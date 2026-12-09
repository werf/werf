package image

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gookit/color"

	"github.com/werf/logboek"
	"github.com/werf/logboek/pkg/style"
	"github.com/werf/logboek/pkg/types"
	"github.com/werf/werf/v3/pkg/build/stage"
	stage_instruction "github.com/werf/werf/v3/pkg/build/stage/instruction"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/docker_registry"
	"github.com/werf/werf/v3/pkg/dockerfile"
	"github.com/werf/werf/v3/pkg/giterminism_manager"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/logging"
	"github.com/werf/werf/v3/pkg/storage/manager"
)

type BaseImageType string

const (
	ImageFromRegistryAsBaseImage BaseImageType = "ImageFromRegistryAsBaseImage"
	FromImage                    BaseImageType = "FromImage"
	NoBaseImage                  BaseImageType = "NoBaseImage"
	ScratchBaseImage             BaseImageType = "ScratchBaseImage"
)

type CommonImageOptions struct {
	prepareLocalGitRepo func() error
	loggedGitCommits    map[[2]string]struct{}

	Conveyor           Conveyor
	GiterminismManager *giterminism_manager.Manager
	ContainerBackend   container_backend.ContainerBackend
	StorageManager     manager.StorageManagerInterface
	ProjectDir         string
	ProjectName        string
	ContainerWerfDir   string
	TmpDir             string

	ForceTargetPlatformLogging bool
}

type ImageOptions struct {
	CommonImageOptions
	IsFinal                          bool
	DockerfileImageConfig            *config.ImageFromDockerfile
	StapelImageConfig                config.StapelImageInterface
	IsDockerfileImage                bool
	RequiresResolvedDependencyInputs bool

	BaseImageReference        string
	BaseImageName             string
	FetchLatestBaseImage      bool
	UseCustomTag              bool
	DockerfileExpanderFactory dockerfile.ExpanderFactory
}

func NewImage(ctx context.Context, targetPlatform, name string, baseImageType BaseImageType, opts ImageOptions) (*Image, error) {
	switch baseImageType {
	case NoBaseImage, ImageFromRegistryAsBaseImage, FromImage, ScratchBaseImage:
	default:
		panic(fmt.Sprintf("unknown opts.BaseImageType %q", baseImageType))
	}

	if targetPlatform == "" {
		panic("assertion: targetPlatform cannot be empty")
	}

	i := &Image{
		Name:                             name,
		CommonImageOptions:               opts.CommonImageOptions,
		IsFinal:                          opts.IsFinal,
		IsDockerfileImage:                opts.IsDockerfileImage,
		DockerfileImageConfig:            opts.DockerfileImageConfig,
		StapelImageConfig:                opts.StapelImageConfig,
		RequiresResolvedDependencyInputs: opts.RequiresResolvedDependencyInputs,
		TargetPlatform:                   targetPlatform,

		baseImageType:             baseImageType,
		baseImageReference:        opts.BaseImageReference,
		baseImageName:             opts.BaseImageName,
		dockerfileExpanderFactory: opts.DockerfileExpanderFactory,
		useCustomTag:              opts.UseCustomTag,
	}

	if opts.FetchLatestBaseImage {
		if err := i.setupBaseImageRepoDigest(ctx, i.baseImageReference); err != nil {
			return nil, fmt.Errorf("error fetching base image id from registry: %w", err)
		}
	}

	return i, nil
}

type Image struct {
	CommonImageOptions

	IsFinal                          bool
	IsDockerfileImage                bool
	IsDockerfileTargetStage          bool
	Name                             string
	DockerfileImageConfig            *config.ImageFromDockerfile
	StapelImageConfig                config.StapelImageInterface
	RequiresResolvedDependencyInputs bool
	TargetPlatform                   string
	BuildDuration                    time.Duration
	AnchorReused                     bool
	ContentAnchorOutLog              []byte
	ContentAnchorErrLog              []byte
	Requested                        bool
	// Skipped marks an image that no image being built needs: it is not final,
	// was not requested explicitly, and every image depending on it is reused
	// by its content anchor. Such an image is not processed at all and has no
	// content tag desc.
	Skipped bool

	anchorDigest        string
	buildContextArchive *BuildContextArchive

	stages            []stage.Interface
	stageDurations    map[stage.StageName]time.Duration
	lastNonEmptyStage stage.Interface
	contentTagDesc    *image.StageDesc
	rebuilt           bool
	useCustomTag      bool

	baseImageType             BaseImageType
	baseImageReference        string
	baseImageName             string
	dockerfileExpanderFactory dockerfile.ExpanderFactory

	// NOTICE: baseImageRepoId is a legacy field, better use Digest instead everywhere
	baseImageRepoId     string
	baseImageRepoDigest string

	baseStageImage       *stage.StageImage
	contentTagStageImage *stage.StageImage

	stagedDockerfileBaseEnv map[string]string

	logImageIndex  int
	logTotalImages int

	hasWorkerID bool
	workerID    int

	// dependencyNames holds the names (same TargetPlatform) of the images this
	// image must be fully built after: base image (fromImage), import/artifact
	// sources, explicit `dependencies:`, and — for staged Dockerfile images —
	// the werf-image-name of every other Dockerfile stage referenced via
	// `FROM`/`COPY --from=`/`RUN --mount=from=`.
	dependencyNames []string

	// platformDependencies holds the images this image must be fully built after
	// that are taken for an explicit platform (import.platform) instead of
	// the image's own TargetPlatform.
	platformDependencies []PlatformDependency
}

type PlatformDependency struct {
	Name     string
	Platform string
}

func (i *Image) AddPlatformDependency(name, platform string) {
	dep := PlatformDependency{Name: name, Platform: platform}
	if slices.Contains(i.platformDependencies, dep) {
		return
	}
	i.platformDependencies = append(i.platformDependencies, dep)
}

func (i *Image) GetPlatformDependencies() []PlatformDependency {
	return i.platformDependencies
}

// AddDependencyName registers another image (by name, same target platform)
// that must be fully built before this image's build can start.
func (i *Image) AddDependencyName(name string) {
	for _, existing := range i.dependencyNames {
		if existing == name {
			return
		}
	}
	i.dependencyNames = append(i.dependencyNames, name)
}

// GetDependencyNames returns the names of images this image directly depends on.
func (i *Image) GetDependencyNames() []string {
	return i.dependencyNames
}

// BuildsOnRuntimePlatform reports that the stapel image targets a non-linux OS, which cannot run build
// containers. Such an image is assembled by the stapel toolchain on the runtime platform, and only its
// last stage is labeled with TargetPlatform.
func (i *Image) BuildsOnRuntimePlatform() bool {
	return i.StapelImageConfig != nil && !stage.IsLinuxPlatform(i.TargetPlatform)
}

// StageImagePlatform returns the platform of the container images that the stages are built as.
func (i *Image) StageImagePlatform() string {
	if i.BuildsOnRuntimePlatform() {
		return i.ContainerBackend.GetRuntimePlatform()
	}
	return i.TargetPlatform
}

func (i *Image) LogName() string {
	return logging.ImageLogName(i.Name)
}

func (i *Image) ShouldLogPlatform() bool {
	return i.ForceTargetPlatformLogging || i.TargetPlatform != i.ContainerBackend.GetRuntimePlatform()
}

func (i *Image) LogDetailedName() string {
	var targetPlatformForLog string
	if i.ShouldLogPlatform() {
		targetPlatformForLog = i.TargetPlatform
	}

	opts := []logging.Option{logging.WithProgress(i.logImageIndex+1, i.logTotalImages)}
	if i.hasWorkerID {
		opts = append(opts, logging.WithWorker(i.workerID))
	}

	return logging.ImageLogProcessName(i.Name, i.IsFinal, targetPlatformForLog, opts...)
}

// LogPlanName is like LogDetailedName but without a progress number: it is
// meant for pre-build listings (e.g. a "concurrent build plan" preview)
// where no build-order index is known yet, unlike LogDetailedName which is
// used for real build-time log lines.
func (i *Image) LogPlanName() string {
	var targetPlatformForLog string
	if i.ShouldLogPlatform() {
		targetPlatformForLog = i.TargetPlatform
	}
	return logging.ImageLogProcessName(i.Name, i.IsFinal, targetPlatformForLog)
}

// SetBuildOrderIndex overrides the image's log progress index (see
// LogDetailedName). ImagesTree.Calculate assigns a static index reflecting
// each image's position in the dependency graph's topological order, which
// is only a meaningful "build progress" indicator for the sequential build
// path. The parallel build scheduler calls this to reassign the index to
// reflect the image's actual position in real build-start order instead.
func (i *Image) SetBuildOrderIndex(index int) {
	i.logImageIndex = index
}

// SetBuildTotalImages excludes images omitted after anchor resolution from log progress.
func (i *Image) SetBuildTotalImages(total int) {
	i.logTotalImages = total
}

// GetBuildOrderIndex returns the image's current log progress index (see
// SetBuildOrderIndex).
func (i *Image) GetBuildOrderIndex() int {
	return i.logImageIndex
}

// SetWorkerID annotates the image's log lines (see LogDetailedName) with
// the parallel worker that is building it, so the log tells which images
// shared a worker and thus were built one after another. The blocks
// themselves come out in build-order index order, whichever worker built
// them (see parallel.Printer).
func (i *Image) SetWorkerID(id int) {
	i.hasWorkerID = true
	i.workerID = id
}

// GetWorkerID returns the worker ID set via SetWorkerID and whether one was
// ever set (false for images built via the sequential path, which has no
// concept of parallel workers).
func (i *Image) GetWorkerID() (int, bool) {
	return i.workerID, i.hasWorkerID
}

func (i *Image) LogProcessStyle() color.Style {
	return ImageLogProcessStyle(i.IsFinal)
}

func (i *Image) LogTagStyle() color.Style {
	return ImageLogTagStyle(i.IsFinal)
}

func ImageLogProcessStyle(isFinal bool) color.Style {
	return logging.ImageDefaultStyle(isFinal)
}

func ImageLogTagStyle(isFinal bool) color.Style {
	return logging.ImageDefaultStyle(isFinal)
}

func (i *Image) IsBasedOnStage() bool {
	return i.baseImageType == FromImage
}

func (i *Image) SetStages(stages []stage.Interface) {
	i.stages = stages
}

func (i *Image) GetStages() []stage.Interface {
	return i.stages
}

func (i *Image) AddStageDuration(stageName stage.StageName, d time.Duration) {
	if d <= 0 {
		return
	}
	if i.stageDurations == nil {
		i.stageDurations = make(map[stage.StageName]time.Duration)
	}
	i.stageDurations[stageName] += d
}

func (i *Image) GetStageDuration(stageName stage.StageName) time.Duration {
	if i.stageDurations == nil {
		return 0
	}
	return i.stageDurations[stageName]
}

func (i *Image) SetLastNonEmptyStage(stg stage.Interface) {
	i.lastNonEmptyStage = stg
}

func (i *Image) GetLastNonEmptyStage() stage.Interface {
	return i.lastNonEmptyStage
}

func (i *Image) SetAnchorDigest(digest string) {
	i.anchorDigest = digest
}

func (i *Image) GetAnchorDigest() string {
	return i.anchorDigest
}

func (i *Image) GetOrCreateBuildContextArchive(ctx context.Context) (*BuildContextArchive, error) {
	if i.buildContextArchive != nil {
		return i.buildContextArchive, nil
	}

	archive := NewBuildContextArchive(i.GiterminismManager, i.TmpDir)
	if err := archive.Create(ctx, container_backend.BuildContextArchiveCreateOptions{
		DockerfileRelToContextPath: i.DockerfileImageConfig.Dockerfile,
		ContextGitSubDir:           i.DockerfileImageConfig.Context,
		ContextAddFiles:            i.DockerfileImageConfig.ContextAddFiles,
	}); err != nil {
		return nil, fmt.Errorf("unable to create build context archive: %w", err)
	}
	i.buildContextArchive = archive

	return archive, nil
}

func (i *Image) SetContentTagDesc(desc *image.StageDesc) {
	i.contentTagDesc = desc
}

func (i *Image) GetContentTagDesc() *image.StageDesc {
	return i.contentTagDesc
}

func (i *Image) GetStage(name stage.StageName) stage.Interface {
	for _, s := range i.stages {
		if s.Name() == name {
			return s
		}
	}

	return nil
}

func (i *Image) GetStageID() string {
	return i.GetContentTagDesc().Info.Tag
}

func (i *Image) UsesBuildContext() bool {
	for _, stg := range i.GetStages() {
		if stg.UsesBuildContext() {
			return true
		}
	}

	return false
}

func (i *Image) UseCustomTag() bool {
	return i.useCustomTag
}

func (i *Image) GetName() string {
	return i.Name
}

func (i *Image) GetLogName() string {
	return i.LogName()
}

func (i *Image) SetStagedDockerfileBaseEnv(env map[string]string) {
	i.stagedDockerfileBaseEnv = env
}

func (i *Image) GetStagedDockerfileBaseEnv() map[string]string {
	return i.stagedDockerfileBaseEnv
}

func (i *Image) SetRebuilt(rebuilt bool) {
	i.rebuilt = rebuilt
}

func (i *Image) GetRebuilt() bool {
	return i.rebuilt
}

func (i *Image) ExpandDependencies(ctx context.Context, baseEnv map[string]string) error {
	for _, stg := range i.stages {
		if err := stg.ExpandDependencies(ctx, i.Conveyor, baseEnv); err != nil {
			return fmt.Errorf("unable to expand dependencies for stage %q: %w", stg.Name(), err)
		}
	}
	return nil
}

func isUnsupportedMediaTypeError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unsupported MediaType")
}

func (i *Image) GetContentTagStageImage() *stage.StageImage {
	if i.contentTagDesc == nil {
		return nil
	}
	stageImage := i.Conveyor.GetOrCreateStageImage(i.contentTagDesc.Info.Name, nil, nil, i)
	stageImage.Image.SetStageDesc(i.contentTagDesc)
	return stageImage
}

func (i *Image) SetupBaseImage(ctx context.Context, storageManager manager.StorageManagerInterface, storageOpts manager.StorageOptions) error {
	logboek.Context(ctx).Debug().LogF(" -- SetupBaseImage for %q\n", i.Name)

	switch i.baseImageType {
	case FromImage:
		baseImg, err := i.Conveyor.FindImage(i.TargetPlatform, i.baseImageName)
		if err != nil {
			return fmt.Errorf("base image for %q: %w", i.Name, err)
		}

		i.contentTagStageImage = baseImg.GetContentTagStageImage()
		if i.contentTagStageImage == nil {
			return fmt.Errorf("base image %q has no content tag", i.baseImageName)
		}

		i.baseImageReference = i.contentTagStageImage.Image.Name()
		i.baseStageImage = i.contentTagStageImage

		i.adoptResolvedBaseImageReference()

	case ImageFromRegistryAsBaseImage:
		if i.IsDockerfileImage && i.dockerfileExpanderFactory != nil {
			dependenciesArgs := stage.ResolveDependenciesArgs(i.TargetPlatform, i.DockerfileImageConfig.Dependencies, i.Conveyor)
			ref, err := i.dockerfileExpanderFactory.GetExpander(dockerfile.ExpandOptions{SkipUnsetEnv: false}).ProcessWordWithMap(i.baseImageReference, dependenciesArgs)
			if err != nil {
				return fmt.Errorf("unable to expand dockerfile base image reference %q: %w", i.baseImageReference, err)
			}
			i.baseImageReference = ref
		}

		// TODO: do not use container_backend.LegacyStageImage for base image.
		stageImageName := i.baseImageReference
		if i.baseImageReference == "scratch" {
			stageImageName = fmt.Sprintf("werf-scratch-%s", uuid.New().String())
		}
		i.baseStageImage = i.Conveyor.GetOrCreateStageImage(stageImageName, nil, nil, i)

		// Do not override the base image description if it is already set.
		// TODO: It might be a stage as base image (passed as dependency), and the absence of StageID in the description will lead to breaking the logic.
		if i.baseStageImage.Image.GetStageDesc() != nil && i.baseStageImage.Image.GetStageDesc().Info != nil {
			break
		}

	case ScratchBaseImage:
		i.baseStageImage = i.Conveyor.GetOrCreateStageImage("scratch", nil, nil, i)
		i.baseStageImage.Image.SetStageDesc(&image.StageDesc{
			StageID: nil,
			Info:    &image.Info{Name: "scratch", Env: nil},
		})

	case NoBaseImage:

	default:
		panic(fmt.Sprintf("unknown base image type %q", i.baseImageType))
	}

	return nil
}

// TODO(staged-dockerfile): this is only for compatibility with stapel-builder logic, and this should be unified with new staged-dockerfile logic
func (i *Image) GetBaseStageImage() *stage.StageImage {
	return i.baseStageImage
}

func (i *Image) GetBaseImageReference() string {
	return i.baseImageReference
}

func (i *Image) GetBaseImageName() string {
	return i.baseImageName
}

// adoptResolvedBaseImageReference hands the base reference resolved for an internal base
// to the FROM stage, which is built before the reference exists and would otherwise keep
// hashing an empty one: two images differing only in their base would share a digest.
func (i *Image) adoptResolvedBaseImageReference() {
	if len(i.stages) == 0 {
		return
	}

	fromStage, ok := i.stages[0].(*stage_instruction.From)
	if !ok {
		return
	}

	fromStage.BaseImageReference = i.baseImageReference
}

func (i *Image) GetBaseImageRepoDigest() string {
	return i.baseImageRepoDigest
}

const (
	BaseImageSourceTypeRepo     = "repo"
	BaseImageSourceTypeRegistry = "registry"
)

type FetchBaseImageInfo struct {
	BaseImagePulled bool
	BaseImageSource string
}

func debugStagesStorage() bool {
	return os.Getenv("WERF_DEBUG_STAGES_STORAGE") == "1"
}

func (i *Image) setBaseStageImageInfo(info *image.Info) {
	stageDesc := i.baseStageImage.Image.GetStageDesc()
	if stageDesc == nil {
		stageDesc = &image.StageDesc{}
	} else {
		stageDescCopy := *stageDesc
		stageDesc = &stageDescCopy
	}
	stageDesc.Info = info
	i.baseStageImage.Image.SetStageDesc(stageDesc)
}

func (i *Image) FetchBaseImage(ctx context.Context) (FetchBaseImageInfo, error) {
	logboek.Context(ctx).Debug().LogF(" -- FetchBaseImage for %q\n", i.Name)

	switch i.baseImageType {
	case ImageFromRegistryAsBaseImage:
		// TODO: Refactor, move manifest fetching into SetupBaseImage, only pull image in FetchBaseImage method

		// Check if image exists locally and is up-to-date.
		if info, err := i.ContainerBackend.GetImageInfo(ctx, i.baseStageImage.Image.Name(), container_backend.GetImageInfoOpts{TargetPlatform: i.TargetPlatform}); err != nil {
			return FetchBaseImageInfo{}, fmt.Errorf("unable to inspect local image %s: %w", i.baseStageImage.Image.Name(), err)
		} else if info != nil {
			if debugStagesStorage() {
				logboek.Context(ctx).Debug().LogF("GetImageInfo of %q -> %#v\n", i.baseStageImage.Image.Name(), info)
			}

			// TODO: do not use container_backend.LegacyStageImage for base image
			i.setBaseStageImageInfo(info)

			err = i.setupBaseImageRepoDigest(ctx, i.baseStageImage.Image.Name())
			if (i.baseImageRepoDigest != "" && i.baseImageRepoDigest == info.RepoDigest) || (err != nil && !isUnsupportedMediaTypeError(err)) {
				if err != nil {
					logboek.Context(ctx).Warn().LogF("WARNING: cannot get base image id (%s): %s\n", i.baseStageImage.Image.Name(), err)
					logboek.Context(ctx).Warn().LogF("WARNING: using existing image %s without pull\n", i.baseStageImage.Image.Name())
					logboek.Context(ctx).Warn().LogOptionalLn()
				} else {
					logboek.Context(ctx).Info().LogF("No pull needed for base image %s of image %q: image by digest %s is up to date\n", i.baseImageReference, i.Name, i.baseImageRepoDigest)
				}
				// No image pull
				return FetchBaseImageInfo{BaseImagePulled: false}, nil
			}
		}

		if err := logboek.Context(ctx).Default().LogProcess("Pulling base image %s", i.baseStageImage.Image.Name()).
			Options(func(options types.LogProcessOptionsInterface) {
				options.Style(style.Highlight())
			}).
			DoError(func() error {
				return container_backend.PullImageFromRegistry(ctx, i.ContainerBackend, i.baseStageImage.Image)
			}); err != nil {
			return FetchBaseImageInfo{}, err
		}

		info, err := i.ContainerBackend.GetImageInfo(ctx, i.baseStageImage.Image.Name(), container_backend.GetImageInfoOpts{TargetPlatform: i.TargetPlatform})
		if err != nil {
			return FetchBaseImageInfo{}, fmt.Errorf("unable to inspect local image %s: %w", i.baseStageImage.Image.Name(), err)
		}

		if info == nil {
			return FetchBaseImageInfo{}, fmt.Errorf("unable to inspect local image %s after successful pull: image is not exist", i.baseStageImage.Image.Name())
		}

		i.setBaseStageImageInfo(info)

		return FetchBaseImageInfo{BaseImagePulled: true, BaseImageSource: BaseImageSourceTypeRegistry}, nil
	case FromImage:
		info, err := i.StorageManager.FetchStageImage(ctx, i.ContainerBackend, i.baseImageName, i.contentTagStageImage)
		return FetchBaseImageInfo{BaseImagePulled: info.BaseImagePulled, BaseImageSource: info.BaseImageSource}, err

	case ScratchBaseImage:
		return FetchBaseImageInfo{}, nil

	case NoBaseImage:
		return FetchBaseImageInfo{BaseImagePulled: true, BaseImageSource: BaseImageSourceTypeRepo}, nil

	default:
		panic(fmt.Sprintf("unknown base image type %q", i.baseImageType))
	}
}

func packRepoIDAndDigest(repoID, digest string) string {
	return fmt.Sprintf("%s/%s", repoID, digest)
}

func unpackRepoIDAndDigest(packed string) (string, string) {
	parts := strings.SplitN(packed, "/", 2)
	return parts[0], parts[1]
}

func (i *Image) setupBaseImageRepoDigest(ctx context.Context, reference string) error {
	i.Conveyor.GetServiceRWMutex("baseImagesRepoIdsCache" + reference).Lock()
	defer i.Conveyor.GetServiceRWMutex("baseImagesRepoIdsCache" + reference).Unlock()

	switch {
	case i.baseImageRepoId != "":
		return nil
	case i.Conveyor.IsBaseImagesRepoIdsCacheExist(reference):
		i.baseImageRepoId, i.baseImageRepoDigest = unpackRepoIDAndDigest(i.Conveyor.GetBaseImagesRepoIdsCache(reference))
		return nil
	case i.Conveyor.IsBaseImagesRepoErrCacheExist(reference):
		return i.Conveyor.GetBaseImagesRepoErrCache(reference)
	}

	var fetchedBaseRepoImage *image.Info
	processMsg := fmt.Sprintf("Trying to get from base image id from registry (%s)", reference)
	if err := logboek.Context(ctx).Info().LogProcessInline(processMsg).DoError(func() error {
		var fetchImageIdErr error
		fetchedBaseRepoImage, fetchImageIdErr = docker_registry.API().GetRepoImage(ctx, reference)
		if fetchImageIdErr != nil {
			i.Conveyor.SetBaseImagesRepoErrCache(reference, fetchImageIdErr)
			return fmt.Errorf("can not get base image id from registry (%s): %w", reference, fetchImageIdErr)
		}

		return nil
	}); err != nil {
		return err
	}

	i.baseImageRepoId = fetchedBaseRepoImage.ID
	i.baseImageRepoDigest = fetchedBaseRepoImage.RepoDigest
	i.Conveyor.SetBaseImagesRepoIdsCache(reference, packRepoIDAndDigest(i.baseImageRepoId, i.baseImageRepoDigest))

	return nil
}

func EnvToMap(env []string) map[string]string {
	res := make(map[string]string)
	for _, kv := range env {
		k, v := parseKeyValue(kv)
		res[k] = v
	}
	return res
}

func parseKeyValue(env string) (string, string) {
	parts := strings.SplitN(env, "=", 2)
	v := ""
	if len(parts) > 1 {
		v = parts[1]
	}

	return parts[0], v
}

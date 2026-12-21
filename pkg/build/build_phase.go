package build

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"golang.org/x/sync/semaphore"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/logboek/pkg/style"
	"github.com/werf/logboek/pkg/types"
	"github.com/werf/werf/v3/pkg/build/cleanup"
	"github.com/werf/werf/v3/pkg/build/image"
	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/build/stage/instruction"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/container_backend"
	backend_instruction "github.com/werf/werf/v3/pkg/container_backend/instruction"
	"github.com/werf/werf/v3/pkg/docker_registry"
	imagePkg "github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/logging"
	"github.com/werf/werf/v3/pkg/opstats"
	"github.com/werf/werf/v3/pkg/stapel"
	"github.com/werf/werf/v3/pkg/storage"
	"github.com/werf/werf/v3/pkg/storage/manager"
	"github.com/werf/werf/v3/pkg/telemetry"
	"github.com/werf/werf/v3/pkg/util/parallel"
	"github.com/werf/werf/v3/pkg/werf"
)

type BuildPhaseOptions struct {
	BuildOptions
	ShouldBeBuiltMode bool
}

type BuildOptions struct {
	ImageBuildOptions container_backend.BuildOptions
	IntrospectOptions
	RequireBuiltImages bool

	ReportPath       string
	ReportFormat     ReportFormat
	ReportOperations bool

	SkipImageMetadataPublication bool
	SkipAddManagedImagesRecords  bool
	CustomTagFuncList            []imagePkg.CustomTagFunc
}

type IntrospectOptions struct {
	Targets []IntrospectTarget
}

type IntrospectTarget struct {
	ImageName string
	StageName string
}

func (opts *IntrospectOptions) ImageStageShouldBeIntrospected(imageName, stageName string) bool {
	for _, s := range opts.Targets {
		if (s.ImageName == "*" || s.ImageName == imageName) && s.StageName == stageName {
			return true
		}
	}

	return false
}

func NewBuildPhase(c *Conveyor, opts BuildPhaseOptions) *BuildPhase {
	if opts.ShouldBeBuiltMode {
		opts.SkipImageMetadataPublication = true
		opts.SkipAddManagedImagesRecords = true
	}

	return &BuildPhase{
		BasePhase:         BasePhase{c},
		BuildPhaseOptions: opts,
		ImagesReport:      NewImagesReport(),
	}
}

type BuildPhase struct {
	BasePhase
	BuildPhaseOptions

	StagesIterator *StagesIterator
	ImagesReport   *ImagesReport

	buildContextArchive       container_backend.BuildContextArchiver
	finalPublicationSemaphore *semaphore.Weighted
}

func GenerateImageEnv(werfImageName, imageName string) string {
	return fmt.Sprintf("WERF_%s_DOCKER_IMAGE_NAME=%s", normalizeImageEnvName(werfImageName), imageName)
}

func normalizeImageEnvName(werfImageName string) string {
	normalizedName := strings.ToUpper(werfImageName)
	for _, character := range []string{"/", "-", ".", "+"} {
		normalizedName = strings.ReplaceAll(normalizedName, character, "_")
	}

	return normalizedName
}

func (phase *BuildPhase) Name() string {
	return "build"
}

func (phase *BuildPhase) BeforeImages(ctx context.Context) error {
	if err := phase.Conveyor.StorageManager.InitCache(ctx); err != nil {
		return fmt.Errorf("unable to init storage manager cache: %w", err)
	}

	imagesPairs := phase.Conveyor.imagesTree.GetImagesByName(false)

	backend := "docker"
	if phase.Conveyor.ContainerBackend.HasStapelBuildSupport() {
		backend = "buildah"
	}

	werfInContainer := os.Getenv("WERF_CONTAINERIZED") == "yes"

	phase.ImagesReport.Runtime = RuntimeInfo{
		WerfVersion: werf.Version,
		Backend:     backend,
		InContainer: werfInContainer,
	}

	telemetry.GetTelemetryWerfIO().BuildStarted(ctx, len(imagesPairs), backend, werfInContainer)

	if err := phase.calculateAnchorDigests(ctx); err != nil {
		return fmt.Errorf("unable to calculate content-based digests: %w", err)
	}

	if err := phase.resolveAvailableContentAnchors(ctx); err != nil {
		return fmt.Errorf("unable to resolve available content anchors: %w", err)
	}

	phase.skipUnneededImages()

	return nil
}

func (phase *BuildPhase) calculateAnchorDigests(ctx context.Context) error {
	defer opstats.Observe(ctx, opstats.OperationContentDigests)()

	graph := phase.Conveyor.imagesTree.GetImagesGraph()
	if graph == nil {
		return nil
	}

	nodes := graph.Nodes()
	calculate := func(ctx context.Context, img *image.Image) error {
		dependencies := graph.Dependencies(img)
		if !canCalculateAnchorDigest(img, dependencies) {
			return nil
		}

		return phase.calculateAnchorDigest(ctx, img, dependencies, false)
	}

	workers := phase.prepassWorkers(len(nodes))
	if workers <= 1 {
		for _, img := range nodes {
			if err := calculate(ctx, img); err != nil {
				return err
			}
		}

		return nil
	}

	scheduler := newGraphScheduler(graph)

	return parallel.DoTasksDynamic(ctx, parallel.DoTasksOptions{MaxNumberOfWorkers: workers}, scheduler.next, func(ctx context.Context, taskID int) error {
		img := nodes[taskID]
		if err := calculate(ctx, img); err != nil {
			return err
		}
		scheduler.complete(img)

		return nil
	})
}

// prepassWorkers keeps the anchor prepass sequential unless the build itself is
// parallel, so a build that a user asked to run one image at a time does not
// start talking to the storage concurrently.
func (phase *BuildPhase) prepassWorkers(numberOfTasks int) int {
	if !phase.Conveyor.Parallel || numberOfTasks <= 1 {
		return 1
	}

	workers := int(phase.Conveyor.ParallelTasksLimit)
	if workers <= 0 || workers > numberOfTasks {
		workers = numberOfTasks
	}

	return workers
}

func canCalculateAnchorDigest(img *image.Image, dependencies []*image.Image) bool {
	return !img.RequiresResolvedDependencyInputs && !slices.ContainsFunc(dependencies, func(dep *image.Image) bool {
		return dep.GetAnchorDigest() == ""
	})
}

func (phase *BuildPhase) calculateAnchorDigest(ctx context.Context, img *image.Image, dependencies []*image.Image, includeResolvedDependencyInputs bool) error {
	stages := img.GetStages()
	if len(stages) == 0 {
		return nil
	}
	anchor := stages[len(stages)-1]
	if !anchor.IsContentAnchor() {
		return nil
	}

	var buildContextArchive container_backend.BuildContextArchiver
	if img.UsesBuildContext() {
		archive, err := img.GetOrCreateBuildContextArchive(ctx)
		if err != nil {
			return fmt.Errorf("image %q: %w", img.Name, err)
		}
		buildContextArchive = archive
	}

	holisticInputs, err := collectHolisticInputs(ctx, img, dependencies, phase.Conveyor, buildContextArchive, includeResolvedDependencyInputs)
	if buildContextArchive != nil {
		buildContextArchive.CleanupExtractedDir(ctx)
	}
	if err != nil {
		return fmt.Errorf("image %q: %w", img.Name, err)
	}

	digest, err := calculateDigest(ctx, string(anchor.Name()), "", nil, phase.Conveyor, calculateDigestOptions{
		TargetPlatform:    img.TargetPlatform,
		BuildCacheVersion: imagePkg.BuildCacheVersion,
		LayerCompression:  img.LayerCompression().DigestInput(),
		Anchor:            true,
		HolisticInputs:    holisticInputs,
	})
	if err != nil {
		return fmt.Errorf("image %q: %w", img.Name, err)
	}
	img.SetAnchorDigest(digest)

	return nil
}

func (phase *BuildPhase) resolveAvailableContentAnchors(ctx context.Context) error {
	defer opstats.Observe(ctx, opstats.OperationContentCacheResolve)()

	graph := phase.Conveyor.imagesTree.GetImagesGraph()
	if graph == nil {
		return nil
	}

	nodes := graph.Nodes()
	resolve := func(ctx context.Context, img *image.Image) error {
		img.Requested = phase.isRequestedImage(img)
		if img.GetAnchorDigest() == "" {
			return nil
		}

		prepass := *phase
		prepass.StagesIterator = NewStagesIterator(phase.Conveyor)

		var outBuf, errBuf bytes.Buffer
		resolveCtx := logboek.NewContext(ctx, logboek.Context(ctx).NewSubLogger(&outBuf, &errBuf))
		if err := prepass.resolveContentAnchor(resolveCtx, img, false); err != nil {
			return fmt.Errorf("image %q: %w", img.Name, err)
		}
		img.ContentAnchorOutLog = bytes.Clone(outBuf.Bytes())
		img.ContentAnchorErrLog = bytes.Clone(errBuf.Bytes())

		return nil
	}

	workers := phase.prepassWorkers(len(nodes))
	if workers <= 1 {
		for _, img := range nodes {
			if err := resolve(ctx, img); err != nil {
				return err
			}
		}

		return nil
	}

	return parallel.DoTasks(ctx, len(nodes), parallel.DoTasksOptions{MaxNumberOfWorkers: workers}, func(ctx context.Context, taskID int) error {
		return resolve(ctx, nodes[taskID])
	})
}

func (phase *BuildPhase) skipUnneededImages() {
	graph := phase.Conveyor.imagesTree.GetImagesGraph()
	if graph == nil {
		return
	}

	nodes := graph.Nodes()
	anchorExists := make(map[*image.Image]bool, len(nodes))
	for _, img := range nodes {
		anchorExists[img] = img.AnchorReused
	}

	markUnneededImages(graph, anchorExists, phase.isRequestedImage)
}

// markUnneededImages marks every non-final image that would have to be built
// while no image being built needs it: one whose own content anchor is gone
// from the storage and whose dependents are all reused by their own content
// anchor. An image that is still available by its content anchor is processed
// normally — reusing it costs nothing and keeps it in the build report.
//
// An image name is decided for all of its platforms at once: the build report
// and the multiplatform image assembly expect every platform of an image name
// to be processed.
func markUnneededImages(graph *image.ImagesGraph, anchorExists map[*image.Image]bool, isRequested func(img *image.Image) bool) {
	nodes := graph.Nodes()

	skipped := make(map[string]bool, len(nodes))
	for _, img := range nodes {
		if img.IsFinal || len(graph.Dependents(img)) == 0 || anchorExists[img] || isRequested(img) {
			skipped[img.Name] = false
			continue
		}
		if _, decided := skipped[img.Name]; !decided {
			skipped[img.Name] = true
		}
	}

	// Dropping an image leaves the images it is built from unneeded in turn, and
	// a dependent of one platform may be decided after a dependency of another,
	// so keep resolving until the decisions stop changing.
	for changed := true; changed; {
		changed = false
		for _, img := range nodes {
			if !skipped[img.Name] {
				continue
			}
			for _, dependent := range graph.Dependents(img) {
				if skipped[dependent.Name] || anchorExists[dependent] {
					continue
				}
				skipped[img.Name] = false
				changed = true
				break
			}
		}
	}

	for _, img := range nodes {
		img.Skipped = skipped[img.Name]
	}
}

func (phase *BuildPhase) isRequestedImage(img *image.Image) bool {
	if slices.Contains(phase.Conveyor.imagesTree.ImagesToProcess.ImageNameList, img.Name) {
		return true
	}

	return slices.ContainsFunc(phase.IntrospectOptions.Targets, func(target IntrospectTarget) bool {
		return target.ImageName == "*" || target.ImageName == img.Name
	})
}

func collectHolisticInputs(ctx context.Context, img *image.Image, dependencies []*image.Image, conveyor stage.Conveyor, buildContextArchive container_backend.BuildContextArchiver, includeResolvedDependencyInputs bool) ([]string, error) {
	var inputs []string

	dependencyInputs := make([]string, 0, len(dependencies))
	for _, dep := range dependencies {
		anchorDigest := dep.GetAnchorDigest()
		if anchorDigest == "" {
			return nil, fmt.Errorf("dependency image %q has no content-based digest", dep.Name)
		}
		dependencyInputs = append(dependencyInputs, fmt.Sprintf("dependency:%s:%s", dep.Name, anchorDigest))
	}

	if img.IsBasedOnStage() {
		dependencyInputs = append(dependencyInputs, fmt.Sprintf("baseImage:%s", img.GetBaseImageName()))
	}

	var configuredDependencies []*config.Dependency
	if img.IsDockerfileImage && img.DockerfileImageConfig != nil {
		configuredDependencies = img.DockerfileImageConfig.Dependencies
		for arg, value := range stage.ResolveDependenciesArgsForContent(configuredDependencies) {
			dependencyInputs = append(dependencyInputs, fmt.Sprintf("dependencyArg:%s:%s", arg, value))
		}
	} else if img.StapelImageConfig != nil {
		configuredDependencies = img.StapelImageConfig.ImageBaseConfig().Dependencies
	}

	if includeResolvedDependencyInputs {
		for _, dependency := range configuredDependencies {
			imageName := conveyor.GetImageContentTagName(img.TargetPlatform, dependency.From)
			imageDigest := conveyor.GetImageContentTagDigest(img.TargetPlatform, dependency.From)
			imageRepo, imageTag := imagePkg.ParseRepositoryAndTag(imageName)
			for _, dependencyImport := range dependency.Imports {
				var value string
				switch dependencyImport.Type {
				case config.ImageNameImport:
					value = imageName
				case config.ImageTagImport:
					value = imageTag
				case config.ImageRepoImport:
					value = imageRepo
				case config.ImageDigestImport:
					value = imageDigest
				default:
					panic(fmt.Sprintf("unexpected dependency import type %q", dependencyImport.Type))
				}
				dependencyInputs = append(dependencyInputs, fmt.Sprintf("dependencyValue:%s:%s:%s:%s:%s", dependency.From, dependencyImport.Type, dependencyImport.TargetBuildArg, dependencyImport.TargetEnv, value))
			}
		}
	}

	sort.Strings(dependencyInputs)
	inputs = append(inputs, dependencyInputs...)

	for _, stg := range img.GetStages() {
		deps, err := stg.GetContentDependencies(ctx, conveyor, buildContextArchive)
		if err != nil {
			return nil, fmt.Errorf("stage %q GetContentDependencies: %w", stg.Name(), err)
		}
		if deps == "" {
			continue
		}
		inputs = append(inputs, fmt.Sprintf("%s:%s", stg.Name(), deps))
	}
	return inputs, nil
}

func (phase *BuildPhase) getPrevNonEmptyStageCreationTsForStage(stg stage.Interface) int64 {
	if stg.IsContentAnchor() {
		return 0
	}
	return phase.getPrevNonEmptyStageCreationTs()
}

func (phase *BuildPhase) AfterImages(ctx context.Context) error {
	forcedTargetPlatforms := phase.Conveyor.GetForcedTargetPlatforms()
	commonTargetPlatforms, err := phase.Conveyor.GetTargetPlatforms()
	if err != nil {
		return fmt.Errorf("invalid common target platforms: %w", err)
	}
	if len(commonTargetPlatforms) == 0 {
		commonTargetPlatforms = []string{phase.Conveyor.ContainerBackend.GetDefaultPlatform()}
	}

	imagesPairs := phase.Conveyor.imagesTree.GetImagesByName(false)
	phase.finalPublicationSemaphore = nil
	if phase.Conveyor.ParallelTasksLimit > 0 {
		phase.finalPublicationSemaphore = semaphore.NewWeighted(phase.Conveyor.ParallelTasksLimit)
	}

	publicationWorkers := len(imagesPairs)
	if phase.Conveyor.ParallelTasksLimit > 0 {
		publicationWorkers = min(publicationWorkers, int(phase.Conveyor.ParallelTasksLimit))
	}
	var nextImage atomic.Int64
	if err := parallel.DoTasksDynamic(ctx, parallel.DoTasksOptions{
		MaxNumberOfWorkers: publicationWorkers,
	}, func(ctx context.Context) (int, bool, error) {
		taskID := int(nextImage.Add(1) - 1)
		return taskID, taskID < len(imagesPairs), nil
	}, func(ctx context.Context, taskId int) error {
		pair := imagesPairs[taskId]

		name, images := pair.Unpair()
		targetPlatforms, err := phase.targetPlatforms(ctx, forcedTargetPlatforms, commonTargetPlatforms, name, images)
		if err != nil {
			return err
		}

		if len(targetPlatforms) == 1 {
			img := images[0]

			if img.IsFinal && phase.Conveyor.StorageManager.GetFinalStagesStorage() != nil {
				if err := phase.publishFinalImage(ctx, name, img); err != nil {
					return err
				}
				logboek.Context(ctx).LogOptionalLn()
			}

			// TODO: Separate LocalStagesStorage and RepoStagesStorage interfaces, local should not include metadata publishing methods at all
			if _, isLocal := phase.Conveyor.StorageManager.GetStagesStorage().(*storage.LocalStagesStorage); !isLocal {
				if err := phase.publishImageMetadata(ctx, name, img); err != nil {
					return fmt.Errorf("unable to publish image %q metadata: %w", name, err)
				}
			}
		} else {
			logIndex, ok := parallel.TaskStartOrder(ctx)
			if !ok {
				logIndex = taskId
			}

			img := image.NewMultiplatformImage(name, images, logIndex, len(imagesPairs))
			phase.Conveyor.imagesTree.SetMultiplatformImage(img)

			// TODO: Separate LocalStagesStorage and RepoStagesStorage interfaces, local should not include metadata publishing methods at all
			if _, isLocal := phase.Conveyor.StorageManager.GetStagesStorage().(*storage.LocalStagesStorage); !isLocal {
				if err := logboek.Context(ctx).LogProcess(img.LogDetailedName()).
					Options(func(options types.LogProcessOptionsInterface) {
						options.Style(logging.ImageMetadataStyle())
					}).
					DoError(func() error {
						if err := phase.publishMultiplatformImageMetadata(ctx, name, img); err != nil {
							return fmt.Errorf("unable to publish image %q multiplatform metadata: %w", name, err)
						}
						return nil
					}); err != nil {
					return err
				}
			}

			if img.IsFinal && phase.Conveyor.StorageManager.GetFinalStagesStorage() != nil {
				if _, isLocal := phase.Conveyor.StorageManager.GetStagesStorage().(*storage.LocalStagesStorage); !isLocal {
					if err := phase.publishMultiplatformFinalImage(ctx, name, img); err != nil {
						return err
					}
				}
			}

			if _, isLocal := phase.Conveyor.StorageManager.GetStagesStorage().(*storage.LocalStagesStorage); !isLocal {
				if err := phase.publishMultiplatformImageCustomTags(ctx, name, img); err != nil {
					return fmt.Errorf("unable to publish image %q multiplatform custom tags: %w", name, err)
				}
			}
		}

		return nil
	}); err != nil {
		return err
	}

	telemetry.GetTelemetryWerfIO().BuildFinished(ctx, true)

	return phase.createReport(ctx, imagesPairs)
}

func (phase *BuildPhase) targetPlatforms(ctx context.Context, forcedTargetPlatforms, commonTargetPlatforms []string, name string, images []*image.Image) ([]string, error) {
	// TODO: this target platforms assertion could be removed in future versions and now exists only as a additional self-testing code
	var targetPlatforms []string
	if len(forcedTargetPlatforms) > 0 {
		targetPlatforms = forcedTargetPlatforms
	} else {
		targetName := name
		nameParts := strings.SplitN(name, "/", 3)
		if len(nameParts) == 3 && nameParts[1] == "stage" {
			targetName = nameParts[0]
		}

		imageTargetPlatforms, err := phase.Conveyor.GetImageTargetPlatforms(targetName)
		if err != nil {
			return []string{}, fmt.Errorf("invalid image %q target platforms: %w", name, err)
		}
		if len(imageTargetPlatforms) > 0 {
			targetPlatforms = imageTargetPlatforms
		} else {
			targetPlatforms = commonTargetPlatforms
		}
	}

	platforms := util.MapFuncToSlice(images, func(img *image.Image) string { return img.TargetPlatform })

AssertAllTargetPlatformsPresent:
	for _, targetPlatform := range targetPlatforms {
		for _, platform := range platforms {
			if targetPlatform == platform {
				logboek.Context(ctx).Debug().LogF("Found image %q built for target platform %q\n", name, targetPlatform)
				continue AssertAllTargetPlatformsPresent
			}
		}
		panic(fmt.Sprintf("There is no image %q built for target platform %q. Please report a bug.", name, targetPlatform))
	}

	if len(targetPlatforms) != len(platforms) {
		panic(fmt.Sprintf("We have built image %q for platforms %v, expected exactly these platforms: %v. Please report a bug.", name, platforms, targetPlatforms))
	}

	return targetPlatforms, nil
}

func (phase *BuildPhase) publishFinalImage(ctx context.Context, name string, img *image.Image) error {
	contentTagDesc := img.GetContentTagDesc()
	if contentTagDesc == nil {
		return fmt.Errorf("content tag desc not set for image %q", name)
	}

	stages := img.GetStages()
	desc, err := phase.copyStageIntoFinalStorages(
		ctx, *contentTagDesc.StageID,
		manager.CopyStageIntoStorageOptions{
			FetchStage:        stages[len(stages)-1],
			ContainerBackend:  phase.Conveyor.ContainerBackend,
			ShouldBeBuiltMode: phase.ShouldBeBuiltMode,
			LogDetailedName:   img.LogDetailedName(),
		},
	)
	if err != nil {
		return fmt.Errorf("unable to copy image into final repo: %w", err)
	}
	img.SetContentTagDesc(desc)

	return nil
}

func (phase *BuildPhase) publishMultiplatformFinalImage(ctx context.Context, name string, img *image.MultiplatformImage) error {
	desc, err := phase.copyStageIntoFinalStorages(
		ctx, img.GetStageID(),
		manager.CopyStageIntoStorageOptions{
			ShouldBeBuiltMode:    phase.ShouldBeBuiltMode,
			ContainerBackend:     phase.Conveyor.ContainerBackend,
			LogDetailedName:      img.Name,
			IsMultiplatformImage: true,
		},
	)
	if err != nil {
		return fmt.Errorf("unable to copy image into final repo: %w", err)
	}
	img.SetFinalStageDesc(desc)

	return nil
}

func (phase *BuildPhase) copyStageIntoFinalStorages(ctx context.Context, stageID imagePkg.StageID, opts manager.CopyStageIntoStorageOptions) (*imagePkg.StageDesc, error) {
	storages := phase.Conveyor.StorageManager.GetFinalStagesStorageList(ctx)
	descriptions := make([]*imagePkg.StageDesc, len(storages))
	publicationWorkers := len(storages)
	if phase.Conveyor.ParallelTasksLimit > 0 {
		publicationWorkers = min(publicationWorkers, int(phase.Conveyor.ParallelTasksLimit))
	}
	var nextStorage atomic.Int64
	if err := parallel.DoTasksDynamic(ctx, parallel.DoTasksOptions{
		MaxNumberOfWorkers: publicationWorkers,
	}, func(ctx context.Context) (int, bool, error) {
		taskID := int(nextStorage.Add(1) - 1)
		return taskID, taskID < len(storages), nil
	}, func(ctx context.Context, taskID int) error {
		if phase.finalPublicationSemaphore != nil {
			if err := phase.finalPublicationSemaphore.Acquire(ctx, 1); err != nil {
				return fmt.Errorf("wait for final image publication slot: %w", err)
			}
			defer phase.finalPublicationSemaphore.Release(1)
		}
		desc, err := phase.Conveyor.StorageManager.CopyStageIntoFinalStorage(ctx, stageID, storages[taskID], opts)
		if err != nil {
			return fmt.Errorf("copy image to final repo %s: %w", storages[taskID].String(), err)
		}
		descriptions[taskID] = desc
		return nil
	}); err != nil {
		return nil, err
	}
	return descriptions[0], nil
}

func (phase *BuildPhase) publishImageMetadata(ctx context.Context, name string, img *image.Image) error {
	if err := phase.addManagedImage(ctx, name); err != nil {
		return err
	}

	if !phase.BuildPhaseOptions.SkipImageMetadataPublication {
		if err := logboek.Context(ctx).Info().
			LogProcess(fmt.Sprintf("Publish image %s git metadata", img.GetName())).
			DoError(func() error {
				return phase.publishImageGitMetadata(ctx, img.GetName(), *img.GetContentTagDesc().StageID)
			}); err != nil {
			return err
		}
	}

	if !img.IsFinal {
		return nil
	}

	if !img.UseCustomTag() {
		return nil
	}

	customTagStorages := phase.Conveyor.StorageManager.GetFinalStagesStorageList(ctx)
	if len(customTagStorages) == 0 {
		customTagStorages = []storage.StagesStorage{phase.Conveyor.StorageManager.GetStagesStorage()}
	}

	for _, customTagStorage := range customTagStorages {
		customContentTagDesc := img.GetContentTagDesc()
		if phase.Conveyor.StorageManager.GetFinalStagesStorage() != nil {
			customContentTagDesc = manager.ConvertStageDescForStagesStorage(customContentTagDesc, customTagStorage)
		}
		if phase.ShouldBeBuiltMode {
			if err := phase.checkCustomImageTagsExistence(ctx, img.GetName(), customContentTagDesc, customTagStorage); err != nil {
				return err
			}
		} else {
			if err := phase.addCustomImageTags(ctx, img.GetName(), customContentTagDesc, customTagStorage, phase.Conveyor.StorageManager.GetMetaStorage(), phase.CustomTagFuncList); err != nil {
				return fmt.Errorf("unable to add custom image tags to stages storage: %w", err)
			}
		}
	}

	return nil
}

func (phase *BuildPhase) publishMultiplatformImageMetadata(ctx context.Context, name string, img *image.MultiplatformImage) error {
	if err := phase.addManagedImage(ctx, name); err != nil {
		return err
	}

	primaryStagesStorage := phase.Conveyor.StorageManager.GetStagesStorage()

	fullImageName := primaryStagesStorage.ConstructStageImageName(phase.Conveyor.ProjectName(), img.GetStageID().Digest, img.GetStageID().CreationTs)
	platforms := img.GetPlatforms()

	container_backend.LogImageName(ctx, fullImageName)
	container_backend.LogMultiplatformImageInfo(ctx, platforms)

	if !phase.ShouldBeBuiltMode {
		if err := primaryStagesStorage.PostMultiplatformImage(ctx, phase.Conveyor.ProjectName(), img.GetStageID().String(), img.GetImagesInfoList(), platforms, storage.PostMultiplatformImageOptions{ManifestAnnotations: img.GetManifestAnnotations()}); err != nil {
			return fmt.Errorf("unable to post multiplatform image %s %s: %w", name, img.GetStageID(), err)
		}
	}

	desc, err := primaryStagesStorage.GetStageDesc(ctx, phase.Conveyor.ProjectName(), img.GetStageID())
	if err != nil {
		if phase.ShouldBeBuiltMode && storage.IsErrStageNotFound(err) {
			return fmt.Errorf("multiplatform image %s %s is not published in %s", name, img.GetStageID(), primaryStagesStorage.String())
		}
		return fmt.Errorf("unable to get image %s %s descriptor: %w", name, img.GetStageID(), err)
	}
	img.SetStageDesc(desc)

	if !phase.BuildPhaseOptions.SkipImageMetadataPublication {
		if err := logboek.Context(ctx).Info().
			LogProcess(fmt.Sprintf("Publish multiarch image %s git metadata", name)).
			DoError(func() error {
				return phase.publishImageGitMetadata(ctx, name, img.GetStageID())
			}); err != nil {
			return err
		}
	}

	return nil
}

func (phase *BuildPhase) publishMultiplatformImageCustomTags(ctx context.Context, name string, img *image.MultiplatformImage) error {
	if !img.IsFinal || !img.UseCustomTag() || len(phase.CustomTagFuncList) == 0 {
		return nil
	}

	customTagStorages := phase.Conveyor.StorageManager.GetFinalStagesStorageList(ctx)
	if len(customTagStorages) == 0 {
		customTagStorages = []storage.StagesStorage{phase.Conveyor.StorageManager.GetStagesStorage()}
	}
	for _, customTagStorage := range customTagStorages {
		customTagStageDesc := img.GetStageDesc()
		if phase.Conveyor.StorageManager.GetFinalStagesStorage() != nil {
			customTagStageDesc = manager.ConvertStageDescForStagesStorage(customTagStageDesc, customTagStorage)
		}
		if phase.ShouldBeBuiltMode {
			if err := phase.checkCustomImageTagsExistence(ctx, name, customTagStageDesc, customTagStorage); err != nil {
				return err
			}
			continue
		}
		if err := phase.addCustomImageTags(ctx, name, customTagStageDesc, customTagStorage, phase.Conveyor.StorageManager.GetMetaStorage(), phase.CustomTagFuncList); err != nil {
			return err
		}
	}
	return nil
}

func (phase *BuildPhase) createReport(ctx context.Context, imagePairs []util.Pair[string, []*image.Image]) error {
	return createBuildReport(ctx, phase, imagePairs)
}

func (phase *BuildPhase) ImageProcessingShouldBeStopped(_ context.Context, _ *image.Image) bool {
	return false
}

func (phase *BuildPhase) BeforeImageStages(ctx context.Context, img *image.Image) (deferFn func(), err error) {
	phase.StagesIterator = NewStagesIterator(phase.Conveyor)

	if stageDesc := img.GetContentTagDesc(); stageDesc != nil {
		if _, err := logboek.Context(ctx).OutStream().Write(img.ContentAnchorOutLog); err != nil {
			return nil, fmt.Errorf("write content anchor stdout log: %w", err)
		}
		if _, err := logboek.Context(ctx).ErrStream().Write(img.ContentAnchorErrLog); err != nil {
			return nil, fmt.Errorf("write content anchor stderr log: %w", err)
		}
		phase.logContentAnchorReuse(ctx, img, stageDesc)
		return nil, nil
	}

	// The content anchor is resolved before the base image is set up: a reused
	// image is not built, so its base image is never needed — and it may not even
	// exist, when nothing being built needs it (see markUnneededImages).
	if err := phase.resolveContentAnchor(ctx, img, true); err != nil {
		return nil, err
	}
	if img.GetContentTagDesc() != nil {
		return nil, nil
	}

	if err := img.SetupBaseImage(ctx, phase.Conveyor.StorageManager, manager.StorageOptions{
		ContainerBackend: phase.Conveyor.ContainerBackend,
		DockerRegistry:   docker_registry.API(),
	}); err != nil {
		return nil, fmt.Errorf("unable to setup base image: %w", err)
	}

	if img.UsesBuildContext() {
		buildContextArchive, err := img.GetOrCreateBuildContextArchive(ctx)
		if err != nil {
			return nil, err
		}
		phase.buildContextArchive = buildContextArchive

		deferFn = func() {
			buildContextArchive.CleanupExtractedDir(ctx)
		}
	}

	return deferFn, nil
}

func (phase *BuildPhase) resolveContentAnchor(ctx context.Context, img *image.Image, logResult bool) error {
	stages := img.GetStages()
	if len(stages) == 0 {
		return nil
	}
	anchor := stages[len(stages)-1]
	if !anchor.IsContentAnchor() {
		return nil
	}

	if img.GetAnchorDigest() == "" {
		graph := phase.Conveyor.imagesTree.GetImagesGraph()
		if graph == nil {
			return fmt.Errorf("calculate deferred content-based digest: images graph is not initialized")
		}
		if err := phase.calculateAnchorDigest(ctx, img, graph.Dependencies(img), img.RequiresResolvedDependencyInputs); err != nil {
			return fmt.Errorf("calculate deferred content-based digest: %w", err)
		}
	}

	// Reusing the content anchor short-circuits conveyor.doImage, so a stage
	// requested for introspection would never be processed.
	if slices.ContainsFunc(stages, func(stg stage.Interface) bool {
		return phase.IntrospectOptions.ImageStageShouldBeIntrospected(img.GetName(), string(stg.Name()))
	}) {
		return nil
	}

	foundInPrimary, unlockFn, err := phase.calculateStage(ctx, img, anchor)
	// Release the digest mutex inline. Holding it would deadlock: if we miss and
	// middles run, the anchor is re-entered via OnImageStage -> calculateStage,
	// which re-locks the same digest. The resolve->build race is closed by the
	// post-check under the mutex in atomicBuildStageImage.
	if unlockFn != nil {
		unlockFn()
	}
	if err != nil {
		return fmt.Errorf("resolve image content tag: %w", err)
	}

	foundSuitable := foundInPrimary
	if !foundSuitable {
		foundInSecondary, err := phase.findAndFetchStageFromSecondaryStagesStorage(ctx, img, anchor)
		if err != nil {
			return fmt.Errorf("resolve image content tag from secondary stages storage: %w", err)
		}
		foundSuitable = foundInSecondary
	}

	if foundSuitable {
		stageDesc := anchor.GetStageImage().Image.GetStageDesc()
		if stageDesc == nil {
			return fmt.Errorf("image content tag for image %q resolved without stage descriptor", img.GetName())
		}
		contentTagDesc, err := phase.authoritativeContentTagDesc(ctx, img, stageDesc)
		if err != nil {
			return fmt.Errorf("resolve image content tag: %w", err)
		}
		img.SetContentTagDesc(contentTagDesc)
		img.AnchorReused = true
		// conveyor.doImage short-circuits when GetContentTagDesc() != nil, so
		// intermediate OnImageStage/AfterImageStages calls are skipped entirely.

		if foundInPrimary && logResult {
			phase.logContentAnchorReuse(ctx, img, stageDesc)
		}
	} else if (phase.ShouldBeBuiltMode || phase.RequireBuiltImages) && logResult {
		logboek.Context(ctx).Warn().LogFHighlight("Content-based digest %s for image %s not found\n", anchor.GetDigest(), img.LogName())
		logboek.Context(ctx).Warn().LogLn()
	}

	return nil
}

func (phase *BuildPhase) logContentAnchorReuse(ctx context.Context, img *image.Image, stageDesc *imagePkg.StageDesc) {
	var platform string
	if img.ShouldLogPlatform() {
		platform = img.TargetPlatform
	}
	logboek.Context(ctx).Default().LogFHighlight("Use previously built image for %s by content-based tag\n", img.LogName())
	container_backend.LogImageInfoByStageDesc(ctx, stageDesc, platform)
}

func (phase *BuildPhase) AfterImageStages(ctx context.Context, img *image.Image) error {
	img.SetLastNonEmptyStage(phase.StagesIterator.PrevNonEmptyStage)
	return nil
}

func (phase *BuildPhase) addManagedImage(ctx context.Context, name string) error {
	if phase.BuildOptions.SkipAddManagedImagesRecords || !phase.Conveyor.ShouldAddManagedImagesRecords() {
		return nil
	}

	metaStorage := phase.Conveyor.StorageManager.GetMetaStorage()
	exist, err := metaStorage.IsManagedImageExist(ctx, phase.Conveyor.ProjectName(), name, storage.WithCache())
	if err != nil {
		return fmt.Errorf("unable to check existence of managed image: %w", err)
	}

	if exist {
		return nil
	}

	if err := metaStorage.AddManagedImage(ctx, phase.Conveyor.ProjectName(), name); err != nil {
		return fmt.Errorf("unable to add image %q to the managed images of project %q: %w", name, phase.Conveyor.ProjectName(), err)
	}

	return nil
}

func (phase *BuildPhase) publishImageGitMetadata(ctx context.Context, imageName string, stageID imagePkg.StageID) error {
	var commits []string

	headCommit := phase.Conveyor.giterminismManager.HeadCommit(ctx)
	commits = append(commits, headCommit)

	stagesStorage := phase.Conveyor.StorageManager.GetStagesStorage()
	metaStorage := phase.Conveyor.StorageManager.GetMetaStorage()

	fullImageName := stagesStorage.ConstructStageImageName(phase.Conveyor.ProjectName(), stageID.Digest, stageID.CreationTs)
	logboek.Context(ctx).Info().LogF("name: %s\n", fullImageName)
	logboek.Context(ctx).Info().LogF("commits:\n")

	for _, commit := range commits {
		logboek.Context(ctx).Info().LogF("  %s\n", commit)

		exist, err := metaStorage.IsImageMetadataExist(ctx, phase.Conveyor.ProjectName(), imageName, commit, stageID.String(), storage.WithCache())
		if err != nil {
			return fmt.Errorf("unable to get image %s metadata by commit %s and stage ID %s: %w", imageName, commit, stageID.String(), err)
		}

		if !exist {
			if err := metaStorage.PutImageMetadata(ctx, phase.Conveyor.ProjectName(), imageName, commit, stageID.String()); err != nil {
				return fmt.Errorf("unable to put image %s metadata by commit %s and stage ID %s: %w", imageName, commit, stageID.String(), err)
			}
		}
	}

	return nil
}

func (phase *BuildPhase) addCustomImageTags(ctx context.Context, imageName string, stageDesc *imagePkg.StageDesc, stagesStorage storage.StagesStorage, primaryStagesStorage storage.PrimaryStagesStorage, customTagFuncList []imagePkg.CustomTagFunc) error {
	if len(customTagFuncList) == 0 {
		return nil
	}

	return logboek.Context(ctx).Default().LogProcess("Adding custom tags").
		Options(func(options types.LogProcessOptionsInterface) {
			options.Style(style.Highlight())
		}).
		DoError(func() error {
			for _, tagFunc := range customTagFuncList {
				tag := tagFunc(imageName, stageDesc.Info.Tag)
				if err := addCustomImageTag(ctx, phase.Conveyor.ProjectName(), stagesStorage, primaryStagesStorage, stageDesc, tag); err != nil {
					return err
				}
			}

			return nil
		})
}

func addCustomImageTag(ctx context.Context, projectName string, stagesStorage storage.StagesStorage, primaryStagesStorage storage.PrimaryStagesStorage, stageDesc *imagePkg.StageDesc, tag string) error {
	return logboek.Context(ctx).Default().LogProcess("tag %s", tag).
		DoError(func() error {
			if err := stagesStorage.AddStageCustomTag(ctx, stageDesc, tag); err != nil {
				return fmt.Errorf("unable to add stage %s custom tag %s in the storage %s: %w", stageDesc.StageID.String(), tag, stagesStorage.String(), err)
			}
			if err := primaryStagesStorage.RegisterStageCustomTag(ctx, projectName, stageDesc, tag); err != nil {
				return fmt.Errorf("unable to register stage %s custom tag %s in the primary storage %s: %w", stageDesc.StageID.String(), tag, primaryStagesStorage.String(), err)
			}

			logboek.Context(ctx).LogFDetails("  name: %s:%s\n", stageDesc.Info.Repository, tag)

			return nil
		})
}

func (phase *BuildPhase) checkCustomImageTagsExistence(ctx context.Context, imageName string, stageDesc *imagePkg.StageDesc, stagesStorage storage.StagesStorage) error {
	if len(phase.CustomTagFuncList) == 0 {
		return nil
	}

	for _, tagFunc := range phase.CustomTagFuncList {
		tag := tagFunc(imageName, stageDesc.Info.Tag)
		if err := stagesStorage.CheckStageCustomTag(ctx, stageDesc, tag); err != nil {
			return fmt.Errorf("check custom tag %q existence failed: %w", tag, err)
		}
	}

	return nil
}

func (phase *BuildPhase) getPrevNonEmptyStageImageSize() int64 {
	if phase.StagesIterator.PrevNonEmptyStage != nil {
		if phase.StagesIterator.PrevNonEmptyStage.GetStageImage().Image.GetStageDesc() != nil {
			return phase.StagesIterator.PrevNonEmptyStage.GetStageImage().Image.GetStageDesc().Info.Size
		}
	}
	return 0
}

func (phase *BuildPhase) getPrevNonEmptyStageCreationTs() int64 {
	if phase.StagesIterator.PrevNonEmptyStage != nil {
		if phase.StagesIterator.PrevNonEmptyStage.GetStageImage().Image.GetStageDesc() != nil {
			return phase.StagesIterator.PrevNonEmptyStage.GetStageImage().Image.GetStageDesc().StageID.CreationTs
		}
	}
	return 0
}

func (phase *BuildPhase) getLogImageNetwork(img *image.Image) string {
	network := phase.ImageBuildOptions.Network
	if network == "" {
		if img.IsDockerfileImage && img.DockerfileImageConfig != nil {
			network = img.DockerfileImageConfig.Network
		} else if img.StapelImageConfig != nil {
			network = img.StapelImageConfig.ImageBaseConfig().Network
		}
	}
	if network == "" {
		network = "default"
	}
	return network
}

func (phase *BuildPhase) OnImageStage(ctx context.Context, img *image.Image, stg stage.Interface) error {
	return phase.StagesIterator.OnImageStage(ctx, img, stg, func(img *image.Image, stg stage.Interface, isEmpty bool) error {
		if isEmpty {
			return nil
		}
		if err := phase.onImageStage(ctx, img, stg); err != nil {
			return err
		}
		if err := phase.afterImageStage(ctx, img, stg); err != nil {
			return err
		}
		return nil
	})
}

func (phase *BuildPhase) onImageStage(ctx context.Context, img *image.Image, stg stage.Interface) error {
	if err := stg.FetchDependencies(ctx, phase.Conveyor, phase.Conveyor.ContainerBackend, docker_registry.API()); err != nil {
		return fmt.Errorf("unable to fetch dependencies for stage %s: %w", stg.LogDetailedName(), err)
	}

	if stg.HasPrevStage() {
		if phase.StagesIterator.PrevNonEmptyStage == nil {
			panic(fmt.Sprintf("expected PrevNonEmptyStage to be set for image %q stage %s", img.GetName(), stg.Name()))
		}
		if phase.StagesIterator.PrevBuiltStage == nil {
			panic(fmt.Sprintf("expected PrevBuiltStage to be set for image %q stage %s", img.GetName(), stg.Name()))
		}
		if phase.StagesIterator.PrevBuiltStage != phase.StagesIterator.PrevNonEmptyStage {
			panic(fmt.Sprintf("expected PrevBuiltStage (%q) to equal PrevNonEmptyStage (%q) for image %q stage %s", phase.StagesIterator.PrevBuiltStage.LogDetailedName(), phase.StagesIterator.PrevNonEmptyStage.LogDetailedName(), img.GetName(), stg.Name()))
		}
	}

	if img.IsDockerfileImage && img.DockerfileImageConfig.Staged {
		if err := stg.ExpandDependencies(ctx, phase.Conveyor, img.GetStagedDockerfileBaseEnv()); err != nil {
			return err
		}
	}

	var foundSuitableStage bool
	var calculateStageCleanupFunc cleanup.Func

	if err := logboek.Context(ctx).Info().LogProcess("Try to find suitable stage for %s", stg.LogDetailedName()).
		DoError(func() error {
			var err error
			foundSuitableStage, calculateStageCleanupFunc, err = phase.calculateStage(ctx, img, stg)
			if err != nil && calculateStageCleanupFunc != nil {
				calculateStageCleanupFunc()
				calculateStageCleanupFunc = nil
			}
			if err != nil {
				return err
			}
			return nil
		}); err != nil {
		if calculateStageCleanupFunc != nil {
			calculateStageCleanupFunc()
		}
		return err
	}
	if calculateStageCleanupFunc != nil {
		defer calculateStageCleanupFunc()
	}

	if foundSuitableStage {
		phase.countStageCacheHit(ctx)
		logboek.Context(ctx).Default().LogFHighlight("Use previously built image for %s\n", stg.LogDetailedName())
		container_backend.LogImageInfo(ctx, stg.GetStageImage().Image, phase.getPrevNonEmptyStageImageSize(), img.ShouldLogPlatform(), phase.getLogImageNetwork(img))

		logboek.Context(ctx).LogOptionalLn()

		if phase.IntrospectOptions.ImageStageShouldBeIntrospected(img.GetName(), string(stg.Name())) {
			if err := introspectStage(ctx, stg); err != nil {
				return err
			}
		}

		stg.SetMeta(&stage.StageMeta{
			Rebuilt: false,
		})

		return nil
	}

	foundSuitableSecondaryStage, err := phase.findAndFetchStageFromSecondaryStagesStorage(ctx, img, stg)
	if err != nil {
		return err
	}

	if !foundSuitableSecondaryStage {
		if phase.RequireBuiltImages {
			return fmt.Errorf("image %q: required stage %s with digest %s not found; build images first without --require-built-images or WERF_REQUIRE_BUILT_IMAGES", img.GetName(), stg.Name(), stg.GetDigest())
		}
		if phase.ShouldBeBuiltMode {
			phase.printShouldBeBuiltError(ctx, img, stg)
			return fmt.Errorf("stages required")
		}

		// Will build a new stage
		i := phase.Conveyor.GetOrCreateStageImage(uuid.New().String(), phase.StagesIterator.GetPrevImage(img, stg), stg, img)
		stg.SetStageImage(i)

		var fetchInfo fetchBaseImageForStageInfo
		reusedPublishedStage := false
		if stg.IsBuildable() {
			info, err := phase.fetchBaseImageForStage(ctx, img, stg)
			if err != nil {
				if !phase.reusePublishedStageAfterFailure(ctx, img, stg, err) {
					return err
				}
				reusedPublishedStage = true
			}
			fetchInfo = info
		} else {
			fetchInfo = fetchBaseImageForStageInfo{
				BaseImagePulled: false,
				BaseImageSource: BaseImageSourceTypeRepo,
			}
		}

		if !reusedPublishedStage {
			if err = phase.prepareStageInstructions(ctx, img, stg); err != nil {
				return err
			}

			reused, err := phase.buildStage(ctx, img, stg)
			if err != nil {
				return err
			}
			reusedPublishedStage = reused
		}

		if reusedPublishedStage {
			stg.SetMeta(&stage.StageMeta{
				Rebuilt: false,
			})
		} else {
			stg.SetMeta(&stage.StageMeta{
				Rebuilt:             true,
				BaseImagePulled:     fetchInfo.BaseImagePulled,
				BaseImageSourceType: fetchInfo.BaseImageSource,
			})
		}
	}

	// debug assertion
	if stg.GetStageImage().Image.GetStageDesc() == nil {
		panic(fmt.Sprintf("expected stage %s image %q built image info (image name = %s) to be set!", stg.Name(), img.GetName(), stg.GetStageImage().Image.Name()))
	}

	if foundSuitableSecondaryStage {
		stg.SetMeta(&stage.StageMeta{
			BaseImageSourceType: BaseImageSourceTypeSecondary,
		})
	}

	// Add managed image record only if there was at least one newly built stage
	if !phase.BuildOptions.SkipAddManagedImagesRecords {
		phase.Conveyor.SetShouldAddManagedImagesRecords()
	}

	return nil
}

func (phase *BuildPhase) afterImageStage(ctx context.Context, img *image.Image, stg stage.Interface) error {
	// TODO(staged-dockerfile): Expand possible ONBUILD instruction into specified intructions,
	// TODO(staged-dockerfile):  proxying ONBUILD instruction to chain of arbitrary instructions.

	if img.IsDockerfileImage && img.DockerfileImageConfig.Staged {
		if _, isFromStage := stg.(*instruction.From); isFromStage {
			img.SetStagedDockerfileBaseEnv(image.EnvToMap(stg.GetStageImage().Image.GetStageDesc().Info.Env))
		}
	}

	if stg.IsContentAnchor() {
		contentTagDesc, err := phase.authoritativeContentTagDesc(ctx, img, stg.GetStageImage().Image.GetStageDesc())
		if err != nil {
			return fmt.Errorf("set image content tag: %w", err)
		}
		img.SetContentTagDesc(contentTagDesc)
	}

	return nil
}

// authoritativeContentTagDesc re-reads from the primary repository the description of an image whose
// manifest digest other images import (dependencies[].imports[].type: ImageDigest). The description at
// hand may come from the local manifest cache or a cache repository, which can hold another serialization
// of the manifest under the same tag, e.g. pushed through a container backend before the tag was cleaned
// up and the stage copied again; the digest of such a manifest does not exist in the primary repository.
func (phase *BuildPhase) authoritativeContentTagDesc(ctx context.Context, img *image.Image, desc *imagePkg.StageDesc) (*imagePkg.StageDesc, error) {
	if !phase.isImageDigestDependency(img) {
		return desc, nil
	}
	stagesStorage := phase.Conveyor.StorageManager.GetStagesStorage()
	if stagesStorage.Address() == storage.LocalStorageAddress {
		return desc, nil
	}

	readStarted := storage.NewStageObservation()
	primaryDesc, err := stagesStorage.GetStageDesc(ctx, phase.Conveyor.ProjectName(), *desc.StageID)
	if storage.IsErrStageUnavailable(err) {
		// The stage was selected by a tag listing and a cached description, which a cache repository
		// that still has the stage keeps providing. Forget both, so that the stage is not selected again
		// until it is published to the repository; nothing is written to the repository, which a check
		// of built images must not do.
		stageImageName := stagesStorage.ConstructStageImageName(phase.Conveyor.ProjectName(), desc.StageID.Digest, desc.StageID.CreationTs)
		if deleteErr := imagePkg.CommonManifestCache.DeleteImageInfo(ctx, stagesStorage.String(), stageImageName); deleteErr != nil {
			return nil, fmt.Errorf("delete stage %s description from local manifest cache: %w", desc.StageID.String(), deleteErr)
		}
		stagesStorage.ForgetStage(ctx, phase.Conveyor.ProjectName(), desc.StageID.Digest, desc.StageID.CreationTs, readStarted)
		return nil, fmt.Errorf("stage %s is not available in %s: %w: %w", desc.StageID.String(), stagesStorage.String(), err, manager.ErrUnexpectedStagesStorageState)
	}
	if err != nil {
		return nil, fmt.Errorf("get stage %s description from %s: %w", desc.StageID.String(), stagesStorage.String(), err)
	}

	return primaryDesc, nil
}

func (phase *BuildPhase) isImageDigestDependency(dependencyImage *image.Image) bool {
	return slices.ContainsFunc(phase.Conveyor.imagesTree.GetImages(), func(img *image.Image) bool {
		if img.TargetPlatform != dependencyImage.TargetPlatform {
			return false
		}

		var dependencies []*config.Dependency
		if img.IsDockerfileImage && img.DockerfileImageConfig != nil {
			dependencies = img.DockerfileImageConfig.Dependencies
		} else if img.StapelImageConfig != nil {
			dependencies = img.StapelImageConfig.ImageBaseConfig().Dependencies
		}

		return slices.ContainsFunc(dependencies, func(dependency *config.Dependency) bool {
			return dependency.From == dependencyImage.Name && slices.ContainsFunc(dependency.Imports, func(dependencyImport *config.DependencyImport) bool {
				return dependencyImport.Type == config.ImageDigestImport
			})
		})
	})
}

func (phase *BuildPhase) findAndFetchStageFromSecondaryStagesStorage(ctx context.Context, img *image.Image, stg stage.Interface) (bool, error) {
	// Promoting a stage out of a secondary stages storage copies it into the primary one, so a
	// check that images are built must not look there at all.
	if phase.ShouldBeBuiltMode {
		return false, nil
	}

	foundSuitableStage := false

	storageManager := phase.Conveyor.StorageManager
	atomicCopySuitableStageFromSecondaryStagesStorage := func(secondaryStageDesc *imagePkg.StageDesc, secondaryStagesStorage storage.StagesStorage) error {
		var stageUnlocked bool
		var unlockStage func()
		if lock, err := phase.Conveyor.StorageLockManager.LockStage(ctx, phase.Conveyor.ProjectName(), stg.GetDigest()); err != nil {
			return fmt.Errorf("unable to lock project %s digest %s: %w", phase.Conveyor.ProjectName(), stg.GetDigest(), err)
		} else {
			unlockStage = func() {
				if stageUnlocked {
					return
				}
				phase.Conveyor.StorageLockManager.Unlock(ctx, lock)
				stageUnlocked = true
			}
			defer unlockStage()
		}

		err := logboek.Context(ctx).Default().LogProcess("Copy suitable stage from secondary %s", secondaryStagesStorage.String()).DoError(func() error {
			stageDescSet, err := storageManager.GetStageDescSetByDigest(ctx, stg.LogDetailedName(), stg.GetDigest(), phase.getPrevNonEmptyStageCreationTsForStage(stg))
			if err != nil {
				return err
			}
			stageDescCopy, err := storageManager.SelectSuitableStageDesc(ctx, phase.Conveyor, stg, stageDescSet)
			if err != nil {
				return err
			}
			if stageDescCopy == nil {
				stageDescCopy, err = storageManager.CopySuitableStageDescByDigest(ctx, secondaryStageDesc, secondaryStagesStorage, storageManager.GetStagesStorage(), phase.Conveyor.ContainerBackend, img.TargetPlatform, img.LayerCompression())
			}
			if err != nil {
				return fmt.Errorf("unable to copy suitable stage %s from %s to %s: %w", secondaryStageDesc.StageID.String(), secondaryStagesStorage.String(), storageManager.GetStagesStorage().String(), err)
			} else {
				i := phase.Conveyor.GetOrCreateStageImage(stageDescCopy.Info.Name, phase.StagesIterator.GetPrevImage(img, stg), stg, img)
				i.Image.SetStageDesc(stageDescCopy)
				stg.SetStageImage(i)

				// The stage digest remains the same, but the content digest may differ (e.g., the content digest of git and some user stages depends on the git commit).
				contentDigest, exist := stageDescCopy.Info.Labels[imagePkg.WerfStageContentDigestLabel]
				if exist {
					stg.SetContentDigest(contentDigest)
				} else {
					panic(fmt.Sprintf("expected stage %q content digest label to be set!", stg.Name()))
				}

				logboek.Context(ctx).Default().LogFHighlight("Use previously built image for %s\n", stg.LogDetailedName())
				container_backend.LogImageInfo(ctx, stg.GetStageImage().Image, phase.getPrevNonEmptyStageImageSize(), img.ShouldLogPlatform(), phase.getLogImageNetwork(img))

				return nil
			}
		})
		if err != nil {
			return err
		}

		unlockStage()

		if err := storageManager.CopyStageIntoCacheStorages(
			ctx, *stg.GetStageImage().Image.GetStageDesc().StageID,
			storageManager.GetCacheStagesStorageList(),
			manager.CopyStageIntoStorageOptions{
				FetchStage:       stg,
				ContainerBackend: phase.Conveyor.ContainerBackend,
				LogDetailedName:  stg.LogDetailedName(),
			},
		); err != nil {
			return fmt.Errorf("unable to copy stage %s into cache storages: %w", stg.GetStageImage().Image.GetStageDesc().StageID.String(), err)
		}

		return nil
	}

ScanSecondaryStagesStorageList:
	for _, secondaryStagesStorage := range storageManager.GetSecondaryStagesStorageList() {
		lookup := storageManager.GetStageDescSetByDigestFromStagesStorageCached
		if phase.RequireBuiltImages {
			lookup = storageManager.GetStageDescSetByDigestFromStagesStorageWithCache
		}
		secondaryStages, err := lookup(ctx, stg.LogDetailedName(), stg.GetDigest(), phase.getPrevNonEmptyStageCreationTsForStage(stg), secondaryStagesStorage)
		if err != nil {
			return false, err
		} else {
			if secondaryStageDesc, err := storageManager.SelectSuitableStageDesc(ctx, phase.Conveyor, stg, secondaryStages); err != nil {
				return false, err
			} else if secondaryStageDesc != nil {
				if err := atomicCopySuitableStageFromSecondaryStagesStorage(secondaryStageDesc, secondaryStagesStorage); err != nil {
					return false, fmt.Errorf("unable to copy suitable stage %s from secondary stages storage %s: %w", secondaryStageDesc.StageID.String(), secondaryStagesStorage.String(), err)
				}
				opstats.CountEvent(ctx, opstats.EventStageCacheHitSecondary)
				foundSuitableStage = true
				break ScanSecondaryStagesStorageList
			}
		}
	}

	return foundSuitableStage, nil
}

type fetchBaseImageForStageInfo struct {
	BaseImagePulled bool
	BaseImageSource string
}

func (phase *BuildPhase) fetchBaseImageForStage(ctx context.Context, img *image.Image, stg stage.Interface) (fetchBaseImageForStageInfo, error) {
	if stg.HasPrevStage() {
		info, err := phase.Conveyor.StorageManager.FetchStage(ctx, phase.Conveyor.ContainerBackend, phase.StagesIterator.PrevBuiltStage)
		return fetchBaseImageForStageInfo{
			BaseImagePulled: info.BaseImagePulled,
			BaseImageSource: info.BaseImageSource,
		}, err
	} else {
		info, err := img.FetchBaseImage(ctx)
		if err != nil {
			return fetchBaseImageForStageInfo{}, fmt.Errorf("unable to fetch base image %q for stage %s: %w", img.GetBaseStageImage().Image.Name(), stg.LogDetailedName(), err)
		}
		stg.GetStageImage().LocalBaseImageID = info.LocalBaseImageID
		return fetchBaseImageForStageInfo{
			BaseImagePulled: info.BaseImagePulled,
			BaseImageSource: info.BaseImageSource,
		}, nil
	}
}

func (phase *BuildPhase) calculateStage(ctx context.Context, img *image.Image, stg stage.Interface) (bool, cleanup.Func, error) {
	var opts calculateDigestOptions
	opts.TargetPlatform = img.TargetPlatform
	opts.BuildCacheVersion = imagePkg.BuildCacheVersion
	opts.LayerCompression = img.LayerCompression().DigestInput()

	var stageDependencies string
	var prevNonEmptyStage stage.Interface
	if stg.IsContentAnchor() {
		// The anchor digest is computed before calculateStage, either during the
		// initial pass or after its dependency values are available. Recomputing
		// it here would mix in instruction data already expanded in place.
		if img.GetAnchorDigest() == "" {
			return false, nil, fmt.Errorf("content-based digest of image %q is not calculated", img.GetName())
		}
	} else {
		// FIXME(stapel-to-buildah): store StageImage-s everywhere in stage and build pkgs
		deps, err := stg.GetDependencies(ctx, phase.Conveyor, phase.Conveyor.ContainerBackend, phase.StagesIterator.GetPrevImage(img, stg), phase.StagesIterator.GetPrevBuiltImage(img, stg), phase.buildContextArchive)
		if err != nil {
			return false, nil, err
		}
		stageDependencies = deps
		prevNonEmptyStage = phase.StagesIterator.PrevNonEmptyStage

		if img.IsDockerfileImage && img.DockerfileImageConfig.Staged {
			if !stg.HasPrevStage() {
				opts.BaseImage = img.GetBaseImageReference()
			}
		}
	}

	stageDigest := img.GetAnchorDigest()
	if !stg.IsContentAnchor() {
		var err error
		stageDigest, err = calculateDigest(ctx, string(stg.Name()), stageDependencies, prevNonEmptyStage, phase.Conveyor, opts)
		if err != nil {
			return false, nil, err
		}
	}
	stg.SetDigest(stageDigest)

	func() {
		stageMutex := phase.Conveyor.GetStageDigestMutex(stg.GetDigest())
		if stageMutex.TryLock() {
			return
		}

		logboek.Context(ctx).Info().LogProcessInline("Waiting for parallel conveyor task using stage %s", stg.LogDetailedName()).
			Options(func(options types.LogProcessInlineOptionsInterface) {
				if !phase.Conveyor.Parallel {
					options.Mute()
				}
			}).
			Do(stageMutex.Lock)
	}()

	storageManager := phase.Conveyor.StorageManager
	var stageDescSet imagePkg.StageDescSet
	var err error
	if phase.ShouldBeBuiltMode || phase.RequireBuiltImages {
		// A stale miss here would fail the build instead of reporting an existing stage, so the
		// lookup must stay strictly fresh.
		stageDescSet, err = storageManager.GetStageDescSetByDigestWithCache(ctx, stg.LogDetailedName(), stageDigest, phase.getPrevNonEmptyStageCreationTsForStage(stg))
	} else {
		// One listing of the stages storage serves the whole build. A stage published by a
		// concurrent builder after that listing is picked up by the fresh lookup every publication
		// makes under the stage lock, so a stale miss costs at most one duplicated stage build.
		stageDescSet, err = storageManager.GetStageDescSetByDigestFromStagesStorageCached(ctx, stg.LogDetailedName(), stageDigest, phase.getPrevNonEmptyStageCreationTsForStage(stg), storageManager.GetStagesStorage())
	}
	if err != nil {
		return false, phase.Conveyor.GetStageDigestMutex(stg.GetDigest()).Unlock, err
	}

	stageDesc, err := storageManager.SelectSuitableStageDesc(ctx, phase.Conveyor, stg, stageDescSet)
	if err != nil {
		return false, phase.Conveyor.GetStageDigestMutex(stg.GetDigest()).Unlock, err
	}

	var stageContentSig string
	foundSuitableStage := false
	if stageDesc != nil {
		i := phase.Conveyor.GetOrCreateStageImage(stageDesc.Info.Name, phase.StagesIterator.GetPrevImage(img, stg), stg, img)
		i.Image.SetStageDesc(stageDesc)
		stg.SetStageImage(i)
		foundSuitableStage = true

		// The stage digest remains the same, but the content digest may differ (e.g., the content digest of git and some user stages depends on the git commit).
		contentDigest, exist := stageDesc.Info.Labels[imagePkg.WerfStageContentDigestLabel]
		if exist {
			stageContentSig = contentDigest
		} else {
			panic(fmt.Sprintf("expected stage %q content digest label to be set!", stg.Name()))
		}
	} else {
		stageContentSig, err = calculateDigest(ctx, fmt.Sprintf("%s-content", stg.Name()), "", stg, phase.Conveyor, calculateDigestOptions{
			TargetPlatform:    img.TargetPlatform,
			BuildCacheVersion: imagePkg.BuildCacheVersion,
			LayerCompression:  img.LayerCompression().DigestInput(),
		})
		if err != nil {
			return false, phase.Conveyor.GetStageDigestMutex(stg.GetDigest()).Unlock, fmt.Errorf("unable to calculate stage %s content digest: %w", stg.Name(), err)
		}
	}

	stg.SetContentDigest(stageContentSig)
	logboek.Context(ctx).Info().LogF("Stage %s content digest: %s\n", stg.LogDetailedName(), stageContentSig)

	return foundSuitableStage, phase.Conveyor.GetStageDigestMutex(stg.GetDigest()).Unlock, nil
}

func (phase *BuildPhase) prepareStageInstructions(ctx context.Context, img *image.Image, stg stage.Interface) error {
	stageImage := stg.GetStageImage()

	serviceLabels := map[string]string{
		imagePkg.WerfLabel:                   phase.Conveyor.ProjectName(),
		imagePkg.WerfVersionLabel:            werf.Version,
		imagePkg.WerfStageContentDigestLabel: stg.GetContentDigest(),
	}

	prevBuiltImage := phase.StagesIterator.GetPrevBuiltImage(img, stg)
	if stg.HasPrevStage() {
		if prevBuiltImage == nil {
			panic(fmt.Sprintf("expected prevBuiltImage to be set for stage %s", stg.Name()))
		}

		serviceLabels[imagePkg.WerfParentStageID] = prevBuiltImage.Image.GetStageDesc().StageID.String()
	} else if img.IsBasedOnStage() {
		baseStageImage := img.GetBaseStageImage()
		serviceLabels[imagePkg.WerfParentStageID] = baseStageImage.Image.GetStageDesc().StageID.String()
	}

	// TODO: refactor this workaround required for the image spec stage.
	stageImage.Image.SetBuildServiceLabels(serviceLabels)

	if stg.IsStapelStage() {
		if phase.Conveyor.UseLegacyStapelBuilder(phase.Conveyor.ContainerBackend) {
			stageImage.Builder.LegacyStapelStageBuilder().Container().ServiceCommitChangeOptions().AddLabel(serviceLabels)
		} else {
			stageImage.Builder.StapelStageBuilder().AddLabels(serviceLabels)
		}

		headHash, err := phase.Conveyor.GiterminismManager().LocalGitRepo().HeadCommitHash(ctx)
		if err != nil {
			return fmt.Errorf("error getting HEAD commit hash: %w", err)
		}
		headTime, err := phase.Conveyor.GiterminismManager().LocalGitRepo().HeadCommitTime(ctx)
		if err != nil {
			return fmt.Errorf("error getting HEAD commit time: %w", err)
		}
		commitEnvs := map[string]string{
			"WERF_COMMIT_HASH":       headHash,
			"WERF_COMMIT_TIME_HUMAN": headTime.String(),
			"WERF_COMMIT_TIME_UNIX":  strconv.FormatInt(headTime.Unix(), 10),
		}
		if len(stg.GetGitMappings()) > 0 {
			gitSources, err := stage.GitSourcesJSON(ctx, stg.GetGitMappings())
			if err != nil {
				return fmt.Errorf("prepare WERF_GIT_SOURCES: %w", err)
			}
			commitEnvs["WERF_GIT_SOURCES"] = gitSources
		}

		if phase.Conveyor.UseLegacyStapelBuilder(phase.Conveyor.ContainerBackend) {
			stageImage.Builder.LegacyStapelStageBuilder().Container().AddBuildTimeEnv(commitEnvs)
		} else {
			stageImage.Builder.StapelStageBuilder().AddBuildTimeEnvs(commitEnvs)
		}
	} else if _, ok := stg.(*stage.FullDockerfileStage); ok {
		var labels []string
		for key, value := range serviceLabels {
			labels = append(labels, fmt.Sprintf("%s=%v", key, value))
		}
		stageImage.Builder.DockerfileBuilder().AppendLabels(labels...)
	} else {
		stageImage.Builder.DockerfileStageBuilder().SetBuildContextArchive(phase.buildContextArchive)

		for k, v := range serviceLabels {
			stageImage.Builder.DockerfileStageBuilder().AppendPostInstruction(
				backend_instruction.NewLabel(*instructions.NewLabelCommand(k, v, true)),
			)
		}
	}

	if err := stg.PrepareImage(ctx, phase.Conveyor, phase.Conveyor.ContainerBackend, prevBuiltImage, stageImage, phase.buildContextArchive); err != nil {
		return fmt.Errorf("error preparing stage %s: %w", stg.Name(), err)
	}

	return nil
}

func (phase *BuildPhase) emptyAnchorRebuildNote(ctx context.Context, img *image.Image, stg stage.Interface) string {
	if !stg.IsContentAnchor() {
		return ""
	}
	detector, ok := stg.(interface {
		IsGitPatchEmpty(context.Context, stage.Conveyor, *stage.StageImage) (bool, error)
	})
	if !ok {
		return ""
	}
	empty, err := detector.IsGitPatchEmpty(ctx, phase.Conveyor, phase.StagesIterator.GetPrevBuiltImage(img, stg))
	if err != nil || !empty {
		return ""
	}
	return " (no git changes; refreshing image content tag)"
}

func (phase *BuildPhase) countStageCacheHit(ctx context.Context) {
	if _, isLocal := phase.Conveyor.StorageManager.GetStagesStorage().(*storage.LocalStagesStorage); isLocal {
		opstats.CountEvent(ctx, opstats.EventStageCacheHitLocal)
	} else {
		opstats.CountEvent(ctx, opstats.EventStageCacheHitRepo)
	}
}

func (phase *BuildPhase) adoptPublishedStage(ctx context.Context, img *image.Image, stg stage.Interface, stageDesc *imagePkg.StageDesc) {
	i := phase.Conveyor.GetOrCreateStageImage(stageDesc.Info.Name, phase.StagesIterator.GetPrevImage(img, stg), stg, img)
	i.Image.SetStageDesc(stageDesc)
	stg.SetStageImage(i)

	// The stage digest remains the same, but the content digest may differ (e.g., the content digest of git and some user stages depends on the git commit).
	contentDigest, exist := stageDesc.Info.Labels[imagePkg.WerfStageContentDigestLabel]
	if !exist {
		panic(fmt.Sprintf("expected stage %q content digest label to be set!", stg.Name()))
	}
	stg.SetContentDigest(contentDigest)
}

// reusePublishedStageAfterFailure checks under the stage lock whether another process has
// published a stage with the same digest while this process was building it, so that a local
// build failure does not fail the whole command over a stage that already exists.
func (phase *BuildPhase) reusePublishedStageAfterFailure(ctx context.Context, img *image.Image, stg stage.Interface, buildErr error) bool {
	lock, err := phase.Conveyor.StorageLockManager.LockStage(ctx, phase.Conveyor.ProjectName(), stg.GetDigest())
	if err != nil {
		logboek.Context(ctx).Warn().LogF("Unable to lock project %s digest %s to look for an already published stage: %s\n", phase.Conveyor.ProjectName(), stg.GetDigest(), err)
		return false
	}
	defer func() {
		if err := phase.Conveyor.StorageLockManager.Unlock(ctx, lock); err != nil {
			logboek.Context(ctx).Warn().LogF("Unable to unlock project %s digest %s: %s\n", phase.Conveyor.ProjectName(), stg.GetDigest(), err)
		}
	}()

	stageDescSet, err := phase.Conveyor.StorageManager.GetStageDescSetByDigest(ctx, stg.LogDetailedName(), stg.GetDigest(), phase.getPrevNonEmptyStageCreationTsForStage(stg))
	if err != nil {
		logboek.Context(ctx).Warn().LogF("Unable to get stage %s digest %s description list: %s\n", stg.LogDetailedName(), stg.GetDigest(), err)
		return false
	}

	stageDesc, err := phase.Conveyor.StorageManager.SelectSuitableStageDesc(ctx, phase.Conveyor, stg, stageDescSet)
	if err != nil {
		logboek.Context(ctx).Warn().LogF("Unable to select suitable stage %s by digest %s: %s\n", stg.LogDetailedName(), stg.GetDigest(), err)
		return false
	}
	if stageDesc == nil {
		return false
	}

	logboek.Context(ctx).Warn().LogF(
		"Reusing already published image %s for stage %s by digest %s, because building it locally failed: %s\n",
		stageDesc.Info.Name, stg.LogDetailedName(), stg.GetDigest(), buildErr,
	)
	phase.countStageCacheHit(ctx)
	phase.adoptPublishedStage(ctx, img, stg, stageDesc)

	return true
}

// buildStage reports whether a stage published by another process has been reused instead of
// the image this process was building.
func (phase *BuildPhase) buildStage(ctx context.Context, img *image.Image, stg stage.Interface) (bool, error) {
	if stg.IsBuildable() {
		if !img.IsDockerfileImage && phase.Conveyor.UseLegacyStapelBuilder(phase.Conveyor.ContainerBackend) {
			_, err := stapel.GetOrCreateContainer(ctx, img.TargetPlatform)
			if err != nil {
				return false, fmt.Errorf("get or create stapel container failed: %w", err)
			}
		}
	}

	infoSectionFunc := func(err error) {
		if err != nil {
			return
		}
		container_backend.LogImageInfo(ctx, stg.GetStageImage().Image, phase.getPrevNonEmptyStageImageSize(), img.ShouldLogPlatform(), phase.getLogImageNetwork(img))
	}

	var reusedPublishedStage bool
	if err := logboek.Context(ctx).Default().LogProcess("Building stage %s%s", stg.LogDetailedName(), phase.emptyAnchorRebuildNote(ctx, img, stg)).
		Options(func(options types.LogProcessOptionsInterface) {
			options.InfoSectionFunc(infoSectionFunc)
			options.Style(style.Highlight())
		}).
		DoError(func() error {
			if err := stg.PreRun(ctx, phase.Conveyor); err != nil {
				return fmt.Errorf("%s preRun failed: %w", stg.LogDetailedName(), err)
			}

			reused, err := phase.atomicBuildStageImage(ctx, img, stg)
			reusedPublishedStage = reused
			return err
		}); err != nil {
		return false, err
	}

	if phase.IntrospectOptions.ImageStageShouldBeIntrospected(img.GetName(), string(stg.Name())) {
		if err := introspectStage(ctx, stg); err != nil {
			return false, err
		}
	}

	return reusedPublishedStage, nil
}

// atomicBuildStageImage reports whether a stage published by another process has been reused
// instead of the image this process was building.
func (phase *BuildPhase) atomicBuildStageImage(ctx context.Context, img *image.Image, stg stage.Interface) (bool, error) {
	stageImage := stg.GetStageImage()

	if stg.IsBuildable() {
		if err := logboek.Context(ctx).Streams().DoErrorWithTag(fmt.Sprintf("%s/%s", img.LogName(), stg.Name()), img.LogTagStyle(), func() error {
			opts := phase.ImageBuildOptions
			opts.TargetPlatform = img.TargetPlatform
			opts.LayerCompression = img.LayerCompression()
			opts.LocalBaseImageID = stageImage.LocalBaseImageID
			if err := stageImage.Builder.Build(ctx, opts); err != nil {
				err = container_backend.SanitizeError(err)
				return fmt.Errorf("error building stage %s: %w", stg.Name(), err)
			}
			return nil
		}); err != nil {
			buildErr := fmt.Errorf("failed to build image for stage %s with digest %s: %w", stg.Name(), stg.GetDigest(), err)
			if phase.reusePublishedStageAfterFailure(ctx, img, stg, buildErr) {
				return true, nil
			}
			return false, buildErr
		}
	}

	var stageUnlocked bool
	var unlockStage func()
	if lock, err := phase.Conveyor.StorageLockManager.LockStage(ctx, phase.Conveyor.ProjectName(), stg.GetDigest()); err != nil {
		return false, fmt.Errorf("unable to lock project %s digest %s: %w", phase.Conveyor.ProjectName(), stg.GetDigest(), err)
	} else {
		unlockStage = func() {
			if stageUnlocked {
				return
			}
			phase.Conveyor.StorageLockManager.Unlock(ctx, lock)
			stageUnlocked = true
		}
		defer unlockStage()
	}

	var stageDescSet imagePkg.StageDescSet
	if os.Getenv("WERF_DISABLE_PUBLISH_TAG_CACHE_SYNC") == "1" {
		stageDescSet = imagePkg.NewStageDescSet()
	} else {
		var err error
		stageDescSet, err = phase.Conveyor.StorageManager.GetStageDescSetByDigest(ctx, stg.LogDetailedName(), stg.GetDigest(), phase.getPrevNonEmptyStageCreationTsForStage(stg))
		if err != nil {
			return false, err
		}
		stageDesc, err := phase.Conveyor.StorageManager.SelectSuitableStageDesc(ctx, phase.Conveyor, stg, stageDescSet)
		if err != nil {
			return false, err
		}

		if stageDesc != nil {
			logboek.Context(ctx).Default().LogF(
				"Discarding newly built image for stage %s by digest %s: detected already existing image %s in the repo\n",
				stg.LogDetailedName(), stg.GetDigest(), stageDesc.Info.Name,
			)

			// Only a buildable stage actually built something here to throw away: a mutable
			// stage has not been mutated yet at this point.
			if stg.IsBuildable() {
				opstats.CountEvent(ctx, opstats.EventStageDiscarded)
			}
			phase.countStageCacheHit(ctx)

			phase.adoptPublishedStage(ctx, img, stg, stageDesc)
			return false, nil
		}
	}

	// use newly built image
	opstats.CountEvent(ctx, opstats.EventStageBuilt)
	newStageImageName, stageCreationTs := phase.Conveyor.StorageManager.GenerateStageDescCreationTs(stg.GetDigest(), stageDescSet)
	phase.Conveyor.UnsetStageImageByPlatform(stageImage.Image.Name(), stageImage.Image.GetTargetPlatform())
	stageImage.Image.SetName(newStageImageName)
	phase.Conveyor.SetStageImage(stageImage)

	if err := logboek.Context(ctx).Default().LogProcess("Store stage into %s", phase.Conveyor.StorageManager.GetStagesStorage().String()).DoError(func() error {
		if stg.IsMutable() {
			prevBuiltImage := phase.StagesIterator.GetPrevBuiltImage(img, stg)
			if prevBuiltImage == nil {
				return fmt.Errorf("expected previous built image for mutable stage %s", stg.Name())
			}

			if err := stg.MutateImage(ctx, phase.Conveyor.StorageManager.GetStagesStorage(), prevBuiltImage, stageImage); err != nil {
				if storage.IsErrBrokenImage(err) {
					// Invalidate manifest cache for the broken previous stage
					prevStageDesc := prevBuiltImage.Image.GetStageDesc()
					if prevStageDesc != nil && prevStageDesc.StageID != nil {
						prevStageID := prevStageDesc.StageID
						prevStageImageName := phase.Conveyor.StorageManager.GetStagesStorage().ConstructStageImageName(phase.Conveyor.ProjectName(), prevStageID.Digest, prevStageID.CreationTs)
						if err := imagePkg.CommonManifestCache.DeleteImageInfo(ctx, phase.Conveyor.StorageManager.GetStagesStorage().String(), prevStageImageName); err != nil {
							logboek.Context(ctx).Warn().LogF("Unable to delete manifest cache for broken stage %s: %s\n", prevStageImageName, err)
						}
					}
					return manager.ErrUnexpectedStagesStorageState
				}

				return fmt.Errorf("unable to mutate %s: %w", stg.Name(), err)
			}
		} else {
			if err := phase.Conveyor.StorageManager.GetStagesStorage().StoreImage(ctx, stageImage.Image); err != nil {
				return fmt.Errorf("unable to store stage %s digest %s image %s into repo %s: %w", stg.LogDetailedName(), stg.GetDigest(), stageImage.Image.Name(), phase.Conveyor.StorageManager.GetStagesStorage().String(), err)
			}
		}

		desc, err := phase.Conveyor.StorageManager.GetStagesStorage().GetStageDesc(ctx, phase.Conveyor.ProjectName(), *imagePkg.NewStageID(stg.GetDigest(), stageCreationTs))
		if err != nil {
			return fmt.Errorf("unable to get stage %s digest %s image %s description from repo %s after stages has been stored into repo: %w", stg.LogDetailedName(), stg.GetDigest(), stageImage.Image.Name(), phase.Conveyor.StorageManager.GetStagesStorage().String(), err)
		}
		stageImage.Image.SetStageDesc(desc)
		img.SetRebuilt(true)

		return nil
	}); err != nil {
		return false, err
	}

	unlockStage()

	if err := phase.Conveyor.StorageManager.CopyStageIntoCacheStorages(
		ctx, *stg.GetStageImage().Image.GetStageDesc().StageID,
		phase.Conveyor.StorageManager.GetCacheStagesStorageList(),
		manager.CopyStageIntoStorageOptions{
			FetchStage:       stg,
			ContainerBackend: phase.Conveyor.ContainerBackend,
			LogDetailedName:  stg.LogDetailedName(),
		},
	); err != nil {
		return false, fmt.Errorf("unable to copy stage %s into cache storages: %w", stageImage.Image.GetStageDesc().StageID.String(), err)
	}
	return false, nil
}

func introspectStage(ctx context.Context, s stage.Interface) error {
	return logboek.Context(ctx).Info().LogProcess("Introspecting stage %s", s.Name()).
		Options(func(options types.LogProcessOptionsInterface) {
			options.Style(style.Highlight())
		}).
		DoError(func() error {
			if err := logboek.Context(ctx).Streams().DoErrorWithoutProxyStreamDataFormatting(func() error {
				return s.GetStageImage().Image.Introspect(ctx) // FIXME(stapel-to-buildah): use container backend operation
			}); err != nil {
				return fmt.Errorf("introspect error failed: %w", err)
			}

			return nil
		})
}

type calculateDigestOptions struct {
	TargetPlatform    string
	BuildCacheVersion string
	// LayerCompression is empty for gzip, keeping the digests of stages without compression settings.
	LayerCompression string
	BaseImage        string
	// Anchor switches calculateDigest to the anchor path:
	// Sha3_224(BuildCacheVersion, TargetPlatform, HolisticInputs...).
	Anchor         bool
	HolisticInputs []string
}

func calculateDigest(ctx context.Context, stageName, stageDependencies string, prevNonEmptyStage stage.Interface, conveyor *Conveyor, opts calculateDigestOptions) (string, error) {
	if opts.Anchor {
		args := []string{opts.BuildCacheVersion, opts.TargetPlatform}
		if opts.LayerCompression != "" {
			args = append(args, "layer-compression="+opts.LayerCompression)
		}
		for _, s := range opts.HolisticInputs {
			if s == "" {
				continue
			}
			args = append(args, s)
		}
		digest := util.Sha3_224Hash(args...)
		logboek.Context(ctx).Debug().LogBlock(fmt.Sprintf("Content-based tag stage %s digest %s", stageName, digest)).Do(func() {
			for i, a := range args {
				logboek.Context(ctx).Debug().LogF("input[%d] => %q\n", i, a)
			}
		})
		return digest, nil
	}

	var checksumArgs []string
	var checksumArgsNames []string

	if opts.TargetPlatform != "" {
		checksumArgs = append(checksumArgs, opts.TargetPlatform)
		checksumArgsNames = append(checksumArgsNames, "TargetPlatform")
	}

	if opts.LayerCompression != "" {
		checksumArgs = append(checksumArgs, opts.LayerCompression)
		checksumArgsNames = append(checksumArgsNames, "LayerCompression")
	}

	checksumArgs = append(checksumArgs, opts.BuildCacheVersion, stageName, stageDependencies)
	checksumArgsNames = append(checksumArgsNames,
		"BuildCacheVersion",
		"StageName",
		"StageDependencies",
	)

	if prevNonEmptyStage != nil {
		prevStageDependencies, err := prevNonEmptyStage.GetNextStageDependencies(ctx, conveyor)
		if err != nil {
			return "", fmt.Errorf("unable to get prev stage %s dependencies for the stage %s: %w", prevNonEmptyStage.Name(), stageName, err)
		}

		checksumArgs = append(checksumArgs, prevNonEmptyStage.GetDigest(), prevStageDependencies)
		checksumArgsNames = append(checksumArgsNames,
			"PrevNonEmptyStage digest",
			"PrevNonEmptyStage dependencies for next stage",
		)
	}

	if opts.BaseImage != "" {
		checksumArgs = append(checksumArgs, opts.BaseImage)
		checksumArgsNames = append(checksumArgsNames, "BaseImage")
	}

	digest := util.Sha3_224Hash(checksumArgs...)

	logboek.Context(ctx).Debug().LogF("Stage %s digest %s\n", stageName, digest)
	if debugStageDigest() {
		for ind, checksumArg := range checksumArgs {
			logboek.Context(ctx).Debug().LogF("%s => %q\n", checksumArgsNames[ind], checksumArg)
		}
	}

	return digest, nil
}

// TODO: move these prints to the after-images hook, print summary over all images
func (phase *BuildPhase) printShouldBeBuiltError(ctx context.Context, img *image.Image, stg stage.Interface) {
	logboek.Context(ctx).Default().LogProcess("Built stages cache check").
		Options(func(options types.LogProcessOptionsInterface) {
			options.Style(style.Highlight())
		}).
		Do(func() {
			logboek.Context(ctx).Warn().LogF("%s with digest %s is not exist in repo\n", stg.LogDetailedName(), stg.GetDigest())

			var reasonNumber int
			reasonNumberFunc := func() string {
				reasonNumber++
				return fmt.Sprintf("(%d) ", reasonNumber)
			}

			logboek.Context(ctx).Warn().LogLn()
			logboek.Context(ctx).Warn().LogLn("There are some possible reasons:")
			logboek.Context(ctx).Warn().LogLn()

			if img.IsDockerfileImage {
				logboek.Context(ctx).Warn().LogLn(reasonNumberFunc() + `Dockerfile has COPY or ADD instruction which uses non-permanent data that affects stage digest:
- .git directory which should be excluded with .dockerignore file (https://docs.docker.com/engine/reference/builder/#dockerignore-file)
- auto-generated file`)
				logboek.Context(ctx).Warn().LogLn()
			}

			logboek.Context(ctx).Warn().LogLn(reasonNumberFunc() + `werf.yaml has non-permanent data that affects stage digest:
- environment variable (e.g. {{ env "JOB_ID" }})
- dynamic go template function (e.g. one of sprig date functions http://masterminds.github.io/sprig/date.html)
- auto-generated file content (e.g. {{ .Files.Get "hash_sum_of_something" }})`)
			logboek.Context(ctx).Warn().LogLn()

			logboek.Context(ctx).Warn().LogLn(`To quickly find the problem compare current and previous rendered werf configurations.
Get the path at the beginning of command output by the following prefix 'Using werf config render file: '.
E.g.:

  diff /tmp/werf-config-render-502883762 /tmp/werf-config-render-837625028`)
			logboek.Context(ctx).Warn().LogLn()

			logboek.Context(ctx).Warn().LogLn(reasonNumberFunc() + `Stages have not been built yet or stages have been removed:
- automatically with werf cleanup command
- manually with werf purge or werf host purge commands`)
			logboek.Context(ctx).Warn().LogLn()
			primaryStagesStorageAddress := phase.Conveyor.StorageManager.GetStagesStorage().String()
			logboek.Context(ctx).Warn().LogLn(reasonNumberFunc() + fmt.Sprintf(`You are checking that images are already built (e.g. werf build --check-built-images or WERF_CHECK_BUILT_IMAGES), so only the primary stages storage %[1]s has been searched:
- If you expect images to be built and available in the registry, check the reasons above
- Secondary stages storages (--secondary-repo and the implicit local one) are not consulted by the check and no stage is promoted into %[1]s
- If the stage exists in a secondary stages storage only, publish it with an ordinary build first: werf build --repo %[1]s
- If you want to build images instead of checking them, remove the flag / env`, primaryStagesStorageAddress))
			logboek.Context(ctx).Warn().LogLn()
		})
}

func (phase *BuildPhase) Clone() Phase {
	u := *phase
	return &u
}

func (phase *BuildPhase) Report() *ImagesReport {
	return phase.ImagesReport
}

func debugStageDigest() bool {
	return os.Getenv("WERF_DEBUG_STAGE_DIGEST") == "1"
}

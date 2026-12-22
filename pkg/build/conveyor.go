package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/samber/lo"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/logboek/pkg/level"
	stylePkg "github.com/werf/logboek/pkg/style"
	"github.com/werf/logboek/pkg/types"
	"github.com/werf/werf/v3/pkg/build/image"
	"github.com/werf/werf/v3/pkg/build/import_server"
	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/container_backend/thirdparty/platformutil"
	"github.com/werf/werf/v3/pkg/git_repo"
	"github.com/werf/werf/v3/pkg/giterminism_manager"
	imagePkg "github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/opstats"
	"github.com/werf/werf/v3/pkg/storage"
	"github.com/werf/werf/v3/pkg/storage/manager"
	"github.com/werf/werf/v3/pkg/storage/synchronization/lock_manager"
	"github.com/werf/werf/v3/pkg/telemetry"
	"github.com/werf/werf/v3/pkg/util/parallel"
)

type Conveyor struct {
	werfConfig *config.WerfConfig

	projectDir       string
	containerWerfDir string
	baseTmpDir       string

	baseImagesRepoIdsCache map[string]string
	baseImagesRepoErrCache map[string]error

	imagesTree *image.ImagesTree

	stageImages        map[string]*stage.StageImage
	giterminismManager giterminism_manager.Interface
	remoteGitRepos     map[string]*git_repo.Remote

	shouldAddManagedImagesRecords bool

	tmpDir string

	ContainerBackend container_backend.ContainerBackend

	StorageLockManager lock_manager.Interface
	StorageManager     manager.StorageManagerInterface

	onTerminateFuncs []ConveyorCleanupFunc
	importServers    map[string]*import_server.RsyncServer

	ConveyorOptions

	mutex            sync.Mutex
	serviceRWMutex   map[string]*sync.RWMutex
	stageDigestMutex map[string]*sync.Mutex
}

func stageImageCacheKey(name, targetPlatform string) string {
	return name + "\x00" + targetPlatform
}

type ConveyorCleanupFunc func(context.Context) error

type ConveyorOptions struct {
	Parallel           bool
	ParallelTasksLimit int64
	TargetPlatforms    []string
	DeferBuildLog      bool
	ImagesToProcess    config.ImagesToProcess
	UseBuildReport     bool
	BuildReportPath    string
	// LayerCompression applies to the images without compression settings in werf.yaml.
	LayerCompression imagePkg.LayerCompression
}

func NewConveyor(werfConfig *config.WerfConfig, giterminismManager giterminism_manager.Interface, projectDir, baseTmpDir string, containerBackend container_backend.ContainerBackend, storageManager manager.StorageManagerInterface, storageLockManager lock_manager.Interface, opts ConveyorOptions) *Conveyor {
	c := &Conveyor{
		werfConfig: werfConfig,

		projectDir:       projectDir,
		containerWerfDir: "/.werf",
		baseTmpDir:       baseTmpDir,

		giterminismManager: giterminismManager,

		stageImages:            make(map[string]*stage.StageImage),
		baseImagesRepoIdsCache: make(map[string]string),
		baseImagesRepoErrCache: make(map[string]error),
		remoteGitRepos:         make(map[string]*git_repo.Remote),
		tmpDir:                 filepath.Join(baseTmpDir, util.GenerateConsistentRandomString(10)),
		importServers:          make(map[string]*import_server.RsyncServer),

		ContainerBackend:   containerBackend,
		StorageLockManager: storageLockManager,
		StorageManager:     storageManager,

		ConveyorOptions: opts,

		serviceRWMutex:   map[string]*sync.RWMutex{},
		stageDigestMutex: map[string]*sync.Mutex{},
	}

	remoteGitTasksLimit := 1
	if opts.Parallel {
		remoteGitTasksLimit = 4
		if opts.ParallelTasksLimit > 0 && opts.ParallelTasksLimit < int64(remoteGitTasksLimit) {
			remoteGitTasksLimit = int(opts.ParallelTasksLimit)
		}
	}

	c.imagesTree = image.NewImagesTree(werfConfig, image.ImagesTreeOptions{
		CommonImageOptions: image.CommonImageOptions{
			Conveyor:           c,
			GiterminismManager: c.GiterminismManager().(*giterminism_manager.Manager),
			ContainerBackend:   c.ContainerBackend,
			StorageManager:     c.StorageManager,
			ProjectDir:         c.projectDir,
			ProjectName:        c.ProjectName(),
			ContainerWerfDir:   c.containerWerfDir,
			TmpDir:             c.tmpDir,

			DefaultLayerCompression: opts.LayerCompression,
		},
		ImagesToProcess:     opts.ImagesToProcess,
		RemoteGitTasksLimit: remoteGitTasksLimit,
	})

	return c
}

func validatePlatforms(platforms []string) error {
	for _, p := range platforms {
		parts := strings.Split(p, ",")
		if len(parts) > 1 {
			return fmt.Errorf("invalid platform specified %q: specify multiple platforms using yaml array", p)
		}
	}
	return nil
}

func prepareConfigurationPlatforms(platforms []string) ([]string, error) {
	if err := validatePlatforms(platforms); err != nil {
		return nil, fmt.Errorf("unable to validate platforms: %w", err)
	}
	res, err := platformutil.NormalizeUserParams(platforms)
	if err != nil {
		return nil, fmt.Errorf("unable to normalize platforms specified in the werf.yaml %v: %w", platforms, err)
	}
	return res, nil
}

func (c *Conveyor) GetImageTargetPlatforms(targetImageName string) ([]string, error) {
	if image := c.werfConfig.GetImage(targetImageName); image != nil {
		return prepareConfigurationPlatforms(image.Platform())
	}
	return nil, nil
}

func (c *Conveyor) GetForcedTargetPlatforms() []string {
	return c.ConveyorOptions.TargetPlatforms
}

func (c *Conveyor) GetTargetPlatforms() ([]string, error) {
	return prepareConfigurationPlatforms(c.werfConfig.Meta.Build.Platform)
}

func (c *Conveyor) ResolveTargetPlatforms(imageName string) ([]string, error) {
	if forcedPlatforms := c.GetForcedTargetPlatforms(); len(forcedPlatforms) > 0 {
		return forcedPlatforms, nil
	}

	imagePlatforms, err := c.GetImageTargetPlatforms(imageName)
	if err != nil {
		return nil, fmt.Errorf("get image %q target platforms: %w", imageName, err)
	}
	if len(imagePlatforms) > 0 {
		return imagePlatforms, nil
	}

	commonPlatforms, err := c.GetTargetPlatforms()
	if err != nil {
		return nil, fmt.Errorf("get common target platforms: %w", err)
	}
	if len(commonPlatforms) > 0 {
		return commonPlatforms, nil
	}

	return []string{c.ContainerBackend.GetDefaultPlatform()}, nil
}

func (c *Conveyor) GetServiceRWMutex(service string) *sync.RWMutex {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	rwMutex, ok := c.serviceRWMutex[service]
	if !ok {
		rwMutex = &sync.RWMutex{}
		c.serviceRWMutex[service] = rwMutex
	}

	return rwMutex
}

func (c *Conveyor) UseLegacyStapelBuilder(cr container_backend.ContainerBackend) bool {
	return !cr.HasStapelBuildSupport()
}

func (c *Conveyor) IsBaseImagesRepoIdsCacheExist(key string) bool {
	c.GetServiceRWMutex("BaseImagesRepoIdsCache").RLock()
	defer c.GetServiceRWMutex("BaseImagesRepoIdsCache").RUnlock()

	_, exist := c.baseImagesRepoIdsCache[key]
	return exist
}

func (c *Conveyor) GetBaseImagesRepoIdsCache(key string) string {
	c.GetServiceRWMutex("BaseImagesRepoIdsCache").RLock()
	defer c.GetServiceRWMutex("BaseImagesRepoIdsCache").RUnlock()

	return c.baseImagesRepoIdsCache[key]
}

func (c *Conveyor) SetBaseImagesRepoIdsCache(key, value string) {
	c.GetServiceRWMutex("BaseImagesRepoIdsCache").Lock()
	defer c.GetServiceRWMutex("BaseImagesRepoIdsCache").Unlock()

	c.baseImagesRepoIdsCache[key] = value
}

func (c *Conveyor) IsBaseImagesRepoErrCacheExist(key string) bool {
	c.GetServiceRWMutex("GetBaseImagesRepoErrCache").RLock()
	defer c.GetServiceRWMutex("GetBaseImagesRepoErrCache").RUnlock()

	_, exist := c.baseImagesRepoErrCache[key]
	return exist
}

func (c *Conveyor) GetBaseImagesRepoErrCache(key string) error {
	c.GetServiceRWMutex("GetBaseImagesRepoErrCache").RLock()
	defer c.GetServiceRWMutex("GetBaseImagesRepoErrCache").RUnlock()

	return c.baseImagesRepoErrCache[key]
}

func (c *Conveyor) SetBaseImagesRepoErrCache(key string, err error) {
	c.GetServiceRWMutex("BaseImagesRepoErrCache").Lock()
	defer c.GetServiceRWMutex("BaseImagesRepoErrCache").Unlock()

	c.baseImagesRepoErrCache[key] = err
}

func (c *Conveyor) GetStageDigestMutex(stage string) *sync.Mutex {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	m, ok := c.stageDigestMutex[stage]
	if !ok {
		m = &sync.Mutex{}
		c.stageDigestMutex[stage] = m
	}

	return m
}

func (c *Conveyor) GetImportServer(ctx context.Context, targetPlatform, imageName string, fromExternalImage bool) (import_server.ImportServer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.GetServiceRWMutex("ImportServer").Lock()
	defer c.GetServiceRWMutex("ImportServer").Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	importServerName := imageName

	if targetPlatform == "" {
		panic("assertion: targetPlatform cannot be empty")
	}
	importServerName += fmt.Sprintf("[%s]", targetPlatform)

	var pinnedSource string
	if cached, hasKey := c.importServers[importServerName]; hasKey {
		healthy, err := cached.Healthy(ctx)
		if err != nil {
			return nil, err
		}
		if healthy {
			return cached, nil
		}
		pinnedSource = cached.DockerImageName
		logboek.Context(ctx).Warn().LogF("Replacing unavailable import server %s for image %s\n", cached.DockerContainerName, imageName)
	}

	var srv *import_server.RsyncServer

	if !fromExternalImage && pinnedSource == "" {
		img := c.GetImage(targetPlatform, imageName)
		contentTagStageImage := img.GetContentTagStageImage()
		if contentTagStageImage == nil {
			return nil, fmt.Errorf("image %q has no content tag", imageName)
		}
		if _, err := c.StorageManager.FetchStageImage(ctx, c.ContainerBackend, imageName, contentTagStageImage); err != nil {
			return nil, fmt.Errorf("unable to fetch stage %s: %w", contentTagStageImage.Image.Name(), err)
		}
	}

	if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Firing up import rsync server for image %s", imageName)).
		DoError(func() error {
			var tmpDir, imageSubDir string

			if fromExternalImage {
				imageSubDir = strings.NewReplacer(":", "_", "/", "_").Replace(imageName)
			} else {
				imageSubDir = imageName
			}

			tmpDir = filepath.Join(c.tmpDir, "import-server", imageSubDir, targetPlatform)

			if err := os.MkdirAll(tmpDir, os.ModePerm); err != nil {
				return fmt.Errorf("unable to create dir %s: %w", tmpDir, err)
			}

			var dockerImageName string
			if fromExternalImage {
				dockerImageName = imageName
			} else {
				dockerImageName = c.GetImageContentTagName(targetPlatform, imageName)
			}

			if pinnedSource != "" {
				dockerImageName = pinnedSource
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			var err error
			srv, err = import_server.RunRsyncServer(ctx, dockerImageName, tmpDir, targetPlatform)
			if err != nil {
				return fmt.Errorf("unable to run rsync import server: %w", err)
			}

			c.AppendOnTerminateFunc(srv.Shutdown)

			return nil
		}); err != nil {
		return nil, err
	}

	c.importServers[importServerName] = srv

	return srv, nil
}

func (c *Conveyor) AppendOnTerminateFunc(f ConveyorCleanupFunc) {
	c.GetServiceRWMutex("TerminateFunctions").Lock()
	defer c.GetServiceRWMutex("TerminateFunctions").Unlock()
	c.onTerminateFuncs = append(c.onTerminateFuncs, f)
}

func (c *Conveyor) Terminate(ctx context.Context) error {
	terminateErrors := make([]error, 0, len(c.onTerminateFuncs))

	for _, cleanupFunc := range c.onTerminateFuncs {
		terminateErrors = append(terminateErrors, cleanupFunc(ctx))
	}

	err := errors.Join(terminateErrors...)
	if err != nil {
		// NOTE: Errors printed here because conveyor termination should occur in defer,
		// NOTE: and errors in the defer will be silenced otherwise.
		logboek.Context(ctx).Warn().LogF("%s", err)

		return err
	}

	return nil
}

func (c *Conveyor) GiterminismManager() giterminism_manager.Interface {
	return c.giterminismManager
}

func (c *Conveyor) SetRemoteGitRepo(key string, repo *git_repo.Remote) {
	c.GetServiceRWMutex("RemoteGitRepo").Lock()
	defer c.GetServiceRWMutex("RemoteGitRepo").Unlock()

	c.remoteGitRepos[key] = repo
}

func (c *Conveyor) GetRemoteGitRepo(key string) *git_repo.Remote {
	c.GetServiceRWMutex("RemoteGitRepo").RLock()
	defer c.GetServiceRWMutex("RemoteGitRepo").RUnlock()

	return c.remoteGitRepos[key]
}

func (c *Conveyor) SetShouldAddManagedImagesRecords() {
	c.GetServiceRWMutex("ShouldAddManagedImagesRecords").Lock()
	defer c.GetServiceRWMutex("ShouldAddManagedImagesRecords").Unlock()
	c.shouldAddManagedImagesRecords = true
}

func (c *Conveyor) ShouldAddManagedImagesRecords() bool {
	c.GetServiceRWMutex("ShouldAddManagedImagesRecords").RLock()
	defer c.GetServiceRWMutex("ShouldAddManagedImagesRecords").RUnlock()
	return c.shouldAddManagedImagesRecords
}

type ShouldBeBuiltOptions struct {
	SkipImageMetadataPublication bool
	SkipAddManagedImagesRecords  bool
	CustomTagFuncList            []imagePkg.CustomTagFunc
	ReportPath                   string
	ReportFormat                 ReportFormat
	ReportOperations             bool
}

func (c *Conveyor) ShouldBeBuilt(ctx context.Context, opts ShouldBeBuiltOptions) ([]*ImagesReport, error) {
	ctx, opsCollector, buildStartedAt := c.newOperationsCollector(ctx, opts.ReportOperations)

	if err := c.determineStages(ctx); err != nil {
		return nil, err
	}

	buildCtx, buf := c.prepareBuildCtx(ctx)

	phases := []Phase{
		NewBuildPhase(c, BuildPhaseOptions{
			ShouldBeBuiltMode: true,
			BuildOptions: BuildOptions{
				SkipImageMetadataPublication: opts.SkipImageMetadataPublication,
				SkipAddManagedImagesRecords:  opts.SkipAddManagedImagesRecords,
				CustomTagFuncList:            opts.CustomTagFuncList,
				ReportPath:                   opts.ReportPath,
				ReportFormat:                 opts.ReportFormat,
				ReportOperations:             opts.ReportOperations,
			},
		}),
	}

	err := c.runPhases(buildCtx, phases, false)
	if err != nil {
		c.printDeferredBuildLog(ctx, buf)
	}

	opstats.LogSummary(ctx, opsCollector, "build time", time.Since(buildStartedAt))

	reports := lo.Map(phases, func(phase Phase, _ int) *ImagesReport {
		return phase.Report()
	})

	return reports, err
}

func (c *Conveyor) FetchLastImageStage(ctx context.Context, targetPlatform, imageName string) error {
	img := c.GetImage(targetPlatform, imageName)
	contentTagStageImage := img.GetContentTagStageImage()
	if contentTagStageImage == nil {
		return fmt.Errorf("image %q has no content tag", imageName)
	}
	_, err := c.StorageManager.FetchStageImage(ctx, c.ContainerBackend, imageName, contentTagStageImage)

	return err
}

func (c *Conveyor) GetFullImageName(imageName string) (string, error) {
	infoGetters, err := c.GetImageInfoGetters(imagePkg.InfoGetterOptions{})
	if err != nil {
		return "", err
	}

	for _, getter := range infoGetters {
		if getter.WerfImageName == imageName {
			return getter.GetName(), nil
		}
	}

	return "", fmt.Errorf("image %q not found", imageName)
}

func (c *Conveyor) GetFullImageNameFromReport(ctx context.Context, imageName string) (string, error) {
	infoGetters, err := c.GetImageInfoGettersFromReport(ctx, imagePkg.InfoGetterOptions{})
	if err != nil {
		return "", err
	}

	for _, getter := range infoGetters {
		if getter.WerfImageName == imageName {
			return getter.GetName(), nil
		}
	}

	return "", fmt.Errorf("image %q not found in build report", imageName)
}

func (c *Conveyor) GetImageInfoGettersWithOpts(opts imagePkg.InfoGetterOptions) ([]*imagePkg.InfoGetter, error) {
	var infoGetters []*imagePkg.InfoGetter

	for _, desc := range c.imagesTree.GetImagesByName(opts.OnlyFinal) {
		name, images := desc.Unpair()
		targetPlatforms := util.MapFuncToSlice(images, func(img *image.Image) string { return img.TargetPlatform })

		for _, img := range images {
			for _, stg := range img.GetStages() {
				stageImage := stg.GetStageImage()
				if stageImage != nil {
					stDesc := stageImage.Image.GetStageDesc()
					getter := c.StorageManager.GetImageInfoGetter(stageImage.Image.Name(), stDesc, opts)
					infoGetters = append(infoGetters, getter)
				}
			}
		}

		if _, isLocal := c.StorageManager.GetStagesStorage().(*storage.LocalStagesStorage); !isLocal {
			if len(targetPlatforms) > 1 {
				img := c.imagesTree.GetMultiplatformImage(name)

				for _, pImg := range img.Images {
					for _, stg := range pImg.GetStages() {
						stageImage := stg.GetStageImage()
						if stageImage != nil {
							stDesc := stageImage.Image.GetStageDesc()
							getter := c.StorageManager.GetImageInfoGetter(stageImage.Image.Name(), stDesc, opts)
							infoGetters = append(infoGetters, getter)
						}
					}
				}
			}
		}
	}

	return infoGetters, nil
}

func (c *Conveyor) GetImageInfoGetters(opts imagePkg.InfoGetterOptions) ([]*imagePkg.InfoGetter, error) {
	var imagesGetters []*imagePkg.InfoGetter
	for _, desc := range c.imagesTree.GetImagesByName(true) {
		name, images := desc.Unpair()
		platforms := util.MapFuncToSlice(images, func(img *image.Image) string { return img.TargetPlatform })

		if len(platforms) == 1 {
			img := images[0]
			getter := c.StorageManager.GetImageInfoGetter(img.Name, img.GetContentTagDesc(), opts)
			imagesGetters = append(imagesGetters, getter)
		} else {
			img := c.imagesTree.GetMultiplatformImage(name)
			stageDesc := img.GetFinalStageDesc()
			if stageDesc == nil {
				stageDesc = img.GetStageDesc()
			}
			getter := c.StorageManager.GetImageInfoGetter(img.Name, stageDesc, opts)
			imagesGetters = append(imagesGetters, getter)
		}
	}

	return imagesGetters, nil
}

func (c *Conveyor) GetImageInfoGettersFromReport(ctx context.Context, opts imagePkg.InfoGetterOptions) ([]*imagePkg.InfoGetter, error) {
	report, err := LoadBuildReportFromFile(ctx, c.BuildReportPath)
	if err != nil {
		return nil, fmt.Errorf("unable to load build report: %w", err)
	}

	return report.ToImageInfoGetters(opts), nil
}

func (c *Conveyor) GetExportedImages() (res []*image.Image) {
	for _, img := range c.imagesTree.GetImages() {
		if !img.IsFinal {
			continue
		}
		res = append(res, img)
	}
	return res
}

func (c *Conveyor) GetImagesEnvArray() []string {
	var envArray []string
	for _, img := range c.imagesTree.GetImages() {
		if !img.IsFinal {
			continue
		}

		envArray = append(envArray, GenerateImageEnv(img.Name, c.GetImageContentTagName(img.TargetPlatform, img.Name)))
	}

	return envArray
}

func (c *Conveyor) GetImagesEnvArrayFromReport(ctx context.Context) ([]string, error) {
	var envArray []string

	report, err := LoadBuildReportFromFile(ctx, c.BuildReportPath)
	if err != nil {
		return nil, fmt.Errorf("unable to load build report: %w", err)
	}

	for imageName, img := range report.Images {
		if !img.Final {
			continue
		}

		envArray = append(envArray, GenerateImageEnv(imageName, c.GetImageNameForLastImageStageFromReport(img)))
	}

	return envArray, nil
}

func (c *Conveyor) GetImageNameForLastImageStageFromReport(image ReportImageRecord) string {
	if len(image.Stages) == 0 {
		return image.DockerImageName
	}

	return image.Stages[len(image.Stages)-1].DockerImageName
}

// prepareBuildCtx creates buffer and a new logger context if printing build log should be deferred.
func (c *Conveyor) prepareBuildCtx(ctx context.Context) (context.Context, *bytes.Buffer) {
	if !c.DeferBuildLog {
		return ctx, nil
	}

	buf := new(bytes.Buffer)
	bufLogger := logboek.NewLogger(buf, buf)
	return logboek.NewContext(ctx, bufLogger), buf
}

func (c *Conveyor) printDeferredBuildLog(_ context.Context, buf *bytes.Buffer) {
	if !c.DeferBuildLog || buf == nil {
		return
	}

	_, _ = os.Stdout.Write(buf.Bytes())
}

func (c *Conveyor) Build(ctx context.Context, opts BuildOptions) ([]*ImagesReport, error) {
	if opts.ImageBuildOptions.Network != "" {
		if _, isBuildah := c.ContainerBackend.(*container_backend.BuildahBackend); isBuildah {
			return nil, fmt.Errorf("--network option is not supported with Buildah backend")
		}

		for _, i := range c.werfConfig.Images(false) {
			if img, ok := i.(*config.ImageFromDockerfile); ok && img.Staged {
				return nil, fmt.Errorf("staged Dockerfile build (staged: true) is not supported with --network option (use staged: false for %q image or remove --network option)", img.Name)
			}
		}
	}

	ctx, opsCollector, buildStartedAt := c.newOperationsCollector(ctx, opts.ReportOperations)

	if err := c.determineStages(ctx); err != nil {
		return nil, err
	}

	if err := c.checkManifestAnnotationsSupported(); err != nil {
		return nil, err
	}

	buildCtx, buf := c.prepareBuildCtx(ctx)

	phases := []Phase{
		NewBuildPhase(c, BuildPhaseOptions{
			BuildOptions: opts,
		}),
	}

	err := c.runPhases(buildCtx, phases, true)
	if err != nil {
		c.printDeferredBuildLog(ctx, buf)
	}

	opstats.LogSummary(ctx, opsCollector, "build time", time.Since(buildStartedAt))

	reports := lo.Map(phases, func(phase Phase, _ int) *ImagesReport {
		return phase.Report()
	})

	return reports, err
}

func (c *Conveyor) Export(ctx context.Context, opts ExportOptions) error {
	return NewExporter(c, opts).Run(ctx)
}

func (c *Conveyor) ExportFromReport(ctx context.Context, opts ExportOptions) error {
	return NewExporter(c, opts).RunFromReport(ctx, c.BuildReportPath)
}

func (c *Conveyor) determineStages(ctx context.Context) error {
	return logboek.Context(ctx).Info().LogProcess("Determining of stages").
		Options(func(options types.LogProcessOptionsInterface) {
			options.Style(stylePkg.Highlight())
		}).
		DoError(func() error {
			return c.doDetermineStages(ctx)
		})
}

func (c *Conveyor) doDetermineStages(ctx context.Context) error {
	if err := c.imagesTree.Calculate(ctx); err != nil {
		return fmt.Errorf("unable to calculate images tree: %w", err)
	}

	return c.checkStapelCompressionSupported()
}

func (c *Conveyor) checkStapelCompressionSupported() error {
	if !c.UseLegacyStapelBuilder(c.ContainerBackend) {
		return nil
	}

	for _, img := range c.imagesTree.GetImages() {
		if img.IsDockerfileImage {
			continue
		}
		compression := img.LayerCompression()
		if compression.Level == nil || (compression.Format != "" && compression.Format != imagePkg.LayerCompressionGzip) {
			continue
		}

		// Docker commits Stapel layers as gzip before BuildKit can apply a level.
		// Manifest-only stages bypass docker commit.
		for _, stg := range img.GetStages() {
			if stg.IsBuildable() {
				return fmt.Errorf("image %q: Docker does not support setting the gzip compression level for Stapel builds: omit the level or use Buildah", img.Name)
			}
		}
	}
	return nil
}

func (c *Conveyor) checkManifestAnnotationsSupported() error {
	if _, isLocal := c.StorageManager.GetStagesStorage().(*storage.LocalStagesStorage); !isLocal {
		return nil
	}

	for _, img := range c.imagesTree.GetImages() {
		if len(img.GetManifestAnnotations()) > 0 {
			return fmt.Errorf("image %q sets imageSpec.manifest.annotations, which the local stages storage cannot store: use --repo to set a container registry", img.Name)
		}
	}

	return nil
}

func debugConveyorPhases() bool {
	return os.Getenv("WERF_DEBUG_CONVEYOR_PHASES") == "1"
}

func muteUnlessDebugConveyorPhases(options types.LogProcessOptionsInterface) {
	if !debugConveyorPhases() {
		options.Mute()
	}
}

// Mute() only affects the Do/DoError path in logboek; the imperative
// Start/Fail/End path honors Disable() instead. Disable() must not be used
// with DoError, as it would skip the closure entirely.
func disableUnlessDebugConveyorPhases(logProcess types.LogProcessInterface) types.LogProcessInterface {
	if !debugConveyorPhases() {
		logProcess.Disable()
	}
	return logProcess
}

// newOperationsCollector installs a collector for the conveyor run scope. When a collector is
// already bound to ctx (command-scoped statistics), it is reused and nil is returned: the
// context owner prints the summary, not the conveyor.
func (c *Conveyor) newOperationsCollector(ctx context.Context, forceEnabled bool) (context.Context, *opstats.Collector, time.Time) {
	if opstats.FromContext(ctx) != nil {
		return ctx, nil, time.Time{}
	}

	if !forceEnabled && !logboek.Context(ctx).IsAcceptedLevel(level.Debug) {
		return ctx, nil, time.Time{}
	}

	collector := opstats.NewCollector()
	return opstats.NewContext(ctx, collector), collector, time.Now()
}

func (c *Conveyor) runPhases(ctx context.Context, phases []Phase, logImages bool) error {
	for _, phase := range phases {
		logProcess := disableUnlessDebugConveyorPhases(logboek.Context(ctx).Debug().LogProcess("Phase %s -- BeforeImages()", phase.Name()))
		logProcess.Start()
		if err := phase.BeforeImages(ctx); err != nil {
			logProcess.Fail()
			return fmt.Errorf("phase %s before images handler failed: %w", phase.Name(), err)
		}
		logProcess.End()
	}

	if err := c.doImages(ctx, phases, logImages); err != nil {
		telemetry.GetTelemetryWerfIO().BuildFinished(ctx, false)
		return fmt.Errorf("unable to process images: %w", err)
	}

	for _, phase := range phases {
		if err := logboek.Context(ctx).Debug().LogProcess(fmt.Sprintf("Phase %s -- AfterImages()", phase.Name())).
			Options(muteUnlessDebugConveyorPhases).
			DoError(func() error {
				if err := phase.AfterImages(ctx); err != nil {
					return fmt.Errorf("phase %s after images handler failed: %w", phase.Name(), err)
				}

				return nil
			}); err != nil {
			return err
		}
	}

	return nil
}

const skippedImageReason = "no image being built needs it"

func (c *Conveyor) hiddenFromLog(ctx context.Context, img *image.Image) bool {
	if logboek.Context(ctx).IsAcceptedLevel(level.Info) || img.Requested {
		return false
	}
	return img.Skipped || (!img.IsFinal && img.AnchorReused)
}

func (c *Conveyor) doImages(ctx context.Context, phases []Phase, logImages bool) error {
	images := c.imagesTree.GetImages()
	if c.Parallel && len(images) > 1 {
		err := c.doImagesInParallel(ctx, phases, logImages)
		if err != nil {
			return fmt.Errorf("unable to process images in parallel: %w", err)
		}
	} else {
		loggedImages := lo.Filter(images, func(img *image.Image, _ int) bool {
			return !img.Skipped && !c.hiddenFromLog(ctx, img)
		})
		processedIndex := 0
		for _, img := range images {
			if !img.Skipped && !c.hiddenFromLog(ctx, img) {
				img.SetBuildOrderIndex(processedIndex)
				img.SetBuildTotalImages(len(loggedImages))
				processedIndex++
			}
			if err := c.doImage(ctx, img, phases); err != nil {
				return fmt.Errorf("unable to process image %q: %w", img.LogName(), err)
			}
		}
	}

	return nil
}

func (c *Conveyor) doImagesInParallel(ctx context.Context, phases []Phase, logImages bool) error {
	graph := c.imagesTree.GetImagesGraph()
	nodes := graph.Nodes()

	if logImages {
		blockMsg := "Concurrent build plan"
		if c.ParallelTasksLimit > 0 {
			blockMsg = fmt.Sprintf("%s (no more than %d images at the same time)", blockMsg, c.ParallelTasksLimit)
		}

		logboek.Context(ctx).LogBlock(blockMsg).
			Options(func(options types.LogBlockOptionsInterface) {
				options.Style(stylePkg.Highlight())
			}).
			Do(func() {
				levelId := 0
				for _, levelImages := range graph.Levels() {
					visible := lo.Filter(levelImages, func(img *image.Image, _ int) bool { return !c.hiddenFromLog(ctx, img) })
					if len(visible) == 0 {
						continue
					}
					logboek.Context(ctx).LogFHighlight("Level #%d:\n", levelId)
					levelId++
					for _, img := range visible {
						if img.Skipped {
							logboek.Context(ctx).LogLnHighlight("-", fmt.Sprintf("%s (skipped: %s)", img.LogPlanName(), skippedImageReason))
							continue
						}
						logboek.Context(ctx).LogLnHighlight("-", img.LogPlanName())
					}
					logboek.Context(ctx).LogOptionalLn()
				}
			})
	}

	processedNodes := lo.Filter(nodes, func(img *image.Image, _ int) bool { return !img.Skipped })
	processedGraph, err := image.BuildImagesGraph(processedNodes)
	if err != nil {
		return fmt.Errorf("build processed images dependency graph: %w", err)
	}
	processedNodes = processedGraph.Nodes()

	numberOfWorkers := int(c.ParallelTasksLimit)
	if numberOfWorkers <= 0 || numberOfWorkers > len(processedNodes) {
		numberOfWorkers = len(processedNodes)
	}

	scheduler := newGraphScheduler(processedGraph)

	loggedNodes := lo.Filter(processedNodes, func(img *image.Image, _ int) bool { return !c.hiddenFromLog(ctx, img) })
	loggedOrder := 0

	// Each logged image takes its build-time log progress index from the order
	// it is actually handed out for building, instead of the static topological
	// position ImagesTree.Calculate assigned it — the two can diverge
	// arbitrarily under concurrent, dependency-driven scheduling, and only
	// the former is a meaningful "N/Total" progress indicator to a user
	// watching the log. That order is also the order the parallel printer
	// emits the per-image blocks in, so the numbers come out ascending.
	if err := parallel.DoTasksDynamic(ctx, parallel.DoTasksOptions{
		InitDockerCLIForEachWorker: true,
		MaxNumberOfWorkers:         numberOfWorkers,
		OnTaskEnqueued: func(taskID, _ int) {
			taskImage := processedNodes[taskID]
			if c.hiddenFromLog(ctx, taskImage) {
				return
			}
			taskImage.SetBuildOrderIndex(loggedOrder)
			taskImage.SetBuildTotalImages(len(loggedNodes))
			loggedOrder++
		},
	}, scheduler.next, func(ctx context.Context, taskId int) error {
		taskImage := processedNodes[taskId]
		if workerID, ok := ctx.Value(parallel.CtxBackgroundTaskIDKey).(int); ok {
			taskImage.SetWorkerID(workerID)
		}

		var taskPhases []Phase
		for _, phase := range phases {
			taskPhases = append(taskPhases, phase.Clone())
		}

		if err := c.doImage(ctx, taskImage, taskPhases); err != nil {
			return fmt.Errorf("unable to process image %q with parallel task %d: %w", taskImage.LogName(), taskId, err)
		}

		scheduler.complete(taskImage)

		return nil
	}); err != nil {
		return err
	}

	if logImages {
		// Print in build-order (not nodes' topological order): the two can
		// diverge, and listing topologically while showing each image's
		// build-order index would make the summary numbers look scattered
		// again, defeating the point of assigning them in the first place.
		byBuildOrder := slices.Clone(loggedNodes)
		sort.Slice(byBuildOrder, func(i, j int) bool {
			return byBuildOrder[i].GetBuildOrderIndex() < byBuildOrder[j].GetBuildOrderIndex()
		})

		blockMsg := "Build summary"
		logboek.Context(ctx).LogBlock(blockMsg).
			Options(func(options types.LogBlockOptionsInterface) {
				options.Style(stylePkg.Highlight())
			}).
			Do(func() {
				for _, img := range byBuildOrder {
					logboek.Context(ctx).LogLnHighlight("-", fmt.Sprintf("%s (%.2f seconds)", img.LogDetailedName(), img.BuildDuration.Seconds()))
				}
				for _, img := range nodes {
					if img.Skipped && !c.hiddenFromLog(ctx, img) {
						logboek.Context(ctx).LogLnHighlight("-", fmt.Sprintf("%s (skipped: %s)", img.LogPlanName(), skippedImageReason))
					}
				}
			})
	}

	return nil
}

func (c *Conveyor) doImage(ctx context.Context, img *image.Image, phases []Phase) error {
	if c.hiddenFromLog(ctx, img) {
		ctx = logboek.NewContext(ctx, logboek.Context(ctx).NewSubLogger(io.Discard, io.Discard))
	}

	if img.Skipped {
		logboek.Context(ctx).Default().LogFDetails("Skipping image %s: %s\n", img.LogName(), skippedImageReason)
		return nil
	}

	start := time.Now()

	err := logboek.Context(ctx).LogProcess(img.LogDetailedName()).
		Options(func(options types.LogProcessOptionsInterface) {
			options.Style(img.LogProcessStyle())
		}).
		DoError(func() error {
			for _, phase := range phases {
				logProcess := disableUnlessDebugConveyorPhases(logboek.Context(ctx).Debug().LogProcess("Phase %s -- BeforeImageStages()", phase.Name()))
				logProcess.Start()
				deferFn, err := phase.BeforeImageStages(ctx, img)
				if deferFn != nil {
					defer deferFn()
				}
				if err != nil {
					logProcess.Fail()
					return fmt.Errorf("phase %s before image %s stages handler failed: %w", phase.Name(), img.GetLogName(), err)
				}
				logProcess.End()

				if contentTagDesc := img.GetContentTagDesc(); contentTagDesc != nil {
					logboek.Context(ctx).LogOptionalLn()
					return nil
				}

				logProcess = disableUnlessDebugConveyorPhases(logboek.Context(ctx).Debug().LogProcess("Phase %s -- OnImageStage()", phase.Name()))
				logProcess.Start()
				for _, stg := range img.GetStages() {
					if debugConveyorPhases() {
						logboek.Context(ctx).Debug().LogF("Phase %s -- OnImageStage() %s %s\n", phase.Name(), img.GetLogName(), stg.LogDetailedName())
					}
					stageStart := time.Now()
					if err := phase.OnImageStage(ctx, img, stg); err != nil {
						logProcess.Fail()
						return fmt.Errorf("phase %s on image %s stage %s handler failed: %w", phase.Name(), img.GetLogName(), stg.Name(), err)
					}
					img.AddStageDuration(stg.Name(), time.Since(stageStart))
				}
				logProcess.End()

				logProcess = disableUnlessDebugConveyorPhases(logboek.Context(ctx).Debug().LogProcess("Phase %s -- AfterImageStages()", phase.Name()))
				logProcess.Start()
				if err := phase.AfterImageStages(ctx, img); err != nil {
					logProcess.Fail()
					return fmt.Errorf("phase %s after image %s stages handler failed: %w", phase.Name(), img.GetLogName(), err)
				}
				logProcess.End()

				logProcess = disableUnlessDebugConveyorPhases(logboek.Context(ctx).Debug().LogProcess("Phase %s -- ImageProcessingShouldBeStopped()", phase.Name()))
				logProcess.Start()
				if phase.ImageProcessingShouldBeStopped(ctx, img) {
					logProcess.End()
					return nil
				}
				logProcess.End()
			}

			return nil
		})

	img.BuildDuration = time.Since(start)

	return err
}

func (c *Conveyor) ProjectName() string {
	return c.werfConfig.Meta.Project
}

// getStageImage returns the cached stage image for the given name when exactly one
// platform variant is cached. In a multiplatform build, where the same image name is
// cached separately for each target platform, this method returns nil —
// use GetStageImageByPlatform to retrieve a specific platform variant.
func (c *Conveyor) getStageImage(name string) *stage.StageImage {
	c.GetServiceRWMutex("StageImages").RLock()
	defer c.GetServiceRWMutex("StageImages").RUnlock()

	prefix := stageImageCacheKey(name, "")
	var found *stage.StageImage
	for key, stageImage := range c.stageImages {
		if !strings.HasPrefix(key, prefix) {
			continue
		}

		if found != nil {
			return nil
		}

		found = stageImage
	}

	return found
}

func (c *Conveyor) GetStageImageByPlatform(name, targetPlatform string) *stage.StageImage {
	c.GetServiceRWMutex("StageImages").RLock()
	defer c.GetServiceRWMutex("StageImages").RUnlock()

	return c.stageImages[stageImageCacheKey(name, targetPlatform)]
}

func (c *Conveyor) UnsetStageImage(name string) {
	c.GetServiceRWMutex("StageImages").Lock()
	defer c.GetServiceRWMutex("StageImages").Unlock()

	prefix := stageImageCacheKey(name, "")
	for key := range c.stageImages {
		if strings.HasPrefix(key, prefix) {
			delete(c.stageImages, key)
		}
	}
}

func (c *Conveyor) UnsetStageImageByPlatform(name, targetPlatform string) {
	c.GetServiceRWMutex("StageImages").Lock()
	defer c.GetServiceRWMutex("StageImages").Unlock()

	delete(c.stageImages, stageImageCacheKey(name, targetPlatform))
}

func (c *Conveyor) SetStageImage(stageImage *stage.StageImage) {
	c.GetServiceRWMutex("StageImages").Lock()
	defer c.GetServiceRWMutex("StageImages").Unlock()

	c.stageImages[stageImageCacheKey(stageImage.Image.Name(), stageImage.Image.GetTargetPlatform())] = stageImage
}

func extractLegacyStageImage(stageImage *stage.StageImage) *container_backend.LegacyStageImage {
	if stageImage == nil || stageImage.Image == nil {
		return nil
	}
	return stageImage.Image.(*container_backend.LegacyStageImage)
}

func (c *Conveyor) GetOrCreateStageImage(name string, prevStageImage *stage.StageImage, stg stage.Interface, img *image.Image) *stage.StageImage {
	if stageImage := c.GetStageImageByPlatform(name, img.TargetPlatform); stageImage != nil {
		return stageImage
	}

	i := container_backend.NewLegacyStageImage(extractLegacyStageImage(prevStageImage), name, c.ContainerBackend, img.TargetPlatform)
	i.SetLayerCompression(img.LayerCompression())

	resolvePrevStageBaseImage := func(prevStageImage *stage.StageImage) string {
		if prevStageImage == nil || prevStageImage.Image == nil {
			return ""
		}
		// Publishing a stage in the OCI image format converts its config, so the ID in the description
		// of a published stage does not address the local image built before; its tag does.
		if prevStageImage.Image.GetLayerCompression().PublishesOCIImage() {
			return prevStageImage.Image.Name()
		}
		if stageDesc := prevStageImage.Image.GetStageDesc(); stageDesc != nil && stageDesc.Info != nil {
			if _, err := digest.Parse(stageDesc.Info.ID); err == nil {
				return stageDesc.Info.ID
			}
		}
		return prevStageImage.Image.Name()
	}

	var baseImage string
	if stg != nil {
		if stg.HasPrevStage() {
			baseImage = resolvePrevStageBaseImage(prevStageImage)
		} else if stg.IsStapelStage() && stg.Name() == "from" {
			baseImage = resolvePrevStageBaseImage(prevStageImage)
		} else {
			baseImage = img.GetBaseImageReference()
		}
	}

	stageImage := stage.NewStageImage(c.ContainerBackend, baseImage, i)
	c.SetStageImage(stageImage)
	return stageImage
}

func (c *Conveyor) GetImage(targetPlatform, name string) *image.Image {
	if targetPlatform == "" {
		panic("assertion: targetPlatform should not be empty")
	}

	for _, img := range c.imagesTree.GetImages() {
		if img.GetName() == name && img.TargetPlatform == targetPlatform {
			return img
		}
	}

	panic(fmt.Sprintf("Image %q with target platform %q not found!", name, targetPlatform))
}

func (c *Conveyor) FindImage(targetPlatform, name string) (*image.Image, error) {
	if targetPlatform == "" {
		return nil, fmt.Errorf("targetPlatform must not be empty")
	}

	var availablePlatforms []string
	for _, img := range c.imagesTree.GetImages() {
		if img.GetName() == name {
			if img.TargetPlatform == targetPlatform {
				return img, nil
			}
			availablePlatforms = append(availablePlatforms, img.TargetPlatform)
		}
	}

	if len(availablePlatforms) > 0 {
		availablePlatforms = lo.Uniq(availablePlatforms)
		sort.Strings(availablePlatforms)
		return nil, fmt.Errorf("image %q does not support platform %q (available: %s)", name, targetPlatform, strings.Join(availablePlatforms, ", "))
	}
	return nil, fmt.Errorf("image %q not found", name)
}

func (c *Conveyor) GetImageContentTagStageID(targetPlatform, imageName string) string {
	return c.GetImage(targetPlatform, imageName).GetContentTagDesc().StageID.String()
}

func (c *Conveyor) GetImageContentTagName(targetPlatform, imageName string) string {
	return c.GetImage(targetPlatform, imageName).GetContentTagDesc().Info.Name
}

func (c *Conveyor) GetImageContentTagDigest(targetPlatform, imageName string) string {
	return c.GetImage(targetPlatform, imageName).GetContentTagDesc().Info.GetDigest()
}

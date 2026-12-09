package image

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/logboek/pkg/types"
	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/git_repo"
	"github.com/werf/werf/v3/pkg/giterminism_manager"
	"github.com/werf/werf/v3/pkg/logging"
	"github.com/werf/werf/v3/pkg/util/parallel"
)

type ImagesTree struct {
	ImagesTreeOptions

	werfConfig *config.WerfConfig

	images      []*Image
	imagesGraph *ImagesGraph

	multiplatformImages []*MultiplatformImage
	mutex               sync.RWMutex
}

type ImagesTreeOptions struct {
	CommonImageOptions

	ImagesToProcess     config.ImagesToProcess
	RemoteGitTasksLimit int
}

func NewImagesTree(werfConfig *config.WerfConfig, opts ImagesTreeOptions) *ImagesTree {
	return &ImagesTree{
		ImagesTreeOptions: opts,
		werfConfig:        werfConfig,
		mutex:             sync.RWMutex{},
	}
}

func (tree *ImagesTree) Calculate(ctx context.Context) error {
	imagesToProcess := tree.werfConfig.GetImagesForProcessing(tree.ImagesToProcess)
	if len(imagesToProcess) == 0 {
		return nil
	}

	forcedTargetPlatforms := tree.Conveyor.GetForcedTargetPlatforms()
	commonTargetPlatforms, err := tree.Conveyor.GetTargetPlatforms()
	if err != nil {
		return fmt.Errorf("invalid common target platforms: %w", err)
	}
	if len(commonTargetPlatforms) == 0 {
		commonTargetPlatforms = []string{tree.ContainerBackend.GetDefaultPlatform()}
	}

	if err := tree.prepareRemoteGitRepos(ctx, imagesToProcess); err != nil {
		return err
	}

	commonImageOpts := tree.CommonImageOptions
	commonImageOpts.loggedGitCommits = make(map[[2]string]struct{})
	commonImageOpts.prepareLocalGitRepo = sync.OnceValue(func() error {
		return prepareLocalGitRepo(ctx, tree.werfConfig.Meta, tree.GiterminismManager.LocalGitRepo())
	})

	var allImages []*Image

	for _, imageConfigI := range imagesToProcess {
		var targetPlatforms []string
		if len(forcedTargetPlatforms) > 0 {
			targetPlatforms = forcedTargetPlatforms
		} else {
			imageTargetPlatforms, err := tree.Conveyor.GetImageTargetPlatforms(imageConfigI.GetName())
			if err != nil {
				return fmt.Errorf("invalid image %q target platforms: %w", imageConfigI.GetName(), err)
			}
			if len(imageTargetPlatforms) > 0 {
				targetPlatforms = imageTargetPlatforms
			} else {
				targetPlatforms = commonTargetPlatforms
			}
		}

		commonImageOpts.ForceTargetPlatformLogging = len(targetPlatforms) > 1

		dependencyNames, platformDependencies := splitImageDependencies(tree.werfConfig.GetImageDependsOn(imageConfigI), imageConfigI)

		for _, targetPlatform := range targetPlatforms {
			imageLogName := logging.ImageLogProcessName(imageConfigI.GetName(), imageConfigI.IsFinal(), targetPlatform)
			style := ImageLogProcessStyle(imageConfigI.IsFinal())
			err := logboek.Context(ctx).Info().LogProcess(imageLogName).
				Options(func(options types.LogProcessOptionsInterface) {
					options.Style(style)
				}).
				DoError(func() error {
					var err error
					var newImages []*Image

					useCustomTag := slices.Contains(tree.ImagesToProcess.ImageNameList, imageConfigI.GetName())

					switch imageConfig := imageConfigI.(type) {
					case config.StapelImageInterface:
						newImages, err = MapStapelConfigToImages(ctx, tree.werfConfig.Meta, imageConfig, targetPlatform, useCustomTag, commonImageOpts)
						if err != nil {
							return fmt.Errorf("unable to map stapel config to images: %w", err)
						}
					case *config.ImageFromDockerfile:
						newImages, err = MapDockerfileConfigToImages(ctx, tree.werfConfig.Meta, imageConfig, targetPlatform, useCustomTag, commonImageOpts)
						if err != nil {
							return fmt.Errorf("unable to map dockerfile to images: %w", err)
						}
					}

					// The `dependencies:`/`fromImage:`/`import:` names apply to
					// the whole config-level image, which for a staged
					// Dockerfile expands into multiple per-stage sub-images —
					// all of them need these dependencies (e.g. `dependencies:`
					// args can be used in any stage).
					for _, img := range newImages {
						for _, depName := range dependencyNames {
							img.AddDependencyName(depName)
						}
						for _, dep := range platformDependencies {
							img.AddPlatformDependency(dep.Name, dep.Platform)
						}
					}

					allImages = append(allImages, newImages...)

					return nil
				})
			if err != nil {
				return err
			}
		}
	}

	graph, err := BuildImagesGraph(allImages)
	if err != nil {
		return fmt.Errorf("unable to build images dependency graph: %w", err)
	}

	tree.imagesGraph = graph
	tree.images = graph.Nodes()

	for ind, img := range tree.images {
		img.logImageIndex = ind
		img.logTotalImages = len(tree.images)
	}

	return nil
}

func (tree *ImagesTree) prepareRemoteGitRepos(ctx context.Context, images []config.ImageInterface) error {
	if tree.RemoteGitTasksLimit <= 1 {
		return nil
	}

	var mirrors [][]*config.GitRemote
	mirrorIndexes := make(map[string]int)
	seenKeys := make(map[string]bool)
	for _, imageConfig := range images {
		stapelConfig, ok := imageConfig.(config.StapelImageInterface)
		if !ok {
			continue
		}
		for _, remote := range stapelConfig.ImageBaseConfig().Git.Remote {
			if seenKeys[remote.RepoCacheKey] || tree.Conveyor.GetRemoteGitRepo(remote.RepoCacheKey) != nil {
				continue
			}
			seenKeys[remote.RepoCacheKey] = true
			repo, err := git_repo.OpenRemoteRepo(remote.Name, remote.Url, remote.BasicAuth)
			if err != nil {
				return fmt.Errorf("open remote git repo %s: %w", remote.Name, err)
			}
			// Before fetching, GetClonePath identifies the shared full mirror, including
			// URLs that differ only in credentials.
			mirrorPath := repo.GetClonePath()
			index, ok := mirrorIndexes[mirrorPath]
			if !ok {
				index = len(mirrors)
				mirrorIndexes[mirrorPath] = index
				mirrors = append(mirrors, nil)
			}
			mirrors[index] = append(mirrors[index], remote)
		}
	}
	if len(mirrors) == 0 {
		return nil
	}

	var nextMirror atomic.Int64
	return parallel.DoTasksDynamic(ctx, parallel.DoTasksOptions{MaxNumberOfWorkers: tree.RemoteGitTasksLimit}, func(context.Context) (int, bool, error) {
		taskID := int(nextMirror.Add(1)) - 1
		return taskID, taskID < len(mirrors), nil
	}, func(ctx context.Context, taskID int) error {
		for _, remote := range mirrors[taskID] {
			if _, err := prepareRemoteGitRepo(ctx, remote, tree.Conveyor); err != nil {
				return err
			}
		}
		return nil
	})
}

type GetImagesByNameOption func(*getImagesByNameConfig)

type getImagesByNameConfig struct {
	compareWithImagesList bool
	exportImageNameList   map[string]struct{}
}

func WithExportImageNameList(l []string) GetImagesByNameOption {
	return func(config *getImagesByNameConfig) {
		config.exportImageNameList = util.SliceToMapWithValue(l, struct{}{})
		config.compareWithImagesList = true
	}
}

func (tree *ImagesTree) GetImagesByName(onlyFinal bool, opts ...GetImagesByNameOption) []util.Pair[string, []*Image] {
	config := &getImagesByNameConfig{}

	for _, opt := range opts {
		opt(config)
	}

	images := make(map[string]map[string]*Image)
	var names []string

	appendImage := func(img *Image) {
		names = util.UniqAppendString(names, img.Name)
		if images[img.Name] == nil {
			images[img.Name] = make(map[string]*Image)
		}
		images[img.Name][img.TargetPlatform] = img
	}

	for _, img := range tree.GetImages() {
		if onlyFinal && !img.IsFinal {
			continue
		}
		if img.Skipped {
			continue
		}
		if config.compareWithImagesList {
			if _, ok := config.exportImageNameList[img.Name]; !ok {
				continue
			}
		}
		appendImage(img)
	}

	var res []util.Pair[string, []*Image]

	sort.Strings(names)
	for _, name := range names {
		platforms := util.MapKeys(images[name])
		sort.Strings(platforms)

		allPlatformsImages := util.NewPair(name, make([]*Image, 0, len(platforms)))
		for _, platform := range platforms {
			allPlatformsImages.Second = append(allPlatformsImages.Second, images[name][platform])
		}
		res = append(res, allPlatformsImages)
	}

	return res
}

func (tree *ImagesTree) GetImagePlatformsByName(onlyFinal bool) map[string][]string {
	res := make(map[string][]string)
	for _, img := range tree.GetImages() {
		if onlyFinal && !img.IsFinal {
			continue
		}
		res[img.Name] = append(res[img.Name], img.TargetPlatform)
	}
	return res
}

func (tree *ImagesTree) GetImagesNames() (res []string) {
	for _, img := range tree.images {
		res = util.UniqAppendString(res, img.Name)
	}
	return res
}

func (tree *ImagesTree) GetImages() []*Image {
	return tree.images
}

func (tree *ImagesTree) AppendImageForTests(img *Image) {
	tree.images = append(tree.images, img)
}

// SetImagesGraphForTests wires a pre-built ImagesGraph (see BuildImagesGraph)
// directly into the tree, bypassing Calculate/werfConfig. Used by tests that
// need to exercise real build scheduling (Conveyor.doImagesInParallel) over a
// hand-constructed dependency graph.
func (tree *ImagesTree) SetImagesGraphForTests(graph *ImagesGraph) {
	tree.imagesGraph = graph
	tree.images = graph.Nodes()
}

func (tree *ImagesTree) GetImagesGraph() *ImagesGraph {
	return tree.imagesGraph
}

func (tree *ImagesTree) GetMultiplatformImage(name string) *MultiplatformImage {
	tree.mutex.RLock()
	defer tree.mutex.RUnlock()
	for _, img := range tree.multiplatformImages {
		if img.Name == name {
			return img
		}
	}
	return nil
}

func (tree *ImagesTree) SetMultiplatformImage(newImg *MultiplatformImage) {
	tree.mutex.Lock()
	defer tree.mutex.Unlock()
	for _, img := range tree.multiplatformImages {
		if img.Name == newImg.Name {
			return
		}
	}
	tree.multiplatformImages = append(tree.multiplatformImages, newImg)
}

func (tree *ImagesTree) GetMultiplatformImages() []*MultiplatformImage {
	tree.mutex.RLock()
	defer tree.mutex.RUnlock()
	return tree.multiplatformImages
}

func filterAndLogGitMappings(ctx context.Context, gitMappings []*stage.GitMapping, opts CommonImageOptions) ([]*stage.GitMapping, error) {
	var res []*stage.GitMapping

	for ind, gitMapping := range gitMappings {
		if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("[%d] git mapping from %s repository", ind, gitMapping.Name)).DoError(func() error {
			withTripleIndent := func(f func()) {
				if logboek.Context(ctx).Info().IsAccepted() {
					logboek.Context(ctx).Streams().IncreaseIndent()
					logboek.Context(ctx).Streams().IncreaseIndent()
					logboek.Context(ctx).Streams().IncreaseIndent()
				}

				f()

				if logboek.Context(ctx).Info().IsAccepted() {
					logboek.Context(ctx).Streams().DecreaseIndent()
					logboek.Context(ctx).Streams().DecreaseIndent()
					logboek.Context(ctx).Streams().DecreaseIndent()
				}
			}

			withTripleIndent(func() {
				logboek.Context(ctx).Info().LogFDetails("add: %s\n", gitMapping.Add)
				logboek.Context(ctx).Info().LogFDetails("to: %s\n", gitMapping.To)

				if len(gitMapping.IncludePaths) != 0 {
					logboek.Context(ctx).Info().LogFDetails("includePaths: %+v\n", gitMapping.IncludePaths)
				}

				if len(gitMapping.ExcludePaths) != 0 {
					logboek.Context(ctx).Info().LogFDetails("excludePaths: %+v\n", gitMapping.ExcludePaths)
				}

				if gitMapping.Commit != "" {
					logboek.Context(ctx).Info().LogFDetails("commit: %s\n", gitMapping.Commit)
				}

				if gitMapping.Branch != "" {
					logboek.Context(ctx).Info().LogFDetails("branch: %s\n", gitMapping.Branch)
				}

				if gitMapping.Owner != "" {
					logboek.Context(ctx).Info().LogFDetails("owner: %s\n", gitMapping.Owner)
				}

				if gitMapping.Group != "" {
					logboek.Context(ctx).Info().LogFDetails("group: %s\n", gitMapping.Group)
				}

				if len(gitMapping.StagesDependencies) != 0 {
					logboek.Context(ctx).Info().LogLnDetails("stageDependencies:")

					for s, values := range gitMapping.StagesDependencies {
						if len(values) != 0 {
							logboek.Context(ctx).Info().LogFDetails("  %s: %v\n", s, values)
						}
					}
				}
			})

			logboek.Context(ctx).Info().LogLn()

			commitInfo, err := gitMapping.GetLatestCommitInfo(ctx, opts.Conveyor)
			if err != nil {
				return fmt.Errorf("unable to get commit of repo %q: %w", gitMapping.GitRepo().GetName(), err)
			}

			repo := gitMapping.GitRepo()
			var repoID string
			if remote, ok := repo.(*git_repo.Remote); ok {
				repoID = remote.Url
			} else {
				repoID = repo.GetWorkTreeDir()
			}
			key := [2]string{repoID, commitInfo.Commit}
			if _, logged := opts.loggedGitCommits[key]; !logged {
				logboek.Context(ctx).Info().LogFDetails("Commit %s will be used for %s repository\n", commitInfo.Commit, repo.GetName())
				if opts.loggedGitCommits != nil {
					opts.loggedGitCommits[key] = struct{}{}
				}
			}

			res = append(res, gitMapping)

			return nil
		}); err != nil {
			return nil, err
		}
	}

	return res, nil
}

func appendIfExist(stages []stage.Interface, stage stage.Interface) []stage.Interface {
	if !reflect.ValueOf(stage).IsNil() {
		return append(stages, stage)
	}

	return stages
}

func gitRemoteArtifactInit(ctx context.Context, remoteGitMappingConfig *config.GitRemote, remoteGitRepo *git_repo.Remote, imageName string, conveyor Conveyor, containerWerfDir, tmpDir string) (*stage.GitMapping, error) {
	gitMapping := baseGitMappingInit(remoteGitMappingConfig.GitLocalExport, imageName, conveyor, containerWerfDir, tmpDir)

	gitMapping.Tag = remoteGitMappingConfig.Tag
	gitMapping.Commit = remoteGitMappingConfig.Commit
	gitMapping.Branch = remoteGitMappingConfig.Branch

	gitMapping.Name = remoteGitMappingConfig.Name
	gitMapping.SetGitRepo(remoteGitRepo)

	gitMappingTo, err := makeGitMappingTo(ctx, gitMapping, remoteGitMappingConfig.GitLocalExport.GitMappingTo(), conveyor)
	if err != nil {
		return nil, fmt.Errorf("unable to make remote git.to mapping for image %q: %w", imageName, err)
	}
	gitMapping.To = gitMappingTo

	return gitMapping, nil
}

func gitLocalPathInit(ctx context.Context, localGitMappingConfig *config.GitLocal, imageName string, conveyor Conveyor, giterminismManager giterminism_manager.Interface, containerWerfDir, tmpDir string) (*stage.GitMapping, error) {
	gitMapping := baseGitMappingInit(localGitMappingConfig.GitLocalExport, imageName, conveyor, containerWerfDir, tmpDir)

	gitMapping.Name = "own"
	gitMapping.SetGitRepo(giterminismManager.LocalGitRepo())

	gitMappingTo, err := makeGitMappingTo(ctx, gitMapping, localGitMappingConfig.GitLocalExport.GitMappingTo(), conveyor)
	if err != nil {
		return nil, fmt.Errorf("unable to make local git.to mapping for image %q: %w", imageName, err)
	}
	gitMapping.To = gitMappingTo

	return gitMapping, nil
}

func baseGitMappingInit(local *config.GitLocalExport, imageName string, conveyor Conveyor, containerWerfDir, tmpDir string) *stage.GitMapping {
	var stageDependencies map[stage.StageName][]string
	if local.StageDependencies != nil {
		stageDependencies = stageDependenciesToMap(local.StageDependencies)
	}

	gitMapping := stage.NewGitMapping()

	gitMapping.ContainerPatchesDir = path.Join(containerWerfDir, "patch")
	gitMapping.ContainerArchivesDir = path.Join(containerWerfDir, "archive")
	gitMapping.ScriptsDir = filepath.Join(tmpDir, imageName, "scripts")
	gitMapping.ContainerScriptsDir = path.Join(containerWerfDir, "scripts")

	gitMapping.Add = local.GitMappingAdd()
	gitMapping.ExcludePaths = local.ExcludePaths
	gitMapping.IncludePaths = local.IncludePaths
	gitMapping.Owner = local.Owner
	gitMapping.Group = local.Group
	gitMapping.StagesDependencies = stageDependencies

	return gitMapping
}

func makeGitMappingTo(ctx context.Context, gitMapping *stage.GitMapping, gitMappingTo string, conveyor Conveyor) (string, error) {
	if gitMappingTo != "/" {
		return gitMappingTo, nil
	}

	gitRepoName := gitMapping.GitRepo().GetName()
	commitInfo, err := gitMapping.GetLatestCommitInfo(ctx, conveyor)
	if err != nil {
		return "", fmt.Errorf("unable to get latest commit info for repo %q: %w", gitRepoName, err)
	}

	if gitMappingAddIsDir, err := gitMapping.GitRepo().IsCommitTreeEntryDirectory(ctx, commitInfo.Commit, gitMapping.Add); err != nil {
		return "", fmt.Errorf("unable to determine whether git `add: %s` is dir or file for repo %q: %w", gitMapping.Add, gitRepoName, err)
	} else if !gitMappingAddIsDir {
		return "", fmt.Errorf("for git repo %q specifying `to: /` when adding a single file from git with `add: %s` is not allowed. Fix this by changing `to: /` to `to: /%s`", gitRepoName, gitMapping.Add, filepath.Base(gitMapping.Add))
	}

	return gitMappingTo, nil
}

func stageDependenciesToMap(sd *config.StageDependencies) map[stage.StageName][]string {
	result := map[stage.StageName][]string{
		stage.Install:     sd.Install,
		stage.BeforeSetup: sd.BeforeSetup,
		stage.Setup:       sd.Setup,
	}
	for name, paths := range result {
		if paths == nil {
			delete(result, name)
		}
	}

	return result
}

// splitImageDependencies separates imports taken for an explicit platform (import.platform) from
// the dependencies that are resolved on the image's own target platform.
func splitImageDependencies(dependsOn config.DependsOn, imageConfig config.ImageInterface) ([]string, []PlatformDependency) {
	stapelConfig, ok := imageConfig.(config.StapelImageInterface)
	if !ok {
		return dependsOn.RelatedImageNameList(), nil
	}

	var names []string
	if dependsOn.From != "" {
		names = append(names, dependsOn.From)
	}

	var platformDependencies []PlatformDependency
	for _, imp := range stapelConfig.ImageBaseConfig().Import {
		if !slices.Contains(dependsOn.Imports, imp.From) {
			continue
		}
		if imp.Platform == "" {
			names = append(names, imp.From)
			continue
		}
		platformDependencies = append(platformDependencies, PlatformDependency{Name: imp.From, Platform: imp.Platform})
	}

	return append(names, dependsOn.Dependencies...), platformDependencies
}

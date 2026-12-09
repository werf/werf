package image

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"

	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/git_repo"
	"github.com/werf/werf/v3/pkg/util/option"
)

func MapStapelConfigToImages(ctx context.Context, metaConfig *config.Meta, stapelImageConfig config.StapelImageInterface, targetPlatform string, useCustomTag bool, opts CommonImageOptions) ([]*Image, error) {
	img, err := mapStapelConfigToImage(ctx, metaConfig, stapelImageConfig, targetPlatform, useCustomTag, opts)
	if err != nil {
		return nil, err
	}

	return []*Image{img}, nil
}

func mapStapelConfigToImage(ctx context.Context, metaConfig *config.Meta, stapelImageConfig config.StapelImageInterface, targetPlatform string, useCustomTag bool, opts CommonImageOptions) (*Image, error) {
	imageBaseConfig := stapelImageConfig.ImageBaseConfig()
	imageName := imageBaseConfig.Name

	imageOpts := ImageOptions{
		CommonImageOptions: opts,
		IsFinal:            stapelImageConfig.IsFinal(),
		UseCustomTag:       useCustomTag,
		StapelImageConfig:  stapelImageConfig,
	}
	imageOpts.RequiresResolvedDependencyInputs = slices.ContainsFunc(imageBaseConfig.Dependencies, func(dependency *config.Dependency) bool {
		return len(dependency.Imports) > 0
	})

	var baseImageType BaseImageType

	if imageBaseConfig.From == "scratch" {
		baseImageType = ScratchBaseImage
	} else if imageBaseConfig.FromExternal {
		baseImageType = ImageFromRegistryAsBaseImage
		imageOpts.BaseImageReference = imageBaseConfig.From
		imageOpts.FetchLatestBaseImage = imageBaseConfig.FromLatest
	} else {
		baseImageType = FromImage
		imageOpts.BaseImageName = imageBaseConfig.From
	}

	image, err := NewImage(ctx, targetPlatform, imageName, baseImageType, imageOpts)
	if err != nil {
		return nil, fmt.Errorf("unable to create image %q: %w", imageName, err)
	}

	if image.BuildsOnRuntimePlatform() {
		if err := validateRuntimePlatformImage(imageBaseConfig, targetPlatform); err != nil {
			return nil, fmt.Errorf("image %q: %w", imageName, err)
		}
	}

	if err := initStages(ctx, image, metaConfig, stapelImageConfig, opts); err != nil {
		return nil, err
	}

	return image, nil
}

func initStages(ctx context.Context, image *Image, metaConfig *config.Meta, stapelImageConfig config.StapelImageInterface, opts CommonImageOptions) error {
	var stages []stage.Interface

	imageBaseConfig := stapelImageConfig.ImageBaseConfig()
	imageName := imageBaseConfig.Name

	baseStageOptions := &stage.BaseStageOptions{
		TargetPlatform:   image.TargetPlatform,
		ImageName:        imageName,
		ConfigMounts:     imageBaseConfig.Mount,
		ImageTmpDir:      filepath.Join(opts.TmpDir, "image", imageBaseConfig.Name),
		ContainerWerfDir: opts.ContainerWerfDir,
		ProjectName:      opts.ProjectName,
		Network:          imageBaseConfig.Network,
	}

	gitArchiveStageOptions := &stage.NewGitArchiveStageOptions{
		ScriptsDir:           filepath.Join(opts.TmpDir, imageName, "scripts"),
		ContainerArchivesDir: path.Join(opts.ContainerWerfDir, "archive"),
		ContainerScriptsDir:  path.Join(opts.ContainerWerfDir, "scripts"),
	}

	gitPatchStageOptions := &stage.NewGitPatchStageOptions{
		ScriptsDir:           filepath.Join(opts.TmpDir, imageName, "scripts"),
		ContainerPatchesDir:  path.Join(opts.ContainerWerfDir, "patch"),
		ContainerArchivesDir: path.Join(opts.ContainerWerfDir, "archive"),
		ContainerScriptsDir:  path.Join(opts.ContainerWerfDir, "scripts"),
	}

	gitMappings, err := generateGitMappings(ctx, metaConfig, imageBaseConfig, opts)
	if err != nil {
		return err
	}

	gitMappingsExist := len(gitMappings) != 0

	if err := validateStageDependenciesHaveInstructions(imageBaseConfig, gitMappings); err != nil {
		return err
	}

	imageCacheVersion := option.ValueOrDefault(stapelImageConfig.CacheVersion(), metaConfig.Build.CacheVersion)

	stages = appendIfExist(stages, stage.GenerateFromStage(imageBaseConfig, image.baseImageRepoId, imageCacheVersion, baseStageOptions))
	stages = appendIfExist(stages, stage.GenerateBeforeInstallStage(ctx, imageBaseConfig, baseStageOptions))
	stages = appendIfExist(stages, stage.GenerateDependenciesBeforeInstallStage(imageBaseConfig, baseStageOptions))

	if gitMappingsExist {
		stages = append(stages, stage.NewGitArchiveStage(gitArchiveStageOptions, baseStageOptions))
	}

	stages = appendIfExist(stages, stage.GenerateInstallStage(ctx, imageBaseConfig, gitPatchStageOptions, baseStageOptions))
	stages = appendIfExist(stages, stage.GenerateDependenciesAfterInstallStage(imageBaseConfig, baseStageOptions))
	stages = appendIfExist(stages, stage.GenerateBeforeSetupStage(ctx, imageBaseConfig, gitPatchStageOptions, baseStageOptions))
	stages = appendIfExist(stages, stage.GenerateDependenciesBeforeSetupStage(imageBaseConfig, baseStageOptions))
	stages = appendIfExist(stages, stage.GenerateSetupStage(ctx, imageBaseConfig, gitPatchStageOptions, baseStageOptions))
	stages = appendIfExist(stages, stage.GenerateDependenciesAfterSetupStage(imageBaseConfig, baseStageOptions))

	if gitMappingsExist {
		stages = append(stages, stage.NewGitCacheStage(gitPatchStageOptions, baseStageOptions))
		stages = append(stages, stage.NewGitLatestPatchStage(gitPatchStageOptions, baseStageOptions))
	}

	switch {
	case imageBaseConfig.ImageSpec != nil:
		stages = appendIfExist(stages, stage.GenerateImageSpecStage(imageBaseConfig.ImageSpec, baseStageOptions))
	case image.BuildsOnRuntimePlatform():
		stages = appendIfExist(stages, stage.GenerateImageSpecStage(&config.ImageSpec{}, baseStageOptions))
	}

	if len(gitMappings) != 0 {
		for _, s := range stages {
			s.SetGitMappings(gitMappings)
		}
	}

	if len(stages) > 0 {
		stages[len(stages)-1].SetContentAnchor(true)
	}

	image.SetStages(stages)

	return nil
}

// validateRuntimePlatformImage rejects instructions that would have to run on the target platform: the
// image is assembled on the runtime platform from imports and git only.
func validateRuntimePlatformImage(imageBaseConfig *config.StapelImageBase, targetPlatform string) error {
	if imageBaseConfig.From != "scratch" {
		return fmt.Errorf("an image for the non-linux platform %q must be built `from: scratch`", targetPlatform)
	}

	if shell := imageBaseConfig.Shell; shell != nil && len(shell.BeforeInstall)+len(shell.Install)+len(shell.BeforeSetup)+len(shell.Setup) > 0 {
		return fmt.Errorf("an image for the non-linux platform %q cannot have shell instructions: commands cannot run on this platform, build the files in an image for a linux platform and import them", targetPlatform)
	}

	return nil
}

func validateStageDependenciesHaveInstructions(imageBaseConfig *config.StapelImageBase, gitMappings []*stage.GitMapping) error {
	for _, gitMapping := range gitMappings {
		for stageName, depsPaths := range gitMapping.StagesDependencies {
			if len(depsPaths) == 0 {
				continue
			}

			if hasStageInstructions(imageBaseConfig, stageName) {
				continue
			}

			return fmt.Errorf(
				"git.stageDependencies.%s is defined, but no %s instructions are provided for image %q: "+
					"either add %s instructions or remove the stageDependencies.%s directive",
				stageName, stageName, imageBaseConfig.Name, stageName, stageName,
			)
		}
	}

	return nil
}

func hasStageInstructions(imageBaseConfig *config.StapelImageBase, stageName stage.StageName) bool {
	if imageBaseConfig.Shell != nil {
		switch stageName {
		case stage.Install:
			return len(imageBaseConfig.Shell.Install) > 0
		case stage.BeforeSetup:
			return len(imageBaseConfig.Shell.BeforeSetup) > 0
		case stage.Setup:
			return len(imageBaseConfig.Shell.Setup) > 0
		}
	}

	return false
}

func prepareRemoteGitRepo(ctx context.Context, remoteGitMappingConfig *config.GitRemote, conveyor Conveyor) (*git_repo.Remote, error) {
	remoteGitRepo := conveyor.GetRemoteGitRepo(remoteGitMappingConfig.RepoCacheKey)
	if remoteGitRepo != nil {
		return remoteGitRepo, nil
	}

	remoteGitRepo, err := git_repo.OpenRemoteRepo(remoteGitMappingConfig.Name, remoteGitMappingConfig.Url, remoteGitMappingConfig.BasicAuth)
	if err != nil {
		return nil, fmt.Errorf("open remote git repo %s: %w", remoteGitMappingConfig.Name, err)
	}
	remoteGitRepo.Branch = remoteGitMappingConfig.Branch
	remoteGitRepo.Tag = remoteGitMappingConfig.Tag
	remoteGitRepo.Commit = remoteGitMappingConfig.Commit

	if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Refreshing %s repository", remoteGitMappingConfig.Name)).
		DoError(func() error {
			return remoteGitRepo.CloneAndFetch(ctx)
		}); err != nil {
		return nil, fmt.Errorf("refresh remote git repo %s: %w", remoteGitMappingConfig.Name, err)
	}

	conveyor.SetRemoteGitRepo(remoteGitMappingConfig.RepoCacheKey, remoteGitRepo)
	return remoteGitRepo, nil
}

func generateGitMappings(ctx context.Context, metaConfig *config.Meta, imageBaseConfig *config.StapelImageBase, opts CommonImageOptions) ([]*stage.GitMapping, error) {
	var gitMappings []*stage.GitMapping

	if len(imageBaseConfig.Git.Local) != 0 {
		prepare := opts.prepareLocalGitRepo
		if prepare == nil {
			prepare = func() error {
				return prepareLocalGitRepo(ctx, metaConfig, opts.GiterminismManager.LocalGitRepo())
			}
		}
		if err := prepare(); err != nil {
			return nil, err
		}

		for _, localGitMappingConfig := range imageBaseConfig.Git.Local {
			gitMapping, err := gitLocalPathInit(ctx, localGitMappingConfig, imageBaseConfig.Name, opts.Conveyor, opts.GiterminismManager, opts.ContainerWerfDir, opts.TmpDir)
			if err != nil {
				return nil, err
			}
			gitMappings = append(gitMappings, gitMapping)
		}
	}

	for _, remoteGitMappingConfig := range imageBaseConfig.Git.Remote {
		remoteGitRepo, err := prepareRemoteGitRepo(ctx, remoteGitMappingConfig, opts.Conveyor)
		if err != nil {
			return nil, err
		}

		gitMapping, err := gitRemoteArtifactInit(ctx, remoteGitMappingConfig, remoteGitRepo, imageBaseConfig.Name, opts.Conveyor, opts.ContainerWerfDir, opts.TmpDir)
		if err != nil {
			return nil, err
		}
		gitMappings = append(gitMappings, gitMapping)
	}

	return filterAndLogGitMappings(ctx, gitMappings, opts)
}

func prepareLocalGitRepo(ctx context.Context, metaConfig *config.Meta, localGitRepo git_repo.GitRepo) error {
	if metaConfig.GitWorktree.GetForceShallowClone() {
		return nil
	}
	isShallowClone, err := localGitRepo.IsShallowClone(ctx)
	if err != nil {
		return fmt.Errorf("check shallow clone failed: %w", err)
	}
	if !isShallowClone {
		return nil
	}
	if !metaConfig.GitWorktree.GetAllowUnshallow() {
		logboek.Context(ctx).Warn().LogLn("The usage of shallow git clone may break reproducibility and slow down incremental rebuilds.")
		logboek.Context(ctx).Warn().LogLn("It is recommended to enable automatic unshallow of the git worktree with gitWorktree.allowUnshallow=true werf.yaml directive")
		logboek.Context(ctx).Warn().LogLn("If you still want to use shallow clone, then add gitWorktree.forceShallowClone=true werf.yaml directive.")
		return fmt.Errorf("shallow git clone is not allowed")
	}
	if err := localGitRepo.Unshallow(ctx); err != nil {
		return fmt.Errorf("unable to fetch local git repo: %w", err)
	}
	return nil
}

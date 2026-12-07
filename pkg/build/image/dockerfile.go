package image

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
	"github.com/moby/patternmatcher/ignorefile"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/build/secrets"
	"github.com/werf/werf/v3/pkg/build/stage"
	stage_instruction "github.com/werf/werf/v3/pkg/build/stage/instruction"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/dockerfile"
	"github.com/werf/werf/v3/pkg/dockerfile/frontend"
	"github.com/werf/werf/v3/pkg/giterminism_manager"
	"github.com/werf/werf/v3/pkg/path_matcher"
	"github.com/werf/werf/v3/pkg/util/option"
)

func MapDockerfileConfigToImages(ctx context.Context, metaConfig *config.Meta, dockerfileImageConfig *config.ImageFromDockerfile, targetPlatform string, useCustomTag bool, opts CommonImageOptions) ([]*Image, error) {
	if dockerfileImageConfig.Staged {
		relDockerfilePath := filepath.Join(dockerfileImageConfig.Context, dockerfileImageConfig.Dockerfile)
		dockerfileData, err := opts.GiterminismManager.FileManager.ReadDockerfile(ctx, relDockerfilePath)
		if err != nil {
			return nil, fmt.Errorf("unable to read dockerfile %s: %w", relDockerfilePath, err)
		}

		return mapStagedDockerfileDataToImages(ctx, dockerfileData, relDockerfilePath, metaConfig, dockerfileImageConfig, targetPlatform, useCustomTag, opts)
	}

	img, err := mapLegacyDockerfileToImage(ctx, metaConfig, dockerfileImageConfig, targetPlatform, useCustomTag, opts)
	if err != nil {
		return nil, err
	}

	return []*Image{img}, nil
}

func mapStagedDockerfileDataToImages(ctx context.Context, dockerfileData []byte, relDockerfilePath string, metaConfig *config.Meta, dockerfileImageConfig *config.ImageFromDockerfile, targetPlatform string, useCustomTag bool, opts CommonImageOptions) ([]*Image, error) {
	dependencyArgsKeys := stage.GetDependenciesArgsKeys(dockerfileImageConfig.Dependencies)
	requiresResolvedDependencyInputs, err := dockerfileDependencyArgsReachContent(dockerfileData, dependencyArgsKeys)
	if err != nil {
		return nil, fmt.Errorf("inspect Dockerfile dependency args: %w", err)
	}

	d, err := frontend.ParseDockerfileWithBuildkit(util.Sha256Hash(filepath.Clean(relDockerfilePath)), dockerfileData, dockerfileImageConfig.Name, dockerfile.DockerfileOptions{
		Target:               dockerfileImageConfig.Target,
		TargetPlatform:       targetPlatform,
		BuildArgs:            util.MapStringInterfaceToMapStringString(dockerfileImageConfig.Args),
		AddHost:              dockerfileImageConfig.AddHost,
		Network:              dockerfileImageConfig.Network,
		SSH:                  dockerfileImageConfig.SSH,
		DependenciesArgsKeys: dependencyArgsKeys,
	})
	if err != nil {
		return nil, fmt.Errorf("unable to parse dockerfile %s: %w", relDockerfilePath, err)
	}

	return mapDockerfileToImages(ctx, d, metaConfig, dockerfileImageConfig, targetPlatform, useCustomTag, requiresResolvedDependencyInputs, opts)
}

// mapDockerfileToImages maps every Dockerfile stage reachable from the target
// stage (via FROM and COPY/RUN --from=<stage> references) to its own *Image,
// recording each image's stage-reference predecessors as build dependencies
// so the build scheduler can start each stage as soon as its own specific
// predecessors are ready, instead of waiting for unrelated stages.
func mapDockerfileToImages(ctx context.Context, cfg *dockerfile.Dockerfile, metaConfig *config.Meta, dockerfileImageConfig *config.ImageFromDockerfile, targetPlatform string, useCustomTag, requiresResolvedDependencyInputs bool, opts CommonImageOptions) ([]*Image, error) {
	var images []*Image
	visited := map[string]bool{}

	targetStage, err := cfg.GetTargetStage()
	if err != nil {
		return nil, fmt.Errorf("unable to get target dockerfile stage: %w", err)
	}

	queue := []struct {
		WerfImageName string
		Stage         *dockerfile.DockerfileStage
		IsTargetStage bool
	}{
		{WerfImageName: dockerfileImageConfig.Name, Stage: targetStage, IsTargetStage: true},
	}

	appendQueue := func(werfImageName string, stage *dockerfile.DockerfileStage) {
		queue = append(queue, struct {
			WerfImageName string
			Stage         *dockerfile.DockerfileStage
			IsTargetStage bool
		}{WerfImageName: werfImageName, Stage: stage})
	}

	buildSecrets := make([]string, 0, len(dockerfileImageConfig.Secrets))
	for _, s := range dockerfileImageConfig.Secrets {
		secret, err := secrets.GetSecretStringArg(s)
		if err != nil {
			return nil, fmt.Errorf("unable to get build secrets: %w", err)
		}
		buildSecrets = append(buildSecrets, secret)
	}

	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]

		if visited[item.WerfImageName] {
			continue
		}
		visited[item.WerfImageName] = true

		stg := item.Stage

		var img *Image
		var err error
		if baseStg := cfg.FindStage(stg.BaseName); baseStg != nil {
			img, err = NewImage(ctx, targetPlatform, item.WerfImageName, FromImage, ImageOptions{
				IsFinal:                          dockerfileImageConfig.IsFinal() && item.IsTargetStage,
				IsDockerfileImage:                true,
				UseCustomTag:                     useCustomTag,
				DockerfileImageConfig:            dockerfileImageConfig,
				RequiresResolvedDependencyInputs: requiresResolvedDependencyInputs,
				CommonImageOptions:               opts,
				BaseImageName:                    baseStg.GetWerfImageName(),
				DockerfileExpanderFactory:        stg.ExpanderFactory,
			})
			if err != nil {
				return nil, fmt.Errorf("unable to map stage %s to werf image %q: %w", stg.LogName(), dockerfileImageConfig.Name, err)
			}

			img.AddDependencyName(baseStg.GetWerfImageName())
			appendQueue(baseStg.GetWerfImageName(), baseStg)
		} else {
			img, err = NewImage(ctx, targetPlatform, item.WerfImageName, ImageFromRegistryAsBaseImage, ImageOptions{
				IsDockerfileImage:                true,
				IsFinal:                          dockerfileImageConfig.IsFinal() && item.IsTargetStage,
				UseCustomTag:                     useCustomTag,
				DockerfileImageConfig:            dockerfileImageConfig,
				RequiresResolvedDependencyInputs: requiresResolvedDependencyInputs,
				CommonImageOptions:               opts,
				BaseImageReference:               stg.BaseName,
				DockerfileExpanderFactory:        stg.ExpanderFactory,
			})
			if err != nil {
				return nil, fmt.Errorf("unable to map stage %s to werf image %q: %w", stg.LogName(), dockerfileImageConfig.Name, err)
			}
		}

		commonBaseStageOptions := &stage.BaseStageOptions{
			TargetPlatform:   img.TargetPlatform,
			ImageName:        img.Name,
			ImageTmpDir:      img.TmpDir,
			ContainerWerfDir: img.ContainerWerfDir,
			ProjectName:      opts.ProjectName,
			Network:          dockerfileImageConfig.Network,
		}

		baseStageOptions := *commonBaseStageOptions
		baseStageOptions.LogName = "FROM1"

		imageCacheVersion := option.ValueOrDefault(dockerfileImageConfig.CacheVersion(), metaConfig.Build.CacheVersion)
		fromStage := stage_instruction.NewFrom(img.GetBaseImageReference(), img.GetBaseImageRepoDigest(), imageCacheVersion, dockerfileImageConfig.Dependencies, stg.ExpanderFactory, &baseStageOptions)

		img.stages = append(img.stages, fromStage)
		instrNum := 1

		var entrypointResetCMD bool
	loop:
		for _, instr := range stg.Instructions {
			switch any(instr).(type) {
			case *dockerfile.DockerfileStageInstruction[*instructions.CmdCommand]:
				entrypointResetCMD = false
				break loop
			case *dockerfile.DockerfileStageInstruction[*instructions.EntrypointCommand]:
				entrypointResetCMD = true
			}
		}

		for _, instr := range stg.Instructions {
			stageLogName := fmt.Sprintf("%s%d", strings.ToUpper(instr.GetInstructionData().Name()), instrNum+1)
			isFirstStage := (len(img.stages) == 0)
			baseStageOptions := *commonBaseStageOptions
			baseStageOptions.LogName = stageLogName

			var stg stage.Interface
			switch typedInstr := any(instr).(type) {
			case *dockerfile.DockerfileStageInstruction[*instructions.ArgCommand]:
				continue
			case *dockerfile.DockerfileStageInstruction[*instructions.AddCommand]:
				stg = stage_instruction.NewAdd(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.CmdCommand]:
				stg = stage_instruction.NewCmd(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.CopyCommand]:
				stg = stage_instruction.NewCopy(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.EntrypointCommand]:
				stg = stage_instruction.NewEntrypoint(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, entrypointResetCMD, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.EnvCommand]:
				stg = stage_instruction.NewEnv(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.ExposeCommand]:
				stg = stage_instruction.NewExpose(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.HealthCheckCommand]:
				stg = stage_instruction.NewHealthcheck(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.LabelCommand]:
				stg = stage_instruction.NewLabel(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.MaintainerCommand]:
				stg = stage_instruction.NewMaintainer(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.OnbuildCommand]:
				stg = stage_instruction.NewOnBuild(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.RunCommand]:
				stg = stage_instruction.NewRun(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions, buildSecrets, dockerfileImageConfig.SSH)
			case *dockerfile.DockerfileStageInstruction[*instructions.ShellCommand]:
				stg = stage_instruction.NewShell(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.StopSignalCommand]:
				stg = stage_instruction.NewStopSignal(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.UserCommand]:
				stg = stage_instruction.NewUser(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.VolumeCommand]:
				stg = stage_instruction.NewVolume(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			case *dockerfile.DockerfileStageInstruction[*instructions.WorkdirCommand]:
				stg = stage_instruction.NewWorkdir(typedInstr, dockerfileImageConfig.Dependencies, !isFirstStage, &baseStageOptions)
			default:
				panic(fmt.Sprintf("unsupported instruction type %#v", instr))
			}

			img.stages = append(img.stages, stg)

			for _, dep := range instr.GetDependenciesByStageRef() {
				img.AddDependencyName(dep.GetWerfImageName())
				appendQueue(dep.GetWerfImageName(), dep)
			}

			instrNum++
		}

		if item.IsTargetStage && dockerfileImageConfig.ImageSpec != nil {
			img.stages = append(img.stages, stage.GenerateImageSpecStage(dockerfileImageConfig.ImageSpec, commonBaseStageOptions))
			img.manifestAnnotations = dockerfileImageConfig.ImageSpec.ManifestAnnotations
		}

		if len(img.stages) > 0 {
			img.stages[len(img.stages)-1].SetContentAnchor(true)
		}

		images = append(images, img)
	}

	return images, nil
}

func mapLegacyDockerfileToImage(ctx context.Context, metaConfig *config.Meta, dockerfileImageConfig *config.ImageFromDockerfile, targetPlatform string, useCustomTag bool, opts CommonImageOptions) (*Image, error) {
	img, err := NewImage(ctx, targetPlatform, dockerfileImageConfig.Name, NoBaseImage, ImageOptions{
		CommonImageOptions:    opts,
		IsFinal:               dockerfileImageConfig.IsFinal(),
		IsDockerfileImage:     true,
		UseCustomTag:          useCustomTag,
		DockerfileImageConfig: dockerfileImageConfig,
	})
	if err != nil {
		return nil, fmt.Errorf("unable to create image %q: %w", dockerfileImageConfig.Name, err)
	}

	for _, contextAddFile := range dockerfileImageConfig.ContextAddFiles {
		relContextAddFile := filepath.Join(dockerfileImageConfig.Context, contextAddFile)
		absContextAddFile := filepath.Join(opts.ProjectDir, relContextAddFile)
		exist, err := util.FileExists(absContextAddFile)
		if err != nil {
			return nil, fmt.Errorf("unable to check existence of file %s: %w", absContextAddFile, err)
		}

		if !exist {
			return nil, fmt.Errorf("contextAddFile %q was not found (the path must be relative to the context %q)", contextAddFile, dockerfileImageConfig.Context)
		}
	}

	dockerIgnorePathMatcher, err := createDockerIgnorePathMatcher(ctx, *opts.GiterminismManager, dockerfileImageConfig.Context, dockerfileImageConfig.Dockerfile)
	if err != nil {
		return nil, fmt.Errorf("unable to create dockerignore path matcher: %w", err)
	}

	relDockerfilePath := filepath.Join(dockerfileImageConfig.Context, dockerfileImageConfig.Dockerfile)
	dockerfileData, err := opts.GiterminismManager.FileManager.ReadDockerfile(ctx, relDockerfilePath)
	if err != nil {
		return nil, fmt.Errorf("unable to read dockerfile %s: %w", relDockerfilePath, err)
	}

	p, err := parser.Parse(bytes.NewReader(dockerfileData))
	if err != nil {
		return nil, fmt.Errorf("unable to parse dockerfile %s: %w", relDockerfilePath, err)
	}

	dockerStages, dockerMetaArgs, err := instructions.Parse(p.AST, nil)
	if err != nil {
		return nil, fmt.Errorf("unable to parse dockerfile %s: %w", relDockerfilePath, err)
	}

	frontend.ResolveDockerStagesFromValue(dockerStages)

	requiresResolvedDependencyInputs, err := dependencyArgsReachContent(dockerStages, stage.GetDependenciesArgsKeys(dockerfileImageConfig.Dependencies), p.EscapeToken, false)
	if err != nil {
		return nil, fmt.Errorf("inspect Dockerfile dependency args: %w", err)
	}
	img.RequiresResolvedDependencyInputs = requiresResolvedDependencyInputs

	dockerTargetIndex, err := frontend.GetDockerTargetStageIndex(dockerStages, dockerfileImageConfig.Target)
	if err != nil {
		return nil, err
	}

	ds := stage.NewDockerStages(
		dockerStages,
		util.MapStringInterfaceToMapStringString(dockerfileImageConfig.Args),
		dockerMetaArgs,
		dockerTargetIndex,
	)

	baseStageOptions := &stage.BaseStageOptions{
		TargetPlatform: targetPlatform,
		ImageName:      dockerfileImageConfig.Name,
		ProjectName:    opts.ProjectName,
		Network:        dockerfileImageConfig.Network,
	}

	buildSecrets := make([]string, 0, len(dockerfileImageConfig.Secrets))
	for _, s := range dockerfileImageConfig.Secrets {
		secret, err := secrets.GetSecretStringArg(s)
		if err != nil {
			return nil, fmt.Errorf("unable to get build secrets: %w", err)
		}
		buildSecrets = append(buildSecrets, secret)
	}

	imageCacheVersion := option.ValueOrDefault(dockerfileImageConfig.CacheVersion(), metaConfig.Build.CacheVersion)

	dockerfileStage := stage.GenerateFullDockerfileStage(stage.NewDockerRunArgs(
		dockerfileData,
		dockerfileImageConfig.Dockerfile,
		dockerfileImageConfig.Target,
		dockerfileImageConfig.Context,
		dockerfileImageConfig.ContextAddFiles,
		dockerfileImageConfig.Args,
		dockerfileImageConfig.AddHost,
		dockerfileImageConfig.SSH,
		buildSecrets,
	), ds, stage.NewContextChecksum(dockerIgnorePathMatcher), baseStageOptions, dockerfileImageConfig.Dependencies, imageCacheVersion)

	img.stages = append(img.stages, dockerfileStage)

	if dockerfileImageConfig.ImageSpec != nil {
		img.stages = append(img.stages, stage.GenerateImageSpecStage(dockerfileImageConfig.ImageSpec, baseStageOptions))
		img.manifestAnnotations = dockerfileImageConfig.ImageSpec.ManifestAnnotations
	}

	if len(img.stages) > 0 {
		img.stages[len(img.stages)-1].SetContentAnchor(true)
	}

	return img, nil
}

func dockerfileDependencyArgsReachContent(data []byte, dependencyArgKeys []string) (bool, error) {
	parsed, err := parser.Parse(bytes.NewReader(data))
	if err != nil {
		return false, fmt.Errorf("parse Dockerfile: %w", err)
	}

	stages, _, err := instructions.Parse(parsed.AST, nil)
	if err != nil {
		return false, fmt.Errorf("parse Dockerfile instructions: %w", err)
	}

	return dependencyArgsReachContent(stages, dependencyArgKeys, parsed.EscapeToken, true)
}

func dependencyArgsReachContent(stages []instructions.Stage, dependencyArgKeys []string, escapeToken rune, dependencyArgsReachRun bool) (bool, error) {
	if len(dependencyArgKeys) == 0 {
		return false, nil
	}

	dependencyArgs := make(map[string]struct{}, len(dependencyArgKeys))
	dependencyEnv := make([]string, 0, len(dependencyArgKeys))
	for _, key := range dependencyArgKeys {
		dependencyArgs[key] = struct{}{}
		dependencyEnv = append(dependencyEnv, key+"=dependency")
	}

	lex := shell.NewLex(escapeToken)
	heredocLex := shell.NewLex('\\')
	heredocLex.SkipProcessQuotes = true
	for _, dockerStage := range stages {
		for _, command := range dockerStage.Commands {
			if _, ok := command.(*instructions.RunCommand); ok && dependencyArgsReachRun {
				return true, nil
			}
			if argCommand, ok := command.(*instructions.ArgCommand); ok {
				for _, arg := range argCommand.Args {
					if _, ok := dependencyArgs[arg.Key]; ok {
						return true, nil
					}
				}
			}

			var sourceContents []instructions.SourceContent
			switch typedCommand := command.(type) {
			case *instructions.CopyCommand:
				sourceContents = typedCommand.SourceContents
			case *instructions.AddCommand:
				sourceContents = typedCommand.SourceContents
			}
			for _, content := range sourceContents {
				if !content.Expand {
					continue
				}
				result, err := heredocLex.ProcessWordWithMatches(content.Data, shell.EnvsFromSlice(dependencyEnv))
				if err != nil || len(result.Matched) > 0 {
					return true, nil
				}
			}

			stringer, ok := command.(interface{ String() string })
			if !ok {
				continue
			}
			commandString := stringer.String()
			result, err := lex.ProcessWordWithMatches(commandString, shell.EnvsFromSlice(dependencyEnv))
			if err != nil {
				return true, nil
			}
			if len(result.Matched) > 0 {
				return true, nil
			}
		}
	}

	return false, nil
}

func createDockerIgnorePathMatcher(ctx context.Context, giterminismMgr giterminism_manager.Manager, contextGitSubDir, dockerfileRelToContextPath string) (path_matcher.PathMatcher, error) {
	var dockerIgnorePatterns []string
	var dockerIgnorePath string
	for _, dockerIgnoreRelToContextPath := range []string{
		dockerfileRelToContextPath + ".dockerignore",
		dockerfileRelToContextPath + ".containerignore",
		".dockerignore",
		".containerignore",
	} {
		relDockerIgnorePath := filepath.Join(contextGitSubDir, dockerIgnoreRelToContextPath)
		if exist, err := giterminismMgr.FileManager.IsDockerignoreExistAnywhere(ctx, relDockerIgnorePath); err != nil {
			return nil, err
		} else if !exist {
			continue
		}

		dockerIgnore, err := giterminismMgr.FileManager.ReadDockerignore(ctx, relDockerIgnorePath)
		if err != nil {
			return nil, err
		}

		r := bytes.NewReader(dockerIgnore)
		dockerIgnorePatterns, err = ignorefile.ReadAll(r)
		if err != nil {
			return nil, fmt.Errorf("unable to read %q file: %w", dockerIgnoreRelToContextPath, err)
		}

		dockerIgnorePath = relDockerIgnorePath
		break
	}

	contextRelToGitPath := filepath.Join(giterminismMgr.RelativeToGitProjectDir(), contextGitSubDir)

	ignoreMatcher, err := path_matcher.NewDockerfileIgnorePathMatcher(ctx, dockerIgnorePatterns)
	if err != nil {
		return nil, fmt.Errorf("read ignore file %q: %w", dockerIgnorePath, err)
	}
	var matchers []path_matcher.PathMatcher
	if dockerIgnorePatterns != nil {
		matchers = append(matchers, ignoreMatcher)
	}
	dockerIgnorePathMatcher := path_matcher.NewPathMatcher(path_matcher.PathMatcherOptions{
		BasePath: contextRelToGitPath,
		Matchers: matchers,
	})

	dockerfileRelToGitPath := filepath.Join(contextRelToGitPath, dockerfileRelToContextPath)
	if filepath.IsLocal(dockerfileRelToContextPath) && !dockerIgnorePathMatcher.IsPathMatched(dockerfileRelToGitPath) {
		logboek.Context(ctx).Warn().LogLn("WARNING: There is no way to ignore the Dockerfile due to docker limitation when building an image for a compressed context that reads from STDIN.")
		logboek.Context(ctx).Warn().LogF("WARNING: To hide this message, remove the Dockerfile ignore rule or add an exception rule.\n")

		exceptionRule := "!" + dockerfileRelToContextPath
		dockerIgnorePatterns = append(dockerIgnorePatterns, exceptionRule)
		ignoreMatcher, err = path_matcher.NewDockerfileIgnorePathMatcher(ctx, dockerIgnorePatterns)
		if err != nil {
			return nil, fmt.Errorf("include Dockerfile %q in build context: %w", dockerfileRelToContextPath, err)
		}
		dockerIgnorePathMatcher = path_matcher.NewPathMatcher(path_matcher.PathMatcherOptions{
			BasePath: contextRelToGitPath,
			Matchers: []path_matcher.PathMatcher{ignoreMatcher},
		})
	}

	return dockerIgnorePathMatcher, nil
}

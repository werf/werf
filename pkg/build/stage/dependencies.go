package stage

import (
	"context"
	"fmt"
	"strings"

	"github.com/containerd/containerd/platforms"
	"github.com/samber/lo"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/image"
)

type getImportsOptions struct {
	Before StageName
	After  StageName
}

func getImports(imageBaseConfig *config.StapelImageBase, options *getImportsOptions) []*config.Import {
	var imports []*config.Import
	for _, elm := range imageBaseConfig.Import {
		if options.Before != "" && elm.Before != "" && elm.Before == string(options.Before) {
			imports = append(imports, elm)
		} else if options.After != "" && elm.After != "" && elm.After == string(options.After) {
			imports = append(imports, elm)
		}
	}

	return imports
}

func getDependencies(imageBaseConfig *config.StapelImageBase, options *getImportsOptions) []*config.Dependency {
	var dependencies []*config.Dependency

	for _, dep := range imageBaseConfig.Dependencies {
		switch {
		case dep.Before != "" && string(options.Before) == dep.Before:
			dependencies = append(dependencies, dep)
		case dep.After != "" && string(options.After) == dep.After:
			dependencies = append(dependencies, dep)
		}
	}

	return dependencies
}

func newDependenciesStage(imports []*config.Import, dependencies []*config.Dependency, name StageName, baseStageOptions *BaseStageOptions) *DependenciesStage {
	s := &DependenciesStage{}
	s.imports = resolveImportsTargetPlatformVars(imports, baseStageOptions.TargetPlatform)
	s.dependencies = dependencies
	s.BaseStage = NewBaseStage(name, baseStageOptions)
	return s
}

type DependenciesStage struct {
	*BaseStage

	imports      []*config.Import
	dependencies []*config.Dependency
}

func (s *DependenciesStage) GetDependencies(ctx context.Context, c Conveyor, _ container_backend.ContainerBackend, _, _ *StageImage, _ container_backend.BuildContextArchiver) (string, error) {
	return s.dependenciesDigest(func(importElm *config.Import) string {
		return getSourceImageID(c, importSourcePlatform(importElm, s.targetPlatform), importElm)
	}, func(dep *config.Dependency) string {
		return c.GetImageContentTagStageID(s.targetPlatform, dep.From)
	}), nil
}

// GetContentDependencies identifies source and dependency images by their config
// names instead of their built stage IDs: the content of those images is folded
// into the anchor digest as a dependency input, and a stage ID changes on every
// rebuild of the referenced image.
func (s *DependenciesStage) GetContentDependencies(_ context.Context, _ Conveyor, _ container_backend.BuildContextArchiver) (string, error) {
	return s.dependenciesDigest(func(importElm *config.Import) string {
		if importElm.ExternalImage {
			return externalSourceImageID(importElm)
		}
		return getSourceImageName(importElm)
	}, func(dep *config.Dependency) string {
		return dep.From
	}), nil
}

func (s *DependenciesStage) dependenciesDigest(importSourceID func(importElm *config.Import) string, dependencyID func(dep *config.Dependency) string) string {
	var args []string

	for _, elm := range s.imports {
		args = append(args, importSourceID(elm))
		args = append(args, elm.Add)
		args = append(args, elm.To)
		args = append(args, elm.Group, elm.Owner)
		args = append(args, strings.Join(elm.IncludePaths, "///"))
		args = append(args, strings.Join(elm.ExcludePaths, "///"))
		if elm.Platform != "" {
			args = append(args, "Platform", elm.Platform)
		}
	}

	for _, dep := range s.dependencies {
		args = append(args, "Dependency", dependencyID(dep))
		for _, imp := range dep.Imports {
			args = append(args, "DependencyImport", getDependencyImportID(imp))
		}
	}

	return util.Sha256Hash(args...)
}

func (s *DependenciesStage) prepareImageWithLegacyStapelBuilder(ctx context.Context, c Conveyor, cr container_backend.ContainerBackend, _, stageImage *StageImage) error {
	imageServiceCommitChangeOptions := stageImage.Builder.LegacyStapelStageBuilder().Container().ServiceCommitChangeOptions()

	if len(s.imports) != 0 {
		stageImage.Builder.LegacyStapelStageBuilder().Container().SetImportCommandsPreparer(ctx, func(ctx context.Context) ([]string, error) {
			var commands []string
			for _, elm := range s.imports {
				sourceImageName := getSourceImageName(elm)
				srv, err := c.GetImportServer(ctx, importSourcePlatform(elm, s.targetPlatform), sourceImageName, elm.ExternalImage)
				if err != nil {
					return nil, fmt.Errorf("get import server for image %q: %w", sourceImageName, err)
				}
				commands = append(commands, srv.GetCopyCommand(ctx, elm))
			}
			return commands, nil
		})
	}
	for _, elm := range s.imports {
		sourceStageIDLabelKey := image.WerfImportSourceStageIDLabelPrefix + getImportID(elm)
		sourceStageID := getSourceStageID(c, importSourcePlatform(elm, s.targetPlatform), elm)

		imageServiceCommitChangeOptions.AddLabel(map[string]string{
			sourceStageIDLabelKey: sourceStageID,
		})
	}

	for _, dep := range s.dependencies {
		depImageServiceOptions := stageImage.Builder.LegacyStapelStageBuilder().Container().ServiceCommitChangeOptions()

		depImageName := c.GetImageContentTagName(s.targetPlatform, dep.From)
		depImageDigest := c.GetImageContentTagDigest(s.targetPlatform, dep.From)
		depImageRepo, depImageTag := image.ParseRepositoryAndTag(depImageName)

		for _, img := range dep.Imports {
			switch img.Type {
			case config.ImageRepoImport:
				depImageServiceOptions.AddEnv(map[string]string{
					img.TargetEnv: depImageRepo,
				})
			case config.ImageTagImport:
				depImageServiceOptions.AddEnv(map[string]string{
					img.TargetEnv: depImageTag,
				})
			case config.ImageNameImport:
				depImageServiceOptions.AddEnv(map[string]string{
					img.TargetEnv: depImageName,
				})
			case config.ImageDigestImport:
				depImageServiceOptions.AddEnv(map[string]string{
					img.TargetEnv: depImageDigest,
				})
			}
		}

		imageServiceCommitChangeOptions.AddLabel(map[string]string{
			dependencyLabelKey(depImageName): depImageName,
		})
	}

	return nil
}

func (s *DependenciesStage) prepareImage(ctx context.Context, c Conveyor, cr container_backend.ContainerBackend, _, stageImage *StageImage) error {
	for _, elm := range s.imports {

		var sourceImageName string

		if elm.ExternalImage {
			sourceImageName = elm.From
		} else {
			sourceImageName = c.GetImageContentTagName(importSourcePlatform(elm, s.targetPlatform), getSourceImageName(elm))
		}

		sourceStageIDLabelKey := image.WerfImportSourceStageIDLabelPrefix + getImportID(elm)
		sourceStageID := getSourceStageID(c, importSourcePlatform(elm, s.targetPlatform), elm)

		stageImage.Builder.StapelStageBuilder().AddLabels(map[string]string{
			sourceStageIDLabelKey: sourceStageID,
		})
		stageImage.Builder.StapelStageBuilder().AddDependencyImport(sourceImageName, importSourcePlatform(elm, s.targetPlatform), elm.Add, elm.To, elm.IncludePaths, elm.ExcludePaths, elm.Owner, elm.Group)
	}

	for _, dep := range s.dependencies {
		depImageName := c.GetImageContentTagName(s.targetPlatform, dep.From)
		depImageDigest := c.GetImageContentTagDigest(s.targetPlatform, dep.From)
		depImageRepo, depImageTag := image.ParseRepositoryAndTag(depImageName)

		for _, img := range dep.Imports {
			switch img.Type {
			case config.ImageRepoImport:
				stageImage.Builder.StapelStageBuilder().AddEnvs(map[string]string{
					img.TargetEnv: depImageRepo,
				})
			case config.ImageTagImport:
				stageImage.Builder.StapelStageBuilder().AddEnvs(map[string]string{
					img.TargetEnv: depImageTag,
				})
			case config.ImageNameImport:
				stageImage.Builder.StapelStageBuilder().AddEnvs(map[string]string{
					img.TargetEnv: depImageName,
				})
			case config.ImageDigestImport:
				stageImage.Builder.StapelStageBuilder().AddEnvs(map[string]string{
					img.TargetEnv: depImageDigest,
				})
			}
		}
		stageImage.Builder.StapelStageBuilder().AddLabels(map[string]string{
			dependencyLabelKey(depImageName): depImageName,
		})
	}

	return nil
}

func (s *DependenciesStage) PrepareImage(ctx context.Context, c Conveyor, cb container_backend.ContainerBackend, prevBuiltImage, stageImage *StageImage, buildContextArchive container_backend.BuildContextArchiver) error {
	s.addProjectRepoCommitLabel(ctx, c, cb, stageImage)

	if c.UseLegacyStapelBuilder(cb) {
		return s.prepareImageWithLegacyStapelBuilder(ctx, c, cb, prevBuiltImage, stageImage)
	} else {
		return s.prepareImage(ctx, c, cb, prevBuiltImage, stageImage)
	}
}

func getDependencyImportID(dependencyImport *config.DependencyImport) string {
	return util.Sha256Hash(
		"Type", string(dependencyImport.Type),
		"TargetEnv", dependencyImport.TargetEnv,
	)
}

func getImportID(importElm *config.Import) string {
	args := []string{
		"ImageName", importElm.From,
		"After", importElm.After,
		"Before", importElm.Before,
		"Add", importElm.Add,
		"To", importElm.To,
		"Group", importElm.Group,
		"Owner", importElm.Owner,
		"IncludePaths", strings.Join(importElm.IncludePaths, "///"),
		"ExcludePaths", strings.Join(importElm.ExcludePaths, "///"),
	}
	if importElm.Platform != "" {
		args = append(args, "Platform", importElm.Platform)
	}
	return util.Sha256Hash(args...)
}

func importSourcePlatform(importElm *config.Import, targetPlatform string) string {
	if importElm.Platform != "" {
		return importElm.Platform
	}
	return targetPlatform
}

// resolveImportsTargetPlatformVars substitutes ${TARGETOS}, ${TARGETARCH}, ${TARGETVARIANT} and
// ${TARGETPLATFORM} of the importing image in the add and to paths, so that one import selects a
// per-platform file from a source image built for another platform.
func resolveImportsTargetPlatformVars(imports []*config.Import, targetPlatform string) []*config.Import {
	if !lo.SomeBy(imports, func(elm *config.Import) bool {
		return strings.Contains(elm.Add, "${") || strings.Contains(elm.To, "${")
	}) {
		return imports
	}

	spec, err := platforms.Parse(targetPlatform)
	if err != nil {
		panic(fmt.Sprintf("assertion: target platform %q must be valid: %s", targetPlatform, err))
	}

	replacer := strings.NewReplacer(
		"${TARGETOS}", spec.OS,
		"${TARGETARCH}", spec.Architecture,
		"${TARGETVARIANT}", spec.Variant,
		"${TARGETPLATFORM}", targetPlatform,
	)

	return lo.Map(imports, func(elm *config.Import, _ int) *config.Import {
		add, to := replacer.Replace(elm.Add), replacer.Replace(elm.To)
		if add == elm.Add && to == elm.To {
			return elm
		}

		exportBase := *elm.ExportBase
		exportBase.Add, exportBase.To = add, to
		export := *elm.Export
		export.ExportBase = &exportBase
		resolved := *elm
		resolved.Export = &export
		return &resolved
	})
}

func getSourceStageID(c Conveyor, targetPlatform string, importElm *config.Import) string {
	if importElm.ExternalImage {
		return externalSourceImageID(importElm)
	}

	return c.GetImageContentTagStageID(targetPlatform, getSourceImageName(importElm))
}

func getSourceImageID(c Conveyor, targetPlatform string, importElm *config.Import) string {
	if importElm.ExternalImage {
		return externalSourceImageID(importElm)
	}

	return c.GetImageContentTagStageID(targetPlatform, getSourceImageName(importElm))
}

func externalSourceImageID(importElm *config.Import) string {
	return fmt.Sprintf("%s:%s", image.WerfImportSourceExternalImagePrefix, importElm.From)
}

func getSourceImageName(importElm *config.Import) string {
	return importElm.From
}

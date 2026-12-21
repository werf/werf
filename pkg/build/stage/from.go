package stage

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/container_backend"
	imagePkg "github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/stapel"
	"github.com/werf/werf/v3/pkg/storage"
)

func GenerateFromStage(imageBaseConfig *config.StapelImageBase, baseImageRepoId, imageCacheVersion string, baseStageOptions *BaseStageOptions) *FromStage {
	var baseImageRepoIdOrNone string
	if imageBaseConfig.FromLatest {
		baseImageRepoIdOrNone = baseImageRepoId
	}

	fromImageName := imageBaseConfig.From

	s := &FromStage{}
	s.fromCacheVersion = imageBaseConfig.FromCacheVersion
	s.fromImageName = fromImageName
	s.baseImageRepoIdOrNone = baseImageRepoIdOrNone
	s.BaseStage = NewBaseStage(From, baseStageOptions)
	s.imageCacheVersion = imageCacheVersion
	s.fromExternal = imageBaseConfig.FromExternal
	s.fromScratch = imageBaseConfig.From == "scratch"
	return s
}

type FromStage struct {
	*BaseStage

	baseImageRepoIdOrNone string
	fromCacheVersion      string
	fromImageName         string
	fromExternal          bool
	fromScratch           bool

	imageCacheVersion string
}

func (s *FromStage) HasPrevStage() bool {
	return false
}

func (s *FromStage) IsBuildable() bool {
	// Scratch has no base filesystem to build from here: the first stage image is created later
	// in MutateImage via storage.PostManifest + config mutation.
	if s.fromScratch {
		return false
	}

	return s.BaseStage.IsBuildable()
}

func (s *FromStage) IsMutable() bool {
	return s.fromScratch
}

func (s *FromStage) GetDependencies(_ context.Context, c Conveyor, _ container_backend.ContainerBackend, _, _ *StageImage, _ container_backend.BuildContextArchiver) (string, error) {
	var baseImageID string
	if s.fromImageName != "" && !s.fromExternal && !s.fromScratch {
		baseImageID = c.GetImageContentTagStageID(s.targetPlatform, s.fromImageName)
	}
	return s.dependencies(baseImageID), nil
}

// GetContentDependencies identifies the base image by its config name instead of
// its built stage ID: the base image's own content is folded into the anchor
// digest as a dependency input, and the stage ID changes on every rebuild.
func (s *FromStage) GetContentDependencies(_ context.Context, _ Conveyor, _ container_backend.BuildContextArchiver) (string, error) {
	var baseImageID string
	if s.fromImageName != "" && !s.fromExternal && !s.fromScratch {
		baseImageID = s.fromImageName
	}
	return s.dependencies(baseImageID), nil
}

func (s *FromStage) dependencies(baseImageID string) string {
	var args []string

	if s.imageCacheVersion != "" {
		args = append(args, s.imageCacheVersion)
	}

	if s.fromCacheVersion != "" {
		args = append(args, s.fromCacheVersion)
	}

	if s.baseImageRepoIdOrNone != "" {
		args = append(args, s.baseImageRepoIdOrNone)
	}

	for _, mount := range s.configMounts {
		args = append(args, filepath.ToSlash(filepath.Clean(mount.From)), path.Clean(mount.To), mount.Type)
	}

	if s.fromScratch {
		args = append(args, "scratch")
	} else if s.fromImageName != "" && !s.fromExternal {
		args = append(args, baseImageID)
	} else if s.fromExternal {
		// The reference is the base identity werf promises for an external image: a mutable tag
		// is followed only with fromLatest, which adds the resolved repo id above.
		args = append(args, s.fromImageName)
	}

	return util.Sha256Hash(args...)
}

func (s *FromStage) PrepareImage(ctx context.Context, c Conveyor, cb container_backend.ContainerBackend, prevBuiltImage, stageImage *StageImage, _ container_backend.BuildContextArchiver) error {
	s.addProjectRepoCommitLabel(ctx, c, cb, stageImage)

	// For scratch there is no builder execution, so labels added only to the builder would be lost.
	// Merge them into the build service labels used later by MutateImage.
	if s.fromScratch {
		headCommit := c.GiterminismManager().HeadCommit(ctx)
		if headCommit == "" {
			return nil
		}

		serviceLabels := stageImage.Image.GetBuildServiceLabels()
		if serviceLabels == nil {
			serviceLabels = map[string]string{}
		}
		serviceLabels[imagePkg.WerfProjectRepoCommitLabel] = headCommit
		stageImage.Image.SetBuildServiceLabels(serviceLabels)
		return nil
	}

	serviceMounts := s.getServiceMounts(prevBuiltImage)
	s.addServiceMountsLabels(serviceMounts, c, cb, stageImage)
	if !c.UseLegacyStapelBuilder(cb) {
		if err := s.addServiceMountsVolumes(serviceMounts, c, cb, stageImage, true); err != nil {
			return fmt.Errorf("error adding mounts volumes: %w", err)
		}
	}

	customMounts := s.getCustomMounts(prevBuiltImage)
	s.addCustomMountLabels(customMounts, c, cb, stageImage)
	if !c.UseLegacyStapelBuilder(cb) {
		if err := s.addCustomMountVolumes(customMounts, c, cb, stageImage, true); err != nil {
			return fmt.Errorf("error adding mounts volumes: %w", err)
		}
	}

	var mountpoints []string
	for _, mountCfg := range s.configMounts {
		mountpoints = append(mountpoints, mountCfg.To)
	}
	if len(mountpoints) > 0 {
		if c.UseLegacyStapelBuilder(cb) {
			mountpointsStr := strings.Join(mountpoints, " ")
			stageImage.Builder.LegacyStapelStageBuilder().Container().AddServiceRunCommands(fmt.Sprintf("%s -rf %s", stapel.RmBinPath(), mountpointsStr))
		}
	}

	return nil
}

// ScratchImageStageStorage extends ImageMutatorPusher with PostManifest for creating empty scratch stage images.
type ScratchImageStageStorage interface {
	ImageMutatorPusher
	PostManifest(ctx context.Context, ref string, opts container_backend.PostManifestOpts) error
}

func (s *FromStage) MutateImage(ctx context.Context, mutator ImageMutatorPusher, prevBuiltImage, stageImage *StageImage) error {
	if !s.fromScratch {
		return s.BaseStage.MutateImage(ctx, mutator, prevBuiltImage, stageImage)
	}

	scratchStorage, ok := mutator.(ScratchImageStageStorage)
	if !ok {
		return fmt.Errorf("scratch from stage storage does not support manifest creation")
	}

	serviceLabels := stageImage.Image.GetBuildServiceLabels()
	labelSpecs := make([]string, 0, len(serviceLabels))
	for key, value := range serviceLabels {
		labelSpecs = append(labelSpecs, fmt.Sprintf("%s=%s", key, value))
	}

	// Scratch starts from an empty image. First create the manifest with service labels, then mutate
	// the resulting image config so downstream stages see the same metadata as on regular stage images.
	if err := scratchStorage.PostManifest(ctx, stageImage.Image.Name(), container_backend.PostManifestOpts{
		CommonOpts:       container_backend.CommonOpts{TargetPlatform: s.targetPlatform},
		Labels:           labelSpecs,
		LayerCompression: stageImage.Image.GetLayerCompression(),
	}); err != nil {
		return fmt.Errorf("create scratch stage image: %w", err)
	}

	return scratchStorage.MutateAndPushImage(ctx, stageImage.Image.Name(), stageImage.Image.Name(), imagePkg.SpecConfig{Labels: serviceLabels}, stageImage.Image, storage.MutateAndPushImageOptions{})
}

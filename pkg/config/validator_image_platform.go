package config

import (
	"fmt"
	"runtime"
	"slices"

	"github.com/samber/lo"
)

type imagePlatformValidator struct{}

func newImagePlatformValidator() *imagePlatformValidator {
	return &imagePlatformValidator{}
}

// Validate that all dependencies/imports (image:platform) have required base images (image:platform)
func (v *imagePlatformValidator) Validate(rawStapelImages []*rawStapelImage, rawImagesFromDockerfile []*rawImageFromDockerfile) error {
	// Collect all combinations of image:platform from both sources
	allImagesPlatforms := make([]lo.Tuple2[string, string], 0, len(rawStapelImages)+len(rawImagesFromDockerfile))

	for _, img := range rawStapelImages {
		allImagesPlatforms = append(allImagesPlatforms, v.crossJoinImagesPlatforms(img.Images, img.Platform)...)
	}

	for _, img := range rawImagesFromDockerfile {
		allImagesPlatforms = append(allImagesPlatforms, v.crossJoinImagesPlatforms(img.Images, img.Platform)...)
	}

	for _, img := range rawStapelImages {
		for _, dep := range img.RawDependencies {
			_, rightDiff := lo.Difference(allImagesPlatforms, v.crossJoinImagesPlatforms([]string{dep.From}, img.Platform))

			if len(rightDiff) > 0 {
				return v.newDependencyError(img.Images[0], rightDiff[0].A, rightDiff[0].B)
			}
		}

		for _, dep := range img.RawImport {
			if v.isExternalImage(allImagesPlatforms, dep.From) {
				continue
			}

			requiredPlatforms := img.Platform
			if dep.Platform != "" {
				if !v.hasExplicitPlatforms(rawStapelImages, rawImagesFromDockerfile, dep.From) {
					continue
				}
				requiredPlatforms = []string{dep.Platform}
			}

			_, rightDiff := lo.Difference(allImagesPlatforms, v.crossJoinImagesPlatforms([]string{dep.From}, requiredPlatforms))

			if len(rightDiff) > 0 {
				return v.newImportError(img.Images[0], rightDiff[0].A, rightDiff[0].B)
			}
		}
	}

	for _, img := range rawImagesFromDockerfile {
		for _, dep := range img.RawDependencies {
			_, rightDiff := lo.Difference(allImagesPlatforms, v.crossJoinImagesPlatforms([]string{dep.From}, img.Platform))

			if len(rightDiff) > 0 {
				return v.newDependencyError(img.Images[0], rightDiff[0].A, rightDiff[0].B)
			}
		}
	}

	return nil
}

func (v *imagePlatformValidator) crossJoinImagesPlatforms(names, platforms []string) []lo.Tuple2[string, string] {
	if len(platforms) == 0 {
		platforms = []string{fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH)} // default platform
	}
	return lo.CrossJoin2(names, platforms)
}

// hasExplicitPlatforms reports whether the image declares its platforms in werf.yaml. Otherwise its
// platforms come from build.platform or --platform, which are not known here.
func (v *imagePlatformValidator) hasExplicitPlatforms(rawStapelImages []*rawStapelImage, rawImagesFromDockerfile []*rawImageFromDockerfile, imageName string) bool {
	for _, img := range rawStapelImages {
		if slices.Contains(img.Images, imageName) {
			return len(img.Platform) > 0
		}
	}
	for _, img := range rawImagesFromDockerfile {
		if slices.Contains(img.Images, imageName) {
			return len(img.Platform) > 0
		}
	}
	return false
}

func (v *imagePlatformValidator) isExternalImage(images []lo.Tuple2[string, string], imageName string) bool {
	return !lo.ContainsBy(images, func(img lo.Tuple2[string, string]) bool {
		return img.A == imageName
	})
}

func (v *imagePlatformValidator) newDependencyError(imageName, requiredImageName, requiredImagePlatform string) error {
	return fmt.Errorf("image=%q platform=%q requires dependency image=%q platform=%q which is not present in configuration", imageName, requiredImagePlatform, requiredImageName, requiredImagePlatform)
}

func (v *imagePlatformValidator) newImportError(imageName, requiredImageName, requiredImagePlatform string) error {
	return fmt.Errorf("image=%q platform=%q requires import image=%q platform=%q which is not present in configuration", imageName, requiredImagePlatform, requiredImageName, requiredImagePlatform)
}

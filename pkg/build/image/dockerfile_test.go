package image

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/dockerfile"
	"github.com/werf/werf/v3/pkg/dockerfile/frontend"
)

var _ = Describe("staged Dockerfile image mapping", func() {
	It("appends the imageSpec stage only to the target image, which keeps a single content anchor at its end", func() {
		data := []byte("FROM scratch AS base\nRUN env\nFROM base\n")
		dockerfileConfig := &config.ImageFromDockerfile{
			Name:      "app",
			Staged:    true,
			ImageSpec: &config.ImageSpec{Labels: map[string]string{"com.example.channel": "pilot"}},
		}

		images, err := mapStagedDockerfileDataToImages(context.Background(), data, "Dockerfile", &config.Meta{}, dockerfileConfig, "linux/amd64", false, CommonImageOptions{})
		Expect(err).To(Succeed())
		Expect(images).To(HaveLen(2))

		for _, img := range images {
			stages := img.GetStages()
			imageSpecStages := 0
			anchors := 0
			for _, s := range stages {
				if _, ok := s.(*stage.ImageSpecStage); ok {
					imageSpecStages++
				}
				if s.IsContentAnchor() {
					anchors++
				}
			}
			Expect(anchors).To(Equal(1), "image %q must have exactly one content anchor", img.Name)

			if img.Name != "app" {
				Expect(imageSpecStages).To(Equal(0), "image %q must not get the imageSpec stage", img.Name)
				continue
			}
			Expect(imageSpecStages).To(Equal(1))
			last := stages[len(stages)-1]
			Expect(last).To(BeAssignableToTypeOf(&stage.ImageSpecStage{}))
			Expect(last.IsContentAnchor()).To(BeTrue(), "the imageSpec stage must be the content anchor of the target image")
		}
	})
})

func TestMapDockerfileToImages_RecordsStageRefDependenciesAndDedupes(t *testing.T) {
	dockerfileData := []byte(`
FROM alpine AS base
RUN echo base

FROM base AS builder
RUN echo builder

FROM alpine AS final
COPY --from=builder /b /b
RUN --mount=from=base,target=/mnt echo hi
`)

	d, err := frontend.ParseDockerfileWithBuildkit(util.Sha256Hash("Dockerfile"), dockerfileData, "app", dockerfile.DockerfileOptions{
		Target:         "final",
		TargetPlatform: "linux/amd64",
	})
	require.NoError(t, err)

	images, err := mapDockerfileToImages(context.Background(), d, &config.Meta{}, &config.ImageFromDockerfile{Name: "app", Target: "final"}, "linux/amd64", false, false, CommonImageOptions{})
	require.NoError(t, err)

	byName := map[string]*Image{}
	for _, img := range images {
		require.NotContains(t, byName, img.Name, "stage %q must be mapped exactly once", img.Name)
		byName[img.Name] = img
	}
	require.Len(t, byName, 3)

	require.ElementsMatch(t, []string{"app/stage/builder", "app/stage/base"}, byName["app"].GetDependencyNames())
	require.ElementsMatch(t, []string{"app/stage/base"}, byName["app/stage/builder"].GetDependencyNames())
	require.Empty(t, byName["app/stage/base"].GetDependencyNames())
}

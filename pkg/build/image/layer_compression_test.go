package image

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/image"
)

var _ = ginkgo.Describe("Image.LayerCompression", func() {
	ginkgo.It("uses the image or build settings instead of the CLI format and level", func(ctx ginkgo.SpecContext) {
		dir := newProjectRepo(ctx, map[string]string{
			"werf.yaml": `project: test
configVersion: 1
build:
  compression: {format: zstd}
---
image: app
from: scratch
compression: {format: none}
---
image: other
dockerfile: Dockerfile
`,
			"Dockerfile": "FROM scratch\n",
		})
		_, cfg, err := config.GetWerfConfig(ctx, "", "", "", giterminismManagerOf(ctx, dir), config.WerfConfigOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		level := 9
		opts := CommonImageOptions{DefaultLayerCompression: image.LayerCompression{Format: image.LayerCompressionGzip, Level: &level}}
		stapel := &Image{CommonImageOptions: opts, StapelImageConfig: cfg.GetImage("app").(config.StapelImageInterface)}
		dockerfile := &Image{CommonImageOptions: opts, DockerfileImageConfig: cfg.GetImage("other").(*config.ImageFromDockerfile)}
		gomega.Expect(stapel.LayerCompression()).To(gomega.Equal(image.LayerCompression{Format: image.LayerCompressionNone}))
		gomega.Expect(dockerfile.LayerCompression()).To(gomega.Equal(image.LayerCompression{Format: image.LayerCompressionZstd}))
	})

	ginkgo.It("falls back to the command line compression for images without compression settings in werf.yaml", func() {
		defaultCompression := image.LayerCompression{Format: image.LayerCompressionZstd}

		dockerfileImage := &Image{
			CommonImageOptions:    CommonImageOptions{DefaultLayerCompression: defaultCompression},
			DockerfileImageConfig: &config.ImageFromDockerfile{Name: "app"},
		}
		gomega.Expect(dockerfileImage.LayerCompression()).To(gomega.Equal(defaultCompression))

		stapelImage := &Image{
			CommonImageOptions: CommonImageOptions{DefaultLayerCompression: defaultCompression},
			StapelImageConfig:  &config.StapelImage{StapelImageBase: &config.StapelImageBase{Name: "app"}},
		}
		gomega.Expect(stapelImage.LayerCompression()).To(gomega.Equal(defaultCompression))
	})
})

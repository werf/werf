package buildah

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/pkg/compression"

	"github.com/werf/werf/v3/pkg/image"
)

var _ = ginkgo.Describe("push compression", func() {
	ginkgo.DescribeTable("newPushCompression",
		func(format string, level *int, expectedAlgorithm, expectedManifestType string, expectedForce bool) {
			compressionOpts, err := newPushCompression(image.LayerCompression{Format: format, Level: level})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			if expectedAlgorithm == "" {
				gomega.Expect(compressionOpts.Algorithm).To(gomega.BeNil())
			} else {
				gomega.Expect(compressionOpts.Algorithm).NotTo(gomega.BeNil())
				gomega.Expect(compressionOpts.Algorithm.Name()).To(gomega.Equal(expectedAlgorithm))
			}
			gomega.Expect(compressionOpts.Level).To(gomega.Equal(level))
			gomega.Expect(compressionOpts.ManifestType).To(gomega.Equal(expectedManifestType))
			gomega.Expect(compressionOpts.Force).To(gomega.Equal(expectedForce))
		},
		ginkgo.Entry("empty format forces gzip with the Docker manifest", "", nil, compression.Gzip.Name(), manifest.DockerV2Schema2MediaType, true),
		ginkgo.Entry("empty format with level forces gzip with the Docker manifest", "", lo.ToPtr(9), compression.Gzip.Name(), manifest.DockerV2Schema2MediaType, true),
		ginkgo.Entry("explicit gzip forces gzip with the Docker manifest", image.LayerCompressionGzip, nil, compression.Gzip.Name(), manifest.DockerV2Schema2MediaType, true),
		ginkgo.Entry("gzip with level forces gzip with the Docker manifest", image.LayerCompressionGzip, lo.ToPtr(0), compression.Gzip.Name(), manifest.DockerV2Schema2MediaType, true),
		ginkgo.Entry("zstd switches to the OCI manifest", image.LayerCompressionZstd, nil, compression.Zstd.Name(), "application/vnd.oci.image.manifest.v1+json", true),
		ginkgo.Entry("zstd with level switches to the OCI manifest", image.LayerCompressionZstd, lo.ToPtr(22), compression.Zstd.Name(), "application/vnd.oci.image.manifest.v1+json", true),
		ginkgo.Entry("none switches to the OCI manifest", image.LayerCompressionNone, nil, "", "application/vnd.oci.image.manifest.v1+json", false),
	)

	ginkgo.DescribeTable("newPushCompression rejects what LayerCompression.Validate rejects",
		func(layerCompression image.LayerCompression) {
			_, err := newPushCompression(layerCompression)
			gomega.Expect(err).To(gomega.MatchError(layerCompression.Validate().Error()))
		},
		ginkgo.Entry("unknown format", image.LayerCompression{Format: "lz4"}),
		ginkgo.Entry("format is case-sensitive", image.LayerCompression{Format: "GZIP"}),
		ginkgo.Entry("none with a level", image.LayerCompression{Format: image.LayerCompressionNone, Level: lo.ToPtr(0)}),
		ginkgo.Entry("default format validates the level as gzip", image.LayerCompression{Level: lo.ToPtr(10)}),
		ginkgo.Entry("zstd level below the minimum", image.LayerCompression{Format: image.LayerCompressionZstd, Level: lo.ToPtr(0)}),
	)
})

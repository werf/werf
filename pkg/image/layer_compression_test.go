package image

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = ginkgo.Describe("LayerCompression", func() {
	ginkgo.DescribeTable("Validate accepts supported settings",
		func(compression LayerCompression) {
			gomega.Expect(compression.Validate()).To(gomega.Succeed())
		},
		ginkgo.Entry("default", LayerCompression{}),
		ginkgo.Entry("gzip level bounds", LayerCompression{Format: LayerCompressionGzip, Level: lo.ToPtr(9)}),
		ginkgo.Entry("level without format is a gzip level", LayerCompression{Level: lo.ToPtr(0)}),
		ginkgo.Entry("zstd level bounds", LayerCompression{Format: LayerCompressionZstd, Level: lo.ToPtr(22)}),
		ginkgo.Entry("none", LayerCompression{Format: LayerCompressionNone}),
	)

	ginkgo.DescribeTable("Validate rejects unsupported settings",
		func(compression LayerCompression, expectedError string) {
			gomega.Expect(compression.Validate()).To(gomega.MatchError(gomega.ContainSubstring(expectedError)))
		},
		ginkgo.Entry("unknown format", LayerCompression{Format: "lz4"}, `unexpected compression format "lz4"`),
		ginkgo.Entry("gzip level above the range", LayerCompression{Level: lo.ToPtr(10)}, "expected 0-9 for the gzip compression format"),
		ginkgo.Entry("zstd level below the range", LayerCompression{Format: LayerCompressionZstd, Level: lo.ToPtr(0)}, "expected 1-22 for the zstd compression format"),
		ginkgo.Entry("none with a level", LayerCompression{Format: LayerCompressionNone, Level: lo.ToPtr(0)}, "the none compression format has no level"),
	)

	ginkgo.DescribeTable("DigestInput separates explicit formats and ignores the level",
		func(compression LayerCompression, expected string) {
			gomega.Expect(compression.DigestInput()).To(gomega.Equal(expected))
		},
		ginkgo.Entry("default", LayerCompression{}, ""),
		ginkgo.Entry("explicit gzip", LayerCompression{Format: LayerCompressionGzip}, "gzip"),
		ginkgo.Entry("gzip level", LayerCompression{Level: lo.ToPtr(1)}, "gzip"),
		ginkgo.Entry("zstd", LayerCompression{Format: LayerCompressionZstd}, "zstd"),
		ginkgo.Entry("zstd level", LayerCompression{Format: LayerCompressionZstd, Level: lo.ToPtr(19)}, "zstd"),
		ginkgo.Entry("none", LayerCompression{Format: LayerCompressionNone}, "none"),
	)
})

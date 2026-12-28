package config

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestGiterminismConfig(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Giterminism Config Suite")
}

var _ = Describe("goTemplateRendering.IsEnvNameAccepted", func() {
	DescribeTable("handles literal, slash-delimited regex, and single-slash patterns without panicking",
		func(yamlData, envName string, wantAccepted bool, wantErr bool) {
			cfg, err := NewConfig(context.Background(), fakeFileReader{
				exist: true,
				data:  []byte(yamlData),
			}, "werf-giterminism.yaml")
			Expect(err).NotTo(HaveOccurred())

			accepted, err := cfg.IsConfigGoTemplateRenderingEnvNameAccepted(envName)
			if wantErr {
				Expect(err).To(HaveOccurred())
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(accepted).To(Equal(wantAccepted))
		},
		Entry("single slash is treated as literal pattern",
			"giterminismConfigVersion: 1\nconfig:\n  goTemplateRendering:\n    allowEnvVariables:\n      - /\n",
			"/", true, false),
		Entry("single slash does not match arbitrary variable",
			"giterminismConfigVersion: 1\nconfig:\n  goTemplateRendering:\n    allowEnvVariables:\n      - /\n",
			"WERF_ENV", false, false),
		Entry("empty regex // matches empty string only",
			"giterminismConfigVersion: 1\nconfig:\n  goTemplateRendering:\n    allowEnvVariables:\n      - //\n",
			"WERF_ENV", false, false),
		Entry("valid regex /WERF_.*/ matches prefix",
			"giterminismConfigVersion: 1\nconfig:\n  goTemplateRendering:\n    allowEnvVariables:\n      - /WERF_.*/\n",
			"WERF_ENV", true, false),
		Entry("invalid regex returns error",
			"giterminismConfigVersion: 1\nconfig:\n  goTemplateRendering:\n    allowEnvVariables:\n      - /[/\n",
			"WERF_ENV", false, true),
	)
})

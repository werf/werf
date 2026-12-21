package frontend_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/dockerfile"
	"github.com/werf/werf/v3/pkg/dockerfile/frontend"
)

func TestFrontend(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Dockerfile Frontend Suite")
}

var _ = Describe("stage-less Dockerfile handling", func() {
	It("rejects Dockerfile input with no FROM stages in ParseDockerfileWithBuildkit", func() {
		_, err := frontend.ParseDockerfileWithBuildkit("Dockerfile", []byte("ARG 0\n"), "app", dockerfile.DockerfileOptions{})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("dockerfile contains no stages to build"))
	})

	It("rejects empty stage slice in GetDockerTargetStageIndex", func() {
		_, err := frontend.GetDockerTargetStageIndex(nil, "")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("dockerfile contains no stages to build"))
	})

	It("rejects empty stage slice in Dockerfile.GetTargetStage", func() {
		empty := dockerfile.NewDockerfile("Dockerfile", nil, dockerfile.DockerfileOptions{})
		_, err := empty.GetTargetStage()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("dockerfile contains no stages to build"))
	})
})

package ci_env

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/werf"
)

var _ = ginkgo.Describe("ci-env custom output file", func() {
	var outputPath string

	ginkgo.BeforeEach(func() {
		gomega.Expect(werf.Init(ginkgo.GinkgoT().TempDir(), ginkgo.GinkgoT().TempDir())).To(gomega.Succeed())
		outputPath = filepath.Join(ginkgo.GinkgoT().TempDir(), "werf.env")
		oldPath := cmdData.OutputFilePath
		ginkgo.DeferCleanup(func() { cmdData.OutputFilePath = oldPath })
		cmdData.OutputFilePath = outputPath
	})

	ginkgo.It("replaces the previous content", func() {
		gomega.Expect(os.WriteFile(outputPath, []byte("A=1\nSTALE=1\n"), 0o600)).To(gomega.Succeed())

		_, err := createSourceFile([]byte("A=2\n"))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		data, err := os.ReadFile(outputPath)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(string(data)).To(gomega.Equal("A=2\n"))
	})

	ginkgo.It("creates the file readable only by its owner", func() {
		if runtime.GOOS == "windows" {
			ginkgo.Skip("no unix file modes on windows")
		}

		_, err := createSourceFile([]byte("WERF_REPO_GITHUB_TOKEN=token\n"))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		info, err := os.Stat(outputPath)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(info.Mode().Perm()).To(gomega.Equal(os.FileMode(0o600)))
	})
})

package ssh_agent

import (
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("ssh key config", func() {
	ginkgo.DescribeTable("splits the key path from the passphrase",
		func(prefix, expectedPassphrase string) {
			keyPath := filepath.Join(ginkgo.GinkgoT().TempDir(), "id_rsa")
			gomega.Expect(os.WriteFile(keyPath, []byte("key"), 0o600)).To(gomega.Succeed())

			cfg, err := getSshKeyConfig(prefix + keyPath)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(cfg.FilePath).To(gomega.Equal(keyPath))
			gomega.Expect(string(cfg.Passphrase)).To(gomega.Equal(expectedPassphrase))
		},
		ginkgo.Entry("plain path", "", ""),
		ginkgo.Entry("file url with a passphrase", "file://secret-passphrase@", "secret-passphrase"),
		ginkgo.Entry("file url without a passphrase", "file://", ""),
	)

	ginkgo.It("names a missing key without exposing its passphrase", func(ctx ginkgo.SpecContext) {
		keyPath := filepath.Join(ginkgo.GinkgoT().TempDir(), "missing")

		err := Init(ctx, []string{"file://secret-passphrase@" + keyPath})
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(keyPath)))
		gomega.Expect(err).NotTo(gomega.MatchError(gomega.ContainSubstring("secret-passphrase")))
	})
})

package cleaning

import (
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("GetAllContextsClients with an unusable kube config", func() {
	var brokenConfig string

	ginkgo.BeforeEach(func() {
		brokenConfig = filepath.Join(ginkgo.GinkgoT().TempDir(), "config")
		gomega.Expect(os.WriteFile(brokenConfig, []byte("{broken"), 0o600)).To(gomega.Succeed())
	})

	ginkgo.DescribeTable("names the reason",
		func(options func() GetAllContextsClientsOptions, expected string) {
			_, err := GetAllContextsClients(options())
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(expected)))
		},
		ginkgo.Entry("malformed file", func() GetAllContextsClientsOptions {
			return GetAllContextsClientsOptions{ConfigPath: brokenConfig}
		}, "error loading config file"),
		ginkgo.Entry("absent file", func() GetAllContextsClientsOptions {
			return GetAllContextsClientsOptions{ConfigPath: brokenConfig + "-absent"}
		}, "no such file or directory"),
		ginkgo.Entry("malformed base64", func() GetAllContextsClientsOptions {
			return GetAllContextsClientsOptions{ConfigDataBase64: "%"}
		}, "unable to decode base64 config data"),
	)

	ginkgo.It("connects with the bearer token if one is specified", func() {
		clients, err := GetAllContextsClients(GetAllContextsClientsOptions{
			ConfigPath:   brokenConfig,
			BearerToken:  "secret",
			APIServerURL: "https://api.example.com",
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(clients).To(gomega.HaveLen(1))
		gomega.Expect(clients[0].ContextName).To(gomega.Equal("token"))
	})
})

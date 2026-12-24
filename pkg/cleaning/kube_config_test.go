package cleaning

import (
	"encoding/base64"
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("GetKubernetesContextClients", func() {
	var devConfig, prodConfig string

	ginkgo.BeforeEach(func() {
		dir := ginkgo.GinkgoT().TempDir()
		ginkgo.GinkgoT().Setenv("KUBECONFIG", filepath.Join(dir, "absent"))

		devConfig = filepath.Join(dir, "dev")
		prodConfig = filepath.Join(dir, "prod")
		gomega.Expect(os.WriteFile(devConfig, newKubeConfig("dev"), 0o600)).To(gomega.Succeed())
		gomega.Expect(os.WriteFile(prodConfig, newKubeConfig("prod"), 0o600)).To(gomega.Succeed())
	})

	ginkgo.It("returns every context of a config file", func() {
		clients, err := GetKubernetesContextClients(devConfig, "", nil, "", "", "", "", "", false)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(contextNamespaces(clients)).To(gomega.Equal(map[string]string{"dev": "dev-ns", "dev-admin": ""}))
	})

	ginkgo.It("returns every context of base64 config data", func() {
		data := base64.StdEncoding.EncodeToString(newKubeConfig("dev"))
		clients, err := GetKubernetesContextClients("", data, nil, "", "", "", "", "", false)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(contextNamespaces(clients)).To(gomega.Equal(map[string]string{"dev": "dev-ns", "dev-admin": ""}))
	})

	ginkgo.It("returns the contexts of all merged config files", func() {
		clients, err := GetKubernetesContextClients("", "", []string{devConfig, prodConfig}, "", "", "", "", "", false)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(contextNamespaces(clients)).To(gomega.Equal(map[string]string{
			"dev": "dev-ns", "dev-admin": "", "prod": "prod-ns", "prod-admin": "",
		}))
	})

	ginkgo.It("returns only the specified context", func() {
		clients, err := GetKubernetesContextClients("", "", []string{devConfig, prodConfig}, "prod", "", "", "", "", false)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(contextNamespaces(clients)).To(gomega.Equal(map[string]string{"prod": "prod-ns"}))
	})

	ginkgo.It("connects every context to its own cluster", func() {
		clients, err := GetKubernetesContextClients("", "", []string{devConfig, prodConfig}, "", "", "", "", "", false)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		hosts := map[string]string{}
		for _, client := range clients {
			hosts[client.ContextName] = client.Client.CoreV1().RESTClient().Get().URL().Host
		}
		gomega.Expect(hosts).To(gomega.Equal(map[string]string{
			"dev": "dev.example.com", "dev-admin": "dev.example.com",
			"prod": "prod.example.com", "prod-admin": "prod.example.com",
		}))
	})

	ginkgo.It("fails when the specified context does not exist", func() {
		_, err := GetKubernetesContextClients(devConfig, "", nil, "stage", "", "", "", "", false)
		gomega.Expect(err).To(gomega.MatchError(`cannot find specified kube context "stage"`))
	})

	ginkgo.Context("without a kube config", func() {
		ginkgo.It("connects with a bearer token", func() {
			clients, err := GetKubernetesContextClients("", "", nil, "", "secret", "", "https://api.example.com", "", true)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(contextNamespaces(clients)).To(gomega.Equal(map[string]string{"token": ""}))
			gomega.Expect(clients[0].Client.CoreV1().RESTClient().Get().URL().Host).To(gomega.Equal("api.example.com"))
		})

		ginkgo.DescribeTable("rejects incomplete connection options",
			func(token, server, ca, expected string) {
				_, err := GetKubernetesContextClients("", "", nil, "", token, "", server, ca, false)
				gomega.Expect(err).To(gomega.MatchError(gomega.HavePrefix(expected)))
			},
			ginkgo.Entry("no token", "", "https://api.example.com", "", "missing bearer token"),
			ginkgo.Entry("no server", "secret", "", "", "missing API server URL"),
			ginkgo.Entry("CA is not base64", "secret", "https://api.example.com", "%", "invalid CADataBase64: "),
			ginkgo.Entry("CA is not a certificate", "secret", "https://api.example.com", "YWJj", "cannot create kubernetes client: "),
		)
	})
})

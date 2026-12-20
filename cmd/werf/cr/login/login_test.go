package login

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/cli/cli/config"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

func TestLogin(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "cr login")
}

var _ = ginkgo.Describe("Login", func() {
	ginkgo.It("requires a username even when a password is set", func(ctx ginkgo.SpecContext) {
		err := Login(ctx, "127.0.0.1:0", LoginOptions{Password: "password"})
		gomega.Expect(err).To(gomega.MatchError("provide --username"))
	})

	ginkgo.It("uses only the host and port and replaces only that registry's credentials", func(ctx ginkgo.SpecContext) {
		dir := ginkgo.GinkgoT().TempDir()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/" {
				http.NotFound(w, r)
			}
		})
		first := httptest.NewTLSServer(handler)
		defer first.Close()
		second := httptest.NewServer(handler)
		defer second.Close()
		firstHost, secondHost := first.Listener.Addr().String(), second.Listener.Addr().String()

		gomega.Expect(Login(ctx, firstHost+"/org/project", LoginOptions{
			DockerConfigDir: dir, Username: "first", Password: "old",
		})).To(gomega.Succeed())
		gomega.Expect(Login(ctx, second.URL+"/werf-cache", LoginOptions{
			DockerConfigDir: dir, Username: "second", Password: "unchanged", InsecureRegistry: true,
		})).To(gomega.Succeed())
		conf, err := config.Load(dir)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(conf.AuthConfigs).To(gomega.HaveLen(2))
		gomega.Expect(conf.AuthConfigs[firstHost].Password).To(gomega.Equal("old"))
		gomega.Expect(conf.AuthConfigs[secondHost].Password).To(gomega.Equal("unchanged"))

		gomega.Expect(Login(ctx, "oci://"+firstHost+"/group/project", LoginOptions{
			DockerConfigDir: dir, Username: "updated", Password: "new",
		})).To(gomega.Succeed())
		updated, err := config.Load(dir)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(updated.AuthConfigs).To(gomega.HaveLen(2))
		gomega.Expect(updated.AuthConfigs[firstHost].Username).To(gomega.Equal("updated"))
		gomega.Expect(updated.AuthConfigs[firstHost].Password).To(gomega.Equal("new"))
		gomega.Expect(updated.AuthConfigs[secondHost]).To(gomega.Equal(conf.AuthConfigs[secondHost]))
	})

	ginkgo.It("authenticates and stores a long password read from stdin without truncation", func(ctx ginkgo.SpecContext) {
		password := strings.Repeat("ABcd09+/", 256)
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user, pass, ok := r.BasicAuth(); !ok || user != "AWS" || pass != password {
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		defer server.Close()
		dir := ginkgo.GinkgoT().TempDir()
		path := filepath.Join(dir, "stdin")
		gomega.Expect(os.WriteFile(path, []byte(password), 0o600)).To(gomega.Succeed())
		input, err := os.Open(path)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer input.Close()
		previous := os.Stdin
		os.Stdin = input
		defer func() { os.Stdin = previous }()

		host := server.Listener.Addr().String()
		gomega.Expect(Login(ctx, host, LoginOptions{Username: "AWS", PasswordStdin: true, DockerConfigDir: dir})).To(gomega.Succeed())
		conf, err := config.Load(dir)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(conf.AuthConfigs[host].Password).To(gomega.Equal(password))
	})
})

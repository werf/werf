package git_repo

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/true_git"
	"github.com/werf/werf/v3/pkg/werf"
	"github.com/werf/werf/v3/test/pkg/utils"
)

var _ = ginkgo.Describe("Remote repository with basic auth", func() {
	var sourceDir, url string

	ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
		gomega.Expect(werf.Init(ginkgo.GinkgoT().TempDir(), ginkgo.GinkgoT().TempDir())).To(gomega.Succeed())
		gomega.Expect(true_git.Init(ctx, true_git.Options{})).To(gomega.Succeed())
		gomega.Expect(Init(&fakeGitDataManager{})).To(gomega.Succeed())
		resetLsRemoteTagsCache()

		// The system credential helper would save the test password, and an inherited askpass would open a dialog.
		ginkgo.GinkgoT().Setenv("GIT_CONFIG_NOSYSTEM", "1")
		ginkgo.GinkgoT().Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		ginkgo.GinkgoT().Setenv("GIT_ASKPASS", "false")

		sourceDir = newChecksumTestRepo(ctx)
		gomega.Expect(os.WriteFile(filepath.Join(sourceDir, "file"), []byte("v1"), 0o644)).To(gomega.Succeed())
		commitChecksumTestRepo(ctx, sourceDir)
		utils.RunSucceedCommand(ctx, sourceDir, "git", "-c", "tag.gpgsign=false", "tag", "v1")

		gitPath, err := exec.LookPath("git")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		backend := &cgi.Handler{
			Path: gitPath,
			Args: []string{"http-backend"},
			Env:  []string{"GIT_PROJECT_ROOT=" + sourceDir, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=user"},
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user, password, _ := r.BasicAuth(); user != "user" || password != "p@ss word" {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			backend.ServeHTTP(w, r)
		}))
		ginkgo.DeferCleanup(server.Close)
		url = server.URL + "/.git"
	})

	ginkgo.DescribeTable("clones and fetches", func(ctx ginkgo.SpecContext, branch, tag string, expectedKind mirrorKind) {
		repo, err := OpenRemoteRepo("private", url, &BasicAuthCredentials{Username: "user", Password: PasswordSource{PlainValue: "p@ss word"}})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		repo.Branch, repo.Tag = branch, tag

		resolve := func() string {
			var commit string
			var err error
			if tag != "" {
				commit, err = repo.TagCommit(ctx, tag)
			} else {
				commit, err = repo.LatestBranchCommit(ctx, branch)
			}
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			return commit
		}

		gomega.Expect(repo.CloneAndFetch(ctx)).To(gomega.Succeed())
		gomega.Expect(repo.mirrorKind()).To(gomega.Equal(expectedKind))
		commit := resolve()
		gomega.Expect(commit).To(gomega.Equal(utils.GetHeadCommit(ctx, sourceDir)))
		gomega.Expect(repo.ReadCommitFile(ctx, commit, "file")).To(gomega.Equal([]byte("v1")))

		gomega.Expect(os.WriteFile(filepath.Join(sourceDir, "file"), []byte("v2"), 0o644)).To(gomega.Succeed())
		commitChecksumTestRepo(ctx, sourceDir)
		utils.RunSucceedCommand(ctx, sourceDir, "git", "-c", "tag.gpgsign=false", "tag", "-f", "v1")
		resetLsRemoteTagsCache()

		gomega.Expect(repo.FetchOrigin(ctx, FetchOptions{})).To(gomega.Succeed())
		commit = resolve()
		gomega.Expect(commit).To(gomega.Equal(utils.GetHeadCommit(ctx, sourceDir)))
		gomega.Expect(repo.ReadCommitFile(ctx, commit, "file")).To(gomega.Equal([]byte("v2")))
	},
		ginkgo.Entry("a branch into the full mirror", "main", "", mirrorKindFull),
		ginkgo.Entry("a tag into the shallow mirror", "", "v1", mirrorKindShallow),
	)
})

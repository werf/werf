package cleaning

import (
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v2/pkg/cleaning/git_history_based_cleanup"
)

var _ = ginkgo.Describe("Default git history-based policy", func() {
	ginkgo.It("keeps the last two images of the main branch", func(ctx ginkgo.SpecContext) {
		repo, err := git.PlainInit(ginkgo.GinkgoT().TempDir(), false)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		worktree, err := repo.Worktree()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		commit, err := worktree.Commit("initial", &git.CommitOptions{
			AllowEmptyCommits: true,
			Author:            &object.Signature{Name: "Test", Email: "test@example.com", When: time.Now()},
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(repo.Storer.SetReference(plumbing.NewHashReference("refs/remotes/origin/main", commit))).To(gomega.Succeed())

		refs, err := git_history_based_cleanup.ReferencesToScan(ctx, repo, nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(refs).To(gomega.HaveLen(1))
		gomega.Expect(refs[0].String()).To(gomega.Equal("origin/main (last=2 operator=And)"))
	})
})

package git_repo

import (
	"context"
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/path_matcher"
	"github.com/werf/werf/v3/pkg/true_git"
	"github.com/werf/werf/v3/pkg/werf"
	"github.com/werf/werf/v3/test/pkg/utils"
)

var _ = ginkgo.Describe("Local repository status validation", func() {
	var dir, submoduleSource string

	git := func(ctx context.Context, dir string, args ...string) {
		utils.RunSucceedCommand(ctx, dir, "git", append([]string{"-c", "protocol.file.allow=always", "-c", "commit.gpgsign=false"}, args...)...)
	}
	write := func(path string) {
		gomega.Expect(os.WriteFile(path, []byte("changed"), 0o644)).To(gomega.Succeed())
	}
	open := func(ctx context.Context) *Local {
		repo, err := OpenLocalRepo(ctx, "status", dir, OpenLocalRepoOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return repo
	}
	matcher := func(includeGlobs ...string) path_matcher.PathMatcher {
		return path_matcher.NewPathMatcher(path_matcher.PathMatcherOptions{IncludeGlobs: includeGlobs})
	}

	ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
		gomega.Expect(werf.Init(ginkgo.GinkgoT().TempDir(), ginkgo.GinkgoT().TempDir())).To(gomega.Succeed())
		gomega.Expect(true_git.Init(ctx, true_git.Options{})).To(gomega.Succeed())
		gomega.Expect(Init(&fakeGitDataManager{})).To(gomega.Succeed())

		submoduleSource = newChecksumTestRepo(ctx)
		write(filepath.Join(submoduleSource, "file"))
		commitChecksumTestRepo(ctx, submoduleSource)

		dir = newChecksumTestRepo(ctx)
		write(filepath.Join(dir, "own"))
		git(ctx, dir, "submodule", "add", submoduleSource, "module")
		git(ctx, filepath.Join(dir, "module"), "config", "user.name", "Test")
		git(ctx, filepath.Join(dir, "module"), "config", "user.email", "test@example.com")
		commitChecksumTestRepo(ctx, dir)
	})

	ginkgo.It("accepts a clean repository", func(ctx ginkgo.SpecContext) {
		repo := open(ctx)
		gomega.Expect(repo.ValidateStatusResult(ctx, matcher())).To(gomega.Succeed())
		gomega.Expect(repo.StatusPathList(ctx, matcher())).To(gomega.BeEmpty())
	})

	ginkgo.DescribeTable("reports a changed submodule", func(ctx ginkgo.SpecContext, change func(ctx context.Context), expectedPath string, expectedErr error) {
		change(ctx)
		repo := open(ctx)

		err := repo.ValidateStatusResult(ctx, matcher())
		gomega.Expect(err).To(gomega.BeAssignableToTypeOf(expectedErr))
		gomega.Expect(err).To(gomega.HaveField("SubmodulePath", expectedPath))
		gomega.Expect(repo.StatusPathList(ctx, matcher())).To(gomega.ContainElement(expectedPath))

		gomega.Expect(repo.ValidateStatusResult(ctx, matcher("own"))).To(gomega.Succeed())
		gomega.Expect(repo.StatusPathList(ctx, matcher("own"))).To(gomega.BeEmpty())
	},
		ginkgo.Entry("with an untracked file", func(context.Context) {
			write(filepath.Join(dir, "module", "new"))
		}, "module", SubmoduleHasUntrackedChangesError{}),
		ginkgo.Entry("with an uncommitted change", func(context.Context) {
			gomega.Expect(os.WriteFile(filepath.Join(dir, "module", "file"), []byte("other"), 0o644)).To(gomega.Succeed())
		}, "module", SubmoduleHasUncommittedChangesError{}),
		ginkgo.Entry("switched to another commit", func(ctx context.Context) {
			git(ctx, filepath.Join(dir, "module"), "commit", "--allow-empty", "-m", "next")
		}, "module", SubmoduleCommitChangedError{}),
		ginkgo.Entry("deleted from the work tree", func(context.Context) {
			gomega.Expect(os.RemoveAll(filepath.Join(dir, "module"))).To(gomega.Succeed())
		}, "module", SubmoduleDeletedError{}),
	)

	ginkgo.It("reports an added submodule that is not committed", func(ctx ginkgo.SpecContext) {
		git(ctx, dir, "submodule", "add", submoduleSource, "added")

		err := open(ctx).ValidateStatusResult(ctx, matcher("added"))
		gomega.Expect(err).To(gomega.BeAssignableToTypeOf(SubmoduleAddedAndNotCommittedError{}))
		gomega.Expect(err).To(gomega.HaveField("SubmodulePath", "added"))
	})
})

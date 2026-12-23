package status

import (
	"context"
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("Status of special entries", func() {
	var dir string

	ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
		dir = ginkgo.GinkgoT().TempDir()
		runGit(ctx, dir, "init", "--initial-branch=main")
	})

	ginkgo.It("reports both sides of a merge conflict", func(ctx ginkgo.SpecContext) {
		commitFile(ctx, dir, "both modified", "base")
		commitFile(ctx, dir, "deleted by us", "base")
		runGit(ctx, dir, "checkout", "-b", "theirs")
		commitFile(ctx, dir, "both modified", "theirs")
		commitFile(ctx, dir, "deleted by us", "theirs")
		runGit(ctx, dir, "checkout", "main")
		commitFile(ctx, dir, "both modified", "ours")
		runGit(ctx, dir, "rm", "deleted by us")
		runGit(ctx, dir, "commit", "-m", "delete")
		gomega.Expect(gitCommand(ctx, dir, "merge", "theirs").Run()).NotTo(gomega.Succeed())

		result, err := Status(ctx, dir)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(result.Index.PathList()).To(gomega.ConsistOf("both modified", "deleted by us"))
		gomega.Expect(result.Worktree.PathList()).To(gomega.ConsistOf("both modified", "deleted by us"))
		gomega.Expect(result.PathListWithSubmodules()).To(gomega.ConsistOf("both modified", "deleted by us"))
	})

	ginkgo.Context("with a submodule", func() {
		const name = "sub module"

		var submoduleDir string

		ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
			origin := ginkgo.GinkgoT().TempDir()
			runGit(ctx, origin, "init")
			commitFile(ctx, origin, "file", "one")

			runGit(ctx, dir, "submodule", "add", origin, name)
			submoduleDir = filepath.Join(dir, name)
		})

		ginkgo.It("reports a submodule added to the index", func(ctx ginkgo.SpecContext) {
			result, err := Status(ctx, dir)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(result.Index.PathList()).To(gomega.Equal([]string{".gitmodules"}))
			gomega.Expect(result.Index.Submodules()).To(gomega.Equal([]submodule{{Path: name, IsAdded: true}}))
			gomega.Expect(result.Worktree.Submodules()).To(gomega.BeEmpty())
			gomega.Expect(result.PathListWithSubmodules()).To(gomega.Equal([]string{".gitmodules", name}))
		})

		ginkgo.DescribeTable("reports what changed in the worktree of a committed submodule",
			func(ctx ginkgo.SpecContext, change func(ctx context.Context), expected submodule) {
				runGit(ctx, dir, "commit", "-m", "add submodule")
				change(ctx)

				result, err := Status(ctx, dir)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				expected.Path = name
				gomega.Expect(result.Worktree.Submodules()).To(gomega.Equal([]submodule{expected}))
				gomega.Expect(result.Index.Submodules()).To(gomega.BeEmpty())
				gomega.Expect(result.PathListWithSubmodules()).To(gomega.Equal([]string{name}))
			},
			ginkgo.Entry("commit", func(ctx context.Context) { commitFile(ctx, submoduleDir, "file", "two") },
				submodule{IsModified: true, IsCommitChanged: true}),
			ginkgo.Entry("tracked file", func(context.Context) { writeFile(submoduleDir, "file", "two") },
				submodule{IsModified: true, HasTrackedChanges: true}),
			ginkgo.Entry("untracked file", func(context.Context) { writeFile(submoduleDir, "new", "") },
				submodule{IsModified: true, HasUntrackedChanges: true}),
			ginkgo.Entry("removal", func(context.Context) { gomega.Expect(os.RemoveAll(submoduleDir)).To(gomega.Succeed()) },
				submodule{IsDeleted: true}),
		)

		ginkgo.It("changes the index checksum when another commit is staged", func(ctx ginkgo.SpecContext) {
			runGit(ctx, dir, "commit", "-m", "add submodule")

			var checksums []string
			for _, data := range []string{"two", "three"} {
				commitFile(ctx, submoduleDir, "file", data)
				runGit(ctx, dir, "add", name)
				result, err := Status(ctx, dir)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(result.Index.Submodules()).To(gomega.Equal([]submodule{{Path: name, IsModified: true}}))
				checksums = append(checksums, result.Index.Checksum())
			}
			gomega.Expect(checksums[0]).NotTo(gomega.Equal(checksums[1]))
		})
	})

	ginkgo.DescribeTable("rejects malformed entries",
		func(parse func(*Result, string) error, line, expected string) {
			gomega.Expect(parse(&Result{}, line)).To(gomega.MatchError(gomega.HavePrefix(expected)))
		},
		ginkgo.Entry("unknown submodule state", parseOrdinaryEntry, "1 M. X... 1 1 1 a b path", "invalid git status ordinary <sub> field"),
		ginkgo.Entry("short submodule state", parseOrdinaryEntry, "1 M. S.. 1 1 1 a b path", "invalid git status ordinary <sub> field"),
		ginkgo.Entry("short file state", parseOrdinaryEntry, "1 M N... 1 1 1 a b path", "invalid git status ordinary <XY> field"),
		ginkgo.Entry("short conflict state", parseUnmergedEntry, "u U N... 1 1 1 1 a b c path", "invalid git status ordinary <XY> field"),
	)
})

package e2e_stages_copy_test

import (
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/test/pkg/werf"
)

var _ = ginkgo.Describe("Multi-platform stages copy", ginkgo.Label("e2e", "stages copy", "simple"), func() {
	ginkgo.DescribeTable("should keep the common tag with all platforms",
		func(ctx ginkgo.SpecContext, all bool) {
			setupEnv()
			SuiteData.InitTestRepo(ctx, "repo", "multiplatform")
			werfProject := werf.NewProject(SuiteData.WerfBinPath, SuiteData.GetTestRepoPath("repo"))

			werfProject.Build(ctx, &werf.BuildOptions{
				CommonOptions: werf.CommonOptions{ExtraArgs: []string{"--repo", SuiteData.WerfFromAddr}},
			})
			platformTags := listStageTags(ctx, SuiteData.WerfFromAddr)
			gomega.Expect(platformTags).To(gomega.HaveLen(2))
			commonTag := getMultiplatformTag(ctx, SuiteData.WerfFromAddr)
			digest, err := crane.Digest(SuiteData.WerfFromAddr+":"+commonTag, crane.Insecure, crane.WithContext(ctx))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			stagesCopy := func(from, to string, all *bool) {
				werfProject.StagesCopy(ctx, &werf.StagesCopyOptions{
					CommonOptions: werf.CommonOptions{ExtraArgs: getStagesCopyArgs(from, to, commonTestOptions{All: all})},
				})
			}
			stagesCopy(SuiteData.WerfFromAddr, SuiteData.WerfToAddr, &all)
			stagesCopy(SuiteData.WerfFromAddr, SuiteData.WerfArchiveAddr, &all)
			archivePath := filepath.Join(SuiteData.GetTestRepoPath("repo"), strings.TrimPrefix(SuiteData.WerfArchiveAddr, "archive:"))
			// The manifest list, 2 manifests and 2 configs: with the default compression the layers are stored only in the platform stages.
			gomega.Expect(listArchivedBlobs(ctx, archivePath, commonTag)).To(gomega.HaveLen(5))
			stagesCopy(SuiteData.WerfArchiveAddr, SuiteData.WerfFromArchiveAddr, nil)

			for _, repo := range []string{SuiteData.WerfToAddr, SuiteData.WerfFromArchiveAddr} {
				gomega.Expect(listStageTags(ctx, repo)).To(gomega.ConsistOf(platformTags))
				gomega.Expect(crane.Digest(repo+":"+commonTag, crane.Insecure, crane.WithContext(ctx))).To(gomega.Equal(digest))

				werfProject.Build(ctx, &werf.BuildOptions{
					CommonOptions: werf.CommonOptions{ExtraArgs: []string{"--require-built-images", "--repo", repo}},
				})
			}
		},
		ginkgo.Entry("with copy all stages", true),
		ginkgo.Entry("with copy only current build stages", false),
	)
})

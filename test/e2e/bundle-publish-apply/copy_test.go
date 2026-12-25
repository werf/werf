package e2e_bundle_publish_apply_test

import (
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"gopkg.in/yaml.v3"

	"github.com/werf/werf/v3/test/pkg/suite_init"
	"github.com/werf/werf/v3/test/pkg/utils"
	"github.com/werf/werf/v3/test/pkg/werf"
)

var _ = ginkgo.Describe("Bundle copy", ginkgo.Label("e2e", "bundle-publish-apply", "simple"), func() {
	ginkgo.It("should carry a published bundle through an archive into another repo", func(ctx ginkgo.SpecContext) {
		setupEnv()
		SuiteData.InitTestRepo(ctx, "repo0", "simple/state0")
		repoPath := SuiteData.GetTestRepoPath("repo0")
		project := werf.NewProject(SuiteData.WerfBinPath, repoPath)

		sourceRepo := suite_init.TestRepo(SuiteData.ProjectName)
		targetRepo := sourceRepo + "-copy"
		archive := "archive:" + filepath.Join(SuiteData.TestDirPath, "bundle.tar.gz")

		project.BundlePublish(ctx, &werf.BundlePublishOptions{CommonOptions: werf.CommonOptions{ExtraArgs: []string{"--tag", "1.0.0"}}})
		project.RunCommand(ctx, []string{"bundle", "copy", "--from", sourceRepo + ":1.0.0", "--to", archive}, werf.CommonOptions{})
		project.RunCommand(ctx, []string{"bundle", "copy", "--from", archive, "--to", targetRepo + ":2.0.0"}, werf.CommonOptions{})

		output := utils.SucceedCommandOutputString(ctx, repoPath, SuiteData.WerfBinPath, "bundle", "render", "--repo", targetRepo, "--tag", "2.0.0")

		var configMap struct {
			Metadata struct{ Name string }
			Data     map[string]string
		}
		gomega.Expect(yaml.Unmarshal([]byte(output), &configMap)).To(gomega.Succeed())
		gomega.Expect(configMap.Metadata.Name).To(gomega.Equal("test1"))
		gomega.Expect(configMap.Data).To(gomega.Equal(map[string]string{"key1": "value1"}))
	})
})

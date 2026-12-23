package cleanup_test

import (
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/docker_registry"
	"github.com/werf/werf/v3/test/pkg/utils"
)

var _ = ginkgo.Describe("host cleanup command", func() {
	SuiteData.SetupProjectCleanup()

	ginkgo.It("should keep local images in dry-run mode when the allowed volume usage is exceeded", func(ctx ginkgo.SpecContext) {
		SuiteData.Stubs.UnsetEnv("WERF_REPO")
		SuiteData.StagesStorage = utils.NewStagesStorage(ctx, ":local", "default", docker_registry.DockerRegistryOptions{})
		SuiteData.CommitProjectWorktree(ctx, SuiteData.ProjectName, utils.FixturePath("host_purge"), "initial commit")
		projectDir := SuiteData.GetProjectWorktree(SuiteData.ProjectName)

		utils.RunSucceedCommand(ctx, projectDir, SuiteData.WerfBinPath, "build")
		stagesCount := StagesCount(ctx)
		gomega.Expect(stagesCount).To(gomega.BeNumerically(">", 0))

		output, _ := utils.RunCommandWithOptions(ctx, projectDir, SuiteData.WerfBinPath, []string{
			"host", "cleanup", "--dry-run",
			"--allowed-backend-storage-volume-usage", "0",
			"--allowed-backend-storage-volume-usage-margin", "0",
		}, utils.RunCommandOptions{
			ExtraEnv:      []string{"WERF_PROJECT_NAME="},
			ShouldSucceed: true,
		})
		_, backendOutput, found := strings.Cut(string(output), "Running GC for local Docker backend")
		gomega.Expect(found).To(gomega.BeTrue())
		gomega.Expect(backendOutput).To(gomega.ContainSubstring("Needed to free"))

		gomega.Expect(StagesCount(ctx)).To(gomega.Equal(stagesCount))
	})
})

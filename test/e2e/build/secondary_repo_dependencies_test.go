package e2e_build_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/test/pkg/report"
	"github.com/werf/werf/v3/test/pkg/suite_init"
	"github.com/werf/werf/v3/test/pkg/werf"
)

var _ = Describe("Dependencies of images reused from a secondary repo", Label("e2e", "build", "simple"), func() {
	DescribeTable("bake the values of the repo the images are built for", func(ctx SpecContext, opts setupEnvOptions) {
		setupEnv(opts)
		withStagedDockerfile := opts.ContainerBackendMode != "docker"
		if withStagedDockerfile {
			SuiteData.Stubs.SetEnv("ENABLE_STAGED_DOCKERFILE_IMAGE", "1")
		} else {
			SuiteData.Stubs.SetEnv("ENABLE_STAGED_DOCKERFILE_IMAGE", "0")
		}

		SuiteData.InitTestRepo(ctx, "repo0", "secondary_repo_dependencies/state0")
		project := report.NewProjectWithReport(newWerfProject("repo0"))

		devRepo := suite_init.TestRepo(SuiteData.ProjectName)
		prodRepo := suite_init.TestRepo(SuiteData.ProjectName + "-prod")
		SuiteData.CleanupRepositories = append(SuiteData.CleanupRepositories, prodRepo)

		By("building into the dev repo")
		_, devReport := project.BuildWithReport(ctx, SuiteData.GetBuildReportPath("dev.json"), nil)

		By("building into the prod repo with the dev repo as a secondary one")
		output, prodReport := project.BuildWithReport(ctx, SuiteData.GetBuildReportPath("prod.json"), &werf.WithReportOptions{CommonOptions: werf.CommonOptions{
			ExtraArgs: []string{"--repo", prodRepo, "--secondary-repo", devRepo},
		}})

		dep := prodReport.Images["dep"]
		Expect(dep.DockerImageName).To(HavePrefix(prodRepo + ":"))
		Expect(dep.DockerImageDigest).To(Equal(devReport.Images["dep"].DockerImageDigest), "copying from the secondary repo must keep the manifest")

		Expect(remoteImageFile(ctx, prodReport.Images["stapel-name"].DockerImageName, "dep-name")).To(Equal(dep.DockerImageName))
		Expect(remoteImageFile(ctx, prodReport.Images["stapel-digest"].DockerImageName, "dep-digest")).To(Equal(dep.DockerImageDigest))
		Expect(output).NotTo(ContainSubstring("Building stage stapel-digest/"), "a stage importing an unchanged digest must be reused")

		if withStagedDockerfile {
			stagedDockerfileImage := prodReport.Images["staged-dockerfile"].DockerImageName
			Expect(remoteImageFile(ctx, stagedDockerfileImage, "dep-name")).To(Equal(dep.DockerImageName))
			Expect(remoteImageFile(ctx, stagedDockerfileImage, "dep-digest")).To(Equal(dep.DockerImageDigest))
		}
	},
		backendEntry("Docker", setupEnvOptions{ContainerBackendMode: "docker", WithLocalRepo: true}),
		backendEntry("Buildah", setupEnvOptions{ContainerBackendMode: "native-rootless", WithLocalRepo: true}),
	)
})

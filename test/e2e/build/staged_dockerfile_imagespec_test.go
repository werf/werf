package e2e_build_test

import (
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/test/pkg/report"
	"github.com/werf/werf/v3/test/pkg/suite_init"
)

var _ = Describe("Staged Dockerfile build with imageSpec", Label("e2e", "build", "staged_dockerfile_imagespec"), func() {
	DescribeTable("should apply imageSpec to the published target image",
		func(ctx SpecContext, testOpts setupEnvOptions) {
			setupEnv(testOpts)
			if testOpts.WithLocalRepo {
				SuiteData.WerfRepo = suite_init.TestRepo(SuiteData.ProjectName)
			}
			Expect(SuiteData.WerfRepo).NotTo(BeEmpty())

			SuiteData.InitTestRepo(ctx, "repo0", "staged_dockerfile_imagespec/state0")

			By("building the staged Dockerfile image")
			werfProject := newWerfProject("repo0")
			reportProject := report.NewProjectWithReport(werfProject)
			_, buildReport := reportProject.BuildWithReport(ctx, SuiteData.GetBuildReportPath("report-staged-imagespec.json"), nil)

			By("checking the labels of the published image")
			ref, err := name.NewTag(fmt.Sprintf("%s:%s", SuiteData.WerfRepo, buildReport.Images["app"].DockerTag), name.Insecure)
			Expect(err).NotTo(HaveOccurred())
			img, err := remote.Image(ref, remote.WithContext(ctx))
			Expect(err).NotTo(HaveOccurred())
			configFile, err := img.ConfigFile()
			Expect(err).NotTo(HaveOccurred())
			Expect(configFile.Config.Labels).To(HaveKeyWithValue("com.example.channel", "pilot"))
			Expect(configFile.Config.Labels).To(HaveKeyWithValue("com.example.global", "fixture"))
			Expect(configFile.Config.Env).To(ContainElement("EXAMPLE_ENV=from-spec"))
			Expect(configFile.Config.Cmd).To(Equal([]string{"--serve"}))
			Expect(configFile.Config.Entrypoint).To(Equal([]string{"/bin/sh", "-c"}))
			Expect(configFile.Config.User).To(Equal("1000:1000"))
			Expect(configFile.Config.WorkingDir).To(Equal("/srv"))
			Expect(configFile.Author).To(Equal("Frontend Maintainer <frontend@example.com>"))

			By("rebuilding without changes")
			rebuildOut := werfProject.Build(ctx, nil)
			Expect(rebuildOut).To(ContainSubstring("Use previously built image"))
			Expect(rebuildOut).NotTo(ContainSubstring("Building stage"))
		},
		backendEntry("with local repo using Native Buildah with rootless isolation", setupEnvOptions{
			ContainerBackendMode: "native-rootless",
			WithLocalRepo:        true,
		}),
		backendEntry("with local repo using Native Buildah with chroot isolation", setupEnvOptions{
			ContainerBackendMode: "native-chroot",
			WithLocalRepo:        true,
		}),
	)
})

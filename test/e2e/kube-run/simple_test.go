package e2e_kube_run_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/test/pkg/report"
	"github.com/werf/werf/v3/test/pkg/suite_init"
	"github.com/werf/werf/v3/test/pkg/utils"
	"github.com/werf/werf/v3/test/pkg/werf"
)

var _ = Describe("Simple kube-run", Label("e2e", "kube-run", "simple"), func() {
	DescribeTable("should",
		func(ctx SpecContext, kubeRunOpts *werf.KubeRunOptions, expectOutFn func(out string)) {
			By("initializing")
			setupEnv()
			repoDirname := "repo0"
			fixtureRelPath := "simple/state0"

			By("state0: preparing test repo")
			SuiteData.InitTestRepo(ctx, repoDirname, fixtureRelPath)
			werfProject := werf.NewProject(SuiteData.WerfBinPath, SuiteData.GetTestRepoPath(repoDirname))

			By("state0: execute kube-run")
			combinedOut := werfProject.KubeRun(ctx, kubeRunOpts)
			Expect(combinedOut).To(ContainSubstring("Creating namespace"))
			Expect(combinedOut).To(ContainSubstring("Running pod"))
			Expect(combinedOut).To(ContainSubstring("Executing into pod"))
			Expect(combinedOut).To(ContainSubstring("Stopping container"))
			Expect(combinedOut).To(ContainSubstring("Cleaning up pod"))

			expectOutFn(combinedOut)
		},
		Entry(
			"succeed and produce expected output, running non-interactively",
			&werf.KubeRunOptions{
				Command: []string{"sh", "-ec", "cat /etc/os-release"},
				Image:   "main",
			},
			func(out string) {
				Expect(out).To(ContainSubstring("ID=ubuntu"))
			},
		),
		Entry(
			"succeed and produce expected output, running interactively with TTY",
			&werf.KubeRunOptions{
				Command: []string{"sh", "-ec", "cat /etc/os-release"},
				Image:   "main",
				CommonOptions: werf.CommonOptions{
					ExtraArgs: []string{"-i", "-t"},
				},
			},
			func(out string) {
				Expect(out).To(ContainSubstring("ID=ubuntu"))
			},
		),
		Entry(
			"fail and produce expected output, running non-interactively",
			&werf.KubeRunOptions{
				Command: []string{"sh", "-ec", "cat /etc/os-release; exit 1"},
				Image:   "main",
				CommonOptions: werf.CommonOptions{
					ShouldFail: true,
				},
			},
			func(out string) {
				Expect(out).To(ContainSubstring("ID=ubuntu"))
			},
		),
		Entry(
			"fail and produce expected output, running interactively with TTY",
			&werf.KubeRunOptions{
				Command: []string{"sh", "-ec", "cat /etc/os-release; exit 1"},
				Image:   "main",
				CommonOptions: werf.CommonOptions{
					ShouldFail: true,
					ExtraArgs:  []string{"-i", "-t"},
				},
			},
			func(out string) {
				Expect(out).To(ContainSubstring("ID=ubuntu"))
			},
		),
		Entry(
			"should cancel long running process",
			&werf.KubeRunOptions{
				Command: []string{"/opt/app.sh"},
				Image:   "main",
				CommonOptions: werf.CommonOptions{
					ShouldFail:            true,
					ExtraArgs:             []string{}, // be able to work without "-it" options
					CancelOnOutput:        "Looping ...",
					CancelOnOutputTimeout: time.Minute,
				},
			},
			func(out string) {
				Expect(out).To(ContainSubstring("Signal container"))
				Expect(out).To(ContainSubstring("Signal handled"))   // from script
				Expect(out).To(ContainSubstring("Script completed")) // from script
			},
			SpecTimeout(time.Minute*3),
		),
	)

	DescribeTable("should",
		func(ctx SpecContext, kubeRunOpts *werf.KubeRunOptions, expectOutFn func(out string)) {
			By("initializing")
			setupEnv()
			repoDirname := "repo0"
			fixtureRelPath := "simple/state0"
			buildReportName := "report0.json"
			kubeRunOpts.ExtraArgs = append(kubeRunOpts.ExtraArgs, "--use-build-report", "--build-report-path", SuiteData.GetBuildReportPath(buildReportName))

			By("state0: preparing test repo")
			SuiteData.InitTestRepo(ctx, repoDirname, fixtureRelPath)
			werfProject := werf.NewProject(SuiteData.WerfBinPath, SuiteData.GetTestRepoPath(repoDirname))
			reportProject := report.NewProjectWithReport(werfProject)

			By("state0: building images")
			buildOut, _ := reportProject.BuildWithReport(ctx, SuiteData.GetBuildReportPath(buildReportName), &werf.WithReportOptions{
				CommonOptions: werf.CommonOptions{
					ShouldFail: false,
				},
			})
			Expect(buildOut).To(ContainSubstring("Building stage"))
			Expect(buildOut).NotTo(ContainSubstring("Use previously built image"))

			By("state0: execute kube-run")
			combinedOut := werfProject.KubeRun(ctx, kubeRunOpts)
			Expect(combinedOut).To(ContainSubstring("Creating namespace"))
			Expect(combinedOut).To(ContainSubstring("Running pod"))
			Expect(combinedOut).To(ContainSubstring("Executing into pod"))
			Expect(combinedOut).To(ContainSubstring("Stopping container"))
			Expect(combinedOut).To(ContainSubstring("Cleaning up pod"))

			expectOutFn(combinedOut)
		},
		Entry(
			"succeed and produce expected output with using build report, running non-interactively",
			&werf.KubeRunOptions{
				Command: []string{"sh", "-ec", "cat /etc/os-release"},
				Image:   "main",
			},
			func(out string) {
				Expect(out).To(ContainSubstring("ID=ubuntu"))
			},
		),
		Entry(
			"succeed and produce expected output with using build report, running interactively with TTY",
			&werf.KubeRunOptions{
				Command: []string{"sh", "-ec", "cat /etc/os-release"},
				Image:   "main",
				CommonOptions: werf.CommonOptions{
					ExtraArgs: []string{"-i", "-t"},
				},
			},
			func(out string) {
				Expect(out).To(ContainSubstring("ID=ubuntu"))
			},
		),
		Entry(
			"fail and produce expected output with using build report, running non-interactively",
			&werf.KubeRunOptions{
				Command: []string{"sh", "-ec", "cat /etc/os-release; exit 1"},
				Image:   "main",
				CommonOptions: werf.CommonOptions{
					ShouldFail: true,
				},
			},
			func(out string) {
				Expect(out).To(ContainSubstring("ID=ubuntu"))
			},
		),
		Entry(
			"fail and produce expected output with using build report, running interactively with TTY",
			&werf.KubeRunOptions{
				Command: []string{"sh", "-ec", "cat /etc/os-release; exit 1"},
				Image:   "main",
				CommonOptions: werf.CommonOptions{
					ShouldFail: true,
					ExtraArgs:  []string{"-i", "-t"},
				},
			},
			func(out string) {
				Expect(out).To(ContainSubstring("ID=ubuntu"))
			},
		),
		Entry(
			"should cancel long running process with using build report",
			&werf.KubeRunOptions{
				Command: []string{"/opt/app.sh"},
				Image:   "main",
				CommonOptions: werf.CommonOptions{
					ShouldFail:            true,
					ExtraArgs:             []string{}, // be able to work without "-it" options
					CancelOnOutput:        "Looping ...",
					CancelOnOutputTimeout: time.Minute,
				},
			},
			func(out string) {
				Expect(out).To(ContainSubstring("Signal container"))
				Expect(out).To(ContainSubstring("Signal handled"))   // from script
				Expect(out).To(ContainSubstring("Script completed")) // from script
			},
			SpecTimeout(time.Minute*3),
		),
	)

	DescribeTable("should copy files to and from the pod",
		func(ctx SpecContext, exitCode int) {
			setupEnv()
			repoDirname := "repo0"
			podName := "kube-run-copy-" + utils.GetRandomString(6)

			SuiteData.InitTestRepo(ctx, repoDirname, "simple/state0")
			werfProject := werf.NewProject(SuiteData.WerfBinPath, SuiteData.GetTestRepoPath(repoDirname))

			localDir := GinkgoT().TempDir()
			input := filepath.Join(localDir, "input.txt")
			output := filepath.Join(localDir, "output.txt")
			Expect(os.WriteFile(input, []byte("from host\n"), 0o644)).To(Succeed())

			combinedOut := werfProject.KubeRun(ctx, &werf.KubeRunOptions{
				Command: []string{"sh", "-ec", fmt.Sprintf(`cat /tmp/input.txt > /tmp/result.txt; echo "from $POD_NAME" >> /tmp/result.txt; exit %d`, exitCode)},
				CommonOptions: werf.CommonOptions{
					ShouldFail: exitCode != 0,
					ExtraArgs: []string{
						"--pod", podName,
						"--copy-to", input + ":/tmp/input.txt",
						"--copy-from", "/tmp/result.txt:" + output,
						"--overrides", `{"spec":{"containers":[{"name":"%container_name%","image":"%container_image%","env":[{"name":"POD_NAME","value":"%pod_name%"}]}]}}`,
					},
				},
			})
			Expect(combinedOut).To(ContainSubstring("Cleaning up pod"))

			result, err := os.ReadFile(output)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(result)).To(Equal("from host\nfrom " + podName + "\n"))
		},
		Entry("when the command succeeds", 0),
		Entry("when the command fails", 1),
	)

	DescribeTable("should run every new commit with --follow",
		func(ctx SpecContext, extraArgs ...string) {
			setupEnv()
			repoDirname := "repo0"

			SuiteData.InitTestRepo(ctx, repoDirname, "simple/state0")
			repoPath := SuiteData.GetTestRepoPath(repoDirname)
			werfProject := werf.NewProject(SuiteData.WerfBinPath, repoPath)
			firstRunResult := filepath.Join(GinkgoT().TempDir(), "result")

			outCh := make(chan string, 1)
			go func() {
				defer GinkgoRecover()
				defer close(outCh)
				outCh <- werfProject.KubeRun(ctx, &werf.KubeRunOptions{
					Command: []string{"sh", "-ec", `echo "image=$IMAGE" | tee /tmp/result; cat /opt/*.txt || true`},
					Image:   "main",
					CommonOptions: werf.CommonOptions{
						ShouldFail:            true,
						CancelOnOutput:        "content of the second commit",
						CancelOnOutputTimeout: time.Minute * 2,
						ExtraArgs: append([]string{
							"--follow",
							"--copy-from", "/tmp/result:" + firstRunResult,
							"--overrides", `{"spec":{"containers":[{"name":"%container_name%","image":"%container_image%","env":[{"name":"IMAGE","value":"%container_image%"}]}]}}`,
						}, extraArgs...),
					},
				})
			}()
			Eventually(firstRunResult).WithContext(ctx).WithTimeout(time.Minute * 2).Should(BeARegularFile())

			werfConfigPath := filepath.Join(repoPath, "werf.yaml")
			werfConfig, err := os.ReadFile(werfConfigPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(werfConfigPath, append(werfConfig, "  - add: /second.txt\n    to: /opt/second.txt\n"...), 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(repoPath, "second.txt"), []byte("content of the second commit\n"), 0o644)).To(Succeed())
			utils.RunSucceedCommand(ctx, repoPath, "git", "add", ".")
			utils.RunSucceedCommand(ctx, repoPath, "git", "commit", "-m", "second")

			var out string
			Eventually(ctx, outCh).WithTimeout(time.Minute * 3).Should(Receive(&out))
			Expect(out).To(ContainSubstring("content of the second commit"))
			images := regexp.MustCompile(`image=\S+`).FindAllString(out, -1)
			Expect(images).To(HaveLen(2))
			Expect(images[0]).NotTo(Equal(images[1]))
		},
		Entry("keeping the namespace", SpecTimeout(time.Minute*6)),
		Entry("removing the namespace after every run", SpecTimeout(time.Minute*6), "--rm-with-namespace"),
	)
})

func setupEnv() {
	SuiteData.Stubs.SetEnv("WERF_REPO", suite_init.TestRepo(SuiteData.ProjectName))

	if util.GetBoolEnvironmentDefaultFalse("WERF_TEST_K8S_DOCKER_REGISTRY_INSECURE") {
		SuiteData.Stubs.SetEnv("WERF_INSECURE_REGISTRY", "1")
		SuiteData.Stubs.SetEnv("WERF_SKIP_TLS_VERIFY_REGISTRY", "1")
	} else {
		SuiteData.Stubs.UnsetEnv("WERF_INSECURE_REGISTRY")
		SuiteData.Stubs.UnsetEnv("WERF_SKIP_TLS_VERIFY_REGISTRY")
	}
}

package host_cleaning

import (
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/samber/lo"

	"github.com/werf/werf/v3/pkg/host_cleaning/units"
	"github.com/werf/werf/v3/pkg/werf"
)

var _ = ginkgo.Describe("Host cleanup run", func() {
	var orphanedDir, outdatedCacheDir string

	ginkgo.BeforeEach(func() {
		initWerfHomeDirs()

		orphanedDir = filepath.Join(werf.GetTmpDir(), "werf-project-data-1")
		outdatedCacheDir = filepath.Join(werf.GetLocalCacheDir(), "git_repos", "0")
		gomega.Expect(os.MkdirAll(orphanedDir, 0o755)).To(gomega.Succeed())
		gomega.Expect(os.MkdirAll(outdatedCacheDir, 0o755)).To(gomega.Succeed())
	})

	ginkgo.Describe("RunHostCleanup on a backend without a cleaner", func() {
		ginkgo.BeforeEach(func() {
			makeOutdated(orphanedDir)
		})

		ginkgo.It("removes orphaned tmp dirs and outdated git caches", func(ctx ginkgo.SpecContext) {
			gomega.Expect(RunHostCleanup(ctx, unsupportedBackend{}, HostCleanupOptions{})).To(gomega.Succeed())
			gomega.Expect(orphanedDir).NotTo(gomega.BeADirectory())
			gomega.Expect(outdatedCacheDir).NotTo(gomega.BeADirectory())
		})

		ginkgo.It("removes nothing in dry run mode", func(ctx ginkgo.SpecContext) {
			gomega.Expect(RunHostCleanup(ctx, unsupportedBackend{}, HostCleanupOptions{DryRun: true})).To(gomega.Succeed())
			gomega.Expect(orphanedDir).To(gomega.BeADirectory())
			gomega.Expect(outdatedCacheDir).To(gomega.BeADirectory())
		})
	})

	ginkgo.Describe("RunAutoHostCleanup", func() {
		var output string

		// The detached process is a stub: without it the test binary would start itself.
		ginkgo.BeforeEach(func() {
			dir := ginkgo.GinkgoT().TempDir()
			output = filepath.Join(dir, "output")
			stub := filepath.Join(dir, "werf")
			gomega.Expect(os.WriteFile(stub, []byte(`#!/bin/sh
printf '%s\n' "$@" "$WERF_TMP_DIR" "$WERF_HOME" > "$STUB_OUTPUT.tmp"
mv "$STUB_OUTPUT.tmp" "$STUB_OUTPUT"
`), 0o755)).To(gomega.Succeed())
			ginkgo.GinkgoT().Setenv("WERF_ORIGINAL_EXECUTABLE", stub)
			ginkgo.GinkgoT().Setenv("WERF_SELF_INVOCATION_COMMAND", "")
			ginkgo.GinkgoT().Setenv("STUB_OUTPUT", output)
		})

		noLimit := lo.Must(units.ParseUnitValue("100"))
		percent := func(value string) *units.UnitValue { return lo.Must(units.ParseUnitValue(value)) }

		ginkgo.It("passes its options to the detached process", func(ctx ginkgo.SpecContext) {
			makeOutdated(orphanedDir)
			gomega.Expect(RunAutoHostCleanup(ctx, unsupportedBackend{}, AutoHostCleanupOptions{
				TmpDir:  lo.ToPtr(os.Getenv("WERF_TMP_DIR")),
				HomeDir: lo.ToPtr(os.Getenv("WERF_HOME")),
				HostCleanupOptions: HostCleanupOptions{
					BackendStoragePath:                     lo.ToPtr("/storage"),
					AllowedBackendStorageVolumeUsage:       percent("81"),
					AllowedBackendStorageVolumeUsageMargin: percent("12"),
					AllowedLocalCacheVolumeUsage:           percent("83"),
					AllowedLocalCacheVolumeUsageMargin:     percent("14"),
					Force:                                  true,
				},
			})).To(gomega.Succeed())

			gomega.Eventually(output, "10s").Should(gomega.BeAnExistingFile())
			gomega.Expect(readLines(output)).To(gomega.Equal([]string{
				"host", "cleanup", "--dry-run=false", "--force=true",
				"--allowed-backend-storage-volume-usage", percent("81").String(),
				"--allowed-backend-storage-volume-usage-margin", percent("12").String(),
				"--allowed-local-cache-volume-usage", percent("83").String(),
				"--allowed-local-cache-volume-usage-margin", percent("14").String(),
				"--backend-storage-path", "/storage",
				os.Getenv("WERF_TMP_DIR"), os.Getenv("WERF_HOME"),
			}))
		})

		ginkgo.DescribeTable("runs only when there is something to clean up",
			func(ctx ginkgo.SpecContext, orphaned bool, projectName string, localCacheUsage *units.UnitValue, expected bool) {
				if orphaned {
					makeOutdated(orphanedDir)
				}
				shouldRun, err := shouldRunAutoHostCleanup(ctx, unsupportedBackend{}, AutoHostCleanupOptions{
					ProjectName:        &projectName,
					HostCleanupOptions: HostCleanupOptions{AllowedLocalCacheVolumeUsage: localCacheUsage},
				})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(shouldRun).To(gomega.Equal(expected))
			},
			ginkgo.Entry("clean host", false, "", noLimit, false),
			ginkgo.Entry("orphaned tmp dir", true, "", noLimit, true),
			ginkgo.Entry("local cache volume over the limit", false, "", percent("0"), true),
			ginkgo.Entry("cleanup limited to a project", true, "project", percent("0"), false),
		)

		ginkgo.DescribeTable("checks the volume of the backend storage",
			func(ctx ginkgo.SpecContext, backendUsage *units.UnitValue, expected bool) {
				shouldRun, err := shouldRunAutoHostCleanup(ctx, newTestDockerServerBackend(), AutoHostCleanupOptions{
					HostCleanupOptions: HostCleanupOptions{
						BackendStoragePath:               lo.ToPtr(ginkgo.GinkgoT().TempDir()),
						AllowedBackendStorageVolumeUsage: backendUsage,
						AllowedLocalCacheVolumeUsage:     noLimit,
					},
				})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(shouldRun).To(gomega.Equal(expected))
			},
			ginkgo.Entry("within the limit", noLimit, false),
			ginkgo.Entry("over the limit", percent("0"), true),
		)

		ginkgo.It("does not fail the command when the check fails", func(ctx ginkgo.SpecContext) {
			options := AutoHostCleanupOptions{HostCleanupOptions: HostCleanupOptions{
				BackendStoragePath:           lo.ToPtr("/absent"),
				AllowedLocalCacheVolumeUsage: noLimit,
			}}
			_, err := shouldRunAutoHostCleanup(ctx, newTestDockerServerBackend(), options)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(RunAutoHostCleanup(ctx, newTestDockerServerBackend(), options)).To(gomega.Succeed())
			gomega.Consistently(output, "300ms").ShouldNot(gomega.BeAnExistingFile())
		})
	})
})

package tmp_manager

import (
	"os"
	"path/filepath"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/prashantv/gostub"

	"github.com/werf/werf/v3/pkg/werf"
)

var _ = ginkgo.Describe("image mutation tmp data", func() {
	var stubs *gostub.Stubs

	ginkgo.BeforeEach(func() {
		stubs = gostub.New()
		ginkgo.DeferCleanup(stubs.Reset)
		stubs.SetEnv("WERF_TMP_DIR", ginkgo.GinkgoT().TempDir())
		stubs.SetEnv("WERF_HOME", ginkgo.GinkgoT().TempDir())
		gomega.Expect(werf.Init("", "")).To(gomega.Succeed())
	})

	createDir := func() string {
		dir, err := TempDir("image-mutation-*")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(os.WriteFile(filepath.Join(dir, "blob"), []byte("payload"), 0o444)).To(gomega.Succeed())
		return dir
	}
	createTar := func() string {
		file, err := TempFile("werf-image-mutation-*.tar")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(file.Close()).To(gomega.Succeed())
		return file.Name()
	}

	ginkgo.DescribeTable("is collected when orphaned by a killed process",
		func(ctx ginkgo.SpecContext, create func() string, age time.Duration, shouldBeRemoved bool) {
			path := create()
			past := time.Now().Add(-age)
			gomega.Expect(os.Chtimes(path, past, past)).To(gomega.Succeed())

			shouldRun, err := ShouldRunAutoGC()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(shouldRun).To(gomega.Equal(shouldBeRemoved))
			gomega.Expect(RunGC(ctx, RunGCOptions{DryRun: true})).To(gomega.Succeed())
			gomega.Expect(path).To(gomega.BeAnExistingFile())
			gomega.Expect(RunGC(ctx, RunGCOptions{})).To(gomega.Succeed())
			if shouldBeRemoved {
				gomega.Expect(path).NotTo(gomega.BeAnExistingFile())
			} else {
				gomega.Expect(path).To(gomega.BeAnExistingFile())
			}
		},
		ginkgo.Entry("orphaned OCI store", createDir, imageMutationMaxAge+time.Hour, true),
		ginkgo.Entry("fresh OCI store", createDir, imageMutationMaxAge-time.Hour, false),
		ginkgo.Entry("orphaned tarball", createTar, imageMutationMaxAge+time.Hour, true),
		ginkgo.Entry("fresh tarball", createTar, imageMutationMaxAge-time.Hour, false),
	)

	ginkgo.DescribeTable("never removes what a matching symlink points at", func(ctx ginkgo.SpecContext, name string) {
		target := filepath.Join(ginkgo.GinkgoT().TempDir(), "data")
		gomega.Expect(os.WriteFile(target, []byte("payload"), 0o644)).To(gomega.Succeed())
		link := filepath.Join(werf.GetTmpDir(), name)
		gomega.Expect(os.Symlink(target, link)).To(gomega.Succeed())
		stubs.Stub(&timeSince, func(time.Time) time.Duration { return imageMutationMaxAge + time.Hour })

		gomega.Expect(RunGC(ctx, RunGCOptions{})).To(gomega.Succeed())
		gomega.Expect(target).To(gomega.BeARegularFile())
		gomega.Expect(link).NotTo(gomega.BeAnExistingFile())
	},
		ginkgo.Entry("OCI store", commonPrefix+"image-mutation-123"),
		ginkgo.Entry("tarball", "werf-image-mutation-123.tar"),
	)
})

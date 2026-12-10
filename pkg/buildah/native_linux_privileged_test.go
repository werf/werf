//go:build linux && buildah_privileged

package buildah

import (
	"bytes"
	"context"
	"os"
	"path/filepath"

	graphdriver "github.com/containers/storage/drivers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"

	"github.com/werf/logboek"
	"github.com/werf/werf/v2/pkg/buildah/thirdparty"
)

// Needs CAP_SYS_ADMIN and root-owned directories. Run: ginkgo -tags=buildah_privileged ./pkg/buildah
var _ = Describe("buildah overlay storage reopen", func() {
	const (
		rememberedReason  = "The storage was configured to use a mount program before and keeps using it."
		unsupportedReason = "Native OverlayFS is not supported for the storage directory."
	)

	var graphRoot, driverHome, runRoot string

	newNonOverlayfsDir := func() string {
		if _, err := os.Stat("/dev/shm"); err != nil {
			Skip("needs /dev/shm, which is not on overlayfs")
		}
		dir, err := os.MkdirTemp("/dev/shm", "werf-buildah-privileged-")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(os.RemoveAll(dir)).To(Succeed()) })

		var stat unix.Statfs_t
		Expect(unix.Statfs(dir, &stat)).To(Succeed())
		if graphdriver.FsMagic(stat.Type) == graphdriver.FsMagicOverlay {
			Skip("/dev/shm is on overlayfs")
		}

		return dir
	}

	BeforeEach(func() {
		graphRoot = newNonOverlayfsDir()
		driverHome = overlayDriverHome(graphRoot)
		Expect(os.MkdirAll(driverHome, 0o700)).To(Succeed())
		runRoot = newNonOverlayfsDir()
	})

	installFuseOverlayfs := func() string {
		binDir := GinkgoT().TempDir()
		path := filepath.Join(binDir, "fuse-overlayfs")
		// A symlink, because a script is not executable on a noexec temp dir.
		Expect(os.Symlink("/bin/sh", path)).To(Succeed())
		GinkgoT().Setenv("PATH", binDir)
		return path
	}

	captureLog := func() (context.Context, *bytes.Buffer) {
		output := &bytes.Buffer{}
		return logboek.NewContext(context.Background(), logboek.NewLogger(output, output)), output
	}

	openWithMountProgram := func(ctx context.Context, before mountProgramSnapshot, binary string) {
		store, err := openStorage(ctx, &thirdparty.StoreOptions{
			RunRoot:         runRoot,
			GraphRoot:       graphRoot,
			GraphDriverName: string(StorageDriverOverlay),
			GraphDriverOptions: []string{
				"overlay.mount_program=" + binary,
				"overlay.skip_mount_home=true",
			},
		}, before)
		Expect(err).NotTo(HaveOccurred())

		_, err = store.Shutdown(false)
		Expect(err).NotTo(HaveOccurred())
	}

	It("should warn on every open and name previous usage only from the second open", func() {
		binary := installFuseOverlayfs()

		firstCtx, firstOutput := captureLog()
		openWithMountProgram(firstCtx, takeMountProgramSnapshot(graphRoot), binary)
		Expect(firstOutput.String()).To(ContainSubstring("WARNING! Buildah storage " + graphRoot))
		Expect(firstOutput.String()).To(ContainSubstring(unsupportedReason))
		Expect(firstOutput.String()).NotTo(ContainSubstring(rememberedReason))

		secondCtx, secondOutput := captureLog()
		openWithMountProgram(secondCtx, takeMountProgramSnapshot(graphRoot), binary)
		Expect(secondOutput.String()).To(ContainSubstring("WARNING! Buildah storage " + graphRoot))
		Expect(secondOutput.String()).To(ContainSubstring(rememberedReason))
	})

	It("should stay silent for the vfs driver", func() {
		flagPath := filepath.Join(driverHome, mountProgramFlagFileName)
		Expect(os.WriteFile(flagPath, []byte("true"), 0o600)).To(Succeed())
		installFuseOverlayfs()
		ctx, output := captureLog()

		store, err := openStorage(ctx, &thirdparty.StoreOptions{
			RunRoot:         runRoot,
			GraphRoot:       graphRoot,
			GraphDriverName: string(StorageDriverVFS),
		}, takeMountProgramSnapshot(graphRoot))
		Expect(err).NotTo(HaveOccurred())
		_, err = store.Shutdown(false)
		Expect(err).NotTo(HaveOccurred())

		Expect(output.String()).To(BeEmpty())
	})

	It("should open the storage and stay silent when the flag cannot be understood", func() {
		Expect(os.WriteFile(filepath.Join(driverHome, mountProgramFlagFileName), []byte("yes"), 0o600)).To(Succeed())
		binary := installFuseOverlayfs()
		ctx, output := captureLog()

		openWithMountProgram(ctx, takeMountProgramSnapshot(graphRoot), binary)

		Expect(output.String()).To(BeEmpty())
	})
})

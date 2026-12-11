//go:build linux && buildah_privileged

package buildah

import (
	"bytes"
	"context"
	"os"
	"path/filepath"

	"github.com/containers/storage"
	graphdriver "github.com/containers/storage/drivers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"

	"github.com/werf/logboek"
	"github.com/werf/werf/v2/pkg/buildah/thirdparty"
)

// Requires CAP_SYS_ADMIN: run in a container started with --privileged, as root:
// TASK_X_REMOTE_TASKFILES=1 task test:unit paths=./pkg/buildah -- -tags="dfrunsecurity dfrunnetwork dfrunmount dfssh containers_image_openpgp osusergo exclude_graphdriver_devicemapper netgo no_devmapper static_build cni buildah_privileged"
var _ = Describe("buildah overlay storage reopen", func() {
	const (
		rememberedReason = "The storage was configured to use a mount program before and keeps using it."
		cachedReason     = "The native OverlayFS check failed, in this run or earlier, so the storage was set up with fuse-overlayfs and keeps using it."
	)

	var graphRoot, runRoot string
	var paths nativeStorePaths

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
		runRoot = newNonOverlayfsDir()
		paths = nativeStorePaths{RunRoot: runRoot, GraphRoot: graphRoot}
		// Recorded in both run root directories, so the driver also falls back to fuse-overlayfs on its own.
		for _, dir := range []string{runRoot, filepath.Join(runRoot, string(StorageDriverOverlay))} {
			Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, overlayCheckFailureFileName), []byte("kernel does not support overlay fs"), 0o600)).To(Succeed())
		}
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

	closeStore := func(store storage.Store) {
		_, err := store.Shutdown(false)
		Expect(err).NotTo(HaveOccurred())
		store.Free()
	}

	It("should reopen with a new store instance and name the configured mount program", func() {
		binary := installFuseOverlayfs()

		firstCtx, firstOutput := captureLog()
		first, err := openNativeStorage(firstCtx, paths, StorageDriverOverlay)
		Expect(err).NotTo(HaveOccurred())
		closeStore(first)
		Expect(firstOutput.String()).To(ContainSubstring("WARNING! Buildah storage " + graphRoot))
		Expect(firstOutput.String()).To(ContainSubstring(cachedReason))
		Expect(firstOutput.String()).NotTo(ContainSubstring(rememberedReason))

		secondCtx, secondOutput := captureLog()
		second, err := openNativeStorage(secondCtx, paths, StorageDriverOverlay)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(closeStore, second)
		Expect(second).NotTo(BeIdenticalTo(first))
		Expect(second.GraphOptions()).To(ContainElement("overlay.mount_program=" + binary))
		Expect(secondOutput.String()).To(ContainSubstring("WARNING! Buildah storage " + graphRoot))
		Expect(secondOutput.String()).To(ContainSubstring(rememberedReason))
	})

	It("should stay silent for the vfs driver", func() {
		driverHome := overlayDriverHome(graphRoot)
		Expect(os.MkdirAll(driverHome, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(driverHome, mountProgramFlagFileName), []byte("true"), 0o600)).To(Succeed())
		installFuseOverlayfs()
		ctx, output := captureLog()

		store, err := openStorage(ctx, &thirdparty.StoreOptions{
			RunRoot:         runRoot,
			GraphRoot:       graphRoot,
			GraphDriverName: string(StorageDriverVFS),
		}, takeMountProgramSnapshot(graphRoot))
		Expect(err).NotTo(HaveOccurred())
		closeStore(store)

		Expect(output.String()).To(BeEmpty())
	})

	It("should open the storage and stay silent when the flag cannot be understood", func() {
		driverHome := overlayDriverHome(graphRoot)
		Expect(os.MkdirAll(driverHome, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(driverHome, mountProgramFlagFileName), []byte("yes"), 0o600)).To(Succeed())
		installFuseOverlayfs()
		ctx, output := captureLog()

		store, err := openNativeStorage(ctx, paths, StorageDriverOverlay)
		Expect(err).NotTo(HaveOccurred())
		closeStore(store)

		Expect(output.String()).To(BeEmpty())
	})
})

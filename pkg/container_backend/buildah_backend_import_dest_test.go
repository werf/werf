package container_backend

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	copyrec "github.com/werf/copy-recurse"
)

var _ = Describe("BuildahBackend dependency import destination resolution", func() {
	It("resolves a directory source into a relative symlink destination under the root mount", func() {
		root := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755))
		require.NoError(GinkgoT(), os.Symlink("usr/bin", filepath.Join(root, "bin")))

		src := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(src, "myapp"), []byte("hello"), 0o755))

		dest, err := resolveContainerRootPath(root, "bin")
		Expect(err).ToNot(HaveOccurred())
		absTo, err := normalizeDependencyImportDestination(src, dest)
		Expect(err).ToNot(HaveOccurred())
		Expect(absTo).To(Equal(filepath.Join(root, "usr", "bin")))
	})

	It("resolves a file source into a relative symlink destination under the root mount", func() {
		root := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755))
		require.NoError(GinkgoT(), os.Symlink("usr/bin", filepath.Join(root, "bin")))

		srcDir := GinkgoT().TempDir()
		srcFile := filepath.Join(srcDir, "myapp")
		require.NoError(GinkgoT(), os.WriteFile(srcFile, []byte("hello"), 0o755))

		dest, err := resolveContainerRootPath(root, "bin")
		Expect(err).ToNot(HaveOccurred())
		absTo, err := normalizeDependencyImportDestination(srcFile, dest)
		Expect(err).ToNot(HaveOccurred())
		Expect(absTo).To(Equal(filepath.Join(root, "usr", "bin", "myapp")))
	})

	It("anchors an absolute symlink destination target under the root mount", func() {
		root := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755))
		require.NoError(GinkgoT(), os.Symlink("/usr/bin", filepath.Join(root, "bin")))

		src := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(src, "myapp"), []byte("hello"), 0o755))

		dest, err := resolveContainerRootPath(root, "bin")
		Expect(err).ToNot(HaveOccurred())
		absTo, err := normalizeDependencyImportDestination(src, dest)
		Expect(err).ToNot(HaveOccurred())
		Expect(absTo).To(Equal(filepath.Join(root, "usr", "bin")))
	})

	It("leaves a non-symlink directory destination unchanged", func() {
		root := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "opt"), 0o755))

		src := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(src, "myapp"), []byte("hello"), 0o755))

		dest, err := resolveContainerRootPath(root, "opt")
		Expect(err).ToNot(HaveOccurred())
		absTo, err := normalizeDependencyImportDestination(src, dest)
		Expect(err).ToNot(HaveOccurred())
		Expect(absTo).To(Equal(dest))
	})

	// A symlink pointing above the container root is resolved the way the kernel would
	// resolve it inside the container: the leading ".." is clamped at the root, so
	// /bin -> ../outside lands on /outside of that same container. Resolution must not
	// reach the host filesystem, and it must not be rejected either — such a layout is
	// legal inside an image.
	It("resolves a destination symlink pointing above the root against the root itself", func() {
		base := GinkgoT().TempDir()
		root := filepath.Join(base, "root")
		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(base, "outside"), 0o755))
		require.NoError(GinkgoT(), os.MkdirAll(root, 0o755))
		require.NoError(GinkgoT(), os.Symlink("../outside", filepath.Join(root, "bin")))

		absTo, err := resolveContainerRootPath(root, "bin")
		Expect(err).ToNot(HaveOccurred())
		Expect(absTo).To(Equal(filepath.Join(root, "outside")))
		Expect(absTo).To(HavePrefix(root + string(filepath.Separator)))
		Expect(absTo).ToNot(Equal(filepath.Join(base, "outside")))
	})

	DescribeTable("replaces an image symlink at a file import destination without following it",
		func(sourceIsSymlink bool, imageLinkTarget func(hostDir string) string) {
			root := GinkgoT().TempDir()
			hostDir := GinkgoT().TempDir()
			require.NoError(GinkgoT(), os.WriteFile(filepath.Join(hostDir, "keep"), []byte("host"), 0o644))
			require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "opt", "myapp"), 0o755))
			require.NoError(GinkgoT(), os.WriteFile(filepath.Join(root, "opt", "myapp", "keep"), []byte("image"), 0o644))
			require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755))
			require.NoError(GinkgoT(), os.Symlink(imageLinkTarget(hostDir), filepath.Join(root, "usr", "bin", "myapp")))

			srcFile := filepath.Join(GinkgoT().TempDir(), "myapp")
			if sourceIsSymlink {
				require.NoError(GinkgoT(), os.Symlink("../lib/myapp", srcFile))
			} else {
				require.NoError(GinkgoT(), os.WriteFile(srcFile, []byte("hello"), 0o755))
			}

			dest, err := resolveContainerRootPath(root, "/usr/bin")
			Expect(err).ToNot(HaveOccurred())
			absTo, err := normalizeDependencyImportDestination(srcFile, dest)
			Expect(err).ToNot(HaveOccurred())
			Expect(absTo).To(Equal(filepath.Join(root, "usr", "bin", "myapp")))

			copyRec, err := copyrec.New(srcFile, absTo, copyrec.Options{})
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(context.Background())).To(Succeed())

			if sourceIsSymlink {
				Expect(os.Readlink(absTo)).To(Equal("../lib/myapp"))
			} else {
				info, err := os.Lstat(absTo)
				Expect(err).ToNot(HaveOccurred())
				Expect(info.Mode().IsRegular()).To(BeTrue())
				Expect(os.ReadFile(absTo)).To(BeEquivalentTo("hello"))
			}
			Expect(os.ReadFile(filepath.Join(hostDir, "keep"))).To(BeEquivalentTo("host"))
			Expect(os.ReadFile(filepath.Join(root, "opt", "myapp", "keep"))).To(BeEquivalentTo("image"))
		},
		Entry("file over an absolute symlink to a directory outside the container root", false, func(hostDir string) string { return hostDir }),
		Entry("symlink over an absolute symlink to a directory outside the container root", true, func(hostDir string) string { return hostDir }),
		Entry("file over a relative symlink to a directory in the image", false, func(string) string { return "../../opt/myapp" }),
	)
})

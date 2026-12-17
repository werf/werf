package container_backend

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	copyrec "github.com/werf/copy-recurse"
	"github.com/werf/werf/v3/pkg/buildah"
	"github.com/werf/werf/v3/test/pkg/buildahstub"
)

// importSourceBuildah mounts every container at rootMount, which stands for the root of the image an
// import is taken from.
type importSourceBuildah struct {
	buildahstub.BuildahStub
	rootMount string
}

func (b *importSourceBuildah) Mount(context.Context, string, buildah.MountOpts) (string, error) {
	return b.rootMount, nil
}

// importSymlinkFixture is a container root two directories below base, an image to import /out/bin/tool
// from, and directories on the build host that a symlink of the container root resolved on the host
// would lead to.
type importSymlinkFixture struct {
	root, sourceRoot, hostDir, hostUsrBin string
}

// newImportSymlinkFixture creates the symlinks of imageLinks in the container root. HOST in a path stands
// for the build host directory.
func newImportSymlinkFixture(imageLinks map[string]string) importSymlinkFixture {
	base := GinkgoT().TempDir()
	f := importSymlinkFixture{
		root:       filepath.Join(base, "sysroot", "root"),
		sourceRoot: GinkgoT().TempDir(),
		hostDir:    filepath.Join(base, "host"),
		hostUsrBin: filepath.Join(base, "usr", "bin"),
	}

	for _, dir := range []string{f.hostDir, f.hostUsrBin, filepath.Join(f.root, "usr", "bin"), filepath.Join(f.sourceRoot, "out", "bin")} {
		require.NoError(GinkgoT(), os.MkdirAll(dir, 0o755))
	}
	require.NoError(GinkgoT(), os.WriteFile(filepath.Join(f.root, "usr", "bin", "keep"), []byte("image"), 0o644))
	require.NoError(GinkgoT(), os.WriteFile(filepath.Join(f.sourceRoot, "out", "bin", "tool"), []byte("imported"), 0o755))
	for link, target := range imageLinks {
		require.NoError(GinkgoT(), os.Symlink(f.path(target), filepath.Join(f.root, link)))
	}

	return f
}

func (f importSymlinkFixture) path(path string) string {
	return strings.ReplaceAll(path, "HOST", f.hostDir)
}

func (f importSymlinkFixture) importFromSource(spec DependencyImportSpec) error {
	spec.ImageName = "source"
	backend := NewBuildahBackend(&importSourceBuildah{rootMount: f.sourceRoot}, BuildahBackendOptions{})
	return backend.applyDependenciesImports(context.Background(), &containerDesc{RootMount: f.root}, []DependencyImportSpec{spec}, CommonOpts{})
}

func (f importSymlinkFixture) expectHostDirsUntouched() {
	for _, dir := range []string{f.hostDir, f.hostUsrBin} {
		entries, err := os.ReadDir(dir)
		Expect(err).ToNot(HaveOccurred())
		Expect(entries).To(BeEmpty())
	}
}

var _ = Describe("BuildahBackend dependency import destination resolution", func() {
	It("resolves a directory source into a relative symlink destination under the root mount", func() {
		root := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755))
		require.NoError(GinkgoT(), os.Symlink("usr/bin", filepath.Join(root, "bin")))

		src := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(src, "myapp"), []byte("hello"), 0o755))

		absTo, err := dependencyImportDestination(root, src, "bin")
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

		absTo, err := dependencyImportDestination(root, srcFile, "bin")
		Expect(err).ToNot(HaveOccurred())
		Expect(absTo).To(Equal(filepath.Join(root, "usr", "bin", "myapp")))
	})

	It("anchors an absolute symlink destination target under the root mount", func() {
		root := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755))
		require.NoError(GinkgoT(), os.Symlink("/usr/bin", filepath.Join(root, "bin")))

		src := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(src, "myapp"), []byte("hello"), 0o755))

		absTo, err := dependencyImportDestination(root, src, "bin")
		Expect(err).ToNot(HaveOccurred())
		Expect(absTo).To(Equal(filepath.Join(root, "usr", "bin")))
	})

	It("leaves a non-symlink directory destination unchanged", func() {
		root := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "opt"), 0o755))

		src := GinkgoT().TempDir()
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(src, "myapp"), []byte("hello"), 0o755))

		absTo, err := dependencyImportDestination(root, src, "opt")
		Expect(err).ToNot(HaveOccurred())
		Expect(absTo).To(Equal(filepath.Join(root, "opt")))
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

			srcDir := GinkgoT().TempDir()
			srcFile := filepath.Join(srcDir, "myapp")
			if sourceIsSymlink {
				// The source symlink points at an existing directory, so it must not be stat-ed as one.
				require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(srcDir, "lib", "myapp"), 0o755))
				require.NoError(GinkgoT(), os.Symlink("lib/myapp", srcFile))
			} else {
				require.NoError(GinkgoT(), os.WriteFile(srcFile, []byte("hello"), 0o755))
			}

			absTo, err := dependencyImportDestination(root, srcFile, "/usr/bin")
			Expect(err).ToNot(HaveOccurred())
			Expect(absTo).To(Equal(filepath.Join(root, "usr", "bin", "myapp")))

			copyRec, err := copyrec.New(srcFile, absTo, copyrec.Options{DestRoot: root})
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(context.Background())).To(Succeed())

			if sourceIsSymlink {
				Expect(os.Readlink(absTo)).To(Equal("lib/myapp"))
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

	DescribeTable("replaces an image symlink at an explicit file import destination without following it",
		func(sourceIsSymlink bool, imageLinkTarget string) {
			root := GinkgoT().TempDir()
			require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "opt"), 0o755))
			require.NoError(GinkgoT(), os.WriteFile(filepath.Join(root, "opt", "current"), []byte("original"), 0o644))
			require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(root, "app"), 0o755))
			require.NoError(GinkgoT(), os.Symlink(imageLinkTarget, filepath.Join(root, "app", "tool")))

			srcDir := GinkgoT().TempDir()
			srcFile := filepath.Join(srcDir, "tool")
			if sourceIsSymlink {
				// The source symlink points at an existing directory, so it must not be stat-ed as one.
				require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(srcDir, "lib", "tool"), 0o755))
				require.NoError(GinkgoT(), os.Symlink("lib/tool", srcFile))
			} else {
				require.NoError(GinkgoT(), os.WriteFile(srcFile, []byte("imported"), 0o755))
			}

			absTo, err := dependencyImportDestination(root, srcFile, "/app/tool")
			Expect(err).ToNot(HaveOccurred())
			Expect(absTo).To(Equal(filepath.Join(root, "app", "tool")))

			copyRec, err := copyrec.New(srcFile, absTo, copyrec.Options{DestRoot: root})
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(context.Background())).To(Succeed())

			if sourceIsSymlink {
				Expect(os.Readlink(absTo)).To(Equal("lib/tool"))
			} else {
				info, err := os.Lstat(absTo)
				Expect(err).ToNot(HaveOccurred())
				Expect(info.Mode().IsRegular()).To(BeTrue())
				Expect(os.ReadFile(absTo)).To(BeEquivalentTo("imported"))
			}
			Expect(os.ReadFile(filepath.Join(root, "opt", "current"))).To(BeEquivalentTo("original"))
		},
		Entry("file over a relative symlink to a file", false, "../opt/current"),
		Entry("file over an absolute symlink to a file", false, "/opt/current"),
		Entry("file over a dangling symlink", false, "../opt/missing"),
		Entry("symlink over a symlink to a file", true, "../opt/current"),
	)

	DescribeTable("leaves out excluded paths inside a matched directory of an import",
		func(includePaths, excludePaths, wantCopied, wantSkipped []string) {
			src := GinkgoT().TempDir()
			for _, file := range append(slices.Clone(wantCopied), wantSkipped...) {
				require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(src, filepath.Dir(file)), 0o755))
				require.NoError(GinkgoT(), os.WriteFile(filepath.Join(src, file), []byte(file), 0o644))
			}
			dest := filepath.Join(GinkgoT().TempDir(), "dest")

			copyRec, err := copyrec.New(src, dest, dependencyImportCopyOptions(src, includePaths, excludePaths, nil, nil))
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(context.Background())).To(Succeed())

			for _, file := range wantCopied {
				Expect(filepath.Join(dest, file)).To(BeARegularFile())
			}
			for _, file := range wantSkipped {
				Expect(filepath.Join(dest, file)).ToNot(BeAnExistingFile())
			}
		},
		Entry("excluded file in a directory", nil, []string{"lib/skip"}, []string{"lib/ok", "top"}, []string{"lib/skip"}),
		Entry("excluded directory", nil, []string{"skip"}, []string{"lib/ok", "top"}, []string{"skip/file"}),
		Entry("excluded glob in nested directories", nil, []string{"**/*.log"}, []string{"lib/ok", "lib/sub/ok"}, []string{"lib/a.log", "lib/sub/b.log"}),
		Entry("excluded file in an included directory 12 levels deep", []string{"d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12"}, []string{"d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12/skip"}, []string{"d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12/ok"}, []string{"d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12/skip"}),
	)

	DescribeTable("keeps a matched directory of an import when nothing inside it is copied",
		func(includePaths, excludePaths, srcDirs, srcFiles, wantDirs, wantAbsent []string) {
			src := GinkgoT().TempDir()
			for _, dir := range srcDirs {
				require.NoError(GinkgoT(), os.Mkdir(filepath.Join(src, dir), 0o755))
				require.NoError(GinkgoT(), os.Chmod(filepath.Join(src, dir), 0o750))
			}
			for _, file := range srcFiles {
				require.NoError(GinkgoT(), os.WriteFile(filepath.Join(src, file), []byte(file), 0o644))
			}
			dest := filepath.Join(GinkgoT().TempDir(), "dest")

			copyRec, err := copyrec.New(src, dest, dependencyImportCopyOptions(src, includePaths, excludePaths, nil, nil))
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(context.Background())).To(Succeed())

			for _, dir := range wantDirs {
				info, err := os.Lstat(filepath.Join(dest, dir))
				Expect(err).ToNot(HaveOccurred())
				Expect(info.Mode()).To(Equal(os.ModeDir | 0o750))
			}
			for _, path := range wantAbsent {
				Expect(filepath.Join(dest, path)).ToNot(BeAnExistingFile())
			}
		},
		Entry("empty directory and directory of excluded files with an excluded glob", nil, []string{"**/*.log"}, []string{"empty", "logs"}, []string{"logs/a.log"}, []string{"empty", "logs"}, []string{"logs/a.log"}),
		Entry("included empty directory with an excluded path inside", []string{"runtime", "tool"}, []string{"runtime/debug.log"}, []string{"runtime"}, []string{"tool"}, []string{"runtime"}, nil),
		Entry("included empty directories with a deeper included path", []string{"app", "app/sub/file"}, nil, []string{"app", "app/sub"}, nil, []string{"app", "app/sub"}, nil),
		Entry("directory only walked through for an included glob", []string{"**/*.txt"}, nil, []string{"none"}, []string{"none/a.log"}, nil, []string{"none"}),
	)

	DescribeTable("copies an imported directory through an image symlink to a directory, keeping the symlink",
		func(imageLinks map[string]string, wantToolDir string, includePaths []string) {
			f := newImportSymlinkFixture(imageLinks)
			// The directory an absolute symlink to the build host directory leads to inside the container root.
			require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(f.root, f.hostDir), 0o755))

			Expect(f.importFromSource(DependencyImportSpec{FromPath: "/out", ToPath: "/", IncludePaths: includePaths})).To(Succeed())

			Expect(os.Readlink(filepath.Join(f.root, "bin"))).To(Equal(f.path(imageLinks["bin"])))
			Expect(os.ReadFile(filepath.Join(f.root, f.path(wantToolDir), "tool"))).To(BeEquivalentTo("imported"))
			Expect(os.ReadFile(filepath.Join(f.root, "usr", "bin", "keep"))).To(BeEquivalentTo("image"))
			f.expectHostDirsUntouched()
		},
		Entry("relative symlink", map[string]string{"bin": "usr/bin"}, "usr/bin", nil),
		Entry("relative symlink, with includePaths", map[string]string{"bin": "usr/bin"}, "usr/bin", []string{"bin/tool"}),
		Entry("chain of symlinks", map[string]string{"bin": "sbin", "sbin": "usr/bin"}, "usr/bin", nil),
		Entry("symlink leading above the container root", map[string]string{"bin": "../../usr/bin"}, "usr/bin", nil),
		Entry("absolute symlink", map[string]string{"bin": "HOST"}, "HOST", nil),
	)

	DescribeTable("replaces an image symlink that leads to no directory in the container root with an imported directory",
		func(imageLinks map[string]string) {
			f := newImportSymlinkFixture(imageLinks)

			Expect(f.importFromSource(DependencyImportSpec{FromPath: "/out", ToPath: "/"})).To(Succeed())

			info, err := os.Lstat(filepath.Join(f.root, "bin"))
			Expect(err).ToNot(HaveOccurred())
			Expect(info.IsDir()).To(BeTrue())
			Expect(os.ReadFile(filepath.Join(f.root, "bin", "tool"))).To(BeEquivalentTo("imported"))
			Expect(os.ReadFile(filepath.Join(f.root, "usr", "bin", "keep"))).To(BeEquivalentTo("image"))
			f.expectHostDirsUntouched()
		},
		Entry("symlink loop", map[string]string{"bin": "loop", "loop": "bin"}),
		Entry("dangling symlink", map[string]string{"bin": "missing"}),
		Entry("symlink to a file", map[string]string{"bin": "usr/bin/keep"}),
		Entry(`symlink to a directory through ".." of a missing path`, map[string]string{"bin": "missing/../usr/bin"}),
		Entry("absolute symlink to a directory that is only on the build host", map[string]string{"bin": "HOST"}),
	)

	It("copies an imported directory below the container root through an absolute image symlink, with includePaths", func() {
		// /app/bin leads to /usr/bin of the image: the symlink is resolved from the container root, not from the
		// import destination.
		f := newImportSymlinkFixture(nil)
		require.NoError(GinkgoT(), os.Mkdir(filepath.Join(f.root, "app"), 0o755))
		require.NoError(GinkgoT(), os.Symlink("/usr/bin", filepath.Join(f.root, "app", "bin")))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(f.sourceRoot, "out", "bin", "other"), []byte("not included"), 0o644))

		Expect(f.importFromSource(DependencyImportSpec{FromPath: "/out", ToPath: "/app", IncludePaths: []string{"bin/tool"}})).To(Succeed())

		Expect(os.Readlink(filepath.Join(f.root, "app", "bin"))).To(Equal("/usr/bin"))
		Expect(os.ReadFile(filepath.Join(f.root, "usr", "bin", "tool"))).To(BeEquivalentTo("imported"))
		Expect(filepath.Join(f.root, "usr", "bin", "other")).ToNot(BeAnExistingFile())
		Expect(os.ReadFile(filepath.Join(f.root, "usr", "bin", "keep"))).To(BeEquivalentTo("image"))
		f.expectHostDirsUntouched()
	})

	It("copies an imported file to a path under an image symlink to a directory, keeping the symlink", func() {
		f := newImportSymlinkFixture(map[string]string{"bin": "usr/bin"})

		Expect(f.importFromSource(DependencyImportSpec{FromPath: "/out/bin/tool", ToPath: "/bin/tool"})).To(Succeed())

		Expect(os.Readlink(filepath.Join(f.root, "bin"))).To(Equal("usr/bin"))
		Expect(os.ReadFile(filepath.Join(f.root, "usr", "bin", "tool"))).To(BeEquivalentTo("imported"))
	})
})

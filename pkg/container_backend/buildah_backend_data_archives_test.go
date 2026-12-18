package container_backend

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	copyrec "github.com/werf/copy-recurse"
	"github.com/werf/werf/v3/pkg/logging"
	"github.com/werf/werf/v3/pkg/werf"
)

var _ = Describe("BuildahBackend data archives", func() {
	BeforeEach(func() {
		Expect(werf.Init(GinkgoT().TempDir(), "")).To(Succeed())
	})

	It("parentDirsWithin lists ancestors created implicitly by a patch archive", func() {
		Expect(parentDirsWithin("/app", "/app/nested/deeper/new-file")).To(Equal([]string{"/app/nested", "/app/nested/deeper"}))
		Expect(parentDirsWithin("/app", "/app/file")).To(BeEmpty())
		Expect(parentDirsWithin("/app", "/other/file")).To(BeEmpty())
		Expect(parentDirsWithin("/", "/bin/sub/file")).To(Equal([]string{"/bin", "/bin/sub"}))
	})

	It("extractTarWithChown applies ownership to extracted archive entries", func() {
		dstDir := GinkgoT().TempDir()
		preExistingDir := filepath.Join(dstDir, "preexisting")
		Expect(os.MkdirAll(preExistingDir, 0o755)).To(Succeed())

		uid, gid := testChownableOwnership()

		archiveData := newTestTarArchive(map[string]string{"newfile.txt": "content"})
		err := extractTarWithChown(archiveData, dstDir, "/", &uid, &gid)

		Expect(err).ToNot(HaveOccurred())
		assertOwnership(filepath.Join(dstDir, "newfile.txt"), uid, gid)
	})

	It("extractTarWithChown works without ownership when uid/gid are nil", func() {
		dstDir := GinkgoT().TempDir()
		archiveData := newTestTarArchive(map[string]string{"file.txt": "data"})

		Expect(extractTarWithChown(archiveData, dstDir, "/", nil, nil)).To(Succeed())

		data, err := os.ReadFile(filepath.Join(dstDir, "file.txt"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("data"))
	})

	It("applyDataArchives extracts and applies string owner/group", func(ctx SpecContext) {
		var testCtx context.Context = logging.WithLogger(ctx)
		rootMount := GinkgoT().TempDir()
		uid, gid := testChownableOwnership()
		Expect(os.MkdirAll(filepath.Join(rootMount, "etc"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(rootMount, "etc", "passwd"), fmt.Appendf(nil, "gitlab:x:%d:%d::/home/gitlab:/bin/sh\n", uid, gid), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(rootMount, "etc", "group"), fmt.Appendf(nil, "gitlab:x:%d:\n", gid), 0o644)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(rootMount, "app"), 0o755)).To(Succeed())

		archiveReader := newTestTarArchive(map[string]string{"README.md": "content"})
		backend := &BuildahBackend{}

		err := backend.applyDataArchives(testCtx, &containerDesc{RootMount: rootMount}, []DataArchiveSpec{{
			Archive: archiveReader,
			Type:    DirectoryArchive,
			To:      "/app",
			Owner:   "gitlab",
			Group:   "gitlab",
		}})

		Expect(err).ToNot(HaveOccurred())
		data, err := os.ReadFile(filepath.Join(rootMount, "app", "README.md"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("content"))
		assertOwnership(filepath.Join(rootMount, "app", "README.md"), uid, gid)
	})

	It("applyDataArchives without owner/group does not chown", func(ctx SpecContext) {
		var testCtx context.Context = logging.WithLogger(ctx)
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "app"), 0o755)).To(Succeed())

		archiveReader := newTestTarArchive(map[string]string{"file.txt": "data"})
		backend := &BuildahBackend{}

		Expect(backend.applyDataArchives(testCtx, &containerDesc{RootMount: rootMount}, []DataArchiveSpec{{
			Archive: archiveReader,
			Type:    DirectoryArchive,
			To:      "/app",
		}})).To(Succeed())

		data, err := os.ReadFile(filepath.Join(rootMount, "app", "file.txt"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("data"))
	})

	It("applyDataArchives resolves absolute symlink destination against container root", func(ctx SpecContext) {
		var testCtx context.Context = logging.WithLogger(ctx)
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "usr", "bin"), 0o755)).To(Succeed())
		Expect(os.Symlink("/usr/bin", filepath.Join(rootMount, "bin"))).To(Succeed())

		archiveReader := newTestTarArchive(map[string]string{"gotestsum": "binary"})
		backend := &BuildahBackend{}

		Expect(backend.applyDataArchives(testCtx, &containerDesc{RootMount: rootMount}, []DataArchiveSpec{{
			Archive: archiveReader,
			Type:    DirectoryArchive,
			To:      "/bin",
		}})).To(Succeed())

		data, err := os.ReadFile(filepath.Join(rootMount, "usr", "bin", "gotestsum"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("binary"))
	})

	DescribeTable("extractTarWithChown keeps archive entries inside the container root",
		func(hdr tar.Header, expectedRelPath string, redirectedIntoRoot bool, prepareRoot func(rootMount, hostDir string)) {
			if runtime.GOOS == "windows" {
				Skip("skip on windows")
			}
			rootMount := GinkgoT().TempDir()
			hostDir := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(hostDir, "victim"), []byte("host"), 0o644)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(rootMount, "app"), 0o755)).To(Succeed())
			prepareRoot(rootMount, hostDir)

			Expect(extractTarWithChown(newTestTarArchiveFromHeader(hdr, "archive"), rootMount, "/app", nil, nil)).To(Succeed())

			hostEntries, err := os.ReadDir(hostDir)
			Expect(err).ToNot(HaveOccurred())
			Expect(hostEntries).To(HaveLen(1))
			data, err := os.ReadFile(filepath.Join(hostDir, "victim"))
			Expect(err).ToNot(HaveOccurred())
			Expect(string(data)).To(Equal("host"))

			expectedPath := filepath.Join(rootMount, expectedRelPath)
			if redirectedIntoRoot {
				expectedPath = filepath.Join(rootMount, hostDir, expectedRelPath)
			}
			_, err = os.Lstat(expectedPath)
			Expect(err).ToNot(HaveOccurred())
			if hdr.Typeflag == tar.TypeReg {
				data, err = os.ReadFile(expectedPath)
				Expect(err).ToNot(HaveOccurred())
				Expect(string(data)).To(Equal("archive"))
			}
		},
		Entry("file under a parent absolute symlink", tar.Header{Name: "link/victim", Typeflag: tar.TypeReg, Mode: 0o644}, "victim", true, symlinkAppLinkToHostDir),
		Entry("file that is itself an absolute symlink", tar.Header{Name: "victim", Typeflag: tar.TypeReg, Mode: 0o644}, "victim", true, func(rootMount, hostDir string) {
			Expect(os.Symlink(filepath.Join(hostDir, "victim"), filepath.Join(rootMount, "app", "victim"))).To(Succeed())
		}),
		Entry("file name escaping with dot-dot", tar.Header{Name: "../../../../../../../../victim", Typeflag: tar.TypeReg, Mode: 0o644}, "victim", false, func(string, string) {}),
		Entry("directory under a parent absolute symlink", tar.Header{Name: "link/sub/", Typeflag: tar.TypeDir, Mode: 0o755}, "sub", true, symlinkAppLinkToHostDir),
		Entry("symlink under a parent absolute symlink", tar.Header{Name: "link/ln", Typeflag: tar.TypeSymlink, Linkname: "target"}, "ln", true, symlinkAppLinkToHostDir),
	)

	It("extractTarWithChown chowns image symlinks on the entry path, not their targets", func() {
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "usr", "bin"), 0o755)).To(Succeed())
		Expect(os.Symlink("/usr/bin", filepath.Join(rootMount, "bin"))).To(Succeed())
		usrGID, usrBinGID := statGID(filepath.Join(rootMount, "usr")), statGID(filepath.Join(rootMount, "usr", "bin"))
		uid, gid := testChownableOwnership()
		skipUnlessGIDDiffers(gid, usrBinGID)

		archive := newTestTarArchiveFromHeaders(
			tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755},
			tar.Header{Name: "bin/mytool", Typeflag: tar.TypeReg, Mode: 0o755},
		)
		Expect(extractTarWithChown(archive, rootMount, "/", &uid, &gid)).To(Succeed())

		assertOwnership(filepath.Join(rootMount, "bin"), uid, gid)
		assertOwnership(filepath.Join(rootMount, "usr", "bin", "mytool"), uid, gid)
		Expect(statGID(filepath.Join(rootMount, "usr"))).To(Equal(usrGID))
		Expect(statGID(filepath.Join(rootMount, "usr", "bin"))).To(Equal(usrBinGID))
	})

	It("extractTarWithChown does not chown host paths through an absolute symlink in a parent directory", func() {
		rootMount := GinkgoT().TempDir()
		hostDir := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(hostDir, "sub"), 0o755)).To(Succeed())
		hostSubGID := statGID(filepath.Join(hostDir, "sub"))
		Expect(os.MkdirAll(filepath.Join(rootMount, "app"), 0o755)).To(Succeed())
		Expect(os.Symlink(hostDir, filepath.Join(rootMount, "app", "link"))).To(Succeed())
		_, gid := testChownableOwnership()
		skipUnlessGIDDiffers(gid, hostSubGID)

		archive := newTestTarArchiveFromHeaders(tar.Header{Name: "link/sub/file", Typeflag: tar.TypeReg, Mode: 0o644})
		Expect(extractTarWithChown(archive, rootMount, "/app", nil, &gid)).To(Succeed())

		Expect(statGID(filepath.Join(hostDir, "sub"))).To(Equal(hostSubGID))
		Expect(statGID(filepath.Join(rootMount, "app", "link"))).To(Equal(gid))
		Expect(statGID(filepath.Join(rootMount, hostDir, "sub"))).To(Equal(gid))
		Expect(statGID(filepath.Join(rootMount, hostDir, "sub", "file"))).To(Equal(gid))
	})

	DescribeTable("applyDataArchives replaces a file archive destination that is an image symlink and leaves its target alone",
		func(linkTarget string, entry tar.Header) {
			ctx := logging.WithLogger(context.Background())
			rootMount := GinkgoT().TempDir()
			defaultsDir := filepath.Join(rootMount, "opt", "defaults")
			defaultFiles := []string{"app.conf", "real.conf"}
			Expect(os.MkdirAll(filepath.Join(rootMount, "etc"), 0o755)).To(Succeed())
			Expect(os.MkdirAll(defaultsDir, 0o755)).To(Succeed())
			for _, name := range defaultFiles {
				Expect(os.WriteFile(filepath.Join(defaultsDir, name), []byte("default "+name), 0o644)).To(Succeed())
			}
			appConf := filepath.Join(rootMount, "etc", "app.conf")
			Expect(os.Symlink(linkTarget, appConf)).To(Succeed())
			defaultsGID := statGID(defaultsDir)
			_, gid := testChownableOwnership()
			Expect(os.WriteFile(filepath.Join(rootMount, "etc", "group"), fmt.Appendf(nil, "app:x:%d:\n", gid), 0o644)).To(Succeed())

			Expect((&BuildahBackend{}).applyDataArchives(ctx, &containerDesc{RootMount: rootMount}, []DataArchiveSpec{{
				Archive: newTestTarArchiveFromHeader(entry, "from git"),
				Type:    FileArchive,
				To:      "/etc/app.conf",
				Group:   "app",
			}})).To(Succeed())

			if entry.Typeflag == tar.TypeSymlink {
				Expect(os.Readlink(appConf)).To(Equal(entry.Linkname))
			} else {
				info, err := os.Lstat(appConf)
				Expect(err).ToNot(HaveOccurred())
				Expect(info.Mode().IsRegular()).To(BeTrue())
				data, err := os.ReadFile(appConf)
				Expect(err).ToNot(HaveOccurred())
				Expect(string(data)).To(Equal("from git"))
			}
			for _, name := range defaultFiles {
				data, err := os.ReadFile(filepath.Join(defaultsDir, name))
				Expect(err).ToNot(HaveOccurred())
				Expect(string(data)).To(Equal("default " + name))
			}

			skipUnlessGIDDiffers(gid, defaultsGID)
			Expect(statGID(appConf)).To(Equal(gid))
			Expect(statGID(defaultsDir)).To(Equal(defaultsGID))
			for _, name := range defaultFiles {
				Expect(statGID(filepath.Join(defaultsDir, name))).To(Equal(defaultsGID))
			}
		},
		Entry("file over a symlink to a file with the same name", "../opt/defaults/app.conf", tar.Header{Name: "app.conf", Typeflag: tar.TypeReg, Mode: 0o644}),
		Entry("file over a symlink to a file with another name", "../opt/defaults/real.conf", tar.Header{Name: "app.conf", Typeflag: tar.TypeReg, Mode: 0o644}),
		Entry("file over an absolute symlink to a file", "/opt/defaults/real.conf", tar.Header{Name: "app.conf", Typeflag: tar.TypeReg, Mode: 0o644}),
		Entry("file over a symlink to a directory", "../opt/defaults", tar.Header{Name: "app.conf", Typeflag: tar.TypeReg, Mode: 0o644}),
		Entry("file over a dangling symlink", "../opt/defaults/missing.conf", tar.Header{Name: "app.conf", Typeflag: tar.TypeReg, Mode: 0o644}),
		Entry("symlink over a symlink to a file", "../opt/defaults/real.conf", tar.Header{Name: "app.conf", Typeflag: tar.TypeSymlink, Linkname: "../opt/defaults/app.conf"}),
	)

	It("applyDataArchives looks up the group in the image before a file archive replaces /etc/group", func() {
		ctx := logging.WithLogger(context.Background())
		rootMount := GinkgoT().TempDir()
		_, gid := testChownableOwnership()
		Expect(os.MkdirAll(filepath.Join(rootMount, "etc"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(rootMount, "data"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(rootMount, "data", "groups"), fmt.Appendf(nil, "app:x:%d:\n", gid), 0o644)).To(Succeed())
		Expect(os.Symlink("../data/groups", filepath.Join(rootMount, "etc", "group"))).To(Succeed())

		Expect((&BuildahBackend{}).applyDataArchives(ctx, &containerDesc{RootMount: rootMount}, []DataArchiveSpec{{
			Archive: newTestTarArchiveFromHeader(tar.Header{Name: "group", Typeflag: tar.TypeReg, Mode: 0o644}, "from git"),
			Type:    FileArchive,
			To:      "/etc/group",
			Group:   "app",
		}})).To(Succeed())

		etcGroup := filepath.Join(rootMount, "etc", "group")
		info, err := os.Lstat(etcGroup)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().IsRegular()).To(BeTrue())
		Expect(os.ReadFile(etcGroup)).To(BeEquivalentTo("from git"))
		Expect(statGID(etcGroup)).To(Equal(gid))
	})

	It("normalizes dependency import destination for regular file into root directory", func() {
		sourceRoot := GinkgoT().TempDir()
		containerRoot := GinkgoT().TempDir()

		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(sourceRoot, "src"), 0o755))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(sourceRoot, "src", "webhook"), []byte("webhook\n"), 0o644))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(containerRoot, "sentinel"), []byte("keep\n"), 0o644))

		absFrom := filepath.Join(sourceRoot, "src", "webhook")
		absTo, err := dependencyImportDestination(containerRoot, absFrom, "/")
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), filepath.Join(containerRoot, "webhook"), absTo)

		copyRec, err := copyrec.New(absFrom, absTo, copyrec.Options{})
		require.NoError(GinkgoT(), err)
		require.NoError(GinkgoT(), copyRec.Run(context.Background()))

		info, err := os.Lstat(containerRoot)
		require.NoError(GinkgoT(), err)
		assert.True(GinkgoT(), info.IsDir())

		data, err := os.ReadFile(filepath.Join(containerRoot, "webhook"))
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), "webhook\n", string(data))

		data, err = os.ReadFile(filepath.Join(containerRoot, "sentinel"))
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), "keep\n", string(data))
	})

	It("keeps explicit dependency import file destination unchanged", func() {
		sourceRoot := GinkgoT().TempDir()
		containerRoot := GinkgoT().TempDir()

		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(sourceRoot, "src"), 0o755))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(sourceRoot, "src", "webhook"), []byte("webhook\n"), 0o644))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(containerRoot, "sentinel"), []byte("keep\n"), 0o644))

		absFrom := filepath.Join(sourceRoot, "src", "webhook")
		explicitTarget := filepath.Join(containerRoot, "webhook")
		absTo, err := dependencyImportDestination(containerRoot, absFrom, "/webhook")
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), explicitTarget, absTo)

		copyRec, err := copyrec.New(absFrom, absTo, copyrec.Options{})
		require.NoError(GinkgoT(), err)
		require.NoError(GinkgoT(), copyRec.Run(context.Background()))

		info, err := os.Lstat(containerRoot)
		require.NoError(GinkgoT(), err)
		assert.True(GinkgoT(), info.IsDir())

		data, err := os.ReadFile(filepath.Join(containerRoot, "webhook"))
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), "webhook\n", string(data))

		data, err = os.ReadFile(filepath.Join(containerRoot, "sentinel"))
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), "keep\n", string(data))
	})

	It("normalizes dependency import destination for symlink into root directory", func() {
		sourceRoot := GinkgoT().TempDir()
		containerRoot := GinkgoT().TempDir()

		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(sourceRoot, "src"), 0o755))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(sourceRoot, "src", "webhook"), []byte("webhook\n"), 0o644))
		createTestSymlink(filepath.Join(sourceRoot, "src", "webhook"), filepath.Join(sourceRoot, "src", "webhook-link"))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(containerRoot, "sentinel"), []byte("keep\n"), 0o644))

		absFrom := filepath.Join(sourceRoot, "src", "webhook-link")
		absTo, err := dependencyImportDestination(containerRoot, absFrom, "/")
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), filepath.Join(containerRoot, "webhook-link"), absTo)

		copyRec, err := copyrec.New(absFrom, absTo, copyrec.Options{})
		require.NoError(GinkgoT(), err)
		require.NoError(GinkgoT(), copyRec.Run(context.Background()))

		info, err := os.Lstat(containerRoot)
		require.NoError(GinkgoT(), err)
		assert.True(GinkgoT(), info.IsDir())

		linkTarget, err := os.Readlink(filepath.Join(containerRoot, "webhook-link"))
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), filepath.Join(sourceRoot, "src", "webhook"), linkTarget)

		data, err := os.ReadFile(filepath.Join(containerRoot, "sentinel"))
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), "keep\n", string(data))
	})

	It("keeps explicit dependency import symlink destination unchanged", func() {
		sourceRoot := GinkgoT().TempDir()
		containerRoot := GinkgoT().TempDir()

		require.NoError(GinkgoT(), os.MkdirAll(filepath.Join(sourceRoot, "src"), 0o755))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(sourceRoot, "src", "webhook"), []byte("webhook\n"), 0o644))
		createTestSymlink(filepath.Join(sourceRoot, "src", "webhook"), filepath.Join(sourceRoot, "src", "webhook-link"))
		require.NoError(GinkgoT(), os.WriteFile(filepath.Join(containerRoot, "sentinel"), []byte("keep\n"), 0o644))

		absFrom := filepath.Join(sourceRoot, "src", "webhook-link")
		explicitTarget := filepath.Join(containerRoot, "webhook-link")
		absTo, err := dependencyImportDestination(containerRoot, absFrom, "/webhook-link")
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), explicitTarget, absTo)

		copyRec, err := copyrec.New(absFrom, absTo, copyrec.Options{})
		require.NoError(GinkgoT(), err)
		require.NoError(GinkgoT(), copyRec.Run(context.Background()))

		info, err := os.Lstat(containerRoot)
		require.NoError(GinkgoT(), err)
		assert.True(GinkgoT(), info.IsDir())

		linkTarget, err := os.Readlink(filepath.Join(containerRoot, "webhook-link"))
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), filepath.Join(sourceRoot, "src", "webhook"), linkTarget)

		data, err := os.ReadFile(filepath.Join(containerRoot, "sentinel"))
		require.NoError(GinkgoT(), err)
		assert.Equal(GinkgoT(), "keep\n", string(data))
	})
})

func assertOwnership(path string, uid, gid uint32) {
	info, err := os.Lstat(path)
	Expect(err).ToNot(HaveOccurred())
	stat, ok := info.Sys().(*syscall.Stat_t)
	Expect(ok).To(BeTrue())
	Expect(stat.Uid).To(Equal(uid))
	Expect(stat.Gid).To(Equal(gid))
}

func createTestSymlink(oldname, newname string) {
	if runtime.GOOS == "windows" {
		Skip("skip on windows")
	}

	require.NoError(GinkgoT(), os.Symlink(oldname, newname))
}

func symlinkAppLinkToHostDir(rootMount, hostDir string) {
	Expect(os.Symlink(hostDir, filepath.Join(rootMount, "app", "link"))).To(Succeed())
}

func newTestTarArchiveFromHeader(hdr tar.Header, content string) io.ReadCloser {
	var buf bytes.Buffer
	writer := tar.NewWriter(&buf)

	if hdr.Typeflag == tar.TypeReg {
		hdr.Size = int64(len(content))
	}
	Expect(writer.WriteHeader(&hdr)).To(Succeed())
	if hdr.Typeflag == tar.TypeReg {
		_, err := writer.Write([]byte(content))
		Expect(err).ToNot(HaveOccurred())
	}
	Expect(writer.Close()).To(Succeed())

	return io.NopCloser(bytes.NewReader(buf.Bytes()))
}

func skipUnlessGIDDiffers(gid, currentGID uint32) {
	if gid == currentGID {
		Skip("needs a group other than the current one to observe chown")
	}
}

func statGID(path string) uint32 {
	info, err := os.Lstat(path)
	Expect(err).ToNot(HaveOccurred())
	stat, ok := info.Sys().(*syscall.Stat_t)
	Expect(ok).To(BeTrue())
	return stat.Gid
}

func newTestTarArchiveFromHeaders(hdrs ...tar.Header) io.ReadCloser {
	var buf bytes.Buffer
	writer := tar.NewWriter(&buf)

	for _, hdr := range hdrs {
		Expect(writer.WriteHeader(&hdr)).To(Succeed())
	}
	Expect(writer.Close()).To(Succeed())

	return io.NopCloser(bytes.NewReader(buf.Bytes()))
}

func newTestTarArchive(files map[string]string) io.ReadCloser {
	var buf bytes.Buffer
	writer := tar.NewWriter(&buf)

	for name, content := range files {
		Expect(writer.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		})).To(Succeed())
		_, err := writer.Write([]byte(content))
		Expect(err).ToNot(HaveOccurred())
	}

	Expect(writer.Close()).To(Succeed())

	return io.NopCloser(bytes.NewReader(buf.Bytes()))
}

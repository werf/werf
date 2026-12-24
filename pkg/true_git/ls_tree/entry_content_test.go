package ls_tree

import (
	"errors"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/git_repo/repo_handle"
)

var _ repo_handle.SubmoduleHandle = (*fakeRepoHandle)(nil)

type fakeRepoHandle struct {
	repo_handle.SubmoduleHandle

	blobs      map[plumbing.Hash]string
	submodules map[string]*fakeRepoHandle
}

func (h *fakeRepoHandle) Submodule(submodulePath string) (repo_handle.SubmoduleHandle, error) {
	submodule, ok := h.submodules[submodulePath]
	if !ok {
		return nil, errors.New("submodule is not initialized")
	}
	return submodule, nil
}

func (h *fakeRepoHandle) ReadBlobObjectContent(hash plumbing.Hash) ([]byte, error) {
	blob, ok := h.blobs[hash]
	if !ok {
		return nil, plumbing.ErrObjectNotFound
	}
	return []byte(blob), nil
}

var _ = ginkgo.Describe("LsTreeEntryContent", func() {
	newEntry := func(path string) *LsTreeEntry {
		return &LsTreeEntry{FullFilepath: path, TreeEntry: object.TreeEntry{Name: path, Mode: filemode.Regular, Hash: plumbing.ComputeHash(plumbing.BlobObject, []byte(path))}}
	}
	newHandle := func(path string, submodules map[string]*fakeRepoHandle) *fakeRepoHandle {
		return &fakeRepoHandle{blobs: map[plumbing.Hash]string{newEntry(path).Hash: path}, submodules: submodules}
	}

	nested := NewSubmoduleResult("nested", "nested", NewResult("c3", "sub/nested", []*LsTreeEntry{newEntry("sub/nested/file")}, nil))
	sub := NewSubmoduleResult("sub", "sub", NewResult("c2", "sub", []*LsTreeEntry{newEntry("sub/file")}, []*SubmoduleResult{nested}))
	result := NewResult("c1", "", []*LsTreeEntry{newEntry("file")}, []*SubmoduleResult{sub})
	result.setParentRecursively()

	ginkgo.DescribeTable("reads the blob from the repository that owns the entry",
		func(path string) {
			handle := newHandle("file", map[string]*fakeRepoHandle{
				"sub": newHandle("sub/file", map[string]*fakeRepoHandle{
					"nested": newHandle("sub/nested/file", nil),
				}),
			})

			content, err := result.LsTreeEntryContent(handle, path)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(string(content)).To(gomega.Equal(path))
		},
		ginkgo.Entry("main repository", "file"),
		ginkgo.Entry("submodule", "sub/file"),
		ginkgo.Entry("submodule of a submodule", "sub/nested/file"),
	)

	ginkgo.It("reports why the repository of the entry cannot be opened", func() {
		_, err := result.LsTreeEntryContent(newHandle("file", nil), "sub/file")
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("submodule is not initialized")))
	})
})

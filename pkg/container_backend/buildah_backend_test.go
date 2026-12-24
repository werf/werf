package container_backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/samber/lo"
	"go.podman.io/storage"

	commonutil "github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/logboek/pkg/level"
	"github.com/werf/werf/v3/pkg/buildah"
	"github.com/werf/werf/v3/pkg/buildah/thirdparty"
	"github.com/werf/werf/v3/pkg/container_backend/info"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/test/pkg/buildahstub"
)

var _ = Describe("BuildahBackend getBuildahCommonOpts", func() {
	newCtx := func(lvl level.Level) context.Context {
		logger := logboek.NewLogger(io.Discard, io.Discard)
		logger.SetAcceptedLevel(lvl)
		return logboek.NewContext(context.Background(), logger)
	}

	It("passes the log stream when the default level is shown", func() {
		opts := (&BuildahBackend{}).getBuildahCommonOpts(newCtx(level.Default), false, nil, "")
		Expect(opts.LogWriter).NotTo(BeNil())
	})

	It("passes no log writer under --log-quiet so stderr reaches the error", func() {
		opts := (&BuildahBackend{}).getBuildahCommonOpts(newCtx(level.Error), false, nil, "")
		Expect(opts.LogWriter).To(BeNil())
	})

	It("keeps an explicit override regardless of level", func() {
		override := &bytes.Buffer{}
		opts := (&BuildahBackend{}).getBuildahCommonOpts(newCtx(level.Error), false, override, "")
		Expect(opts.LogWriter).To(BeIdenticalTo(override))
	})
})

var _ = Describe("BuildahBackend pulledImageIDs", func() {
	var backend *BuildahBackend

	BeforeEach(func() {
		backend = &BuildahBackend{}
	})

	DescribeTable("getPulledImageID",
		func(storeRef, storePlatform, storeID, queryRef, queryPlatform string, expectOK bool, expectedID string) {
			backend.storePulledImageID(storeRef, storePlatform, storeID)
			id, ok := backend.getPulledImageID(queryRef, queryPlatform)
			Expect(ok).To(Equal(expectOK))
			if expectOK {
				Expect(id).To(Equal(expectedID))
			}
		},
		Entry("same ref and platform", "alpine:latest", "linux/amd64", "sha256:aaa", "alpine:latest", "linux/amd64", true, "sha256:aaa"),
		Entry("different platform", "alpine:latest", "linux/arm64", "sha256:bbb", "alpine:latest", "linux/arm64", true, "sha256:bbb"),
		Entry("digest ref", "alpine@sha256:abc123", "linux/arm64", "sha256:ccc", "alpine@sha256:abc123", "linux/arm64", true, "sha256:ccc"),
		Entry("wrong ref", "alpine:latest", "linux/amd64", "sha256:aaa", "ubuntu:latest", "linux/amd64", false, ""),
		Entry("wrong platform", "alpine:latest", "linux/amd64", "sha256:aaa", "alpine:latest", "linux/arm64", false, ""),
	)

	It("overwrites imageID on repeated pull for same ref+platform", func() {
		backend.storePulledImageID("alpine:latest", "linux/amd64", "sha256:old")
		backend.storePulledImageID("alpine:latest", "linux/amd64", "sha256:new")

		id, ok := backend.getPulledImageID("alpine:latest", "linux/amd64")
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("sha256:new"))
	})

	It("Rmi removes entry from cache", func() {
		backend.storePulledImageID("alpine:latest", "linux/arm64", "sha256:aaa")

		backend.pulledImageIDs.Delete(pulledImageKey{"alpine:latest", "linux/arm64"})

		_, ok := backend.getPulledImageID("alpine:latest", "linux/arm64")
		Expect(ok).To(BeFalse())
	})

	It("Rmi does not remove entry for a different platform", func() {
		backend.storePulledImageID("alpine:latest", "linux/amd64", "sha256:amd64")
		backend.storePulledImageID("alpine:latest", "linux/arm64", "sha256:arm64")

		backend.pulledImageIDs.Delete(pulledImageKey{"alpine:latest", "linux/arm64"})

		id, ok := backend.getPulledImageID("alpine:latest", "linux/amd64")
		Expect(ok).To(BeTrue())
		Expect(id).To(Equal("sha256:amd64"))
	})
})

type mutateNativeBuildahStub struct {
	fromCommandCalls     int
	fromCommandImage     string
	fromCommandContainer string
	rmCalls              []string

	mutateConfigCalls     int
	mutateConfigContainer string
	mutateConfigConfig    image.SpecConfig
	mutateConfigOpts      buildah.CommonOpts

	commitMutationCalls     int
	commitMutationContainer string
	commitMutationOpts      buildah.CommitOpts

	fromCommandErr    error
	mutateConfigErr   error
	commitMutationErr error
}

func (s *mutateNativeBuildahStub) FromCommand(_ context.Context, container, image string, _ buildah.FromCommandOpts) (string, error) {
	s.fromCommandCalls++
	s.fromCommandImage = image
	s.fromCommandContainer = container
	if s.fromCommandErr != nil {
		return "", s.fromCommandErr
	}
	return container, nil
}

func (s *mutateNativeBuildahStub) Rm(_ context.Context, ref string, _ buildah.RmOpts) error {
	s.rmCalls = append(s.rmCalls, ref)
	return nil
}

func (s *mutateNativeBuildahStub) MutateConfig(_ context.Context, container string, newConfig image.SpecConfig, opts buildah.CommonOpts) error {
	s.mutateConfigCalls++
	s.mutateConfigContainer = container
	s.mutateConfigConfig = newConfig
	s.mutateConfigOpts = opts
	return s.mutateConfigErr
}

func (s *mutateNativeBuildahStub) CommitMutation(_ context.Context, container string, opts buildah.CommitOpts) (string, error) {
	s.commitMutationCalls++
	s.commitMutationContainer = container
	s.commitMutationOpts = opts
	if s.commitMutationErr != nil {
		return "", s.commitMutationErr
	}
	return "new-image-id", nil
}

func (s *mutateNativeBuildahStub) Info(context.Context) (info.Info, error) { panic("unexpected call") }
func (s *mutateNativeBuildahStub) GetDefaultPlatform() string              { panic("unexpected call") }
func (s *mutateNativeBuildahStub) GetRuntimePlatform() string              { panic("unexpected call") }

func (s *mutateNativeBuildahStub) Tag(context.Context, string, string, buildah.TagOpts) error {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Push(context.Context, string, buildah.PushOpts) error {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) BuildFromDockerfile(context.Context, string, buildah.BuildFromDockerfileOpts) (string, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) RunCommand(context.Context, string, []string, buildah.RunCommandOpts) error {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Pull(context.Context, string, buildah.PullOpts) (string, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Inspect(context.Context, string) (*thirdparty.BuilderInfo, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Rmi(context.Context, string, buildah.RmiOpts) error {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Mount(context.Context, string, buildah.MountOpts) (string, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Umount(context.Context, string, buildah.UmountOpts) error {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Commit(context.Context, string, buildah.CommitOpts) (string, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Config(context.Context, string, buildah.ConfigOpts) error {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Copy(context.Context, string, string, []string, string, buildah.CopyOpts) error {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Add(context.Context, string, []string, string, buildah.AddOpts) error {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Images(context.Context, buildah.ImagesOptions) (image.ImagesList, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) Containers(context.Context, buildah.ContainersOptions) (image.ContainerList, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) PruneImages(context.Context, buildah.PruneImagesOptions) (buildah.PruneImagesReport, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) SaveImageToStream(context.Context, string) (io.ReadCloser, error) {
	panic("unexpected call")
}

func (s *mutateNativeBuildahStub) LoadImageFromStream(context.Context, io.Reader) (string, error) {
	panic("unexpected call")
}

var _ = Describe("BuildahBackend.MutateAndPushImageNative", func() {
	It("creates a container from src, mutates its config, commits to dest, and removes the temp container", func(ctx SpecContext) {
		stub := &mutateNativeBuildahStub{}
		backend := NewBuildahBackend(stub, BuildahBackendOptions{})

		newConfig := image.SpecConfig{Labels: map[string]string{"foo": "bar"}}
		err := backend.MutateAndPushImageNative(ctx, "src:latest", "dest:latest", newConfig, "linux/amd64")
		Expect(err).NotTo(HaveOccurred())

		Expect(stub.fromCommandCalls).To(Equal(1))
		Expect(stub.fromCommandImage).To(Equal("src:latest"))

		Expect(stub.mutateConfigCalls).To(Equal(1))
		Expect(stub.mutateConfigConfig).To(Equal(newConfig))
		Expect(stub.mutateConfigOpts.TargetPlatform).To(Equal("linux/amd64"))
		Expect(stub.mutateConfigContainer).To(Equal(stub.fromCommandContainer))

		Expect(stub.commitMutationCalls).To(Equal(1))
		Expect(stub.commitMutationOpts.Image).To(Equal("dest:latest"))
		Expect(stub.commitMutationOpts.ClearHistory).To(BeFalse())
		Expect(stub.commitMutationOpts.Created).To(BeNil())
		Expect(stub.commitMutationContainer).To(Equal(stub.fromCommandContainer))

		Expect(stub.rmCalls).To(Equal([]string{stub.fromCommandContainer}))
	})

	It("propagates ClearHistory and parses Created into CommitMutation options", func(ctx SpecContext) {
		stub := &mutateNativeBuildahStub{}
		backend := NewBuildahBackend(stub, BuildahBackendOptions{})

		newConfig := image.SpecConfig{ClearHistory: true, Created: "2024-01-02T03:04:05Z"}
		err := backend.MutateAndPushImageNative(ctx, "src:latest", "dest:latest", newConfig, "")
		Expect(err).NotTo(HaveOccurred())

		Expect(stub.commitMutationOpts.ClearHistory).To(BeTrue())
		Expect(stub.commitMutationOpts.Created).NotTo(BeNil())
		Expect(stub.commitMutationOpts.Created.UTC().Format("2006-01-02T15:04:05Z")).To(Equal("2024-01-02T03:04:05Z"))
	})

	It("removes the temp container even when MutateConfig fails", func(ctx SpecContext) {
		stub := &mutateNativeBuildahStub{mutateConfigErr: fmt.Errorf("mutate boom")}
		backend := NewBuildahBackend(stub, BuildahBackendOptions{})

		err := backend.MutateAndPushImageNative(ctx, "src:latest", "dest:latest", image.SpecConfig{}, "")
		Expect(err).To(MatchError(ContainSubstring("mutate boom")))
		Expect(stub.commitMutationCalls).To(Equal(0))
		Expect(stub.rmCalls).To(Equal([]string{stub.fromCommandContainer}))
	})

	It("returns an error for an unparseable Created timestamp", func(ctx SpecContext) {
		stub := &mutateNativeBuildahStub{}
		backend := NewBuildahBackend(stub, BuildahBackendOptions{})

		err := backend.MutateAndPushImageNative(ctx, "src:latest", "dest:latest", image.SpecConfig{Created: "not-a-timestamp"}, "")
		Expect(err).To(HaveOccurred())
		Expect(stub.commitMutationCalls).To(Equal(0))
		Expect(stub.rmCalls).To(Equal([]string{stub.fromCommandContainer}))
	})

	It("propagates FromCommand errors without calling MutateConfig or CommitMutation", func(ctx SpecContext) {
		stub := &mutateNativeBuildahStub{fromCommandErr: fmt.Errorf("from boom")}
		backend := NewBuildahBackend(stub, BuildahBackendOptions{})

		err := backend.MutateAndPushImageNative(ctx, "src:latest", "dest:latest", image.SpecConfig{}, "")
		Expect(err).To(MatchError(ContainSubstring("from boom")))
		Expect(stub.mutateConfigCalls).To(Equal(0))
		Expect(stub.commitMutationCalls).To(Equal(0))
		Expect(stub.rmCalls).To(BeEmpty())
	})
})

var _ = Describe("resolveContainerRootPath", func() {
	It("resolves an absolute symlink against the container root, not the host root", func() {
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "usr", "bin"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(rootMount, "usr", "bin", "gotestsum"), []byte("bin"), 0o755)).To(Succeed())
		Expect(os.Symlink("/usr/bin", filepath.Join(rootMount, "bin"))).To(Succeed())

		resolved, err := resolveContainerRootPath(rootMount, "/bin/gotestsum")
		Expect(err).ToNot(HaveOccurred())
		Expect(resolved).To(Equal(filepath.Join(rootMount, "usr", "bin", "gotestsum")))
	})

	It("resolves a relative symlink within the container root", func() {
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "usr", "bin"), 0o755)).To(Succeed())
		Expect(os.Symlink("usr/bin", filepath.Join(rootMount, "bin"))).To(Succeed())

		resolved, err := resolveContainerRootPath(rootMount, "/bin/tool")
		Expect(err).ToNot(HaveOccurred())
		Expect(resolved).To(Equal(filepath.Join(rootMount, "usr", "bin", "tool")))
	})

	It("keeps a symlink escaping the container root scoped to it", func() {
		rootMount := GinkgoT().TempDir()
		Expect(os.Symlink("../../../etc", filepath.Join(rootMount, "escape"))).To(Succeed())

		resolved, err := resolveContainerRootPath(rootMount, "/escape/passwd")
		Expect(err).ToNot(HaveOccurred())
		Expect(resolved).To(Equal(filepath.Join(rootMount, "etc", "passwd")))
	})

	It("returns the joined path for a nonexistent destination", func() {
		rootMount := GinkgoT().TempDir()

		resolved, err := resolveContainerRootPath(rootMount, "/app/newfile")
		Expect(err).ToNot(HaveOccurred())
		Expect(resolved).To(Equal(filepath.Join(rootMount, "app", "newfile")))
	})
})

var _ = Describe("resolveContainerRootPathNoFollow", func() {
	It("resolves absolute symlink parents but keeps the final component unresolved", func() {
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "usr", "bin"), 0o755)).To(Succeed())
		Expect(os.Symlink("/usr/bin", filepath.Join(rootMount, "bin"))).To(Succeed())
		Expect(os.Symlink("gotestsum-real", filepath.Join(rootMount, "usr", "bin", "gotestsum"))).To(Succeed())

		resolved, err := resolveContainerRootPathNoFollow(rootMount, "/bin/gotestsum")
		Expect(err).ToNot(HaveOccurred())
		Expect(resolved).To(Equal(filepath.Join(rootMount, "usr", "bin", "gotestsum")))

		info, err := os.Lstat(resolved)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode() & os.ModeSymlink).ToNot(BeZero())
	})

	It("keeps a path that is itself a symlink pointing at its unresolved location", func() {
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "usr", "bin"), 0o755)).To(Succeed())
		Expect(os.Symlink("/usr/bin", filepath.Join(rootMount, "bin"))).To(Succeed())

		resolved, err := resolveContainerRootPathNoFollow(rootMount, "/bin")
		Expect(err).ToNot(HaveOccurred())
		Expect(resolved).To(Equal(filepath.Join(rootMount, "bin")))
	})

	It("normalizes a trailing slash before splitting off the final component", func() {
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "usr", "bin"), 0o755)).To(Succeed())
		Expect(os.Symlink("/usr/bin", filepath.Join(rootMount, "bin"))).To(Succeed())

		resolved, err := resolveContainerRootPathNoFollow(rootMount, "/bin/")
		Expect(err).ToNot(HaveOccurred())
		Expect(resolved).To(Equal(filepath.Join(rootMount, "bin")))
	})

	It("clamps a parent symlink escaping the container root", func() {
		rootMount := GinkgoT().TempDir()
		Expect(os.Symlink("../../../etc", filepath.Join(rootMount, "escape"))).To(Succeed())

		resolved, err := resolveContainerRootPathNoFollow(rootMount, "/escape/passwd")
		Expect(err).ToNot(HaveOccurred())
		Expect(resolved).To(Equal(filepath.Join(rootMount, "etc", "passwd")))
	})

	DescribeTable("keeps a relative path inside the container root",
		func(containerPath, expectedRelPath string) {
			rootMount := GinkgoT().TempDir()

			resolved, err := resolveContainerRootPathNoFollow(rootMount, containerPath)
			Expect(err).ToNot(HaveOccurred())
			Expect(resolved).To(Equal(filepath.Join(rootMount, expectedRelPath)))
		},
		Entry("dot-dot", "..", "/"),
		Entry("dot-dot chain", "../..", "/"),
		Entry("dot-dot chain then a name", "../../etc/passwd", "/etc/passwd"),
		Entry("name", "etc/passwd", "/etc/passwd"),
	)
})

var _ = Describe("getUIDAndGID", func() {
	DescribeTable("rejects the ID chown treats as leave unchanged",
		func(owner, group, expectedErr string) {
			fsRoot := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(fsRoot, "etc"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(fsRoot, "etc", "passwd"), []byte("nobody:x:4294967295:4294967295::/:/bin/sh\n"), 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(fsRoot, "etc", "group"), []byte("nogroup:x:4294967295:\n"), 0o644)).To(Succeed())

			_, _, err := getUIDAndGID(owner, group, fsRoot)
			Expect(err).To(MatchError(expectedErr))
		},
		Entry("numeric UID", "4294967295", "", "invalid UID 4294967295"),
		Entry("numeric GID", "", "4294967295", "invalid GID 4294967295"),
		Entry("UID of a user name", "nobody", "", "invalid UID 4294967295"),
		Entry("GID of a group name", "", "nogroup", "invalid GID 4294967295"),
	)

	It("accepts the largest valid ID", func() {
		uid, gid, err := getUIDAndGID("4294967294", "4294967294", GinkgoT().TempDir())
		Expect(err).ToNot(HaveOccurred())
		Expect(*uid).To(Equal(uint32(4294967294)))
		Expect(*gid).To(Equal(uint32(4294967294)))
	})
})

var _ = Describe("BuildahBackend applyRemoveData", func() {
	It("keeps a symlinked parent dir when removing the last file under it", func(ctx SpecContext) {
		rootMount := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(rootMount, "usr", "bin"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(rootMount, "usr", "bin", "last-file"), []byte("data"), 0o644)).To(Succeed())
		Expect(os.Symlink("/usr/bin", filepath.Join(rootMount, "bin"))).To(Succeed())

		backend := &BuildahBackend{}
		Expect(backend.applyRemoveData(ctx, &containerDesc{RootMount: rootMount}, []RemoveDataSpec{{
			Type:           RemoveExactPathWithEmptyParentDirs,
			Paths:          []string{"/bin/last-file"},
			KeepParentDirs: []string{"/bin"},
		}})).To(Succeed())

		Expect(filepath.Join(rootMount, "usr", "bin", "last-file")).ToNot(BeAnExistingFile())
		Expect(filepath.Join(rootMount, "usr", "bin")).To(BeADirectory())
	})

	It("never prunes empty parent dirs above the container root", func(ctx SpecContext) {
		rootMount := filepath.Join(GinkgoT().TempDir(), "merged")
		Expect(os.MkdirAll(filepath.Join(rootMount, "app"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(rootMount, "app", "last-file"), []byte("data"), 0o644)).To(Succeed())

		backend := &BuildahBackend{}
		Expect(backend.applyRemoveData(ctx, &containerDesc{RootMount: rootMount}, []RemoveDataSpec{{
			Type:  RemoveExactPathWithEmptyParentDirs,
			Paths: []string{"/app/last-file"},
		}})).To(Succeed())

		Expect(filepath.Join(rootMount, "app")).ToNot(BeADirectory())
		Expect(rootMount).To(BeADirectory())
	})
})

var _ = Describe("platformMatches", func() {
	DescribeTable("validates platform",
		func(os, arch, variant, targetPlatform string, expected bool) {
			inspect := &thirdparty.BuilderInfo{
				OCIv1: v1.Image{Platform: v1.Platform{OS: os, Architecture: arch, Variant: variant}},
			}
			Expect(platformMatches(inspect, targetPlatform)).To(Equal(expected))
		},
		Entry("exact match linux/amd64", "linux", "amd64", "", "linux/amd64", true),
		Entry("exact match linux/arm64", "linux", "arm64", "", "linux/arm64", true),
		Entry("match with variant", "linux", "arm64", "v8", "linux/arm64/v8", true),
		Entry("os mismatch", "linux", "amd64", "", "windows/amd64", false),
		Entry("arch mismatch", "linux", "amd64", "", "linux/arm64", false),
		Entry("variant mismatch", "linux", "arm64", "v7", "linux/arm64/v8", false),
		Entry("no variant in target", "linux", "arm64", "v8", "linux/arm64", true),
		Entry("single-part platform passes", "linux", "amd64", "", "linux", true),
		// target specifies variant but image has no variant stored — treat as match
		// (OCI default: arm64 without explicit variant is equivalent to v8)
		Entry("target has variant, image variant empty", "linux", "arm64", "", "linux/arm64/v8", true),
	)
})

var _ = Describe("Buildah stage-local base image", func() {
	const ref = "registry.example.org/base:latest"
	const localID = "sha256:5f1993108ca9f0e3b1a5bd4e1b6f2c7d8e9a0b1c2d3e4f5a6b7c8d9e0f1a2b3c"

	DescribeTable("preserves native variant selection", func(ctx SpecContext, arch, variant, target, expected string) {
		stub := &buildahstub.BuildahStub{}
		stub.InspectFunc = func(context.Context, string) (*thirdparty.BuilderInfo, error) {
			inspect := &thirdparty.BuilderInfo{}
			inspect.OCIv1.Platform = v1.Platform{OS: "linux", Architecture: arch, Variant: variant, OSFeatures: []string{"feature"}}
			inspect.Config = fmt.Sprintf(`{"os":"linux","architecture":%q,"variant":%q,"os.features":["feature"]}`, arch, variant)
			if arch == "" {
				inspect.OCIv1.Platform = v1.Platform{OS: "linux", Architecture: "amd64"}
			}
			return inspect, nil
		}
		backend := NewBuildahBackend(stub, BuildahBackendOptions{})
		_, err := backend.BuildStapelStage(ctx, ref, BuildStapelStageOptions{TargetPlatform: target, LocalBaseImageID: localID})
		Expect(err).NotTo(HaveOccurred())
		Expect(stub.FromCommandImages).To(Equal([]string{expected}))
	},
		Entry("default arm64 variant", "arm64", "v8", "linux/arm64", localID),
		Entry("host architecture supplied by Buildah", "", "v3", "linux/amd64", ref),
		Entry("malformed arm64 variant", "arm64", "v8/", "linux/arm64", ref),
		Entry("newer arm64 variant", "arm64", "v9", "linux/arm64", ref),
		Entry("newer amd64 variant", "amd64", "v3", "linux/amd64", ref),
		Entry("unspecified arm variant", "arm", "", "linux/arm/v6", ref),
	)

	DescribeTable("checks the moved tag when the local ID cannot be used", func(ctx SpecContext, missing bool) {
		stub := &buildahstub.BuildahStub{}
		stub.InspectFunc = func(_ context.Context, name string) (*thirdparty.BuilderInfo, error) {
			inspect := &thirdparty.BuilderInfo{}
			if name == localID {
				if missing {
					return nil, nil
				}
				inspect.OCIv1.Platform = v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v9"}
				inspect.Config = `{"os":"linux","architecture":"arm64","variant":"v9"}`
			} else {
				Expect(name).To(Equal(ref))
				inspect.OCIv1.Platform = v1.Platform{OS: "linux", Architecture: "amd64"}
			}
			return inspect, nil
		}
		backend := NewBuildahBackend(stub, BuildahBackendOptions{})
		_, err := backend.BuildStapelStage(ctx, ref, BuildStapelStageOptions{TargetPlatform: "linux/arm64", LocalBaseImageID: localID})
		Expect(err).To(MatchError(ContainSubstring("has platform linux/amd64")))
		Expect(stub.FromCommandImages).To(BeEmpty())
	},
		Entry("missing image", true),
		Entry("incompatible variant", false),
	)

	It("prefers a newer pull for the same platform", func(ctx SpecContext) {
		const platform = "linux/arm64"
		const freshID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		stub := &buildahstub.BuildahStub{}
		stub.InspectFunc = func(context.Context, string) (*thirdparty.BuilderInfo, error) {
			inspect := &thirdparty.BuilderInfo{Config: `{"os":"linux","architecture":"arm64"}`}
			inspect.OCIv1.Platform = v1.Platform{OS: "linux", Architecture: "arm64"}
			return inspect, nil
		}
		stub.PullFunc = func(context.Context, string, buildah.PullOpts) (string, error) {
			return freshID, nil
		}
		backend := NewBuildahBackend(stub, BuildahBackendOptions{})
		Expect(backend.Pull(ctx, ref, PullOpts{TargetPlatform: platform})).To(Succeed())
		_, err := backend.BuildStapelStage(ctx, ref, BuildStapelStageOptions{TargetPlatform: platform, LocalBaseImageID: localID})
		Expect(err).NotTo(HaveOccurred())
		Expect(stub.FromCommandImages).To(Equal([]string{freshID}))
	})
})

var _ = Describe("BuildahBackend GetImageInfo", func() {
	const (
		imageRef  = "registry.example.org/project/stage:tag"
		storageID = "5f1993108ca9f0e3b1a5bd4e1b6f2c7d8e9a0b1c2d3e4f5a6b7c8d9e0f1a2b3c"
	)

	DescribeTable("selects repository digests using the inspected storage ID",
		func(fromImageID, filterKey, filterValue, ref, repository string) {
			fakeBuildah := &buildahstub.BuildahStub{}
			fakeBuildah.InspectFunc = func(context.Context, string) (*thirdparty.BuilderInfo, error) {
				inspect := &thirdparty.BuilderInfo{FromImageID: fromImageID}
				inspect.Docker.Config = lo.ToPtr(lo.FromPtr(inspect.Docker.Config))
				return inspect, nil
			}
			calls := 0
			fakeBuildah.ImagesFunc = func(_ context.Context, opts buildah.ImagesOptions) (image.ImagesList, error) {
				calls++
				Expect(opts.Filters).To(Equal([]commonutil.Pair[string, string]{commonutil.NewPair(filterKey, filterValue)}))
				return image.ImagesList{{ID: fromImageID, RepoDigests: []string{
					"registry.example.org/foreign@sha256:" + storageID,
					repository + "@sha256:" + storageID,
				}}}, nil
			}
			info, err := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{}).GetImageInfo(context.Background(), ref, GetImageInfoOpts{})
			Expect(err).NotTo(HaveOccurred())
			Expect(calls).To(Equal(1))
			Expect(info.Repository).To(Equal(repository))
			Expect(info.Tag).To(Equal("tag"))
			Expect(info.RepoDigest).To(Equal(repository + "@sha256:" + storageID))
		},
		Entry("unprefixed storage ID", storageID, "id", storageID, imageRef, "registry.example.org/project/stage"),
		Entry("prefixed storage ID", "sha256:"+storageID, "id", storageID, imageRef, "registry.example.org/project/stage"),
		Entry("missing storage ID retains reference fallback", "", "reference", imageRef, imageRef, "registry.example.org/project/stage"),
		Entry("short reference", storageID, "id", storageID, "project:tag", "project"),
		Entry("localhost reference", storageID, "id", storageID, "localhost/project:tag", "localhost/project"),
	)

	DescribeTable("derives the image ID from the container storage image ID",
		func(fromImageID, legacyDockerID, expectedID string) {
			fakeBuildah := &buildahstub.BuildahStub{}
			fakeBuildah.InspectFunc = func(_ context.Context, _ string) (*thirdparty.BuilderInfo, error) {
				inspect := &thirdparty.BuilderInfo{FromImageID: fromImageID}
				inspect.Docker.ID = legacyDockerID
				inspect.Docker.Config = lo.ToPtr(lo.FromPtr(inspect.Docker.Config))
				return inspect, nil
			}

			info, err := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{}).
				GetImageInfo(context.Background(), imageRef, GetImageInfoOpts{})
			Expect(err).ToNot(HaveOccurred())
			Expect(info).ToNot(BeNil())
			Expect(info.ID).To(Equal(expectedID))
			Expect(info.Name).To(Equal(imageRef))
		},
		Entry("unprefixed storage ID, no legacy Docker ID",
			storageID, "", "sha256:"+storageID),
		Entry("already prefixed storage ID is not prefixed twice",
			"sha256:"+storageID, "", "sha256:"+storageID),
		Entry("legacy Docker ID does not win over the storage ID",
			storageID, "0123456789abcdef", "sha256:"+storageID),
		Entry("no storage ID leaves the image ID empty",
			"", "", ""),
	)

	It("keeps the derived image ID when inspecting by the cached platform image ID", func() {
		const platform = "linux/amd64"

		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.InspectFunc = func(_ context.Context, ref string) (*thirdparty.BuilderInfo, error) {
			Expect(ref).To(Equal("sha256:" + storageID))
			inspect := &thirdparty.BuilderInfo{FromImageID: storageID}
			inspect.Docker.Config = lo.ToPtr(lo.FromPtr(inspect.Docker.Config))
			return inspect, nil
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})
		backend.storePulledImageID(imageRef, platform, "sha256:"+storageID)
		fakeBuildah.ImagesFunc = func(_ context.Context, opts buildah.ImagesOptions) (image.ImagesList, error) {
			Expect(opts.Filters).To(Equal([]commonutil.Pair[string, string]{commonutil.NewPair("id", storageID)}))
			return image.ImagesList{{RepoDigests: []string{"registry.example.org/project/stage@sha256:" + storageID}}}, nil
		}

		info, err := backend.GetImageInfo(context.Background(), imageRef, GetImageInfoOpts{TargetPlatform: platform})
		Expect(err).ToNot(HaveOccurred())
		Expect(info).ToNot(BeNil())
		Expect(info.ID).To(Equal("sha256:" + storageID))
		Expect(info.RepoDigest).To(Equal("registry.example.org/project/stage@sha256:" + storageID))
		Expect(fakeBuildah.InspectRefs).To(Equal([]string{"sha256:" + storageID}))
	})

	const manifestDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	DescribeTable("does not synthesize a repository digest outside a cached-ID lookup", func(targetPlatform, cachedID string) {
		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.InspectFunc = func(_ context.Context, inspectedRef string) (*thirdparty.BuilderInfo, error) {
			if inspectedRef != imageRef {
				Expect(inspectedRef).To(Equal(cachedID))
				return nil, fmt.Errorf("cached image unavailable: %w", storage.ErrImageUnknown)
			}
			inspect := &thirdparty.BuilderInfo{FromImageID: storageID, FromImageDigest: manifestDigest}
			inspect.OCIv1.Platform = v1.Platform{OS: "linux", Architecture: "amd64"}
			inspect.Docker.Config = lo.ToPtr(lo.FromPtr(inspect.Docker.Config))
			return inspect, nil
		}
		fakeBuildah.ImagesFunc = func(_ context.Context, opts buildah.ImagesOptions) (image.ImagesList, error) {
			Expect(opts.Filters).To(Equal([]commonutil.Pair[string, string]{commonutil.NewPair("id", storageID)}))
			return image.ImagesList{{ID: storageID}}, nil
		}
		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})
		if cachedID != "" {
			backend.storePulledImageID(imageRef, "linux/amd64", cachedID)
		}
		info, err := backend.GetImageInfo(context.Background(), imageRef, GetImageInfoOpts{TargetPlatform: targetPlatform})
		Expect(err).NotTo(HaveOccurred())
		Expect(info.ID).To(Equal("sha256:" + storageID))
		Expect(info.RepoDigest).To(BeEmpty())
		Expect(info.GetDigest()).To(BeEmpty())
		if cachedID != "" && targetPlatform != "" {
			Expect(fakeBuildah.InspectRefs).To(Equal([]string{cachedID, imageRef}))
		} else {
			Expect(fakeBuildah.InspectRefs).To(Equal([]string{imageRef}))
		}
	},
		Entry("local image without a platform", "", ""),
		Entry("platform requested without a cached ID", "linux/amd64", ""),
		Entry("cached ID is ignored without a requested platform", "", "sha256:"+storageID),
		Entry("stale cached ID falls back to the reference", "linux/amd64", "sha256:missing"),
	)

	DescribeTable("retains the manifest digest of a cached platform image", func(ref string, listedDigests []string, inspectedDigest, expectedDigest string) {
		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.InspectFunc = func(_ context.Context, inspectedRef string) (*thirdparty.BuilderInfo, error) {
			Expect(inspectedRef).To(Equal("sha256:" + storageID))
			inspect := &thirdparty.BuilderInfo{FromImageID: storageID, FromImageDigest: inspectedDigest}
			inspect.Docker.Config = lo.ToPtr(lo.FromPtr(inspect.Docker.Config))
			return inspect, nil
		}
		fakeBuildah.ImagesFunc = func(_ context.Context, opts buildah.ImagesOptions) (image.ImagesList, error) {
			Expect(opts.Filters).To(Equal([]commonutil.Pair[string, string]{commonutil.NewPair("id", storageID)}))
			return image.ImagesList{{ID: storageID, RepoDigests: listedDigests}}, nil
		}
		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})
		backend.storePulledImageID(ref, "linux/amd64", "sha256:"+storageID)
		info, err := backend.GetImageInfo(context.Background(), ref, GetImageInfoOpts{TargetPlatform: "linux/amd64"})
		Expect(err).NotTo(HaveOccurred())
		Expect(info.ID).To(Equal("sha256:" + storageID))
		Expect(info.RepoDigest).To(Equal(expectedDigest))
	},
		Entry("tagless image", imageRef, []string(nil), manifestDigest, "registry.example.org/project/stage@"+manifestDigest),
		Entry("only a foreign alias remains", imageRef, []string{"registry.example.org/foreign@sha256:" + storageID}, manifestDigest, "registry.example.org/project/stage@"+manifestDigest),
		Entry("normalizes Docker Hub repository", "docker.io/library/base:tag", []string(nil), manifestDigest, "base@"+manifestDigest),
		Entry("digest-pinned reference", "registry.example.org/project/base@"+manifestDigest, []string(nil), manifestDigest, "registry.example.org/project/base@"+manifestDigest),
		Entry("unprefixed image ID is not a repository", storageID, []string(nil), manifestDigest, ""),
		Entry("short image ID is not a repository", storageID[:12], []string(nil), manifestDigest, ""),
		Entry("a shorter resolved image ID is not a repository", storageID[:8], []string(nil), manifestDigest, ""),
		Entry("hex repository name is not the resolved image ID", "deadbeef1234", []string(nil), manifestDigest, "deadbeef1234@"+manifestDigest),
		Entry("explicit hex repository tag is not an image ID", storageID[:12]+":latest", []string(nil), manifestDigest, storageID[:12]+"@"+manifestDigest),
		Entry("prefixed image ID is not a repository", "sha256:"+storageID, []string(nil), manifestDigest, ""),
		Entry("preserves an available repository digest", imageRef, []string{"registry.example.org/project/stage@sha256:" + storageID}, manifestDigest, "registry.example.org/project/stage@sha256:"+storageID),
		Entry("does not invent a missing manifest digest", imageRef, []string(nil), "", ""),
	)

	It("returns no info for an image missing in local storage", func() {
		info, err := NewBuildahBackend(&buildahstub.BuildahStub{}, BuildahBackendOptions{}).
			GetImageInfo(context.Background(), imageRef, GetImageInfoOpts{})
		Expect(err).ToNot(HaveOccurred())
		Expect(info).To(BeNil())
	})
})

var _ = Describe("BuildahBackend createContainers", func() {
	It("re-pulls image by ref when cached imageID is missing locally", func() {
		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.FromCommandFunc = func(_ context.Context, _, imageRef string, _ buildah.FromCommandOpts) (string, error) {
			switch imageRef {
			case "sha256:stale":
				return "", fmt.Errorf("locating image with name %q: %w", imageRef, storage.ErrImageUnknown)
			case "sha256:fresh":
				return "container-id", nil
			default:
				return "", errors.New("unexpected image ref")
			}
		}
		fakeBuildah.PullFunc = func(_ context.Context, ref string, _ buildah.PullOpts) (string, error) {
			Expect(ref).To(Equal("registry.example.org/project/stage:tag"))
			return "sha256:fresh", nil
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})
		backend.storePulledImageID("registry.example.org/project/stage:tag", "linux/amd64", "sha256:stale")

		containers, err := backend.createContainers(context.Background(), []string{"registry.example.org/project/stage:tag"}, CommonOpts{TargetPlatform: "linux/amd64"})
		Expect(err).ToNot(HaveOccurred())
		Expect(containers).To(HaveLen(1))
		Expect(fakeBuildah.FromCommandImages).To(Equal([]string{"sha256:stale", "sha256:fresh"}))
		Expect(fakeBuildah.PullRefs).To(Equal([]string{"registry.example.org/project/stage:tag"}))

		cachedID, ok := backend.getPulledImageID("registry.example.org/project/stage:tag", "linux/amd64")
		Expect(ok).To(BeTrue())
		Expect(cachedID).To(Equal("sha256:fresh"))
	})

	It("serializes re-pulls after cached imageID misses", func() {
		const (
			imageRef     = "registry.example.org/project/stage:tag"
			platform     = "linux/amd64"
			staleImageID = "sha256:stale"
			freshImageID = "sha256:fresh"
		)

		firstPullStarted := make(chan struct{})
		releaseFirstPull := make(chan struct{})
		secondPullStarted := make(chan struct{}, 1)
		var pullCalls atomic.Int32
		var staleFromCalls atomic.Int32

		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.FromCommandFunc = func(_ context.Context, _, imageRef string, _ buildah.FromCommandOpts) (string, error) {
			switch imageRef {
			case staleImageID:
				staleFromCalls.Add(1)
				return "", fmt.Errorf("locating image with name %q: %w", imageRef, storage.ErrImageUnknown)
			case freshImageID:
				return "container-id", nil
			default:
				return "", fmt.Errorf("unexpected image ref %q", imageRef)
			}
		}
		fakeBuildah.PullFunc = func(_ context.Context, ref string, _ buildah.PullOpts) (string, error) {
			if ref != imageRef {
				return "", fmt.Errorf("unexpected image ref %q", ref)
			}

			switch pullCalls.Add(1) {
			case 1:
				close(firstPullStarted)
				<-releaseFirstPull
			case 2:
				secondPullStarted <- struct{}{}
			default:
				return "", errors.New("unexpected pull")
			}

			return freshImageID, nil
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})
		backend.storePulledImageID(imageRef, platform, staleImageID)

		createContainers := func() <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := backend.createContainers(context.Background(), []string{imageRef}, CommonOpts{TargetPlatform: platform})
				done <- err
			}()
			return done
		}

		firstDone := createContainers()
		Eventually(firstPullStarted).Should(BeClosed())

		secondDone := createContainers()
		Eventually(staleFromCalls.Load).Should(Equal(int32(2)))
		Consistently(secondPullStarted).ShouldNot(Receive())

		close(releaseFirstPull)
		Eventually(firstDone).Should(Receive(Succeed()))
		Eventually(secondDone).Should(Receive(Succeed()))
		Expect(pullCalls.Load()).To(Equal(int32(2)))
	})
})

type stubMountsInstruction struct {
	mounts    []*instructions.Mount
	applyFunc func() error
}

func (i *stubMountsInstruction) Name() string { return "RUN" }

func (i *stubMountsInstruction) Apply(_ context.Context, _ string, _ buildah.Buildah, _ buildah.CommonOpts, _ BuildContextArchiver) error {
	if i.applyFunc != nil {
		return i.applyFunc()
	}
	return nil
}

func (i *stubMountsInstruction) UsesBuildContext() bool { return false }

func (i *stubMountsInstruction) GetMounts() []*instructions.Mount { return i.mounts }

var _ = Describe("BuildahBackend ensureRunMountImages", func() {
	const (
		imageRef = "registry.example.org/project/stage:tag"
		platform = "linux/amd64"
	)

	newRunInstruction := func(from string) *stubMountsInstruction {
		return &stubMountsInstruction{mounts: []*instructions.Mount{
			{Type: instructions.MountTypeBind, From: from, Target: "/mnt"},
			{Type: instructions.MountTypeTmpfs, Target: "/tmp"},
		}}
	}

	It("pulls the run mount from-image missing in local storage", func() {
		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.PullFunc = func(_ context.Context, ref string, _ buildah.PullOpts) (string, error) {
			Expect(ref).To(Equal(imageRef))
			return "sha256:fresh", nil
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})

		err := backend.ensureRunMountImages(context.Background(), []InstructionInterface{newRunInstruction(imageRef)}, CommonOpts{TargetPlatform: platform})
		Expect(err).ToNot(HaveOccurred())
		Expect(fakeBuildah.InspectRefs).To(Equal([]string{imageRef, imageRef}))
		Expect(fakeBuildah.PullRefs).To(Equal([]string{imageRef}))

		cachedID, ok := backend.getPulledImageID(imageRef, platform)
		Expect(ok).To(BeTrue())
		Expect(cachedID).To(Equal("sha256:fresh"))
	})

	It("does not pull when the from-image is already in local storage", func() {
		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.InspectFunc = func(_ context.Context, _ string) (*thirdparty.BuilderInfo, error) {
			return &thirdparty.BuilderInfo{OCIv1: v1.Image{Platform: v1.Platform{OS: "linux", Architecture: "amd64"}}}, nil
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})

		err := backend.ensureRunMountImages(context.Background(), []InstructionInterface{newRunInstruction(imageRef)}, CommonOpts{TargetPlatform: platform})
		Expect(err).ToNot(HaveOccurred())
		Expect(fakeBuildah.PullRefs).To(BeEmpty())
	})

	It("fails without pulling when the local from-image platform mismatches the target platform", func() {
		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.InspectFunc = func(_ context.Context, _ string) (*thirdparty.BuilderInfo, error) {
			return &thirdparty.BuilderInfo{OCIv1: v1.Image{Platform: v1.Platform{OS: "linux", Architecture: "arm64"}}}, nil
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})

		err := backend.ensureRunMountImages(context.Background(), []InstructionInterface{newRunInstruction(imageRef)}, CommonOpts{TargetPlatform: platform})
		Expect(err).To(MatchError(ContainSubstring("but target platform is")))
		Expect(fakeBuildah.PullRefs).To(BeEmpty())
	})

	It("does not pull again when a concurrent caller already pulled the image", func() {
		var pulled atomic.Bool
		var inspectCalls atomic.Int32
		firstPullStarted := make(chan struct{})
		releaseFirstPull := make(chan struct{})
		var pullCalls atomic.Int32

		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.InspectFunc = func(_ context.Context, _ string) (*thirdparty.BuilderInfo, error) {
			inspectCalls.Add(1)
			if pulled.Load() {
				return &thirdparty.BuilderInfo{OCIv1: v1.Image{Platform: v1.Platform{OS: "linux", Architecture: "amd64"}}}, nil
			}
			return nil, nil
		}
		fakeBuildah.PullFunc = func(_ context.Context, ref string, _ buildah.PullOpts) (string, error) {
			if ref != imageRef {
				return "", fmt.Errorf("unexpected image ref %q", ref)
			}
			if pullCalls.Add(1) > 1 {
				return "", errors.New("unexpected second pull")
			}
			close(firstPullStarted)
			<-releaseFirstPull
			pulled.Store(true)
			return "sha256:fresh", nil
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})

		ensure := func() <-chan error {
			done := make(chan error, 1)
			go func() {
				done <- backend.ensureImageLocally(context.Background(), imageRef, CommonOpts{TargetPlatform: platform})
			}()
			return done
		}

		firstDone := ensure()
		Eventually(firstPullStarted).Should(BeClosed())

		secondDone := ensure()
		Eventually(inspectCalls.Load).Should(BeNumerically(">=", 3))

		close(releaseFirstPull)
		Eventually(firstDone).Should(Receive(Succeed()))
		Eventually(secondDone).Should(Receive(Succeed()))
		Expect(pullCalls.Load()).To(Equal(int32(1)))
	})

	It("fails when the pull fails", func() {
		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.PullFunc = func(_ context.Context, _ string, _ buildah.PullOpts) (string, error) {
			return "", errors.New("no such host")
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})

		err := backend.ensureRunMountImages(context.Background(), []InstructionInterface{newRunInstruction(imageRef)}, CommonOpts{TargetPlatform: platform})
		Expect(err).To(MatchError(ContainSubstring("unable to pull image")))
	})

	It("skips instructions without mounts and mounts without from", func() {
		fakeBuildah := &buildahstub.BuildahStub{}
		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})

		instrs := []InstructionInterface{
			&stubMountsInstruction{mounts: []*instructions.Mount{{Type: instructions.MountTypeBind, Target: "/ctx"}}},
		}

		err := backend.ensureRunMountImages(context.Background(), instrs, CommonOpts{TargetPlatform: platform})
		Expect(err).ToNot(HaveOccurred())
		Expect(fakeBuildah.InspectRefs).To(BeEmpty())
		Expect(fakeBuildah.PullRefs).To(BeEmpty())
	})

	It("BuildDockerfileStage pulls the missing run mount image before applying instructions", func() {
		var events []string

		fakeBuildah := &buildahstub.BuildahStub{}
		fakeBuildah.PullFunc = func(_ context.Context, ref string, _ buildah.PullOpts) (string, error) {
			Expect(ref).To(Equal(imageRef))
			events = append(events, "pull")
			return "sha256:fresh", nil
		}

		instr := newRunInstruction(imageRef)
		instr.applyFunc = func() error {
			events = append(events, "apply")
			return nil
		}

		backend := NewBuildahBackend(fakeBuildah, BuildahBackendOptions{})

		_, err := backend.BuildDockerfileStage(context.Background(), "base-image:tag", BuildDockerfileStageOptions{
			CommonOpts: CommonOpts{TargetPlatform: platform},
		}, instr)
		Expect(err).ToNot(HaveOccurred())
		Expect(events).To(Equal([]string{"pull", "apply"}))
	})
})

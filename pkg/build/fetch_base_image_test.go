package build

import (
	"context"
	"errors"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/samber/lo"
	"go.podman.io/storage"

	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/build/stage/instruction"
	"github.com/werf/werf/v3/pkg/buildah"
	"github.com/werf/werf/v3/pkg/buildah/thirdparty"
	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/test/pkg/buildahstub"
)

var _ = ginkgo.DescribeTable("uses the local arm64 base after an amd64 pull moves the tag", func(ctx ginkgo.SpecContext, dockerfile bool) {
	const ref = "registry.example.org/base:latest"
	const platform = "linux/arm64"
	armID := strings.Repeat("a", 64)
	digest := "registry.example.org/base@sha256:" + strings.Repeat("c", 64)
	arch, id := "arm64", armID
	stub := &buildahstub.BuildahStub{}
	stub.InspectFunc = func(_ context.Context, name string) (*thirdparty.BuilderInfo, error) {
		info := &thirdparty.BuilderInfo{FromImageID: id}
		info.OCIv1.Platform = v1.Platform{OS: "linux", Architecture: arch}
		if name == "sha256:"+armID {
			info.FromImageID = armID
			info.OCIv1.Architecture = "arm64"
			info.Config = `{"os":"linux","architecture":"arm64"}`
		} else {
			gomega.Expect(name).To(gomega.Equal(ref))
		}
		info.Docker.Config = lo.ToPtr(lo.FromPtr(info.Docker.Config))
		return info, nil
	}
	stub.ImagesFunc = func(context.Context, buildah.ImagesOptions) (image.ImagesList, error) {
		return image.ImagesList{{ID: id, RepoDigests: []string{digest}}}, nil
	}
	stub.PullFunc = func(_ context.Context, _ string, opts buildah.PullOpts) (string, error) {
		gomega.Expect(opts.TargetPlatform).To(gomega.Equal("linux/amd64"))
		arch, id = "amd64", strings.Repeat("b", 64)
		return id, nil
	}
	backend := container_backend.NewBuildahBackend(stub, container_backend.BuildahBackendOptions{})
	stub.FromCommandFunc = func(context.Context, string, string, buildah.FromCommandOpts) (string, error) {
		return "", storage.ErrImageUnknown
	}
	srv, _ := newPublicationLockServer()
	phase, _, _ := newPublicationPhase(ctx, &publicationStorageManager{primary: &publicationStorage{}}, srv.URL, false, 10)
	img := newLocalBaseImage(ctx, phase, backend, ref, digest)
	img.IsDockerfileImage = dockerfile
	opts := &stage.BaseStageOptions{ImageName: img.Name, TargetPlatform: platform}
	var stg stage.Interface = &stage.FromStage{BaseStage: stage.NewBaseStage(stage.From, opts)}
	if dockerfile {
		stg = &instruction.From{BaseStage: *stage.NewBaseStage("FROM", opts), BaseImageReference: ref}
	}
	stg.SetDigest("shared-digest")
	stg.SetStageImage(phase.Conveyor.GetOrCreateStageImage("out", img.GetBaseStageImage(), stg, img))
	if dockerfile {
		stg.GetStageImage().Builder.DockerfileStageBuilder()
	} else {
		stg.GetStageImage().Builder.StapelStageBuilder()
	}

	result, err := phase.fetchBaseImageForStage(ctx, img, stg)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(result.BaseImagePulled).To(gomega.BeFalse())
	gomega.Expect(stub.PullRefs).To(gomega.BeEmpty())

	gomega.Expect(backend.Pull(ctx, ref, container_backend.PullOpts{TargetPlatform: "linux/amd64"})).To(gomega.Succeed())
	current, err := backend.GetImageInfo(ctx, ref, container_backend.GetImageInfoOpts{TargetPlatform: platform})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(current).To(gomega.BeNil())

	_, err = phase.atomicBuildStageImage(ctx, img, stg)
	gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(storage.ErrImageUnknown.Error())))
	gomega.Expect(stub.FromCommandImages).To(gomega.Equal([]string{"sha256:" + armID}))
	gomega.Expect(stub.PullRefs).To(gomega.Equal([]string{ref}))

	arch, id = "arm64", strings.Repeat("d", 64)
	next, err := img.FetchBaseImage(ctx)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(next.LocalBaseImageID).To(gomega.Equal("sha256:" + id))
},
	ginkgo.Entry("Stapel", false),
	ginkgo.Entry("staged Dockerfile", true),
)

var _ = ginkgo.It("does not cache a rejected local base across builds after a failed pull", func(ctx ginkgo.SpecContext) {
	const ref = "registry.example.org/base:latest"
	const platform = "linux/arm64"
	id := strings.Repeat("a", 64)
	stub := &buildahstub.BuildahStub{}
	stub.InspectFunc = func(_ context.Context, name string) (*thirdparty.BuilderInfo, error) {
		gomega.Expect(name).To(gomega.Equal(ref))
		info := &thirdparty.BuilderInfo{FromImageID: id}
		info.OCIv1.Platform = v1.Platform{OS: "linux", Architecture: "arm64"}
		info.Docker.Config = lo.ToPtr(lo.FromPtr(info.Docker.Config))
		return info, nil
	}
	stub.ImagesFunc = func(context.Context, buildah.ImagesOptions) (image.ImagesList, error) {
		return image.ImagesList{{ID: id}}, nil
	}
	stub.PullFunc = func(context.Context, string, buildah.PullOpts) (string, error) {
		return "", errors.New("registry unavailable")
	}
	backend := container_backend.NewBuildahBackend(stub, container_backend.BuildahBackendOptions{})
	img := newLocalBaseImage(ctx, newTestBuildPhase(&publicationStorageManager{}, nil), backend, ref, "registry.example.org/base@sha256:"+strings.Repeat("c", 64))
	result, err := img.FetchBaseImage(ctx)
	gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("registry unavailable")))
	gomega.Expect(result.LocalBaseImageID).To(gomega.BeEmpty())
	gomega.Expect(stub.PullRefs).To(gomega.Equal([]string{ref}))

	id = strings.Repeat("b", 64)
	current, err := backend.GetImageInfo(ctx, ref, container_backend.GetImageInfoOpts{TargetPlatform: platform})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(current.ID).To(gomega.Equal("sha256:" + id))
	gomega.Expect(current.RepoDigest).To(gomega.BeEmpty())
})

package storage

import (
	"context"
	"errors"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/docker_registry"
	registry_api "github.com/werf/werf/v3/pkg/docker_registry/api"
	"github.com/werf/werf/v3/pkg/docker_registry/container_registry_extensions"
	"github.com/werf/werf/v3/pkg/image"
)

var _ = Describe("RepoStagesStorage.MutateAndPushImage manifest annotations", func() {
	var (
		storage *RepoStagesStorage
		src     string
		dest    string
	)

	BeforeEach(func(ctx SpecContext) {
		storage, _ = newTagCacheRepoStagesStorage(ctx, nil)
		src = storage.RepoAddress + ":src"
		dest = storage.RepoAddress + ":dest"
		pushRandomImage(src)
	})

	fetchManifest := func(ctx SpecContext, reference string) *v1.Manifest {
		ref, err := name.ParseReference(reference, name.Insecure)
		Expect(err).NotTo(HaveOccurred())
		img, err := remote.Image(ref, remote.WithContext(ctx))
		Expect(err).NotTo(HaveOccurred())
		manifest, err := img.Manifest()
		Expect(err).NotTo(HaveOccurred())
		return manifest
	}

	It("publishes the annotations on an OCI manifest", func(ctx SpecContext) {
		stageImage := container_backend.NewLegacyStageImage(nil, dest, nil, "")
		opts := MutateAndPushImageOptions{ManifestAnnotations: map[string]string{"com.example.channel": "pilot"}}

		Expect(storage.MutateAndPushImage(ctx, src, dest, image.SpecConfig{}, stageImage, opts)).To(Succeed())

		manifest := fetchManifest(ctx, dest)
		Expect(manifest.MediaType).To(Equal(types.OCIManifestSchema1))
		Expect(manifest.Annotations).To(Equal(map[string]string{"com.example.channel": "pilot"}))
	})

	DescribeTable("publishes a Docker manifest without annotations when the map is empty",
		func(ctx SpecContext, annotations map[string]string) {
			stageImage := container_backend.NewLegacyStageImage(nil, dest, nil, "")

			Expect(storage.MutateAndPushImage(ctx, src, dest, image.SpecConfig{}, stageImage, MutateAndPushImageOptions{ManifestAnnotations: annotations})).To(Succeed())

			manifest := fetchManifest(ctx, dest)
			Expect(manifest.MediaType).To(Equal(types.DockerManifestSchema2))
			Expect(manifest.Annotations).To(BeEmpty())
		},
		Entry("nil map", map[string]string(nil)),
		Entry("empty map", map[string]string{}),
	)
})

type pushImageRegistryStub struct {
	docker_registry.Interface

	pushedRef  string
	pushedOpts *docker_registry.PushImageOptions
	mutatedCF  *v1.ConfigFile
}

func (r *pushImageRegistryStub) PushImage(_ context.Context, reference string, opts *docker_registry.PushImageOptions) error {
	r.pushedRef = reference
	r.pushedOpts = opts
	return nil
}

func (r *pushImageRegistryStub) MutateAndPushImage(ctx context.Context, _, destinationReference string, opts ...registry_api.MutateOption) error {
	destRef, err := name.ParseReference(destinationReference)
	if err != nil {
		return err
	}

	mutatedImageOrIndex, _, err := registry_api.MutateImageOrIndex(ctx, registry_api.MutateImageOrIndexOpts{
		ImageOrIndex:      empty.Image,
		Dest:              destRef,
		IsDestRefByDigest: false,
		MutateOptions:     opts,
	})
	if err != nil {
		return err
	}

	mutatedImage, ok := mutatedImageOrIndex.(v1.Image)
	if !ok {
		return nil
	}

	r.mutatedCF, err = mutatedImage.ConfigFile()
	if err != nil {
		return err
	}

	return nil
}

var _ = Describe("RepoStagesStorage", func() {
	It("publishes image metadata without listing registry tags", func(ctx SpecContext) {
		registry := &metadataPushRegistry{pushImageRegistryStub: &pushImageRegistryStub{}}
		storage := &RepoStagesStorage{RepoAddress: "registry.example/project", DockerRegistry: registry}

		Expect(storage.PutImageMetadata(ctx, "project", "app", "commit", "stage")).To(Succeed())
		Expect(registry.pushedRef).To(Equal(makeRepoImageMetadataName(storage.RepoAddress, "app", "commit", "stage")))
		Expect(registry.pushedOpts.Labels).To(HaveKeyWithValue(image.WerfLabel, "project"))
		Expect(registry.pushedOpts.ManifestFormat).To(BeEmpty(), "service records stay in the default format")
	})

	It("publishes the scratch stage manifest in the OCI format", func(ctx SpecContext) {
		registry := &metadataPushRegistry{pushImageRegistryStub: &pushImageRegistryStub{}}
		storage := &RepoStagesStorage{RepoAddress: "registry.example/project", DockerRegistry: registry}

		ref := "registry.example/project:digest-1700000000"
		Expect(storage.PostManifest(ctx, ref, container_backend.PostManifestOpts{Labels: []string{"werf=project"}, LayerCompression: image.LayerCompression{Format: image.LayerCompressionZstd}})).To(Succeed())
		Expect(registry.pushedRef).To(Equal(ref))
		Expect(registry.pushedOpts.Labels).To(HaveKeyWithValue("werf", "project"))
		Expect(registry.pushedOpts.ManifestFormat).To(Equal(container_registry_extensions.ManifestFormatOCI))
		Expect(registry.pushedOpts.LayerCompression.Format).To(Equal(image.LayerCompressionZstd))
	})

	DescribeTable("managed image name encoding", func(imageName, encodedName string) {
		Expect(slugImageName(imageName)).To(Equal(encodedName))
		Expect(unslugImageName(encodedName)).To(Equal(imageName))
	},
		Entry("plus signs", "libstdc++", "libstdc__plus____plus__"),
	)

	DescribeTable("custom tag check against the content-based tag",
		func(ctx SpecContext, customTagInfo *image.Info, registryErr error, expectedErr string) {
			registry := newFakeRegistry()
			const customTagRef = "registry.example/project:v1.0.0"
			registry.tryGetInfo[customTagRef] = customTagInfo
			if registryErr != nil {
				registry.tryGetErr[customTagRef] = registryErr
			}
			storage := &RepoStagesStorage{RepoAddress: "registry.example/project", DockerRegistry: registry}
			stageDesc := &image.StageDesc{
				StageID: image.NewStageID("deadbeef", 1700000000),
				Info:    &image.Info{ID: "sha256:content"},
			}

			err := storage.CheckStageCustomTag(ctx, stageDesc, "v1.0.0")
			if expectedErr == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(expectedErr)))
		},
		Entry("same image ID passes", &image.Info{ID: "sha256:content"}, nil, ""),
		Entry("stale custom tag is rejected", &image.Info{ID: "sha256:stale"}, nil,
			`custom tag "v1.0.0" image must be the same as associated content-based tag "deadbeef-1700000000" image`),
		Entry("missing custom tag is rejected", nil, nil, `custom tag "v1.0.0" not found`),
		Entry("registry failure propagates", nil, errors.New("registry unavailable"), "registry unavailable"),
	)

	It("pushes a manifest-only image to the registry in PostManifest", func(ctx SpecContext) {
		registry := &pushImageRegistryStub{}
		storage := &RepoStagesStorage{DockerRegistry: registry}

		err := storage.PostManifest(ctx, "registry.example/project:tag", container_backend.PostManifestOpts{
			Labels: []string{"werf=project", "werf-stage-content-digest=digest"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(registry.pushedRef).To(Equal("registry.example/project:tag"))
		Expect(registry.pushedOpts).NotTo(BeNil())
		Expect(registry.pushedOpts.Labels).To(Equal(map[string]string{
			"werf":                      "project",
			"werf-stage-content-digest": "digest",
		}))
	})

	It("fails on malformed manifest label specs", func(ctx SpecContext) {
		storage := &RepoStagesStorage{DockerRegistry: &pushImageRegistryStub{}}

		err := storage.PostManifest(ctx, "registry.example/project:tag", container_backend.PostManifestOpts{
			Labels: []string{"broken-label"},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("expected KEY=VALUE"))
	})

	It("accepts target platform option for manifest creation", func(ctx SpecContext) {
		registry := &pushImageRegistryStub{}
		storage := &RepoStagesStorage{DockerRegistry: registry}

		err := storage.PostManifest(ctx, "registry.example/project:tag", container_backend.PostManifestOpts{
			CommonOpts: container_backend.CommonOpts{TargetPlatform: "linux/amd64"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(registry.pushedRef).To(Equal("registry.example/project:tag"))
	})

	It("rejects unsupported manifests option", func(ctx SpecContext) {
		storage := &RepoStagesStorage{DockerRegistry: &pushImageRegistryStub{}}

		err := storage.PostManifest(ctx, "registry.example/project:tag", container_backend.PostManifestOpts{
			Manifests: []*image.Info{{Name: "registry.example/project:tag"}},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unsupported manifests option"))
	})

	It("preserves target platform in repo-backed mutation", func(ctx SpecContext) {
		registry := &pushImageRegistryStub{}
		storage := &RepoStagesStorage{DockerRegistry: registry}
		stageImage := container_backend.NewLegacyStageImage(nil, "registry.example/project:tag", nil, "linux/amd64")

		err := storage.MutateAndPushImage(ctx, "registry.example/project:src", "registry.example/project:dest", image.SpecConfig{}, stageImage, MutateAndPushImageOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(registry.mutatedCF).NotTo(BeNil())
		Expect(registry.mutatedCF.OS).To(Equal("linux"))
		Expect(registry.mutatedCF.Architecture).To(Equal("amd64"))
		Expect(registry.mutatedCF.Variant).To(BeEmpty())
	})
})

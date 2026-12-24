package container_backend

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/containerd/containerd/content"
	"github.com/containerd/containerd/content/local"
	"github.com/containerd/containerd/images"
	"github.com/containerd/containerd/images/archive"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/werf"
)

var _ = ginkgo.It("selects the exact saved variant and retains the descriptor media type", func(ctx ginkgo.SpecContext) {
	store, err := local.NewStore(ginkgo.GinkgoT().TempDir())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	index := ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}}
	for _, variant := range []string{"v7", "v6"} {
		cfg, err := writeImageJSON(ctx, store, ocispec.MediaTypeImageConfig, v1.ConfigFile{OS: "linux", Architecture: "arm", Variant: variant})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		desc, err := writeImageJSON(ctx, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, Config: cfg, Layers: []ocispec.Descriptor{}})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		index.Manifests = append(index.Manifests, desc)
	}
	root, err := writeImageJSON(ctx, store, ocispec.MediaTypeImageIndex, index)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	manifest, cfg, err := savedImageConfig(ctx, store, root, "linux/arm/v6")
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(cfg.Variant).To(gomega.Equal("v6"))
	gomega.Expect(manifest.MediaType).To(gomega.Equal(ocispec.MediaTypeImageManifest))
	_, _, err = savedImageConfig(ctx, store, root, "linux/amd64")
	gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("no saved image for platform")))
})

var _ BackendLoaderStorer = (*ociArchiveBackend)(nil)

type ociArchiveBackend struct {
	saved    io.Reader
	saveErr  error
	closeErr error
	closed   bool
	loadErr  error

	store  content.Store
	loaded *ocispec.Descriptor
}

func (b *ociArchiveBackend) SaveImageToStream(context.Context, string) (io.ReadCloser, error) {
	return b, b.saveErr
}

func (b *ociArchiveBackend) Read(p []byte) (int, error) { return b.saved.Read(p) }

func (b *ociArchiveBackend) Close() error {
	b.closed = true
	return b.closeErr
}

func (b *ociArchiveBackend) LoadImageFromStream(ctx context.Context, input io.Reader) (string, error) {
	if b.loadErr != nil {
		return "", b.loadErr
	}
	index, err := archive.ImportIndex(ctx, b.store, input)
	if err != nil {
		return "", err
	}
	b.loaded = &index
	return "sha256:loaded", nil
}

var _ = ginkgo.Describe("mutateOCIArchive", func() {
	const layerMediaType = ocispec.MediaTypeImageLayerZstd

	newStore := func() content.Store {
		store, err := local.NewStore(ginkgo.GinkgoT().TempDir())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return store
	}

	saveArchive := func(ctx context.Context, architectures ...string) []byte {
		store := newStore()
		index := ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex}
		for _, architecture := range architectures {
			layer := []byte("layer of " + architecture)
			layerDesc := ocispec.Descriptor{MediaType: layerMediaType, Digest: digest.FromBytes(layer), Size: int64(len(layer))}
			gomega.Expect(content.WriteBlob(ctx, store, architecture, bytes.NewReader(layer), layerDesc)).To(gomega.Succeed())

			config, err := writeImageJSON(ctx, store, ocispec.MediaTypeImageConfig, v1.ConfigFile{
				OS: "linux", Architecture: architecture, Config: v1.Config{Cmd: []string{"/bin/sh"}, Labels: map[string]string{"base": "true"}},
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			manifest, err := writeImageJSON(ctx, store, ocispec.MediaTypeImageManifest, ocispec.Manifest{
				Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{layerDesc},
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			manifest.Platform = &ocispec.Platform{OS: "linux", Architecture: architecture}
			index.Manifests = append(index.Manifests, manifest)
		}
		root, err := writeImageJSON(ctx, store, ocispec.MediaTypeImageIndex, index)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		var buf bytes.Buffer
		gomega.Expect(archive.Export(ctx, store, &buf, archive.WithManifest(root), archive.WithSkipDockerManifest(), archive.WithAllPlatforms())).To(gomega.Succeed())
		return buf.Bytes()
	}

	ginkgo.BeforeEach(func() {
		gomega.Expect(werf.Init(ginkgo.GinkgoT().TempDir(), "")).To(gomega.Succeed())
	})

	ginkgo.It("loads only the target platform with a new config and untouched layers", func(ctx ginkgo.SpecContext) {
		backend := &ociArchiveBackend{saved: bytes.NewReader(saveArchive(ctx, "amd64", "arm64")), store: newStore()}

		id, err := mutateOCIArchive(ctx, "project:stage", "linux/arm64", image.SpecConfig{Labels: map[string]string{"werf": "project"}}, backend)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(id).To(gomega.Equal("sha256:loaded"))
		gomega.Expect(backend.closed).To(gomega.BeTrue())

		manifests, err := images.Children(ctx, backend.store, *backend.loaded)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(manifests).To(gomega.HaveLen(1))

		manifest, config, err := savedImageConfig(ctx, backend.store, *backend.loaded, "linux/arm64")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(config.Config.Labels).To(gomega.Equal(map[string]string{"werf": "project"}))
		gomega.Expect(config.Config.Cmd).To(gomega.Equal([]string{"/bin/sh"}))

		gomega.Expect(manifest.Layers).To(gomega.HaveLen(1))
		gomega.Expect(manifest.Layers[0].MediaType).To(gomega.Equal(layerMediaType))
		layer, err := content.ReadBlob(ctx, backend.store, manifest.Layers[0])
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(string(layer)).To(gomega.Equal("layer of arm64"))
	})

	ginkgo.DescribeTable("reports the failed step and loads nothing",
		func(ctx ginkgo.SpecContext, targetPlatform string, prepare func(*ociArchiveBackend), expectedErr string) {
			backend := &ociArchiveBackend{saved: bytes.NewReader(saveArchive(ctx, "amd64")), store: newStore()}
			prepare(backend)

			_, err := mutateOCIArchive(ctx, "project:stage", targetPlatform, image.SpecConfig{}, backend)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(expectedErr)))
			gomega.Expect(backend.loaded).To(gomega.BeNil())
			gomega.Expect(backend.closed).To(gomega.Equal(backend.saveErr == nil))
		},
		ginkgo.Entry("save", "linux/amd64", func(b *ociArchiveBackend) { b.saveErr = errors.New("boom") }, "save Docker image: boom"),
		ginkgo.Entry("broken archive", "linux/amd64", func(b *ociArchiveBackend) { b.saved = strings.NewReader("not a tar archive") }, "import Docker image archive"),
		ginkgo.Entry("close", "linux/amd64", func(b *ociArchiveBackend) { b.closeErr = errors.New("boom") }, "close Docker image archive: boom"),
		ginkgo.Entry("absent platform", "linux/arm64", func(*ociArchiveBackend) {}, `no saved image for platform "linux/arm64"`),
		ginkgo.Entry("load", "linux/amd64", func(b *ociArchiveBackend) { b.loadErr = errors.New("boom") }, "load mutated OCI image: boom"),
	)
})

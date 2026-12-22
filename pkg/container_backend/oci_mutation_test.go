package container_backend

import (
	"github.com/containerd/containerd/content/local"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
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

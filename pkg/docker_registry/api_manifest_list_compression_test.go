package docker_registry

import (
	"context"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.DescribeTable("api.PushManifestList manifest list format", func(children []manifestListChild, expectedIndexType types.MediaType) {
	ctx := context.Background()
	fixture := newWritableBearerRegistryFixture()
	ginkgo.DeferCleanup(fixture.server.Close)
	registry := newAPI(apiOptions{InsecureRegistry: true})
	repo := strings.TrimPrefix(fixture.server.URL, "http://") + "/repo"

	manifests, platforms := pushChildImages(ctx, registry, repo, children)

	listRef := repo + ":multiarch"
	gomega.Expect(registry.PushManifestList(ctx, listRef, ManifestListOptions{
		Manifests: manifests,
		Platforms: platforms,
	})).To(gomega.Succeed())

	desc, _, err := registry.getImageDesc(ctx, listRef)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(desc.MediaType).To(gomega.Equal(expectedIndexType))

	ii, err := desc.ImageIndex()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	im, err := ii.IndexManifest()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(im.MediaType).To(gomega.Equal(expectedIndexType))
	gomega.Expect(im.Manifests).To(gomega.HaveLen(len(children)))

	for i, child := range children {
		gomega.Expect(im.Manifests[i].MediaType).To(gomega.Equal(child.expectedTypeOut))
		gomega.Expect(im.Manifests[i].Platform.String()).To(gomega.Equal(child.platform))

		childImage, err := ii.Image(im.Manifests[i].Digest)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		layers, err := childImage.Layers()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(layers).To(gomega.HaveLen(1))
		gomega.Expect(layers[0].MediaType()).To(gomega.Equal(child.layerType))
	}
},
	ginkgo.Entry("keeps the docker manifest list for docker children", []manifestListChild{dockerChild}, types.DockerManifestList),
	ginkgo.Entry("keeps the docker manifest list for OCI gzip children", []manifestListChild{ociGzipChild}, types.DockerManifestList),
	ginkgo.Entry("publishes an OCI index for zstd layers", []manifestListChild{ociZstdChild}, types.OCIImageIndex),
	ginkgo.Entry("publishes an OCI index for uncompressed layers", []manifestListChild{ociUncompressedChild}, types.OCIImageIndex),
	ginkgo.Entry("publishes an oci index for mixed children", []manifestListChild{dockerChild, ociZstdChild}, types.OCIImageIndex),
)

var _ = ginkgo.DescribeTable("api.MutateAndPushImage manifest list format", func(children []manifestListChild, expectedIndexType types.MediaType) {
	ctx := context.Background()
	fixture := newWritableBearerRegistryFixture()
	ginkgo.DeferCleanup(fixture.server.Close)
	registry := newAPI(apiOptions{InsecureRegistry: true})
	repo := strings.TrimPrefix(fixture.server.URL, "http://") + "/repo"

	var ii v1.ImageIndex = empty.Index
	for _, child := range children {
		img := buildChildImage(child)
		desc, err := partial.Descriptor(img)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		cf, err := img.ConfigFile()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		desc.Platform = cf.Platform()
		ii = mutate.AppendManifests(ii, mutate.IndexAddendum{Add: img, Descriptor: *desc})
	}
	ii = mutate.IndexMediaType(ii, types.DockerManifestList)

	sourceRef := repo + ":source"
	sourceParsedRef, err := name.ParseReference(sourceRef, registry.parseReferenceOptionsForHost(sourceRef)...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(registry.writeToRemote(ctx, sourceParsedRef, ii)).To(gomega.Succeed())

	destRef := repo + ":dest"
	gomega.Expect(registry.MutateAndPushImage(ctx, sourceRef, destRef)).To(gomega.Succeed())

	desc, _, err := registry.getImageDesc(ctx, destRef)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(desc.MediaType).To(gomega.Equal(expectedIndexType))

	publishedIndex, err := desc.ImageIndex()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	im, err := publishedIndex.IndexManifest()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	for i, child := range children {
		gomega.Expect(im.Manifests[i].MediaType).To(gomega.Equal(child.expectedTypeOut))
	}
},
	ginkgo.Entry("keeps the docker manifest list for docker children", []manifestListChild{dockerChild}, types.DockerManifestList),
	ginkgo.Entry("keeps the docker manifest list for OCI gzip children", []manifestListChild{ociGzipChild}, types.DockerManifestList),
	ginkgo.Entry("publishes an OCI index for zstd layers", []manifestListChild{ociZstdChild}, types.OCIImageIndex),
	ginkgo.Entry("publishes an OCI index for uncompressed layers", []manifestListChild{ociUncompressedChild}, types.OCIImageIndex),
	ginkgo.Entry("publishes an oci index for mixed children", []manifestListChild{dockerChild, ociZstdChild}, types.OCIImageIndex),
)

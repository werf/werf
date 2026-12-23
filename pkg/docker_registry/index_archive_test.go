package docker_registry

import (
	"bytes"
	"context"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/validate"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/werf"
)

var _ = ginkgo.Describe("Stage archive restored to another repo", func() {
	var registry *api
	var host string

	get := func(ctx context.Context, reference string) *remote.Descriptor {
		ref, err := name.ParseReference(reference, registry.parseReferenceOptionsForHost(reference)...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		desc, err := remote.Get(ref, registry.defaultRemoteOptionsForHost(ctx, reference)...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return desc
	}

	ginkgo.BeforeEach(func() {
		gomega.Expect(werf.Init(ginkgo.GinkgoT().TempDir(), ginkgo.GinkgoT().TempDir())).To(gomega.Succeed())
		fixture := newWritableBearerRegistryFixture()
		ginkgo.DeferCleanup(fixture.server.Close)
		registry = newAPI(apiOptions{InsecureRegistry: true})
		host = strings.TrimPrefix(fixture.server.URL, "http://")
	})

	ginkgo.DescribeTable("keeps every platform of a multi-platform image", func(ctx ginkgo.SpecContext, children ...manifestListChild) {
		manifests, platforms := pushChildImages(ctx, registry, host+"/from", children)
		gomega.Expect(registry.PushManifestList(ctx, host+"/from:multi", ManifestListOptions{
			Manifests: manifests,
			Platforms: platforms,
		})).To(gomega.Succeed())

		archive := &bytes.Buffer{}
		gomega.Expect(registry.PullImageArchive(ctx, archive, host+"/from:multi")).To(gomega.Succeed())
		gomega.Expect(registry.PushImageArchive(ctx, bytesArchiveOpener(archive.Bytes()), host+"/to:multi")).To(gomega.Succeed())

		restored := get(ctx, host+"/to:multi")
		gomega.Expect(restored.Digest).To(gomega.Equal(get(ctx, host+"/from:multi").Digest))

		index, err := restored.ImageIndex()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		manifest, err := index.IndexManifest()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(manifest.Manifests).To(gomega.HaveLen(len(children)))
		for _, child := range manifest.Manifests {
			img, err := index.Image(child.Digest)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(validate.Image(img, validate.Fast)).To(gomega.Succeed())
		}
	},
		ginkgo.Entry("with docker and OCI manifests", dockerChild, ociUncompressedChild),
		ginkgo.Entry("with zstd layers", ociGzipChild, ociZstdChild),
	)

	ginkgo.It("reads and writes a single image in the docker archive format", func(ctx ginkgo.SpecContext) {
		img := buildChildImage(dockerChild)
		ref, err := name.NewTag(host+"/from:single", registry.parseReferenceOptionsForHost(host)...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(registry.writeToRemote(ctx, ref, img)).To(gomega.Succeed())
		remoteImage, err := get(ctx, ref.String()).Image()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		dockerArchive := &bytes.Buffer{}
		gomega.Expect(tarball.Write(ref, remoteImage, dockerArchive)).To(gomega.Succeed())
		archive := &bytes.Buffer{}
		gomega.Expect(registry.PullImageArchive(ctx, archive, ref.String())).To(gomega.Succeed())
		gomega.Expect(archive.Bytes()).To(gomega.Equal(dockerArchive.Bytes()))

		gomega.Expect(registry.PushImageArchive(ctx, bytesArchiveOpener(dockerArchive.Bytes()), host+"/to:single")).To(gomega.Succeed())
		restored, err := get(ctx, host+"/to:single").Image()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(configDigest(restored)).To(gomega.Equal(configDigest(img)))
	})
})

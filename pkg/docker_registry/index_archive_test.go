package docker_registry

import (
	"bytes"
	"context"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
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

	ginkgo.DescribeTable("keeps every platform of a multi-platform image", func(ctx ginkgo.SpecContext, withPlatformImages bool, expectedLayers int, children ...manifestListChild) {
		manifests, platforms := pushChildImages(ctx, registry, host+"/from", children)
		gomega.Expect(registry.PushManifestList(ctx, host+"/from:multi", ManifestListOptions{
			Manifests: manifests,
			Platforms: platforms,
		})).To(gomega.Succeed())

		archivedLayers := ArchivedLayers{}
		if withPlatformImages {
			for _, info := range manifests {
				archive := &bytes.Buffer{}
				gomega.Expect(registry.PullImageArchive(ctx, archive, info.Name, archivedLayers)).To(gomega.Succeed())
				gomega.Expect(registry.PushImageArchive(ctx, bytesArchiveOpener(archive.Bytes()), strings.Replace(info.Name, "/from:", "/to:", 1))).To(gomega.Succeed())
			}
		}
		archive := &bytes.Buffer{}
		gomega.Expect(registry.PullImageArchive(ctx, archive, host+"/from:multi", archivedLayers)).To(gomega.Succeed())
		gomega.Expect(registry.PushImageArchive(ctx, bytesArchiveOpener(archive.Bytes()), host+"/to:multi")).To(gomega.Succeed())

		restored := get(ctx, host+"/to:multi")
		gomega.Expect(restored.Digest).To(gomega.Equal(get(ctx, host+"/from:multi").Digest))

		index, err := restored.ImageIndex()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		manifest, err := index.IndexManifest()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(manifest.Manifests).To(gomega.HaveLen(len(children)))

		archivedIndex, err := readIndexArchive(bytesArchiveOpener(archive.Bytes()), ginkgo.GinkgoT().TempDir())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(countStoredLayers(archivedIndex)).To(gomega.Equal(expectedLayers))
		gomega.Expect(countStoredLayers(index)).To(gomega.Equal(len(children)))
	},
		ginkgo.Entry("without storing gzip layers of the platform images again", true, 0, dockerChild, ociGzipArm64Child),
		ginkgo.Entry("with the layers that a platform image restores recompressed", true, 1, dockerUncompressedChild, ociGzipArm64Child),
		ginkgo.Entry("with gzip layers when the platform images are not archived", false, 2, dockerChild, ociGzipArm64Child),
		ginkgo.Entry("with zstd and uncompressed layers", false, 2, ociZstdChild, dockerUncompressedChild),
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
		gomega.Expect(registry.PullImageArchive(ctx, archive, ref.String(), ArchivedLayers{})).To(gomega.Succeed())
		gomega.Expect(archive.Bytes()).To(gomega.Equal(dockerArchive.Bytes()))

		gomega.Expect(registry.PushImageArchive(ctx, bytesArchiveOpener(dockerArchive.Bytes()), host+"/to:single")).To(gomega.Succeed())
		restored, err := get(ctx, host+"/to:single").Image()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(configDigest(restored)).To(gomega.Equal(configDigest(img)))
	})
})

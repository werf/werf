package docker_registry

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.DescribeTable("api.PullImageArchive", func(child manifestListChild, expectedErr string) {
	ctx := context.Background()
	fixture := newWritableBearerRegistryFixture()
	ginkgo.DeferCleanup(fixture.server.Close)
	registry := newAPI(apiOptions{InsecureRegistry: true})
	ref := strings.TrimPrefix(fixture.server.URL, "http://") + "/repo:tag"

	parsedRef, err := name.ParseReference(ref, registry.parseReferenceOptionsForHost(ref)...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(registry.writeToRemote(ctx, parsedRef, buildChildImage(child))).To(gomega.Succeed())

	archive := &bytes.Buffer{}
	err = registry.PullImageArchive(ctx, archive, ref, ArchivedLayers{})

	if expectedErr != "" {
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(expectedErr)))
		gomega.Expect(archive.Len()).To(gomega.BeZero(), "a rejected image must not write a partial archive")
		return
	}

	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	restored, err := tarball.Image(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(archive.Bytes())), nil
	}, nil)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	layers, err := restored.Layers()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(layers).To(gomega.HaveLen(1))
},
	ginkgo.Entry("writes an archive for gzip docker layers", dockerChild, ""),
	ginkgo.Entry("writes an archive for gzip oci layers", ociGzipChild, ""),
	ginkgo.Entry("rejects zstd layers", ociZstdChild, "zstd-compressed layers are not supported"),
	ginkgo.Entry("rejects uncompressed oci layers", ociUncompressedChild, "uncompressed layers would be published gzip-compressed"),
)

var _ = ginkgo.DescribeTable("legacy Docker stage archives", func(secondType types.MediaType) {
	ctx := context.Background()
	fixture := newWritableBearerRegistryFixture()
	ginkgo.DeferCleanup(fixture.server.Close)
	registry := newAPI(apiOptions{InsecureRegistry: true})
	ref := strings.TrimPrefix(fixture.server.URL, "http://") + "/repo:legacy"
	parsed, err := name.ParseReference(ref, registry.parseReferenceOptionsForHost(ref)...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	child := dockerChild
	child.layerType = types.DockerUncompressedLayer
	img, err := mutate.AppendLayers(buildChildImage(child), static.NewLayer([]byte("next layer"), secondType))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(registry.writeToRemote(ctx, parsed, img)).To(gomega.Succeed())

	var archive bytes.Buffer
	err = registry.PullImageArchive(ctx, &archive, ref, ArchivedLayers{})
	if secondType == types.DockerLayer {
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("uncompressed")))
		gomega.Expect(archive.Len()).To(gomega.BeZero())
		return
	}
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	restored, err := tarball.Image(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(archive.Bytes())), nil
	}, nil)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	cfg, err := img.ConfigFile()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	layers, err := restored.Layers()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(layers).To(gomega.HaveLen(2))
	for n, layer := range layers {
		blob, err := layer.Compressed()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		r, err := gzip.NewReader(blob)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		hash, _, err := v1.SHA256(r)
		gomega.Expect(r.Close()).To(gomega.Succeed())
		gomega.Expect(blob.Close()).To(gomega.Succeed())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(hash).To(gomega.Equal(cfg.RootFS.DiffIDs[n]))
	}
},
	ginkgo.Entry("restores every uncompressed layer with its original diffID", types.DockerUncompressedLayer),
	ginkgo.Entry("rejects mixed uncompressed and gzip layers", types.DockerLayer),
)

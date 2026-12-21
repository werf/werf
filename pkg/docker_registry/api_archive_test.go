package docker_registry

import (
	"bytes"
	"context"
	"io"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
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
	err = registry.PullImageArchive(ctx, archive, ref)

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
	ginkgo.Entry("rejects uncompressed docker layers", manifestListChild{
		platform: "linux/amd64", manifestType: types.DockerManifestSchema2, configType: types.DockerConfigJSON, layerType: types.DockerUncompressedLayer,
	}, "uncompressed layers would be published gzip-compressed"),
	ginkgo.Entry("rejects uncompressed oci layers", ociUncompressedChild, "uncompressed layers would be published gzip-compressed"),
)

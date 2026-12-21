package docker_registry

import (
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/image"
)

var _ = ginkgo.Describe("PushManifestList", func() {
	ginkgo.DescribeTable("publishes the index with the requested media type and annotations", func(ctx ginkgo.SpecContext, annotations, childAnnotations, expectedChildAnnotations map[string]string, expectedMediaType types.MediaType) {
		fixture := newWritableBearerRegistryFixture()
		ginkgo.DeferCleanup(fixture.server.Close)
		host := strings.TrimPrefix(fixture.server.URL, "http://")
		client := newAPI(apiOptions{InsecureRegistry: true})

		amdName := host + "/repo:amd64"
		armName := host + "/repo:arm64"
		platformImages := map[string]string{amdName: "amd64", armName: "arm64"}
		for reference, architecture := range platformImages {
			ref, err := name.ParseReference(reference, name.Insecure)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			img, err := random.Image(64, 1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			cf, err := img.ConfigFile()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			cf.OS = "linux"
			cf.Architecture = architecture
			img, err = mutate.ConfigFile(img, cf)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			if childAnnotations != nil {
				img = mutate.MediaType(img, types.OCIManifestSchema1)
				img = mutate.ConfigMediaType(img, types.OCIConfigJSON)
				img = mutate.Annotations(img, childAnnotations).(gcrv1.Image)
			}
			gomega.Expect(remote.Write(ref, img)).To(gomega.Succeed())
		}

		indexReference := host + "/repo:index"
		gomega.Expect(client.PushManifestList(ctx, indexReference, ManifestListOptions{
			Manifests:   []*image.Info{{Name: amdName}, {Name: armName}},
			Platforms:   []string{"linux/amd64", "linux/arm64"},
			Annotations: annotations,
		})).To(gomega.Succeed())

		ref, err := name.ParseReference(indexReference, name.Insecure)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		index, err := remote.Index(ref, remote.WithContext(ctx))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(index.MediaType()).To(gomega.Equal(expectedMediaType))

		manifest, err := index.IndexManifest()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(manifest.Annotations).To(gomega.Equal(annotations))
		gomega.Expect(manifest.Manifests).To(gomega.HaveLen(2))
		for _, desc := range manifest.Manifests {
			gomega.Expect(desc.Platform).NotTo(gomega.BeNil())
			gomega.Expect(desc.Annotations).To(gomega.Equal(expectedChildAnnotations))
		}
	},
		ginkgo.Entry("with annotations as an OCI image index and OCI child manifests annotated", map[string]string{"com.example.channel": "pilot"}, map[string]string{"com.example.child": "stage"}, map[string]string(nil), types.OCIImageIndex),
		ginkgo.Entry("without annotations as a Docker manifest list", map[string]string(nil), map[string]string(nil), map[string]string(nil), types.DockerManifestList),
		ginkgo.Entry("without index annotations as a Docker manifest list, keeping annotations of OCI child manifests", map[string]string(nil), map[string]string{"com.example.child": "stage"}, map[string]string{"com.example.child": "stage"}, types.DockerManifestList),
	)
})

package api

import (
	"context"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestApi(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Docker Registry Api Suite")
}

var _ = DescribeTable("mutateImage keeps the media types of the source image",
	func(manifestMediaType, configMediaType types.MediaType) {
		source, err := random.Image(64, 1)
		Expect(err).NotTo(HaveOccurred())
		source = mutate.MediaType(source, manifestMediaType)
		source = mutate.ConfigMediaType(source, configMediaType)

		dest, err := name.NewTag("registry.example.com/repo:tag")
		Expect(err).NotTo(HaveOccurred())

		mutated, _, err := mutateImage(context.Background(), source, dest, false,
			WithLayersMutation(func(_ context.Context, layers []v1.Layer) ([]mutate.Addendum, error) {
				addenda := make([]mutate.Addendum, 0, len(layers))
				for _, layer := range layers {
					addenda = append(addenda, mutate.Addendum{Layer: layer})
				}
				return addenda, nil
			}),
		)
		Expect(err).NotTo(HaveOccurred())

		manifest, err := mutated.Manifest()
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest.MediaType).To(Equal(manifestMediaType))
		Expect(manifest.Config.MediaType).To(Equal(configMediaType))
	},
	Entry("docker", types.DockerManifestSchema2, types.DockerConfigJSON),
	Entry("oci", types.OCIManifestSchema1, types.OCIConfigJSON),
)

var _ = It("mutateIndex keeps a docker manifest list", func() {
	index := mutate.IndexMediaType(empty.Index, types.DockerManifestList)
	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	mutated, _, err := mutateIndex(context.Background(), index, dest, false)
	Expect(err).NotTo(HaveOccurred())
	Expect(mutated.MediaType()).To(Equal(types.DockerManifestList))
})

var _ = DescribeTable("mutateIndex keeps the media type and annotations of the index",
	func(indexMediaType types.MediaType) {
		index := mutate.Annotations(mutate.IndexMediaType(empty.Index, indexMediaType), map[string]string{"com.example.channel": "pilot"}).(v1.ImageIndex)
		dest, err := name.NewTag("registry.example.com/repo:tag")
		Expect(err).NotTo(HaveOccurred())

		mutated, _, err := mutateIndex(context.Background(), index, dest, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(mutated.MediaType()).To(Equal(indexMediaType))

		manifest, err := mutated.IndexManifest()
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest.Annotations).To(Equal(map[string]string{"com.example.channel": "pilot"}))
	},
	Entry("oci", types.OCIImageIndex),
	Entry("docker", types.DockerManifestList),
)

var _ = It("mutateImage merges manifest annotations and switches the image and its layers to OCI media types", func() {
	source, err := random.Image(64, 1)
	Expect(err).NotTo(HaveOccurred())
	source = mutate.MediaType(source, types.DockerManifestSchema2)
	source = mutate.ConfigMediaType(source, types.DockerConfigJSON)
	source = mutate.Annotations(source, map[string]string{"keep": "me", "override": "old"}).(v1.Image)

	sourceManifest, err := source.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(sourceManifest.Layers).NotTo(BeEmpty())
	Expect(sourceManifest.Layers[0].MediaType).To(Equal(types.DockerLayer))

	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	mutated, _, err := mutateImage(context.Background(), source, dest, false,
		WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return map[string]string{"override": "new", "add": "value"}, nil
		}),
	)
	Expect(err).NotTo(HaveOccurred())

	manifest, err := mutated.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(manifest.MediaType).To(Equal(types.OCIManifestSchema1))
	Expect(manifest.Config.MediaType).To(Equal(types.OCIConfigJSON))
	Expect(manifest.Annotations).To(Equal(map[string]string{"keep": "me", "override": "new", "add": "value"}))

	Expect(manifest.Layers).To(HaveLen(len(sourceManifest.Layers)))
	for i, layer := range manifest.Layers {
		Expect(layer.MediaType).To(Equal(types.OCILayer))
		Expect(layer.Digest).To(Equal(sourceManifest.Layers[i].Digest))
		Expect(layer.Size).To(Equal(sourceManifest.Layers[i].Size))
	}
})

var _ = It("mutateImage keeps the manifest of an OCI image with OCI layers unchanged", func() {
	dockerSource, err := random.Image(64, 1)
	Expect(err).NotTo(HaveOccurred())
	layers, err := dockerSource.Layers()
	Expect(err).NotTo(HaveOccurred())
	addenda := make([]mutate.Addendum, 0, len(layers))
	for _, layer := range layers {
		addenda = append(addenda, mutate.Addendum{Layer: layer, MediaType: types.OCILayer})
	}
	ociImage, err := mutate.Append(empty.Image, addenda...)
	Expect(err).NotTo(HaveOccurred())
	cf, err := dockerSource.ConfigFile()
	Expect(err).NotTo(HaveOccurred())
	ociImage, err = mutate.ConfigFile(ociImage, cf)
	Expect(err).NotTo(HaveOccurred())
	ociImage = mutate.MediaType(ociImage, types.OCIManifestSchema1)
	ociImage = mutate.ConfigMediaType(ociImage, types.OCIConfigJSON)

	const artifactType = "application/vnd.example.artifact.v1"
	source := artifactTypeImage{Image: ociImage, artifactType: artifactType}

	sourceManifest, err := source.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(sourceManifest.ArtifactType).To(Equal(artifactType))

	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	mutated, _, err := mutateImage(context.Background(), source, dest, false,
		WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return map[string]string{"add": "value"}, nil
		}),
	)
	Expect(err).NotTo(HaveOccurred())

	manifest, err := mutated.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(manifest.Layers).To(Equal(sourceManifest.Layers))
	Expect(manifest.ArtifactType).To(Equal(artifactType))
})

// artifactTypeImage sets the artifactType of the manifest, which a rebuilt image does not keep.
type artifactTypeImage struct {
	v1.Image
	artifactType string
}

func (i artifactTypeImage) Manifest() (*v1.Manifest, error) {
	manifest, err := i.Image.Manifest()
	if err != nil {
		return nil, err
	}
	manifest.ArtifactType = i.artifactType
	return manifest, nil
}

var _ = It("mutateImage converts Docker layers of an OCI manifest to OCI layers", func() {
	dockerSource, err := random.Image(64, 1)
	Expect(err).NotTo(HaveOccurred())
	cf, err := dockerSource.ConfigFile()
	Expect(err).NotTo(HaveOccurred())
	source, err := mutate.ConfigFile(empty.Image, cf)
	Expect(err).NotTo(HaveOccurred())
	layers, err := dockerSource.Layers()
	Expect(err).NotTo(HaveOccurred())
	source, err = mutate.Append(source, mutate.Addendum{Layer: layers[0], MediaType: types.DockerLayer})
	Expect(err).NotTo(HaveOccurred())
	source = mutate.MediaType(source, types.OCIManifestSchema1)
	source = mutate.ConfigMediaType(source, types.OCIConfigJSON)

	sourceManifest, err := source.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(sourceManifest.Layers[0].MediaType).To(Equal(types.DockerLayer))

	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	mutated, _, err := mutateImage(context.Background(), source, dest, false,
		WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return map[string]string{"add": "value"}, nil
		}),
	)
	Expect(err).NotTo(HaveOccurred())

	manifest, err := mutated.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(manifest.MediaType).To(Equal(types.OCIManifestSchema1))
	Expect(manifest.Layers).To(HaveLen(1))
	Expect(manifest.Layers[0].MediaType).To(Equal(types.OCILayer))
	Expect(manifest.Layers[0].Digest).To(Equal(sourceManifest.Layers[0].Digest))
	Expect(manifest.Layers[0].Size).To(Equal(sourceManifest.Layers[0].Size))
	Expect(manifest.Annotations).To(Equal(map[string]string{"add": "value"}))
})

var _ = It("mutateImage sets the OCI config media type on an OCI manifest with OCI layers", func() {
	dockerSource, err := random.Image(64, 1)
	Expect(err).NotTo(HaveOccurred())
	layers, err := dockerSource.Layers()
	Expect(err).NotTo(HaveOccurred())
	addenda := make([]mutate.Addendum, 0, len(layers))
	for _, layer := range layers {
		addenda = append(addenda, mutate.Addendum{Layer: layer, MediaType: types.OCILayer})
	}
	source, err := mutate.Append(empty.Image, addenda...)
	Expect(err).NotTo(HaveOccurred())
	cf, err := dockerSource.ConfigFile()
	Expect(err).NotTo(HaveOccurred())
	source, err = mutate.ConfigFile(source, cf)
	Expect(err).NotTo(HaveOccurred())
	source = mutate.MediaType(source, types.OCIManifestSchema1)
	source = mutate.ConfigMediaType(source, types.DockerConfigJSON)

	sourceManifest, err := source.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(sourceManifest.Config.MediaType).To(Equal(types.DockerConfigJSON))

	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	mutated, _, err := mutateImage(context.Background(), source, dest, false,
		WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return map[string]string{"add": "value"}, nil
		}),
	)
	Expect(err).NotTo(HaveOccurred())

	manifest, err := mutated.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(manifest.MediaType).To(Equal(types.OCIManifestSchema1))
	Expect(manifest.Config.MediaType).To(Equal(types.OCIConfigJSON))
	Expect(manifest.Layers).To(Equal(sourceManifest.Layers))
})

var _ = It("mutateImage keeps the subject of a manifest converted to OCI", func() {
	dockerSource, err := random.Image(64, 1)
	Expect(err).NotTo(HaveOccurred())
	layers, err := dockerSource.Layers()
	Expect(err).NotTo(HaveOccurred())
	source, err := mutate.Append(empty.Image, mutate.Addendum{Layer: layers[0], MediaType: types.DockerLayer})
	Expect(err).NotTo(HaveOccurred())
	cf, err := dockerSource.ConfigFile()
	Expect(err).NotTo(HaveOccurred())
	source, err = mutate.ConfigFile(source, cf)
	Expect(err).NotTo(HaveOccurred())
	source = mutate.MediaType(source, types.OCIManifestSchema1)
	source = mutate.ConfigMediaType(source, types.OCIConfigJSON)
	subject := v1.Descriptor{MediaType: types.OCIManifestSchema1, Size: 1, Digest: v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("a", 64)}}
	source = mutate.Subject(source, subject).(v1.Image)

	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	mutated, _, err := mutateImage(context.Background(), source, dest, false,
		WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return map[string]string{"add": "value"}, nil
		}),
	)
	Expect(err).NotTo(HaveOccurred())

	manifest, err := mutated.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(manifest.Layers[0].MediaType).To(Equal(types.OCILayer))
	Expect(manifest.Subject).To(Equal(&subject))
})

var _ = It("mutateImage keeps layer annotations and URLs of a Docker layer converted to OCI", func() {
	dockerSource, err := random.Image(64, 1)
	Expect(err).NotTo(HaveOccurred())
	layers, err := dockerSource.Layers()
	Expect(err).NotTo(HaveOccurred())
	source, err := mutate.Append(empty.Image, mutate.Addendum{
		Layer:       layers[0],
		MediaType:   types.DockerLayer,
		URLs:        []string{"https://example.com/layer"},
		Annotations: map[string]string{"com.example.layer": "keep"},
	})
	Expect(err).NotTo(HaveOccurred())
	cf, err := dockerSource.ConfigFile()
	Expect(err).NotTo(HaveOccurred())
	source, err = mutate.ConfigFile(source, cf)
	Expect(err).NotTo(HaveOccurred())
	source = mutate.MediaType(source, types.OCIManifestSchema1)
	source = mutate.ConfigMediaType(source, types.OCIConfigJSON)

	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	mutated, _, err := mutateImage(context.Background(), source, dest, false,
		WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return map[string]string{"add": "value"}, nil
		}),
	)
	Expect(err).NotTo(HaveOccurred())

	manifest, err := mutated.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(manifest.Layers).To(HaveLen(1))
	Expect(manifest.Layers[0].MediaType).To(Equal(types.OCILayer))
	Expect(manifest.Layers[0].URLs).To(Equal([]string{"https://example.com/layer"}))
	Expect(manifest.Layers[0].Annotations).To(Equal(map[string]string{"com.example.layer": "keep"}))
})

var _ = It("mutateIndex rejects manifest annotations", func() {
	index := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	_, _, err = mutateIndex(context.Background(), index, dest, false,
		WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return map[string]string{"add": "value"}, nil
		}),
	)
	Expect(err).To(MatchError(ContainSubstring("not supported for image indexes")))
})

// manifestMetadataImage reports manifest fields that a rebuilt image does not keep.
type manifestMetadataImage struct {
	v1.Image
	artifactType      string
	subject           *v1.Descriptor
	configAnnotations map[string]string
	configURLs        []string
	configData        []byte
}

func (i manifestMetadataImage) Manifest() (*v1.Manifest, error) {
	manifest, err := i.Image.Manifest()
	if err != nil {
		return nil, err
	}
	manifest.ArtifactType = i.artifactType
	manifest.Subject = i.subject
	manifest.Config.Annotations = i.configAnnotations
	manifest.Config.URLs = i.configURLs
	manifest.Config.Data = i.configData
	return manifest, nil
}

var _ = It("mutateImage keeps the metadata of a mixed OCI manifest with a Docker layer", func() {
	dockerSource, err := random.Image(64, 2)
	Expect(err).NotTo(HaveOccurred())
	layers, err := dockerSource.Layers()
	Expect(err).NotTo(HaveOccurred())
	cf, err := dockerSource.ConfigFile()
	Expect(err).NotTo(HaveOccurred())

	source, err := mutate.Append(empty.Image,
		mutate.Addendum{
			Layer:       layers[0],
			MediaType:   types.DockerLayer,
			URLs:        []string{"https://example.com/layer"},
			Annotations: map[string]string{"com.example.layer": "keep"},
		},
		mutate.Addendum{Layer: layers[1], MediaType: types.OCILayer},
	)
	Expect(err).NotTo(HaveOccurred())
	source, err = mutate.ConfigFile(source, cf)
	Expect(err).NotTo(HaveOccurred())
	source = mutate.MediaType(source, types.OCIManifestSchema1)
	source = mutate.ConfigMediaType(source, types.OCIConfigJSON)
	rawConfig, err := source.RawConfigFile()
	Expect(err).NotTo(HaveOccurred())

	subject := v1.Descriptor{MediaType: types.OCIManifestSchema1, Size: 1, Digest: v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("b", 64)}}
	const artifactType = "application/vnd.example.artifact.v1"
	withMetadata := manifestMetadataImage{
		Image:             source,
		artifactType:      artifactType,
		subject:           &subject,
		configAnnotations: map[string]string{"com.example.config": "keep"},
		configURLs:        []string{"https://example.com/config"},
		configData:        rawConfig,
	}

	sourceManifest, err := withMetadata.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(sourceManifest.Layers).To(HaveLen(2))
	Expect(sourceManifest.Layers[0].MediaType).To(Equal(types.DockerLayer))

	dest, err := name.NewTag("registry.example.com/repo:tag")
	Expect(err).NotTo(HaveOccurred())

	mutated, _, err := mutateImage(context.Background(), withMetadata, dest, false,
		WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return map[string]string{"add": "value"}, nil
		}),
	)
	Expect(err).NotTo(HaveOccurred())

	manifest, err := mutated.Manifest()
	Expect(err).NotTo(HaveOccurred())
	Expect(manifest.MediaType).To(Equal(types.OCIManifestSchema1))
	Expect(manifest.Config.MediaType).To(Equal(types.OCIConfigJSON))
	Expect(manifest.ArtifactType).To(Equal(artifactType))
	Expect(manifest.Subject).To(Equal(&subject))
	Expect(manifest.Annotations).To(Equal(map[string]string{"add": "value"}))
	Expect(manifest.Config.Annotations).To(Equal(map[string]string{"com.example.config": "keep"}))
	Expect(manifest.Config.URLs).To(Equal([]string{"https://example.com/config"}))
	Expect(manifest.Config.Data).To(Equal(rawConfig))
	Expect(manifest.Config.Digest).To(Equal(sourceManifest.Config.Digest))
	Expect(manifest.Config.Size).To(Equal(sourceManifest.Config.Size))

	Expect(manifest.Layers).To(HaveLen(2))
	Expect(manifest.Layers[0].MediaType).To(Equal(types.OCILayer))
	Expect(manifest.Layers[0].Digest).To(Equal(sourceManifest.Layers[0].Digest))
	Expect(manifest.Layers[0].URLs).To(Equal([]string{"https://example.com/layer"}))
	Expect(manifest.Layers[0].Annotations).To(Equal(map[string]string{"com.example.layer": "keep"}))
	Expect(manifest.Layers[1].MediaType).To(Equal(types.OCILayer))
	Expect(manifest.Layers[1].Digest).To(Equal(sourceManifest.Layers[1].Digest))
})

var _ = DescribeTable("mutateImage keeps config URLs only while the config digest is unchanged",
	func(changeConfig, expectURLs bool) {
		dockerSource, err := random.Image(64, 1)
		Expect(err).NotTo(HaveOccurred())
		layers, err := dockerSource.Layers()
		Expect(err).NotTo(HaveOccurred())
		cf, err := dockerSource.ConfigFile()
		Expect(err).NotTo(HaveOccurred())

		source, err := mutate.Append(empty.Image, mutate.Addendum{Layer: layers[0], MediaType: types.OCILayer})
		Expect(err).NotTo(HaveOccurred())
		source, err = mutate.ConfigFile(source, cf)
		Expect(err).NotTo(HaveOccurred())
		source = mutate.MediaType(source, types.OCIManifestSchema1)
		source = mutate.ConfigMediaType(source, types.OCIConfigJSON)
		rawConfig, err := source.RawConfigFile()
		Expect(err).NotTo(HaveOccurred())

		withURLs := manifestMetadataImage{
			Image:      source,
			configURLs: []string{"https://example.com/old-config"},
			configData: rawConfig,
		}
		sourceManifest, err := withURLs.Manifest()
		Expect(err).NotTo(HaveOccurred())

		dest, err := name.NewTag("registry.example.com/repo:tag")
		Expect(err).NotTo(HaveOccurred())

		opts := []MutateOption{
			WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
				return map[string]string{"add": "value"}, nil
			}),
		}
		if changeConfig {
			opts = append(opts, WithConfigMutation(func(_ context.Context, config v1.Config) (v1.Config, error) {
				config.Labels = map[string]string{"com.example.changed": "yes"}
				return config, nil
			}))
		}

		mutated, _, err := mutateImage(context.Background(), withURLs, dest, false, opts...)
		Expect(err).NotTo(HaveOccurred())

		manifest, err := mutated.Manifest()
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest.Annotations).To(Equal(map[string]string{"add": "value"}))

		if !expectURLs {
			Expect(manifest.Config.Digest).NotTo(Equal(sourceManifest.Config.Digest))
			Expect(manifest.Config.URLs).To(BeEmpty())

			configName, err := mutated.ConfigName()
			Expect(err).NotTo(HaveOccurred())
			Expect(manifest.Config.Digest).To(Equal(configName))

			newRawConfig, err := mutated.RawConfigFile()
			Expect(err).NotTo(HaveOccurred())
			Expect(manifest.Config.Data).To(Equal(newRawConfig))
			Expect(manifest.Config.Size).To(Equal(int64(len(newRawConfig))))
			return
		}

		Expect(manifest.Config.Digest).To(Equal(sourceManifest.Config.Digest))
		Expect(manifest.Config.URLs).To(Equal([]string{"https://example.com/old-config"}))
	},
	Entry("annotation only keeps the config URLs", false, true),
	Entry("config and annotation change drops the old config URLs and carries the new config", true, false),
)

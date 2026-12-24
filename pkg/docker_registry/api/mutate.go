package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

type MutateOption func(*mutateOptions)

type mutateOptions struct {
	mutateConfigFunc              func(context.Context, v1.Config) (v1.Config, error)
	mutateConfigFileFunc          func(context.Context, *v1.ConfigFile) (*v1.ConfigFile, error)
	mutateImageLayersFunc         func(context.Context, []v1.Layer) ([]mutate.Addendum, error)
	mutateManifestAnnotationsFunc func(context.Context, *v1.Manifest) (map[string]string, error)
}

func WithConfigMutation(f func(context.Context, v1.Config) (v1.Config, error)) MutateOption {
	return func(opts *mutateOptions) {
		opts.mutateConfigFunc = f
	}
}

func WithConfigFileMutation(f func(context.Context, *v1.ConfigFile) (*v1.ConfigFile, error)) MutateOption {
	return func(opts *mutateOptions) {
		opts.mutateConfigFileFunc = f
	}
}

func WithLayersMutation(f func(context.Context, []v1.Layer) ([]mutate.Addendum, error)) MutateOption {
	return func(opts *mutateOptions) {
		opts.mutateImageLayersFunc = f
	}
}

func WithManifestAnnotationsFunc(f func(context.Context, *v1.Manifest) (map[string]string, error)) MutateOption {
	return func(opts *mutateOptions) {
		opts.mutateManifestAnnotationsFunc = f
	}
}

type Api interface {
	MutateImageOrIndex(ctx context.Context, imageOrIndex interface{}, dest name.Reference, isDestRefByDigest bool, opts ...MutateOption) (interface{}, error)
}

type MutateImageOrIndexOpts struct {
	ImageOrIndex      interface{}
	Dest              name.Reference
	IsDestRefByDigest bool
	MutateOptions     []MutateOption
}

func MutateImageOrIndex(ctx context.Context, opts MutateImageOrIndexOpts) (interface{}, name.Reference, error) {
	switch obj := opts.ImageOrIndex.(type) {
	case v1.Image:
		return mutateImage(ctx, obj, opts.Dest, opts.IsDestRefByDigest, opts.MutateOptions...)
	case v1.ImageIndex:
		return mutateIndex(ctx, obj, opts.Dest, opts.IsDestRefByDigest, opts.MutateOptions...)
	default:
		return nil, nil, fmt.Errorf("unsupported type %T", opts.ImageOrIndex)
	}
}

func mutateImage(ctx context.Context, image v1.Image, dest name.Reference, isDestRefByDigest bool, opts ...MutateOption) (v1.Image, name.Reference, error) {
	options := applyMutateOptions(opts...)

	cf, err := image.ConfigFile()
	if err != nil {
		return nil, nil, fmt.Errorf("error reading config file: %w", err)
	}

	manifest, err := image.Manifest()
	if err != nil {
		return nil, nil, fmt.Errorf("error reading image manifest: %w", err)
	}

	if options.mutateConfigFileFunc != nil || options.mutateConfigFunc != nil {
		newCF := cf
		if options.mutateConfigFileFunc != nil {
			newCF, err = options.mutateConfigFileFunc(ctx, cf)
			if err != nil {
				return nil, nil, err
			}
		}
		if options.mutateConfigFunc != nil {
			newConfig, err := options.mutateConfigFunc(ctx, cf.Config)
			if err != nil {
				return nil, nil, err
			}
			newCF.Config = newConfig
		}
		image, err = mutate.ConfigFile(image, newCF)
		if err != nil {
			return nil, nil, fmt.Errorf("unable to mutate image config: %w", err)
		}
	}

	if options.mutateImageLayersFunc != nil {
		layers, err := image.Layers()
		if err != nil {
			return nil, nil, err
		}
		newLayers, err := options.mutateImageLayersFunc(ctx, layers)
		if err != nil {
			return nil, nil, err
		}
		image, err = mutate.Append(empty.Image, newLayers...)
		if err != nil {
			return nil, nil, err
		}
		image, err = mutate.ConfigFile(image, cf)
		if err != nil {
			return nil, nil, err
		}

		// empty.Image carries the Docker media types, so rebuilding on top of it would put the
		// original layers under a manifest of a different format, which containers/image rejects.
		image = mutate.MediaType(image, manifest.MediaType)
		image = mutate.ConfigMediaType(image, manifest.Config.MediaType)

		// preserve manifest annotations
		image = mutate.Annotations(image, manifest.Annotations).(v1.Image)
	}

	if options.mutateManifestAnnotationsFunc != nil {
		manifestAnnotations, err := options.mutateManifestAnnotationsFunc(ctx, manifest)
		if err != nil {
			return nil, nil, fmt.Errorf("error mutating manifest annotations: %w", err)
		}

		if len(manifestAnnotations) > 0 {
			// Docker schema2 manifests have no annotations field, so annotated images must be OCI.
			image, err = convertImageToOCI(image)
			if err != nil {
				return nil, nil, fmt.Errorf("convert image to OCI: %w", err)
			}
			image = mutate.Annotations(image, manifestAnnotations).(v1.Image)
		}
	}

	image, err = restoreManifestMetadata(image, manifest)
	if err != nil {
		return nil, nil, err
	}

	digest, err := image.Digest()
	if err != nil {
		return nil, nil, fmt.Errorf("unable to get new image digest: %w", err)
	}

	destRef := resolveDestRef(dest, digest, isDestRefByDigest)

	return image, destRef, nil
}

func mutateIndex(ctx context.Context, index v1.ImageIndex, dest name.Reference, isDestRefByDigest bool, opts ...MutateOption) (v1.ImageIndex, name.Reference, error) {
	if applyMutateOptions(opts...).mutateManifestAnnotationsFunc != nil {
		return nil, nil, fmt.Errorf("manifest annotations are not supported for image indexes")
	}

	indexManifest, err := index.IndexManifest()
	if err != nil {
		return nil, nil, fmt.Errorf("getting image index manifest: %w", err)
	}

	indexMediaType, err := index.MediaType()
	if err != nil {
		return nil, nil, fmt.Errorf("getting image index media type: %w", err)
	}

	newIndex := mutate.IndexMediaType(empty.Index, indexMediaType)
	newIndex = mutate.Annotations(newIndex, indexManifest.Annotations).(v1.ImageIndex)
	addenda := make([]mutate.IndexAddendum, 0, len(indexManifest.Manifests))

	for _, desc := range indexManifest.Manifests {
		subRef := dest.Context().Digest(desc.Digest.String())
		addendum, err := mutateManifestEntry(ctx, index, desc, subRef, opts...)
		if err != nil {
			return nil, nil, err
		}
		addenda = append(addenda, *addendum)
	}

	newIndex, err = AppendManifests(ctx, newIndex, addenda)
	if err != nil {
		return nil, nil, fmt.Errorf("append mutated manifests: %w", err)
	}

	digest, err := newIndex.Digest()
	if err != nil {
		return nil, nil, fmt.Errorf("error getting new image index digest: %w", err)
	}

	destRef := resolveDestRef(dest, digest, isDestRefByDigest)

	return newIndex, destRef, nil
}

// AppendManifests preserves existing Docker lists with OCI gzip children. Only
// zstd and uncompressed layers require switching the list to an OCI index.
func AppendManifests(_ context.Context, index v1.ImageIndex, addenda []mutate.IndexAddendum) (v1.ImageIndex, error) {
	for _, entry := range addenda {
		img, ok := entry.Add.(v1.Image)
		if !ok {
			continue
		}
		manifest, err := img.Manifest()
		if err != nil {
			return nil, fmt.Errorf("read child manifest %s: %w", entry.Digest, err)
		}
		for _, layer := range manifest.Layers {
			switch layer.MediaType {
			case types.OCILayerZStd, types.OCIUncompressedLayer, types.DockerUncompressedLayer:
				return mutate.AppendManifests(mutate.IndexMediaType(index, types.OCIImageIndex), addenda...), nil
			}
		}
	}
	return mutate.AppendManifests(index, addenda...), nil
}

func mutateManifestEntry(ctx context.Context, index v1.ImageIndex, desc v1.Descriptor, dest name.Reference, opts ...MutateOption) (*mutate.IndexAddendum, error) {
	switch {
	case desc.MediaType.IsIndex():
		subIdx, err := index.ImageIndex(desc.Digest)
		if err != nil {
			return nil, fmt.Errorf("getting index by digest %s: %w", desc.Digest, err)
		}
		newIdx, _, err := mutateIndex(ctx, subIdx, dest, true, opts...)
		if err != nil {
			return nil, fmt.Errorf("mutating sub-index %s: %w", dest, err)
		}
		desc, err := partial.Descriptor(newIdx)
		if err != nil {
			return nil, fmt.Errorf("creating descriptor for index %s: %w", dest, err)
		}
		return &mutate.IndexAddendum{Add: newIdx, Descriptor: *desc}, nil

	case desc.MediaType.IsImage():
		subImg, err := index.Image(desc.Digest)
		if err != nil {
			return nil, fmt.Errorf("getting image by digest %s: %w", desc.Digest, err)
		}
		newImg, _, err := mutateImage(ctx, subImg, dest, true, opts...)
		if err != nil {
			return nil, fmt.Errorf("mutating sub-image %s: %w", dest, err)
		}
		cf, err := newImg.ConfigFile()
		if err != nil {
			return nil, fmt.Errorf("getting config file of %s: %w", dest, err)
		}
		desc, err := partial.Descriptor(newImg)
		if err != nil {
			return nil, fmt.Errorf("creating descriptor for image %s: %w", dest, err)
		}
		desc.Platform = cf.Platform()
		return &mutate.IndexAddendum{Add: newImg, Descriptor: *desc}, nil

	default:
		return nil, fmt.Errorf("unsupported media type %q", desc.MediaType)
	}
}

func convertImageToOCI(image v1.Image) (v1.Image, error) {
	manifest, err := image.Manifest()
	if err != nil {
		return nil, fmt.Errorf("read image manifest: %w", err)
	}

	layers, err := image.Layers()
	if err != nil {
		return nil, fmt.Errorf("read image layers: %w", err)
	}
	if len(layers) != len(manifest.Layers) {
		return nil, fmt.Errorf("image has %d layers, but its manifest lists %d", len(layers), len(manifest.Layers))
	}

	addenda := make([]mutate.Addendum, 0, len(layers))
	layersChanged := false
	for i, layer := range layers {
		mediaType := manifest.Layers[i].MediaType
		ociMediaType := ociLayerMediaType(mediaType)
		layersChanged = layersChanged || ociMediaType != mediaType
		addenda = append(addenda, mutate.Addendum{Layer: layer, MediaType: ociMediaType, URLs: manifest.Layers[i].URLs, Annotations: manifest.Layers[i].Annotations})
	}

	if manifest.MediaType == types.OCIManifestSchema1 && !layersChanged {
		if manifest.Config.MediaType == types.OCIConfigJSON {
			return image, nil
		}
		return mutate.ConfigMediaType(image, types.OCIConfigJSON), nil
	}

	cf, err := image.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	ociImage, err := mutate.Append(empty.Image, addenda...)
	if err != nil {
		return nil, fmt.Errorf("append layers: %w", err)
	}
	ociImage, err = mutate.ConfigFile(ociImage, cf)
	if err != nil {
		return nil, fmt.Errorf("set config file: %w", err)
	}
	ociImage = mutate.MediaType(ociImage, types.OCIManifestSchema1)
	ociImage = mutate.ConfigMediaType(ociImage, types.OCIConfigJSON)

	ociImage = mutate.Annotations(ociImage, manifest.Annotations).(v1.Image)

	return ociImage, nil
}

// restoreManifestMetadata reattaches the artifact type, subject and config descriptor metadata
// of the source manifest, which a rebuilt image does not keep.
func restoreManifestMetadata(image v1.Image, source *v1.Manifest) (v1.Image, error) {
	final, err := image.Manifest()
	if err != nil {
		return nil, fmt.Errorf("read image manifest: %w", err)
	}

	// config URLs point at the source config blob, so they are kept only for the same digest.
	configUnchanged := source.Config.Digest == final.Config.Digest
	var urls []string
	if configUnchanged {
		urls = source.Config.URLs
	}
	data := final.Config.Data
	if source.Config.Data != nil {
		rawConfig, err := image.RawConfigFile()
		if err != nil {
			return nil, fmt.Errorf("read raw config file: %w", err)
		}
		data = rawConfig
	}

	lost := source.ArtifactType != final.ArtifactType ||
		!reflect.DeepEqual(source.Subject, final.Subject) ||
		!reflect.DeepEqual(source.Config.Annotations, final.Config.Annotations) ||
		!reflect.DeepEqual(urls, final.Config.URLs) ||
		!bytes.Equal(data, final.Config.Data)
	if !lost {
		return image, nil
	}

	manifest := *final
	manifest.ArtifactType = source.ArtifactType
	manifest.Subject = source.Subject
	manifest.Config.Annotations = source.Config.Annotations
	manifest.Config.URLs = urls
	manifest.Config.Data = data

	raw, err := json.Marshal(&manifest)
	if err != nil {
		return nil, fmt.Errorf("marshal image manifest: %w", err)
	}

	return &manifestOverrideImage{Image: image, raw: raw, manifest: &manifest}, nil
}

// manifestOverrideImage serves a raw manifest that carries fields the wrapped image does not.
type manifestOverrideImage struct {
	v1.Image
	raw      []byte
	manifest *v1.Manifest
}

func (i *manifestOverrideImage) RawManifest() ([]byte, error) {
	return i.raw, nil
}

func (i *manifestOverrideImage) Manifest() (*v1.Manifest, error) {
	return i.manifest, nil
}

func (i *manifestOverrideImage) Size() (int64, error) {
	return int64(len(i.raw)), nil
}

func (i *manifestOverrideImage) Digest() (v1.Hash, error) {
	hash, _, err := v1.SHA256(bytes.NewReader(i.raw))
	return hash, err
}

func ociLayerMediaType(mediaType types.MediaType) types.MediaType {
	switch mediaType {
	case types.DockerLayer:
		return types.OCILayer
	case types.DockerUncompressedLayer:
		return types.OCIUncompressedLayer
	case types.DockerForeignLayer:
		return types.OCIRestrictedLayer
	default:
		return mediaType
	}
}

func resolveDestRef(dest name.Reference, digest v1.Hash, byDigest bool) name.Reference {
	if byDigest {
		return dest.Context().Digest(digest.String())
	}
	return dest
}

func applyMutateOptions(opts ...MutateOption) *mutateOptions {
	options := &mutateOptions{}
	for _, o := range opts {
		o(options)
	}
	return options
}

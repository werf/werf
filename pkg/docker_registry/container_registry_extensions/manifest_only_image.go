package container_registry_extensions

import (
	"context"
	"fmt"
	"time"

	"github.com/google/go-containerregistry/pkg/compression"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/werf/werf/v3/pkg/image"
)

// ManifestFormat selects the media types of the pushed image. Manifest, config and layer media
// types must belong to the same format: containers/image validates layer media types against the
// manifest format and rejects an image that mixes them, which breaks every buildah-based consumer
// of the image and of the stages built on top of it.
type ManifestFormat string

const (
	ManifestFormatDocker ManifestFormat = "docker"
	ManifestFormatOCI    ManifestFormat = "oci"
)

func (format ManifestFormat) manifestMediaType() types.MediaType {
	if format == ManifestFormatOCI {
		return types.OCIManifestSchema1
	}
	return types.DockerManifestSchema2
}

func (format ManifestFormat) configMediaType() types.MediaType {
	if format == ManifestFormatOCI {
		return types.OCIConfigJSON
	}
	return types.DockerConfigJSON
}

func (format ManifestFormat) emptyLayer() *uncompressedLayer {
	if format == ManifestFormatOCI {
		return ociEmptyUncompressedLayer
	}
	return dockerEmptyUncompressedLayer
}

func NewManifestOnlyImage(_ context.Context, labels map[string]string, format ManifestFormat, settings image.LayerCompression) (v1.Image, error) {
	layer, err := format.compressedEmptyLayer(settings)
	if err != nil {
		return nil, fmt.Errorf("create empty tar layer: %w", err)
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		return nil, fmt.Errorf("append empty tar layer: %w", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read empty image config: %w", err)
	}
	cfg.Created = v1.Time{Time: time.Now()}
	cfg.Config.Labels = labels
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		return nil, fmt.Errorf("set empty image config: %w", err)
	}
	img = mutate.MediaType(img, format.manifestMediaType())
	return mutate.ConfigMediaType(img, format.configMediaType()), nil
}

func (format ManifestFormat) compressedEmptyLayer(settings image.LayerCompression) (v1.Layer, error) {
	layer := format.emptyLayer()
	if !settings.IsSet() {
		return partial.UncompressedToLayer(layer)
	}
	if settings.PublishesOCIImage() && format != ManifestFormatOCI {
		return nil, fmt.Errorf("%s layers require an OCI manifest", settings.Format)
	}
	if settings.Format == image.LayerCompressionNone {
		return static.NewLayer(layer.content, types.OCIUncompressedLayer), nil
	}
	mediaType, algorithm := layer.mediaType, compression.GZip
	if settings.Format == image.LayerCompressionZstd {
		mediaType, algorithm = types.OCILayerZStd, compression.ZStd
	}
	opts := []tarball.LayerOption{tarball.WithCompression(algorithm), tarball.WithMediaType(mediaType)}
	if settings.Level != nil {
		opts = append(opts, tarball.WithCompressionLevel(*settings.Level))
	}
	return tarball.LayerFromOpener(layer.Uncompressed, opts...)
}

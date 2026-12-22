package container_backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/containerd/containerd/content"
	"github.com/containerd/containerd/content/local"
	"github.com/containerd/containerd/images"
	"github.com/containerd/containerd/images/archive"
	"github.com/containerd/containerd/platforms"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/tmp_manager"
)

// Docker's legacy manifest.json loses the layer media types. With the containerd
// store, edit only the OCI config and manifest and copy the layer blobs verbatim.
func mutateOCIArchive(ctx context.Context, imageName, targetPlatform string, spec image.SpecConfig, backend BackendLoaderStorer) (string, error) {
	dir, err := tmp_manager.TempDir("image-mutation-*")
	if err != nil {
		return "", fmt.Errorf("create image mutation directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			logboek.Context(ctx).Error().LogF("Remove temporary image directory %s: %s\n", dir, err)
		}
	}()
	store, err := local.NewStore(dir)
	if err != nil {
		return "", fmt.Errorf("open temporary image store: %w", err)
	}
	input, err := backend.SaveImageToStream(ctx, imageName)
	if err != nil {
		return "", fmt.Errorf("save Docker image: %w", err)
	}
	index, err := archive.ImportIndex(ctx, store, input)
	closeErr := input.Close()
	if err != nil {
		return "", fmt.Errorf("import Docker image archive: %w", err)
	}
	if closeErr != nil {
		return "", fmt.Errorf("close Docker image archive: %w", closeErr)
	}
	manifest, config, err := savedImageConfig(ctx, store, index, targetPlatform)
	if err != nil {
		return "", fmt.Errorf("select saved image: %w", err)
	}
	if err := applyConfigMutations(targetPlatform, spec, &config); err != nil {
		return "", err
	}
	manifest.Config, err = writeImageJSON(ctx, store, manifest.Config.MediaType, config)
	if err != nil {
		return "", fmt.Errorf("write mutated image config: %w", err)
	}
	desc, err := writeImageJSON(ctx, store, manifest.MediaType, manifest)
	if err != nil {
		return "", fmt.Errorf("write mutated image manifest: %w", err)
	}
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		pw.CloseWithError(archive.Export(ctx, store, pw, archive.WithManifest(desc), archive.WithSkipDockerManifest(), archive.WithAllPlatforms()))
	}()
	id, err := backend.LoadImageFromStream(ctx, pr)
	if err != nil {
		return "", fmt.Errorf("load mutated OCI image: %w", err)
	}
	return id, nil
}

func writeImageJSON(ctx context.Context, store content.Store, mediaType string, value any) (ocispec.Descriptor, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("marshal %s: %w", mediaType, err)
	}
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
	if err := content.WriteBlob(ctx, store, desc.Digest.String(), bytes.NewReader(data), desc); err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("store %s: %w", mediaType, err)
	}
	return desc, nil
}

// A saved manifest can omit its mediaType and the index can omit its platform.
// Use the descriptor's media type and match the full config platform, including variant.
func savedImageConfig(ctx context.Context, store content.Provider, index ocispec.Descriptor, targetPlatform string) (ocispec.Manifest, v1.ConfigFile, error) {
	var manifest ocispec.Manifest
	var config v1.ConfigFile
	var matcher platforms.MatchComparer
	if targetPlatform != "" {
		p, err := platforms.Parse(targetPlatform)
		if err != nil {
			return manifest, config, fmt.Errorf("parse target platform %q: %w", targetPlatform, err)
		}
		matcher = platforms.OnlyStrict(p)
	}
	err := images.Walk(ctx, images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if manifest.MediaType != "" {
			return nil, nil
		}
		if images.IsIndexType(desc.MediaType) {
			return images.Children(ctx, store, desc)
		}
		if !images.IsManifestType(desc.MediaType) || (matcher != nil && desc.Platform != nil && !matcher.Match(*desc.Platform)) {
			return nil, nil
		}
		m, err := images.Manifest(ctx, store, desc, nil)
		if err != nil {
			return nil, fmt.Errorf("read saved manifest: %w", err)
		}
		data, err := content.ReadBlob(ctx, store, m.Config)
		if err != nil {
			return nil, fmt.Errorf("read saved image config: %w", err)
		}
		var cfg v1.ConfigFile
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("decode saved image config: %w", err)
		}
		if matcher != nil && desc.Platform == nil && !matcher.Match(ocispec.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant}) {
			return nil, nil
		}
		manifest, config = m, cfg
		manifest.MediaType = desc.MediaType
		return nil, nil
	}), index)
	if err != nil {
		return manifest, config, fmt.Errorf("walk saved image index: %w", err)
	}
	if manifest.MediaType == "" {
		return manifest, config, fmt.Errorf("no saved image for platform %q", targetPlatform)
	}
	return manifest, config, nil
}

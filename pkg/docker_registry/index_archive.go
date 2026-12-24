package docker_registry

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/partial"

	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/tmp_manager"
)

const (
	indexArchiveTmpDirPattern = "index-archive-*"
	ociLayoutFile             = "oci-layout"
)

// writeIndexArchive saves a multi-platform image as a tarred OCI image layout: the docker archive
// format used for single images can neither hold a manifest list nor preserve digests.
// The oci-layout file goes first, isIndexArchive relies on it.
func writeIndexArchive(ctx context.Context, index v1.ImageIndex, w io.Writer, archivedLayers ArchivedLayers) error {
	dir, err := tmp_manager.TempDir(indexArchiveTmpDirPattern)
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer removeIndexArchiveTmpDir(ctx, dir)

	layoutPath, err := layout.Write(dir, empty.Index)
	if err != nil {
		return fmt.Errorf("init OCI layout: %w", err)
	}
	if err := writeIndexToLayout(layoutPath, index, archivedLayers); err != nil {
		return fmt.Errorf("write image index to OCI layout: %w", err)
	}

	tarWriter := tar.NewWriter(w)
	for _, name := range []string{ociLayoutFile, "index.json", "blobs"} {
		if err := filepath.WalkDir(filepath.Join(dir, name), func(filePath string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			return addFileToTar(tarWriter, dir, filePath)
		}); err != nil {
			return fmt.Errorf("write %s to archive: %w", name, err)
		}
	}

	if err := tarWriter.Close(); err != nil {
		return fmt.Errorf("close archive: %w", err)
	}

	return nil
}

func writeIndexToLayout(layoutPath layout.Path, index v1.ImageIndex, archivedLayers ArchivedLayers) error {
	manifest, err := index.IndexManifest()
	if err != nil {
		return fmt.Errorf("read index manifest: %w", err)
	}

	for _, desc := range manifest.Manifests {
		img, err := index.Image(desc.Digest)
		if err != nil {
			return fmt.Errorf("get image %s: %w", desc.Digest, err)
		}
		if err := writeImageToLayout(layoutPath, img, desc.Digest, archivedLayers); err != nil {
			return fmt.Errorf("write image %s: %w", desc.Digest, err)
		}
	}

	desc, err := partial.Descriptor(index)
	if err != nil {
		return fmt.Errorf("get index descriptor: %w", err)
	}
	rawManifest, err := index.RawManifest()
	if err != nil {
		return fmt.Errorf("read index manifest: %w", err)
	}
	if err := layoutPath.WriteBlob(desc.Digest, io.NopCloser(bytes.NewReader(rawManifest))); err != nil {
		return fmt.Errorf("write index manifest: %w", err)
	}

	return layoutPath.AppendDescriptor(*desc)
}

func writeImageToLayout(layoutPath layout.Path, img v1.Image, digest v1.Hash, archivedLayers ArchivedLayers) error {
	manifest, err := img.Manifest()
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}

	for _, desc := range manifest.Layers {
		if _, archived := archivedLayers[desc.Digest]; archived {
			continue
		}

		layer, err := img.LayerByDigest(desc.Digest)
		if err != nil {
			return fmt.Errorf("get layer %s: %w", desc.Digest, err)
		}
		blob, err := layer.Compressed()
		if err != nil {
			return fmt.Errorf("read layer %s: %w", desc.Digest, err)
		}
		if err := layoutPath.WriteBlob(desc.Digest, blob); err != nil {
			return fmt.Errorf("write layer %s: %w", desc.Digest, err)
		}
		archivedLayers[desc.Digest] = struct{}{}
	}

	rawConfig, err := img.RawConfigFile()
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	if err := layoutPath.WriteBlob(manifest.Config.Digest, io.NopCloser(bytes.NewReader(rawConfig))); err != nil {
		return fmt.Errorf("write config: %w", err)
	}

	rawManifest, err := img.RawManifest()
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	if err := layoutPath.WriteBlob(digest, io.NopCloser(bytes.NewReader(rawManifest))); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}

	return nil
}

func addFileToTar(tarWriter *tar.Writer, dir, filePath string) error {
	relPath, err := filepath.Rel(dir, filePath)
	if err != nil {
		return fmt.Errorf("get relative path: %w", err)
	}

	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open file: %w", err)
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat file: %w", err)
	}

	if err := tarWriter.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     filepath.ToSlash(relPath),
		Mode:     0o644,
		Size:     stat.Size(),
	}); err != nil {
		return fmt.Errorf("write header: %w", err)
	}

	if _, err := io.Copy(tarWriter, file); err != nil {
		return fmt.Errorf("write data: %w", err)
	}

	return nil
}

func isIndexArchive(archiveOpener ArchiveOpener) (bool, error) {
	archive, err := archiveOpener.Open()
	if err != nil {
		return false, fmt.Errorf("open archive: %w", err)
	}
	defer archive.Close()

	header, err := tar.NewReader(archive).Next()
	if err != nil {
		return false, fmt.Errorf("read archive: %w", err)
	}

	return header.Name == ociLayoutFile, nil
}

// readIndexArchive unpacks the archive into dir, the returned index reads its blobs from there.
func readIndexArchive(archiveOpener ArchiveOpener, dir string) (v1.ImageIndex, error) {
	if err := unpackIndexArchive(archiveOpener, dir); err != nil {
		return nil, fmt.Errorf("unpack archive: %w", err)
	}

	layoutIndex, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		return nil, fmt.Errorf("read OCI layout: %w", err)
	}

	manifest, err := layoutIndex.IndexManifest()
	if err != nil {
		return nil, fmt.Errorf("read OCI layout index: %w", err)
	}
	if len(manifest.Manifests) != 1 {
		return nil, fmt.Errorf("expected one image index in OCI layout, got %d", len(manifest.Manifests))
	}

	index, err := layoutIndex.ImageIndex(manifest.Manifests[0].Digest)
	if err != nil {
		return nil, fmt.Errorf("read image index: %w", err)
	}

	return index, nil
}

func unpackIndexArchive(archiveOpener ArchiveOpener, dir string) error {
	archive, err := archiveOpener.Open()
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer archive.Close()

	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open dir: %w", err)
	}
	defer root.Close()

	tarReader := tar.NewReader(archive)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}

		if err := unpackFile(root, header.Name, tarReader); err != nil {
			return fmt.Errorf("unpack %q: %w", header.Name, err)
		}
	}
}

func unpackFile(root *os.Root, name string, r io.Reader) error {
	if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return fmt.Errorf("create parent dir: %w", err)
	}

	file, err := root.Create(name)
	if err != nil {
		return fmt.Errorf("create file: %w", err)
	}

	if _, err := io.Copy(file, r); err != nil {
		file.Close()
		return fmt.Errorf("write file: %w", err)
	}

	if err := file.Close(); err != nil {
		return fmt.Errorf("close file: %w", err)
	}

	return nil
}

func removeIndexArchiveTmpDir(ctx context.Context, dir string) {
	if err := os.RemoveAll(dir); err != nil {
		logboek.Context(ctx).Warn().LogF("WARNING: unable to remove temp dir %q: %s\n", dir, err)
	}
}

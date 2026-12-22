package container_backend

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/platforms"
	cerrdefs "github.com/containerd/errdefs"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	dockercontainer "github.com/moby/moby/api/types/container"
	dockerImage "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/lockgate"
	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/container_backend/info"
	"github.com/werf/werf/v3/pkg/container_backend/prune"
	"github.com/werf/werf/v3/pkg/docker"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/ssh_agent"
	"github.com/werf/werf/v3/pkg/stapel"
	"github.com/werf/werf/v3/pkg/tmp_manager"
)

var (
	_ ImageConfigFileGetter = (*DockerServerBackend)(nil)
	_ NativeConfigMutator   = (*DockerServerBackend)(nil)
)

type DockerServerBackend struct {
	locker lockgate.Locker

	layerCompression    image.LayerCompression
	checkImageStoreOnce sync.Once
	checkImageStoreErr  error
	containerdStore     bool
	storageDriver       string
}

type DockerServerBackendOptions struct {
	// CompressionFormat and CompressionLevel select how the layers of built images are compressed.
	// Empty values keep the daemon default.
	CompressionFormat string
	CompressionLevel  *int
}

func NewDockerServerBackend(locker lockgate.Locker, opts DockerServerBackendOptions) *DockerServerBackend {
	return &DockerServerBackend{
		locker:           locker,
		layerCompression: image.LayerCompression{Format: opts.CompressionFormat, Level: opts.CompressionLevel},
	}
}

// compressionExportAttrs returns the BuildKit image exporter attributes for the requested layer
// compression. The layers are compressed when the image is exported into the daemon, and docker
// push uploads them as stored, so the compression has to be decided at build time.
//
// Without compression settings the daemon default is kept. An explicit gzip is forced too: with the
// containerd image store BuildKit otherwise reuses a zstd or uncompressed variant of a layer that
// the daemon already has.
func compressionExportAttrs(compression image.LayerCompression) map[string]string {
	if !compression.IsSet() {
		return nil
	}
	format, level := compression.Format, compression.Level

	attrs := map[string]string{
		// Base image layers keep the compression they were pulled with unless forced.
		"force-compression": "true",
	}
	switch format {
	case "", image.LayerCompressionGzip:
		attrs["compression"] = "gzip"
	case image.LayerCompressionZstd:
		attrs["compression"] = "zstd"
		attrs["oci-mediatypes"] = "true"
	case image.LayerCompressionNone:
		attrs["compression"] = "uncompressed"
		attrs["oci-mediatypes"] = "true"
	}
	if level != nil {
		attrs["compression-level"] = strconv.Itoa(*level)
	}

	return attrs
}

// checkLayerCompressionSupported fails unless the daemon uses the containerd image store: the
// classic image store keeps layers uncompressed and always pushes them gzip-compressed, ignoring
// the exporter compression attributes.
func (backend *DockerServerBackend) checkLayerCompressionSupported(ctx context.Context) error {
	supported, err := backend.usesContainerdStore(ctx)
	if err != nil {
		return err
	}
	if !supported {
		return fmt.Errorf("layer compression settings require the containerd image store with the Docker container backend, but the Docker daemon uses the %q storage driver: enable the containerd image store in the Docker daemon or use the Buildah container backend", backend.storageDriver)
	}
	return nil
}

func (backend *DockerServerBackend) usesContainerdStore(ctx context.Context) (bool, error) {
	backend.checkImageStoreOnce.Do(func() {
		daemonInfo, err := docker.Info(ctx)
		if err != nil {
			backend.checkImageStoreErr = fmt.Errorf("unable to determine the Docker image store: %w", err)
			return
		}

		backend.containerdStore = isContainerdImageStore(daemonInfo.DriverStatus)
		backend.storageDriver = daemonInfo.Driver
	})

	return backend.containerdStore, backend.checkImageStoreErr
}

func isContainerdImageStore(driverStatus [][2]string) bool {
	for _, status := range driverStatus {
		if status[0] == "driver-type" && status[1] == "io.containerd.snapshotter.v1" {
			return true
		}
	}

	return false
}

func (backend *DockerServerBackend) Info(ctx context.Context) (info.Info, error) {
	res := info.Info{}

	sysInfo, err := docker.Info(ctx)
	if err != nil {
		return res, fmt.Errorf("unable to get info: %w", err)
	}

	if sysInfo.OperatingSystem == "Docker Desktop" {
		switch runtime.GOOS {
		case "windows":
			res.StoreGraphRoot = filepath.Join(os.Getenv("HOMEDRIVE"), `\\ProgramData\DockerDesktop\vm-data\`)

		case "darwin":
			res.StoreGraphRoot = filepath.Join(os.Getenv("HOME"), "Library/Containers/com.docker.docker/Data")
		}
	} else {
		res.StoreGraphRoot = sysInfo.DockerRootDir
	}

	return res, nil
}

func (backend *DockerServerBackend) GetDefaultPlatform() string {
	return docker.GetDefaultPlatform()
}

func (backend *DockerServerBackend) GetRuntimePlatform() string {
	return docker.GetRuntimePlatform()
}

func (backend *DockerServerBackend) HasStapelBuildSupport() bool {
	return false
}

func (backend *DockerServerBackend) BuildStapelStage(ctx context.Context, baseImage string, opts BuildStapelStageOptions) (string, error) {
	panic("BuildStapelStage does not implemented for DockerServerBackend. Please report the bug if you've received this message.")
}

func (backend *DockerServerBackend) BuildDockerfile(ctx context.Context, dockerfileContent []byte, opts BuildDockerfileOpts) (string, error) {
	switch {
	case opts.BuildContextArchive == nil:
		panic(fmt.Sprintf("BuildContextArchive can't be nil: %+v", opts))
	case opts.DockerfileCtxRelPath == "":
		panic(fmt.Sprintf("DockerfileCtxRelPath can't be empty: %+v", opts))
	}

	sshOpt := opts.SSH
	if sshOpt == "" && ssh_agent.SSHAuthSock != "" {
		sshOpt = "default"
	}

	var platforms []string
	if opts.TargetPlatform != "" {
		platforms = []string{opts.TargetPlatform}
	}

	buildOpts := docker.CliBuildOptions{
		ContextPath:    "-",
		DockerfileName: opts.DockerfileCtxRelPath,
		Tags:           opts.Tags,
		BuildArgs:      opts.BuildArgs,
		Labels:         opts.Labels,
		Target:         opts.Target,
		Platforms:      platforms,
		Network:        opts.Network,
		ExtraHosts:     opts.AddHost,
		SSH:            sshOpt,
		Secrets:        opts.Secrets,
	}
	compression := backend.layerCompression
	if opts.LayerCompression.IsSet() {
		compression = opts.LayerCompression
	}
	buildOpts.ExportAttrs = compressionExportAttrs(compression)

	// The classic image store ignores the exporter attributes and publishes gzip layers anyway, which
	// only matters for a compression other than the default one.
	if !compression.IsDefault() {
		if err := backend.checkLayerCompressionSupported(ctx); err != nil {
			return "", err
		}
	}

	// A dockerfile outside the build context cannot be addressed within the context archive
	// streamed to the daemon, so the context is passed as a directory instead, which allows
	// buildkit to read the dockerfile from a standalone file.
	if !filepath.IsLocal(opts.DockerfileCtxRelPath) {
		contextDir, err := opts.BuildContextArchive.ExtractOrGetExtractedDir(ctx)
		if err != nil {
			return "", fmt.Errorf("extract build context: %w", err)
		}

		dockerfileDir, err := tmp_manager.TempDir("dockerfile-*")
		if err != nil {
			return "", fmt.Errorf("create temporary dockerfile dir: %w", err)
		}
		defer func() {
			if err := os.RemoveAll(dockerfileDir); err != nil {
				logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporary dockerfile dir %s: %s\n", dockerfileDir, err)
			}
		}()

		dockerfilePath := filepath.Join(dockerfileDir, "Dockerfile")
		if err := os.WriteFile(dockerfilePath, dockerfileContent, 0o600); err != nil {
			return "", fmt.Errorf("write temporary dockerfile %s: %w", dockerfilePath, err)
		}

		// buildkit reads the ignore file next to the dockerfile and only falls back to the
		// context .dockerignore when there is none. The context archive has already been
		// filtered by werf, so a fallback would apply the patterns a second time and undo
		// contextAddFiles and the dockerignore file selection made by werf. The file must not
		// be empty, otherwise buildkit may still treat it as absent.
		ignorePath := dockerfilePath + ".dockerignore"
		if err := os.WriteFile(ignorePath, []byte("# the build context is already filtered by werf\n"), 0o600); err != nil {
			return "", fmt.Errorf("write temporary dockerignore %s: %w", ignorePath, err)
		}

		buildOpts.ContextPath = contextDir
		buildOpts.DockerfileName = dockerfilePath
	}

	if Debug() {
		fmt.Printf("[DOCKER BUILD] docker build %+v\n", buildOpts)
	}

	contextReader, err := opts.BuildContextArchive.Open(ctx)
	if err != nil {
		return "", fmt.Errorf("open build context: %w", err)
	}
	defer contextReader.Close()

	newID, err := docker.CliBuild_LiveOutputWithCustomIn(ctx, contextReader, buildOpts)
	if err != nil {
		return "", err
	}

	if Debug() {
		fmt.Printf("[DOCKER BUILD] extracted image ID: %s\n", newID)
	}

	return newID, nil
}

func (backend *DockerServerBackend) needsRecompression(ctx context.Context, compression image.LayerCompression) (bool, error) {
	if !compression.IsSet() {
		return false, nil
	}
	if compression.IsDefault() {
		return backend.usesContainerdStore(ctx)
	}
	if err := backend.checkLayerCompressionSupported(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// reserveCompressionTag picks a temporary image tag and locks it against host cleanup. The returned
// function removes the tag and only then unlocks it. Call it even when tagging fails: the daemon may
// have created the tag before the response was lost.
func (backend *DockerServerBackend) reserveCompressionTag(ctx context.Context) (string, func(), error) {
	ref := fmt.Sprintf("werf-layer-compression-%s:latest", util.GenerateConsistentRandomString(10))
	_, lock, err := backend.locker.Acquire(ImageLockName(ref), lockgate.AcquireOptions{Shared: true})
	if err != nil {
		return "", nil, fmt.Errorf("lock temporary image tag %s: %w", ref, err)
	}

	return ref, func() {
		removeCompressionTag(ctx, ref)
		if err := backend.locker.Release(lock); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to unlock temporary image tag %s: %s\n", ref, err)
		}
	}, nil
}

// lateCompressionTagTimeout bounds the wait for a tag that the daemon creates after its request was interrupted.
var lateCompressionTagTimeout = 5 * time.Second

func removeCompressionTag(ctx context.Context, ref string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for start := time.Now(); ; time.Sleep(500 * time.Millisecond) {
		// A response may predate the tag, so the last attempt has to start after the wait expires.
		lastAttempt := time.Since(start) >= lateCompressionTagTimeout
		err := docker.CliRmi(cleanupCtx, ref)
		switch {
		case err == nil:
			return
		case !cerrdefs.IsNotFound(err):
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporary image tag %s: %s\n", ref, err)
			return
		case lastAttempt:
			return
		}
	}
}

// recompressImage re-exports a local image through BuildKit with the requested layer compression and
// returns the ID of the new image. Images committed from containers bypass BuildKit, so this is the only
// way to compress their layers: docker push uploads the layers as the daemon stores them. Layers that
// the daemon already holds in the requested format are reused, so only new layers get compressed.
func (backend *DockerServerBackend) recompressImage(ctx context.Context, imageID string, compression image.LayerCompression, targetPlatform string) (string, error) {
	// BuildKit resolves an image ID in FROM as a docker.io repository, so the image needs a local tag.
	tmpRef, releaseTag, err := backend.reserveCompressionTag(ctx)
	if err != nil {
		return "", err
	}
	defer releaseTag()
	if err := docker.CliTag(ctx, imageID, tmpRef); err != nil {
		return "", fmt.Errorf("unable to tag image %s: %w", imageID, err)
	}
	return recompressTaggedImage(ctx, tmpRef, compression, targetPlatform)
}

func recompressTaggedImage(ctx context.Context, tmpRef string, compression image.LayerCompression, targetPlatform string) (string, error) {
	dockerfile := []byte(fmt.Sprintf("FROM %s\n", tmpRef))
	var contextArchive bytes.Buffer
	tw := tar.NewWriter(&contextArchive)
	if err := tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(dockerfile))}); err != nil {
		return "", fmt.Errorf("unable to write build context: %w", err)
	}
	if _, err := tw.Write(dockerfile); err != nil {
		return "", fmt.Errorf("unable to write build context: %w", err)
	}
	if err := tw.Close(); err != nil {
		return "", fmt.Errorf("unable to write build context: %w", err)
	}

	var platforms []string
	if targetPlatform != "" {
		platforms = []string{targetPlatform}
	}

	newID, err := docker.CliBuild_LiveOutputWithCustomIn(ctx, io.NopCloser(&contextArchive), docker.CliBuildOptions{
		ContextPath:    "-",
		DockerfileName: "Dockerfile",
		Platforms:      platforms,
		ExportAttrs:    compressionExportAttrs(compression),
	})
	if err != nil {
		return "", fmt.Errorf("unable to compress the layers of image %s: %w", tmpRef, err)
	}

	return newID, nil
}

func (backend *DockerServerBackend) BuildDockerfileStage(ctx context.Context, baseImage string, opts BuildDockerfileStageOptions, instructions ...InstructionInterface) (string, error) {
	logboek.Context(ctx).Error().LogF("Staged build of Dockerfile is not available for Docker Server backend.\n")
	logboek.Context(ctx).Error().LogF("Please either:\n")
	logboek.Context(ctx).Error().LogF(" * switch to Buildah backend;\n")
	logboek.Context(ctx).Error().LogF(" * or disable staged build by setting `staged: false` for the image in the werf.yaml.\n")
	logboek.Context(ctx).Error().LogLn()
	return "", fmt.Errorf("staged Dockerfile is not available for Docker Server backend")
}

func (backend *DockerServerBackend) GetImageInfo(ctx context.Context, ref string, opts GetImageInfoOpts) (*image.Info, error) {
	inspect, err := docker.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("unable to inspect docker image: %w", err)
	}
	return docker.NewInfoFromInspect(ref, inspect), nil
}

// GetImageInspect only available for DockerServerBackend
func (backend *DockerServerBackend) GetImageInspect(ctx context.Context, ref string) (*dockerImage.InspectResponse, error) {
	inspect, err := docker.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return nil, nil
	}
	return inspect, err
}

func (backend *DockerServerBackend) RefreshImageObject(ctx context.Context, img LegacyImageInterface) error {
	if info, err := backend.GetImageInfo(ctx, img.Name(), GetImageInfoOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
		return err
	} else {
		img.SetInfo(info)
	}
	return nil
}

// FIXME(multiarch): targetPlatform support needed?
func (backend *DockerServerBackend) RenameImage(ctx context.Context, img LegacyImageInterface, newImageName string, removeOldName bool) error {
	if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Tagging image %s by name %s", img.Name(), newImageName)).DoError(func() error {
		if err := docker.CliTag(ctx, img.Name(), newImageName); err != nil {
			return fmt.Errorf("unable to tag image %s by name %s: %w", img.Name(), newImageName, err)
		}
		return nil
	}); err != nil {
		return err
	}

	if removeOldName {
		if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Removing old image tag %s", img.Name())).DoError(func() error {
			if err := docker.CliRmi(ctx, img.Name()); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}

	img.SetName(newImageName)

	if info, err := backend.GetImageInfo(ctx, img.Name(), GetImageInfoOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
		return err
	} else {
		img.SetInfo(info)
	}

	if stageDesc := img.GetStageDesc(); stageDesc != nil {
		repository, tag := image.ParseRepositoryAndTag(newImageName)
		stageDesc.Info.Name = newImageName
		stageDesc.Info.Repository = repository
		stageDesc.Info.Tag = tag
	}

	return nil
}

func (backend *DockerServerBackend) RemoveImage(ctx context.Context, img LegacyImageInterface) error {
	return logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Removing image tag %s", img.Name())).DoError(func() error {
		return backend.Rmi(ctx, img.Name(), RmiOpts{
			CommonOpts: CommonOpts{TargetPlatform: img.GetTargetPlatform()},
		})
	})
}

func (backend *DockerServerBackend) PullImageFromRegistry(ctx context.Context, img LegacyImageInterface) error {
	if err := img.Pull(ctx); err != nil {
		err = SanitizeError(err)
		return fmt.Errorf("unable to pull image %s: %w", img.Name(), err)
	}

	if info, err := backend.GetImageInfo(ctx, img.Name(), GetImageInfoOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
		return fmt.Errorf("unable to get inspect of image %s: %w", img.Name(), err)
	} else {
		img.SetInfo(info)
	}

	return nil
}

func (backend *DockerServerBackend) Tag(ctx context.Context, ref, newRef string, opts TagOpts) error {
	return docker.CliTag(ctx, ref, newRef)
}

func (backend *DockerServerBackend) Push(ctx context.Context, ref string, opts PushOpts) error {
	return docker.CliPushWithRetries(ctx, ref)
}

func (backend *DockerServerBackend) Pull(ctx context.Context, ref string, opts PullOpts) error {
	var args []string
	if opts.TargetPlatform != "" {
		args = append(args, "--platform", opts.TargetPlatform)
	}
	args = append(args, ref)

	if err := docker.CliPull(ctx, args...); err != nil {
		return fmt.Errorf("unable to pull image %s: %w", ref, err)
	}
	return nil
}

func (backend *DockerServerBackend) Rmi(ctx context.Context, ref string, opts RmiOpts) error {
	args := []string{ref}
	if opts.Force {
		args = append(args, "--force")
	}
	return docker.CliRmi(ctx, args...)
}

func (backend *DockerServerBackend) Rm(ctx context.Context, ref string, opts RmOpts) error {
	err := docker.ContainerRemove(ctx, ref, client.ContainerRemoveOptions{Force: opts.Force})
	switch {
	case docker.IsErrContainerPaused(err):
		return errors.Join(ErrCannotRemovePausedContainer, err)
	case docker.IsErrContainerRunning(err):
		return errors.Join(ErrCannotRemoveRunningContainer, err)
	default:
		return err // err or nil
	}
}

func (backend *DockerServerBackend) PushImage(ctx context.Context, img LegacyImageInterface) error {
	if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Pushing %s", img.Name())).DoError(func() error {
		return docker.CliPushWithRetries(ctx, img.Name())
	}); err != nil {
		return err
	}
	return nil
}

func (backend *DockerServerBackend) TagImageByName(ctx context.Context, img LegacyImageInterface) error {
	if img.BuiltID() != "" {
		if err := docker.CliTag(ctx, img.BuiltID(), img.Name()); err != nil {
			return fmt.Errorf("unable to tag image %s: %w", img.Name(), err)
		}
	} else {
		if err := backend.RefreshImageObject(ctx, img); err != nil {
			return err
		}
	}
	return nil
}

func (backend *DockerServerBackend) String() string {
	return "docker-server-backend"
}

func (backend *DockerServerBackend) RemoveHostDirs(ctx context.Context, mountDir string, dirs []string) error {
	serviceImage, rmPath := getHostCleanupService(ctx)
	var args []string
	if os.Getenv("WERF_HOST_CLEANUP_SERVICE_IMAGE") == "" {
		platform := backend.GetRuntimePlatform()
		if err := stapel.EnsureImage(ctx, serviceImage, platform); err != nil {
			return fmt.Errorf("prepare stapel for host cleanup: %w", err)
		}
		if platform != "" {
			args = []string{"--platform", platform}
		}
	}

	var containerDirs []string
	for _, dir := range dirs {
		containerDirs = append(containerDirs, util.ToLinuxContainerPath(dir))
	}

	var mountSpec strings.Builder
	if err := csv.NewWriter(&mountSpec).WriteAll([][]string{{"type=bind", "source=" + mountDir, "target=" + util.ToLinuxContainerPath(mountDir)}}); err != nil {
		return fmt.Errorf("encode host cleanup bind mount: %w", err)
	}
	args = append(args,
		"--rm",
		"--mount", strings.TrimSuffix(mountSpec.String(), "\n"),
		serviceImage,
		rmPath, "-rf", "--",
	)

	args = append(args, containerDirs...)

	return docker.CliRun(ctx, args...)
}

func (backend *DockerServerBackend) Images(ctx context.Context, opts ImagesOptions) (image.ImagesList, error) {
	filterSet := make(client.Filters)
	for _, item := range opts.Filters {
		filterSet.Add(item.First, item.Second)
	}
	images, err := docker.Images(ctx, client.ImageListOptions{Filters: filterSet})
	if err != nil {
		return nil, fmt.Errorf("unable to get docker images: %w", err)
	}

	res := make(image.ImagesList, len(images))
	for i, img := range images {
		res[i] = image.Summary{
			ID:          img.ID,
			RepoDigests: img.RepoDigests,
			RepoTags:    img.RepoTags,
			Labels:      img.Labels,
			Created:     time.Unix(img.Created, 0),
			Size:        img.Size,
		}
	}
	return res, nil
}

func (backend *DockerServerBackend) Containers(ctx context.Context, opts ContainersOptions) (image.ContainerList, error) {
	filterSet := make(client.Filters)
	for _, filter := range opts.Filters {
		if filter.ID != "" {
			filterSet.Add("id", filter.ID)
		}
		if filter.Name != "" {
			filterSet.Add("name", filter.Name)
		}
		if filter.Ancestor != "" {
			filterSet.Add("ancestor", filter.Ancestor)
		}
	}

	containersOptions := client.ContainerListOptions{}
	containersOptions.All = true
	containersOptions.Filters = filterSet

	containers, err := docker.Containers(ctx, containersOptions)
	if err != nil {
		return nil, err
	}

	res := make(image.ContainerList, len(containers))
	for i, container := range containers {
		res[i] = image.Container{
			ID:      container.ID,
			ImageID: container.ImageID,
			Names:   container.Names,
		}
	}

	return res, nil
}

func (backend *DockerServerBackend) PostManifest(ctx context.Context, ref string, opts PostManifestOpts) error {
	recompress, err := backend.needsRecompression(ctx, opts.LayerCompression)
	if err != nil {
		return err
	}
	createOpts := docker.CreateImageOptions{Labels: opts.Labels, TargetPlatform: opts.TargetPlatform}
	if !recompress {
		return docker.CreateImage(ctx, ref, createOpts)
	}

	// A stage tag is discoverable by the next build even after a failed export.
	tmpRef, releaseTag, err := backend.reserveCompressionTag(ctx)
	if err != nil {
		return err
	}
	defer releaseTag()
	if err := docker.CreateImage(ctx, tmpRef, createOpts); err != nil {
		return fmt.Errorf("import scratch image for %q: %w", ref, err)
	}
	id, err := recompressTaggedImage(ctx, tmpRef, opts.LayerCompression, opts.TargetPlatform)
	if err != nil {
		return fmt.Errorf("compress scratch image %q: %w", ref, err)
	}
	if err := docker.CliTag(ctx, id, ref); err != nil {
		return fmt.Errorf("tag compressed scratch image %q: %w", ref, err)
	}
	return nil
}

func (backend *DockerServerBackend) PruneImages(ctx context.Context, options prune.Options) (prune.Report, error) {
	report, err := docker.ImagesPrune(ctx, docker.ImagesPruneOptions(options))

	switch {
	case docker.IsErrPruneRunning(err):
		return prune.Report{}, errors.Join(ErrPruneIsAlreadyRunning, err)
	case err != nil:
		return prune.Report{}, err
	}

	return prune.Report(report), err
}

func (backend *DockerServerBackend) PruneVolumes(ctx context.Context, options prune.Options) (prune.Report, error) {
	report, err := docker.VolumesPrune(ctx, docker.VolumesPruneOptions(options))

	switch {
	case docker.IsErrPruneRunning(err):
		return prune.Report{}, errors.Join(ErrPruneIsAlreadyRunning, err)
	case err != nil:
		return prune.Report{}, err
	}

	return prune.Report(report), err
}

func (backend *DockerServerBackend) SaveImageToStream(ctx context.Context, imageName string) (io.ReadCloser, error) {
	return docker.CliImageSaveToStream(ctx, imageName)
}

// MutateAndPushImageNative mutates src's config into dest via a native docker create+commit,
// avoiding the docker save/load roundtrip. docker commit merges the given config additively over
// the base image config (re-adding omitted labels/env/volumes, stamping created=now, appending
// history) and cannot clear fields. It is therefore used only when newConfig is a pure additive
// superset of the base config (see nativeMutationEligible); otherwise this returns
// errNativeMutationUnsupported and the caller falls back to the save/load path.
func (backend *DockerServerBackend) MutateAndPushImageNative(ctx context.Context, src, dest string, newConfig image.SpecConfig, targetPlatform string) error {
	baseConfig, err := backend.GetImageConfigFile(ctx, src)
	if err != nil {
		return fmt.Errorf("unable to get config of image %q: %w", src, err)
	}

	if !nativeMutationEligible(newConfig, baseConfig) {
		return ErrNativeMutationUnsupported
	}

	exposedPorts, err := toPortSet(newConfig.ExposedPorts)
	if err != nil {
		return fmt.Errorf("unable to parse exposed ports of image %q: %w", dest, err)
	}

	containerConfig := &dockercontainer.Config{
		Image:        src,
		User:         newConfig.User,
		Env:          newConfig.Env,
		Entrypoint:   newConfig.Entrypoint,
		Cmd:          newConfig.Cmd,
		Labels:       newConfig.Labels,
		Volumes:      newConfig.Volumes,
		WorkingDir:   newConfig.WorkingDir,
		StopSignal:   newConfig.StopSignal,
		ExposedPorts: exposedPorts,
		// Shell and OnBuild are not part of image.SpecConfig and are never mutated by werf; carry
		// over the base image's values explicitly since docker commit only preserves what's set on
		// containerConfig, unlike the tarball-based mutation path which starts from the base config.
		Shell:   baseConfig.Config.Shell,
		OnBuild: baseConfig.Config.OnBuild,
	}

	if newConfig.HealthConfig != nil {
		containerConfig.Healthcheck = &dockercontainer.HealthConfig{
			Test:        newConfig.HealthConfig.Test,
			Interval:    newConfig.HealthConfig.Interval,
			Timeout:     newConfig.HealthConfig.Timeout,
			StartPeriod: newConfig.HealthConfig.StartPeriod,
			Retries:     newConfig.HealthConfig.Retries,
		}
	}

	var platform *ocispec.Platform
	if targetPlatform != "" {
		parsed, err := platforms.Parse(targetPlatform)
		if err != nil {
			return fmt.Errorf("unable to parse platform %q: %w", targetPlatform, err)
		}
		platform = &parsed
	}

	containerID, err := docker.ContainerCreate(ctx, containerConfig, platform, "")
	if err != nil {
		return fmt.Errorf("unable to create container from image %q: %w", src, err)
	}
	defer func() {
		if err := docker.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true}); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporary mutation container %q: %s\n", containerID, err)
		}
	}()

	// docker commit sets the image author to CommitOptions.Author unconditionally, so an empty
	// newConfig.Author would wipe the base author. UpdateConfigFile keeps it, so carry it over.
	author := newConfig.Author
	if author == "" {
		author = baseConfig.Author
	}

	if _, err := docker.ContainerCommit(ctx, containerID, client.ContainerCommitOptions{
		NoPause:   true,
		Reference: dest,
		Author:    author,
		Config:    containerConfig,
	}); err != nil {
		return fmt.Errorf("unable to commit mutated container %q as %q: %w", containerID, dest, err)
	}

	return nil
}

func toPortSet(ports map[string]struct{}) (network.PortSet, error) {
	if len(ports) == 0 {
		return nil, nil
	}
	set := make(network.PortSet, len(ports))
	for port := range ports {
		parsed, err := network.ParsePort(port)
		if err != nil {
			return nil, fmt.Errorf("parse port %q: %w", port, err)
		}
		set[parsed] = struct{}{}
	}
	return set, nil
}

func (backend *DockerServerBackend) GetImageConfigFile(ctx context.Context, imageName string) (*v1.ConfigFile, error) {
	inspect, err := docker.ImageInspect(ctx, imageName)
	if err != nil {
		return nil, fmt.Errorf("unable to inspect docker image %q: %w", imageName, err)
	}

	cfg := &v1.ConfigFile{
		Architecture: inspect.Architecture,
		OS:           inspect.Os,
		OSVersion:    inspect.OsVersion,
		Author:       inspect.Author,
		RootFS: v1.RootFS{
			Type:    "layers",
			DiffIDs: []v1.Hash{},
		},
	}

	for _, diffID := range inspect.RootFS.Layers {
		h, err := v1.NewHash(diffID)
		if err != nil {
			return nil, fmt.Errorf("parse diff id %q of image %q: %w", diffID, imageName, err)
		}
		cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, h)
	}

	if inspect.Config != nil {
		ic := inspect.Config
		cfg.Config = v1.Config{
			User:        ic.User,
			Env:         ic.Env,
			Entrypoint:  ic.Entrypoint,
			Cmd:         ic.Cmd,
			Labels:      ic.Labels,
			WorkingDir:  ic.WorkingDir,
			StopSignal:  ic.StopSignal,
			ArgsEscaped: ic.ArgsEscaped,
			Shell:       ic.Shell,
			OnBuild:     ic.OnBuild,
		}

		if len(ic.Volumes) > 0 {
			cfg.Config.Volumes = make(map[string]struct{}, len(ic.Volumes))
			for k := range ic.Volumes {
				cfg.Config.Volumes[k] = struct{}{}
			}
		}

		if len(ic.ExposedPorts) > 0 {
			cfg.Config.ExposedPorts = make(map[string]struct{}, len(ic.ExposedPorts))
			for k := range ic.ExposedPorts {
				cfg.Config.ExposedPorts[k] = struct{}{}
			}
		}
	}

	return cfg, nil
}

func (backend *DockerServerBackend) LoadImageFromStream(ctx context.Context, input io.Reader) (string, error) {
	return docker.CliLoadFromStream(ctx, input)
}

package container_backend

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/platforms"
	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/distribution/reference"
	"github.com/google/uuid"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/opencontainers/runtime-spec/specs-go"
	"go.podman.io/common/libimage/platform"
	"go.podman.io/storage"

	"github.com/werf/common-go/pkg/util"
	copyrec "github.com/werf/copy-recurse"
	"github.com/werf/logboek"
	"github.com/werf/logboek/pkg/level"
	"github.com/werf/werf/v3/pkg/buildah"
	"github.com/werf/werf/v3/pkg/buildah/thirdparty"
	"github.com/werf/werf/v3/pkg/container_backend/info"
	"github.com/werf/werf/v3/pkg/container_backend/prune"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/path_matcher"
	"github.com/werf/werf/v3/pkg/tmp_manager"
)

type BuildahBackend struct {
	buildah          buildah.Buildah
	pulledImageIDs   sync.Map
	pullMutexes      map[string]*sync.Mutex
	pullMutexesGuard sync.Mutex
	BuildahBackendOptions
}

type BuildahBackendOptions struct {
	TmpDir string
}

func NewBuildahBackend(buildah buildah.Buildah, opts BuildahBackendOptions) *BuildahBackend {
	return &BuildahBackend{
		buildah:               buildah,
		pullMutexes:           map[string]*sync.Mutex{},
		BuildahBackendOptions: opts,
	}
}

func (backend *BuildahBackend) getPullMutex(ref string) *sync.Mutex {
	backend.pullMutexesGuard.Lock()
	defer backend.pullMutexesGuard.Unlock()

	if backend.pullMutexes == nil {
		backend.pullMutexes = map[string]*sync.Mutex{}
	}

	m, ok := backend.pullMutexes[ref]
	if !ok {
		m = &sync.Mutex{}
		backend.pullMutexes[ref] = m
	}

	return m
}

type pulledImageKey struct {
	ref      string
	platform string
}

func (backend *BuildahBackend) storePulledImageID(ref, platform, imageID string) {
	backend.pulledImageIDs.Store(pulledImageKey{ref, platform}, imageID)
}

func (backend *BuildahBackend) getPulledImageID(ref, platform string) (string, bool) {
	v, ok := backend.pulledImageIDs.Load(pulledImageKey{ref, platform})
	if !ok {
		return "", false
	}
	return v.(string), true
}

func platformMatches(inspect *thirdparty.BuilderInfo, targetPlatform string) bool {
	parts := strings.SplitN(targetPlatform, "/", 3)
	if len(parts) < 2 {
		return true
	}

	if parts[0] != inspect.OCIv1.OS || parts[1] != inspect.OCIv1.Architecture {
		return false
	}

	if len(parts) == 3 {
		targetVariant := parts[2]
		imageVariant := inspect.OCIv1.Variant
		if targetVariant != imageVariant && imageVariant != "" {
			return false
		}
	}

	return true
}

func isImageNotKnownError(err error) bool {
	if err == nil {
		return false
	}

	return strings.HasSuffix(err.Error(), storage.ErrImageUnknown.Error())
}

func (backend *BuildahBackend) Info(ctx context.Context) (info.Info, error) {
	return backend.buildah.Info(ctx)
}

func (backend *BuildahBackend) HasStapelBuildSupport() bool {
	return true
}

func (backend *BuildahBackend) GetDefaultPlatform() string {
	return backend.buildah.GetDefaultPlatform()
}

func (backend *BuildahBackend) GetRuntimePlatform() string {
	return backend.buildah.GetRuntimePlatform()
}

func (backend *BuildahBackend) getBuildahCommonOpts(ctx context.Context, suppressLog bool, logWriterOverride io.Writer, targetPlatform string) (opts buildah.CommonOpts) {
	if !suppressLog {
		if logWriterOverride != nil {
			opts.LogWriter = logWriterOverride
		} else if logboek.Context(ctx).Default().IsAccepted() {
			opts.LogWriter = logboek.Context(ctx).OutStream()
		}
	}
	opts.TargetPlatform = targetPlatform

	return
}

type containerDesc struct {
	ImageName string
	Name      string
	RootMount string
}

func (backend *BuildahBackend) createContainers(ctx context.Context, images []string, opts CommonOpts) ([]*containerDesc, error) {
	var res []*containerDesc

	for _, img := range images {
		container, err := backend.createContainer(ctx, img, "", opts)
		if err != nil {
			return nil, err
		}
		res = append(res, container)
	}

	return res, nil
}

func (backend *BuildahBackend) createContainer(ctx context.Context, img, localBaseImageID string, opts CommonOpts) (*containerDesc, error) {
	containerID := fmt.Sprintf("werf-%s", uuid.New().String())

	if img == "" {
		panic("cannot start container for an empty image param")
	}

	resolvedImg := img
	usedCachedImageID := false
	if opts.TargetPlatform != "" {
		if id, ok := backend.getPulledImageID(img, opts.TargetPlatform); ok {
			resolvedImg = id
			usedCachedImageID = true
		} else if localBaseImageID != "" {
			inspect, err := backend.buildah.Inspect(ctx, localBaseImageID)
			if err != nil {
				return nil, fmt.Errorf("inspect local base image %q: %w", localBaseImageID, err)
			}
			if inspect != nil && matchesBaseImagePlatform(inspect.Config, opts.TargetPlatform) {
				resolvedImg = localBaseImageID
			}
		}
		if !usedCachedImageID && resolvedImg == img {
			if inspect, err := backend.buildah.Inspect(ctx, img); err == nil && inspect != nil && !platformMatches(inspect, opts.TargetPlatform) {
				return nil, fmt.Errorf("local image %q has platform %s/%s, but target platform is %q; pull the correct image first", img, inspect.OCIv1.OS, inspect.OCIv1.Architecture, opts.TargetPlatform)
			}
		}
	}

	fromCommandOpts := buildah.FromCommandOpts(backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform))
	_, err := backend.buildah.FromCommand(ctx, containerID, resolvedImg, fromCommandOpts)
	if err != nil && opts.TargetPlatform != "" && usedCachedImageID && isImageNotKnownError(err) {
		logboek.Context(ctx).Debug().LogF("Cached imageID %q for %q not found locally, pulling by ref and retrying\n", resolvedImg, img)

		pulledImageID, pullErr := func() (string, error) {
			mu := backend.getPullMutex(img)
			mu.Lock()
			defer mu.Unlock()

			pulledImageID, pullErr := backend.buildah.Pull(ctx, img, buildah.PullOpts(backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform)))
			if pullErr == nil && pulledImageID != "" {
				backend.storePulledImageID(img, opts.TargetPlatform, pulledImageID)
			}

			return pulledImageID, pullErr
		}()
		if pullErr != nil {
			return nil, fmt.Errorf("unable to pull image %q after cached imageID miss: %w", img, pullErr)
		}

		resolvedImg = img
		if pulledImageID != "" {
			resolvedImg = pulledImageID
		}

		_, err = backend.buildah.FromCommand(ctx, containerID, resolvedImg, fromCommandOpts)
	}
	if err != nil {
		return nil, fmt.Errorf("unable to create container using base image %q: %w", img, err)
	}

	logboek.Context(ctx).Debug().LogF("Started container %q for image %q (resolved %q)\n", containerID, img, resolvedImg)
	return &containerDesc{ImageName: img, Name: containerID}, nil
}

// libimage skips platform checks for IDs. Use the original config because Buildah
// fills in a missing architecture and replaces the variant in OCIv1.
func matchesBaseImagePlatform(config, targetPlatform string) bool {
	var raw v1.Platform
	if err := json.Unmarshal([]byte(config), &raw); err != nil || raw.Architecture == "" {
		return false
	}
	target, err := platforms.Parse(targetPlatform)
	if err != nil {
		return false
	}
	actual, err := platforms.Parse(platform.ToString(raw.OS, raw.Architecture, raw.Variant))
	return err == nil && platforms.NewMatcher(target).Match(actual)
}

func (backend *BuildahBackend) removeContainers(ctx context.Context, containers []*containerDesc, opts CommonOpts) error {
	for _, cont := range containers {
		if err := backend.buildah.Rm(ctx, cont.Name, buildah.RmOpts(backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform))); err != nil {
			return fmt.Errorf("unable to remove container %q: %w", cont.Name, err)
		}
	}

	return nil
}

func (backend *BuildahBackend) mountContainers(ctx context.Context, containers []*containerDesc, opts CommonOpts) error {
	for _, cont := range containers {
		containerRoot, err := backend.buildah.Mount(ctx, cont.Name, buildah.MountOpts(backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform)))
		if err != nil {
			return fmt.Errorf("unable to mount container %q root dir: %w", cont.Name, err)
		}
		cont.RootMount = containerRoot
	}

	return nil
}

func (backend *BuildahBackend) unmountContainers(ctx context.Context, containers []*containerDesc, opts CommonOpts) error {
	for _, cont := range containers {
		if err := backend.buildah.Umount(ctx, cont.Name, buildah.UmountOpts(backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform))); err != nil {
			return fmt.Errorf("container %q: %w", cont.Name, err)
		}
	}

	return nil
}

// resolveContainerRootPath resolves containerPath inside the mounted container root,
// following symlinks relative to rootMount instead of the host root: a naive
// filepath.Join would resolve absolute symlinks like /bin -> /usr/bin against the host.
func resolveContainerRootPath(rootMount, containerPath string) (string, error) {
	resolvedPath, err := securejoin.SecureJoin(rootMount, containerPath)
	if err != nil {
		return "", fmt.Errorf("resolve path %q in container root %q: %w", containerPath, rootMount, err)
	}
	return resolvedPath, nil
}

// resolveContainerRootPathNoFollow resolves the parent directories of containerPath the
// same way, but keeps the final component unresolved, preserving lstat semantics for
// paths that are themselves symlinks (import sources, removed paths).
func resolveContainerRootPathNoFollow(rootMount, containerPath string) (string, error) {
	containerPath = filepath.Join("/", containerPath)
	resolvedDir, err := resolveContainerRootPath(rootMount, filepath.Dir(containerPath))
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedDir, filepath.Base(containerPath)), nil
}

func makeScript(commands []string, verbose bool) []byte {
	var scriptCommands []string
	for _, c := range commands {
		// TODO: print commands by default when build secrets are supported.
		if verbose {
			scriptCommands = append(scriptCommands, fmt.Sprintf(`printf "$ %%s\n" %q`, c))
		}
		scriptCommands = append(scriptCommands, c)
	}

	if verbose {
		return []byte(fmt.Sprintf(`#!/bin/sh

set -e

if [ "x$_IS_REEXEC" = "x" ]; then
	if type bash >/dev/null 2>&1 ; then
		echo "# Using bash to execute commands"
		echo
		export _IS_REEXEC="1"
		exec bash $0
	else
		echo "# Using /bin/sh to execute commands"
		echo
	fi
fi

%s
`, strings.Join(scriptCommands, "\n")))
	} else {
		return []byte(fmt.Sprintf(`#!/bin/sh

set -e

if [ "x$_IS_REEXEC" = "x" ]; then
	if type bash >/dev/null 2>&1 ; then
		export _IS_REEXEC="1"
		exec bash $0
	fi
fi

%s
`, strings.Join(scriptCommands, "\n")))
	}
}

func (backend *BuildahBackend) applyCommands(ctx context.Context, container *containerDesc, opts BuildStapelStageOptions, commonOpts CommonOpts) error {
	hostScriptPath := filepath.Join(backend.TmpDir, fmt.Sprintf("script-%s.sh", uuid.New().String()))
	if err := os.WriteFile(hostScriptPath, makeScript(opts.Commands, logboek.Context(ctx).IsAcceptedLevel(level.Info)), os.FileMode(0o555)); err != nil {
		return fmt.Errorf("unable to write script file %q: %w", hostScriptPath, err)
	}
	defer os.RemoveAll(hostScriptPath)

	logboek.Context(ctx).Info().LogF("Executing script %s\n", hostScriptPath)

	destScriptPath := "/.werf/script.sh"

	var mounts []*specs.Mount
	mounts = append(mounts, &specs.Mount{
		Type:        "bind",
		Source:      hostScriptPath,
		Destination: destScriptPath,
	})

	if m, err := makeBuildahMounts(opts.BuildVolumes); err != nil {
		return err
	} else {
		mounts = append(mounts, m...)
	}

	mergedEnvs := make(map[string]string, len(opts.Envs)+len(opts.BuildTimeEnvs))
	for k, v := range opts.Envs {
		mergedEnvs[k] = v
	}
	for k, v := range opts.BuildTimeEnvs {
		mergedEnvs[k] = v
	}

	if err := backend.buildah.RunCommand(ctx, container.Name, []string{"sh", destScriptPath}, buildah.RunCommandOpts{
		CommonOpts:   backend.getBuildahCommonOpts(ctx, false, nil, opts.TargetPlatform),
		User:         "0:0",
		WorkingDir:   "/",
		GlobalMounts: mounts,
		Envs:         makeBuildahEnvs(mergedEnvs),
	}); err != nil {
		return fmt.Errorf("unable to run commands script: %w", err)
	}

	return nil
}

func (backend *BuildahBackend) applyDataArchives(ctx context.Context, container *containerDesc, dataArchives []DataArchiveSpec) error {
	for _, archive := range dataArchives {
		// Looked up before the destination is replaced, which can be /etc/passwd or /etc/group itself.
		var uid, gid *uint32
		if archive.Owner != "" || archive.Group != "" {
			var err error
			if uid, gid, err = getUIDAndGID(archive.Owner, archive.Group, container.RootMount); err != nil {
				return fmt.Errorf("get UID/GID for %s: %w", archive.To, err)
			}
		}

		var extractDestPath string
		switch archive.Type {
		case DirectoryArchive:
			extractDestPath = archive.To
		case FileArchive:
			extractDestPath = filepath.Dir(archive.To)

			// The file replaces the to: path itself, as tar does in the Docker backend: an image
			// symlink there is removed, not followed to a file or directory it points to.
			destPath, err := resolveContainerRootPathNoFollow(container.RootMount, archive.To)
			if err != nil {
				return err
			}

			_, err = os.Lstat(destPath)
			switch {
			case os.IsNotExist(err):
			case err != nil:
				return fmt.Errorf("unable to access container path %q: %w", destPath, err)
			default:
				logboek.Context(ctx).Debug().LogF("Removing archive destination path %s\n", archive.To)
				if err := os.RemoveAll(destPath); err != nil {
					return fmt.Errorf("unable to cleanup archive destination path %s: %w", archive.To, err)
				}
			}
		default:
			return fmt.Errorf("unknown archive type %q", archive.Type)
		}

		logboek.Context(ctx).Debug().LogF("Extracting archive into container path %s\n", archive.To)

		if err := extractTarWithChown(archive.Archive, container.RootMount, extractDestPath, uid, gid); err != nil {
			return fmt.Errorf("unable to extract data archive into %s: %w", archive.To, err)
		}

		if err := archive.Archive.Close(); err != nil {
			return fmt.Errorf("error closing archive data stream: %w", err)
		}
	}

	return nil
}

func (backend *BuildahBackend) applyRemoveData(ctx context.Context, container *containerDesc, removeData []RemoveDataSpec) error {
	for _, spec := range removeData {
		switch spec.Type {
		case RemoveExactPath:
			for _, path := range spec.Paths {
				destPath, err := resolveContainerRootPathNoFollow(container.RootMount, path)
				if err != nil {
					return err
				}
				if err := removeExactPath(ctx, destPath); err != nil {
					return fmt.Errorf("unable to remove %q: %w", path, err)
				}
			}
		case RemoveExactPathWithEmptyParentDirs:
			keepParentDirs := []string{container.RootMount}
			for _, keepPath := range spec.KeepParentDirs {
				resolvedKeepPath, err := resolveContainerRootPath(container.RootMount, keepPath)
				if err != nil {
					return err
				}
				keepParentDirs = append(keepParentDirs, resolvedKeepPath)
			}

			for _, path := range spec.Paths {
				destPath, err := resolveContainerRootPathNoFollow(container.RootMount, path)
				if err != nil {
					return err
				}
				if err := removeExactPathWithEmptyParentDirs(ctx, destPath, keepParentDirs); err != nil {
					return fmt.Errorf("unable to remove %q: %w", path, err)
				}
			}
		case RemoveInsidePath:
			for _, path := range spec.Paths {
				destPath, err := resolveContainerRootPath(container.RootMount, path)
				if err != nil {
					return err
				}
				if err := removeInsidePath(ctx, destPath); err != nil {
					return fmt.Errorf("unable to remove %q: %w", path, err)
				}
			}
		default:
			return fmt.Errorf("unknown remove operation type %q", spec.Type)
		}
	}

	return nil
}

func (backend *BuildahBackend) applyDependenciesImports(ctx context.Context, container *containerDesc, depImports []DependencyImportSpec, opts CommonOpts) error {
	var depImages []string
	for _, imp := range depImports {
		if util.IsStringsContainValue(depImages, imp.ImageName) {
			continue
		}

		depImages = append(depImages, imp.ImageName)
	}

	logboek.Context(ctx).Debug().LogF("Creating containers for depContainers images %v\n", depImages)
	createdDepContainers, err := backend.createContainers(ctx, depImages, opts)
	if err != nil {
		return fmt.Errorf("unable to create depContainers containers: %w", err)
	}
	defer func() {
		if err := backend.removeContainers(ctx, createdDepContainers, opts); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporal depContainers containers: %s\n", err)
		}
	}()

	// NOTE: maybe it is more optimal not to mount all dependencies at once, but mount one-by-one
	if Debug() {
		logboek.Context(ctx).Debug().LogF("Mounting depContainers containers %v\n", createdDepContainers)
	}
	if err := backend.mountContainers(ctx, createdDepContainers, opts); err != nil {
		return fmt.Errorf("unable to mount containers: %w", err)
	}
	defer func() {
		if Debug() {
			logboek.Context(ctx).Debug().LogF("Unmounting depContainers containers %v\n", createdDepContainers)
		}
		if err := backend.unmountContainers(ctx, createdDepContainers, opts); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to unmount containers: %s\n", err)
		}
	}()

	for _, dep := range createdDepContainers {
		for _, imp := range depImports {
			if imp.ImageName != dep.ImageName {
				continue
			}

			absFrom, err := resolveContainerRootPathNoFollow(dep.RootMount, imp.FromPath)
			if err != nil {
				return err
			}
			absTo, err := dependencyImportDestination(container.RootMount, absFrom, imp.ToPath)
			if err != nil {
				return fmt.Errorf("resolve destination path for dependency import from %q to %q: %w", imp.FromPath, imp.ToPath, err)
			}

			var uid, gid *uint32
			if uid, gid, err = getUIDAndGID(imp.Owner, imp.Group, container.RootMount); err != nil {
				return fmt.Errorf("error getting UID/GID: %w", err)
			}

			copyOpts := dependencyImportCopyOptions(absFrom, imp.IncludePaths, imp.ExcludePaths, uid, gid)
			// An image symlink to a directory on the way of an imported path is kept and resolved inside
			// the container root, and nothing is written outside of it.
			copyOpts.DestRoot = container.RootMount

			copyRec, err := copyrec.New(absFrom, absTo, copyOpts)
			if err != nil {
				return fmt.Errorf("error creating recursive copy command: %w", err)
			}

			if err := copyRec.Run(ctx); err != nil {
				return fmt.Errorf("error copying dependency import files from %q to %q: %w", absFrom, absTo, err)
			}
		}
	}

	return nil
}

func dependencyImportCopyOptions(absFrom string, includePaths, excludePaths []string, uid, gid *uint32) copyrec.Options {
	pathMatcher := path_matcher.NewPathMatcher(path_matcher.PathMatcherOptions{
		IncludeGlobs: includePaths,
		ExcludeGlobs: excludePaths,
	})

	return copyrec.Options{
		MatchDir: func(path string) (copyrec.DirAction, error) {
			relPath := util.GetRelativeToBaseFilepath(absFrom, path)

			// A matched directory with paths inside it that are still excluded or included one by one
			// is created and walked through: copying it whole would ignore them, and walking through
			// alone would drop it when nothing inside it is copied.
			matched, goThrough := pathMatcher.IsPathMatched(relPath), pathMatcher.ShouldGoThrough(relPath)
			switch {
			case matched && goThrough:
				return copyrec.DirMatchFallThrough, nil
			case goThrough:
				return copyrec.DirFallThrough, nil
			case matched:
				return copyrec.DirMatch, nil
			default:
				return copyrec.DirSkip, nil
			}
		},
		MatchFile: func(path string) (bool, error) {
			return pathMatcher.IsPathMatched(util.GetRelativeToBaseFilepath(absFrom, path)), nil
		},
		UID:         uid,
		GID:         gid,
		Parallelism: dependencyImportParallelism(),
	}
}

func dependencyImportParallelism() int {
	if p, ok := os.LookupEnv("WERF_BUILDAH_IMPORT_PARALLELISM"); ok {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return n
		}
	}
	n := runtime.NumCPU()
	if n > 8 {
		n = 8
	}
	if n < 1 {
		n = 1
	}
	return n
}

// dependencyImportDestination returns the host path an import of absFrom is copied to. A directory is
// copied into what to: points to. A file or symlink is copied into to: when it is a directory, and
// otherwise replaces to: itself: an image symlink there is replaced, not followed, as with a git file
// mapping.
func dependencyImportDestination(rootMount, absFrom, toPath string) (string, error) {
	absTo, err := resolveContainerRootPath(rootMount, toPath)
	if err != nil {
		return "", err
	}

	fileInfo, err := os.Lstat(absFrom)
	if err != nil {
		return "", fmt.Errorf("lstat source path %q: %w", absFrom, err)
	}

	if fileInfo.IsDir() {
		return absTo, nil
	}

	if !fileInfo.Mode().IsRegular() && fileInfo.Mode()&os.ModeSymlink == 0 {
		return absTo, nil
	}

	destInfo, err := os.Stat(absTo)
	switch {
	case err == nil && destInfo.IsDir():
		return filepath.Join(absTo, filepath.Base(absFrom)), nil
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("stat destination path %q: %w", absTo, err)
	default:
		return resolveContainerRootPathNoFollow(rootMount, toPath)
	}
}

// ensureImageLocally makes ref resolvable by buildah operations that only look up
// the local containers storage (e.g. RUN --mount from=image resolution).
func (backend *BuildahBackend) ensureImageLocally(ctx context.Context, ref string, opts CommonOpts) error {
	checkLocal := func() (bool, error) {
		inspect, err := backend.buildah.Inspect(ctx, ref)
		if err != nil {
			return false, fmt.Errorf("unable to inspect image %q: %w", ref, err)
		}
		if inspect == nil {
			return false, nil
		}
		if opts.TargetPlatform != "" && !platformMatches(inspect, opts.TargetPlatform) {
			return false, fmt.Errorf("local image %q has platform %s/%s, but target platform is %q; pull the correct image first", ref, inspect.OCIv1.OS, inspect.OCIv1.Architecture, opts.TargetPlatform)
		}
		return true, nil
	}

	if found, err := checkLocal(); err != nil || found {
		return err
	}

	logboek.Context(ctx).Debug().LogF("Image %q not found locally, pulling\n", ref)

	mu := backend.getPullMutex(ref)
	mu.Lock()
	defer mu.Unlock()

	// A concurrent caller holding the lock may have pulled the image already.
	if found, err := checkLocal(); err != nil || found {
		return err
	}

	imageID, err := backend.buildah.Pull(ctx, ref, buildah.PullOpts(backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform)))
	if err != nil {
		return fmt.Errorf("unable to pull image %q: %w", ref, err)
	}
	if opts.TargetPlatform != "" && imageID != "" {
		backend.storePulledImageID(ref, opts.TargetPlatform, imageID)
	}

	return nil
}

func (backend *BuildahBackend) ensureRunMountImages(ctx context.Context, instrs []InstructionInterface, opts CommonOpts) error {
	for _, instr := range instrs {
		mounter, ok := instr.(MountsInterface)
		if !ok {
			continue
		}

		for _, mount := range mounter.GetMounts() {
			if mount.From == "" {
				continue
			}

			if err := backend.ensureImageLocally(ctx, mount.From, opts); err != nil {
				return fmt.Errorf("unable to ensure local image for run mount %q: %w", mount.From, err)
			}
		}
	}

	return nil
}

func (backend *BuildahBackend) BuildDockerfileStage(ctx context.Context, baseImage string, opts BuildDockerfileStageOptions, instructions ...InstructionInterface) (string, error) {
	if err := backend.ensureRunMountImages(ctx, instructions, opts.CommonOpts); err != nil {
		return "", err
	}

	container, err := backend.createContainer(ctx, baseImage, opts.LocalBaseImageID, opts.CommonOpts)
	if err != nil {
		return "", err
	}

	defer func() {
		if err := backend.removeContainers(ctx, []*containerDesc{container}, opts.CommonOpts); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporary build container: %s\n", err)
		}
	}()
	// TODO: cleanup orphan build containers in werf-host-cleanup procedure

	if Debug() {
		logboek.Context(ctx).Debug().LogF("Mounting build container %s\n", container.Name)
	}
	if err := backend.mountContainers(ctx, []*containerDesc{container}, opts.CommonOpts); err != nil {
		return "", fmt.Errorf("unable to mount build container %s: %w", container.Name, err)
	}
	defer func() {
		if Debug() {
			logboek.Context(ctx).Debug().LogF("Unmounting build container %s\n", container.Name)
		}
		if err := backend.unmountContainers(ctx, []*containerDesc{container}, opts.CommonOpts); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to unmount containers: %s\n", err)
		}
	}()

	logboek.Context(ctx).Debug().LogF("Executing commands for build container %s: %#v\n", container.Name, instructions)

	for _, instruction := range instructions {
		if err := instruction.Apply(ctx, container.Name, backend.buildah, backend.getBuildahCommonOpts(ctx, false, nil, opts.TargetPlatform), opts.BuildContextArchive); err != nil {
			return "", fmt.Errorf("unable to apply instruction %s: %w", instruction.Name(), err)
		}
	}

	logboek.Context(ctx).Debug().LogF("Committing build container %s\n", container.Name)
	imageID, err := backend.buildah.Commit(ctx, container.Name, buildah.CommitOpts{
		CommonOpts: backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform),
	})
	if err != nil {
		return "", fmt.Errorf("error committing container %s: %w", container.Name, err)
	}

	return imageID, nil
}

func (backend *BuildahBackend) BuildStapelStage(ctx context.Context, baseImage string, opts BuildStapelStageOptions) (string, error) {
	commonOpts := CommonOpts{TargetPlatform: opts.TargetPlatform}

	container, err := backend.createContainer(ctx, baseImage, opts.LocalBaseImageID, commonOpts)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := backend.removeContainers(ctx, []*containerDesc{container}, commonOpts); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporal build container: %s\n", err)
		}
	}()
	// TODO(stapel-to-buildah): cleanup orphan build containers in werf-host-cleanup procedure

	if len(opts.DependencyImportSpecs)+len(opts.DataArchiveSpecs)+len(opts.RemoveDataSpecs) > 0 {
		if Debug() {
			logboek.Context(ctx).Debug().LogF("Mounting build container %s\n", container.Name)
		}
		if err := backend.mountContainers(ctx, []*containerDesc{container}, commonOpts); err != nil {
			return "", fmt.Errorf("unable to mount build container %s: %w", container.Name, err)
		}
		defer func() {
			if Debug() {
				logboek.Context(ctx).Debug().LogF("Unmounting build container %s\n", container.Name)
			}
			if err := backend.unmountContainers(ctx, []*containerDesc{container}, commonOpts); err != nil {
				logboek.Context(ctx).Error().LogF("ERROR: unable to unmount containers: %s\n", err)
			}
		}()
	}

	if len(opts.DependencyImportSpecs) > 0 {
		if err := backend.applyDependenciesImports(ctx, container, opts.DependencyImportSpecs, commonOpts); err != nil {
			return "", err
		}
	}
	if len(opts.DataArchiveSpecs) > 0 {
		if err := backend.applyDataArchives(ctx, container, opts.DataArchiveSpecs); err != nil {
			return "", err
		}
	}
	if len(opts.RemoveDataSpecs) > 0 {
		if err := backend.applyRemoveData(ctx, container, opts.RemoveDataSpecs); err != nil {
			return "", err
		}
	}
	if len(opts.Commands) > 0 {
		if err := backend.applyCommands(ctx, container, opts, commonOpts); err != nil {
			return "", err
		}
	}

	healthcheck, err := newHealthConfigFromString(opts.Healthcheck)
	if err != nil {
		return "", fmt.Errorf("unable to parse healthcheck %q: %w", opts.Healthcheck, err)
	}

	logboek.Context(ctx).Debug().LogF("Setting config for build container %q\n", container.Name)
	if err := backend.buildah.Config(ctx, container.Name, buildah.ConfigOpts{
		CommonOpts:  backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform),
		Labels:      opts.Labels,
		Volumes:     opts.Volumes,
		Expose:      opts.Expose,
		Envs:        opts.Envs,
		Cmd:         opts.Cmd,
		Entrypoint:  opts.Entrypoint,
		User:        opts.User,
		Workdir:     opts.Workdir,
		Healthcheck: healthcheck,
	}); err != nil {
		return "", fmt.Errorf("unable to set container %q config: %w", container.Name, err)
	}

	// TODO(stapel-to-buildah): Save container name as builtID. There is no need to commit an image here,
	//                            because buildah allows to commit and push directly container, which would happen later.
	logboek.Context(ctx).Debug().LogF("committing container %q\n", container.Name)
	imgID, err := backend.buildah.Commit(ctx, container.Name, buildah.CommitOpts{CommonOpts: backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform)})
	if err != nil {
		return "", fmt.Errorf("unable to commit container %q: %w", container.Name, err)
	}

	return imgID, nil
}

// GetImageInfo returns nil, nil if image not found.
func (backend *BuildahBackend) GetImageInfo(ctx context.Context, ref string, opts GetImageInfoOpts) (*image.Info, error) {
	inspectRef := ref
	inspectedByCachedID := false
	if opts.TargetPlatform != "" {
		if id, ok := backend.getPulledImageID(ref, opts.TargetPlatform); ok {
			inspectRef = id
			inspectedByCachedID = true
		}
	}

	inspect, err := backend.buildah.Inspect(ctx, inspectRef)
	if err != nil {
		if inspectRef != ref {
			logboek.Context(ctx).Debug().LogF("Cached imageID %q not found, falling back to %q\n", inspectRef, ref)
			inspect, err = backend.buildah.Inspect(ctx, ref)
			if err != nil {
				return nil, fmt.Errorf("inspect image %q: %w", ref, err)
			}
			inspectedByCachedID = false
		} else {
			return nil, fmt.Errorf("inspect image %q: %w", ref, err)
		}
	}
	if inspect == nil {
		return nil, nil
	}

	if opts.TargetPlatform != "" && !inspectedByCachedID {
		if !platformMatches(inspect, opts.TargetPlatform) {
			logboek.Context(ctx).Debug().LogF("Local image %q platform %s/%s does not match target %q, treating as not found\n", ref, inspect.OCIv1.OS, inspect.OCIv1.Architecture, opts.TargetPlatform)
			return nil, nil
		}
	}

	var repository, tag, repoDigest string
	if !strings.HasPrefix(ref, "sha256:") {
		repository, tag = image.ParseRepositoryAndTag(ref)
		filter := util.NewPair("reference", ref)
		if inspect.FromImageID != "" {
			filter = util.NewPair("id", strings.TrimPrefix(inspect.FromImageID, "sha256:"))
		}
		list, err := backend.buildah.Images(ctx, buildah.ImagesOptions{
			Filters: []util.Pair[string, string]{filter},
		})
		if err != nil {
			return nil, fmt.Errorf("error getting buildah info for image %q: %w", ref, err)
		}
		if len(list) > 0 {
			repoDigest = image.ExtractRepoDigest(list[0].RepoDigests, repository)
		}
		isImageID := inspect.FromImageID != "" && strings.HasPrefix(strings.TrimPrefix(inspect.FromImageID, "sha256:"), ref)
		if inspectedByCachedID && repoDigest == "" && inspect.FromImageDigest != "" && !isImageID {
			if named, err := reference.ParseNormalizedNamed(ref); err == nil {
				repoDigest = image.NormalizeRepository(named.Name()) + "@" + inspect.FromImageDigest
			}
		}
	}

	imageID := ""
	if inspect.FromImageID != "" {
		// FromImageID is the authoritative local image ID from the container storage,
		// an unprefixed hex digest; inspect.Docker.ID is empty for OCI images.
		imageID = digest.NewDigestFromEncoded(digest.SHA256, strings.TrimPrefix(inspect.FromImageID, "sha256:")).String()
	}

	return &image.Info{
		Name:              ref,
		Repository:        repository,
		RepoDigest:        repoDigest,
		Tag:               tag,
		Labels:            inspect.Docker.Config.Labels,
		CreatedAtUnixNano: inspect.Docker.Created.UnixNano(),
		OnBuild:           inspect.Docker.Config.OnBuild,
		Env:               inspect.Docker.Config.Env,
		ID:                imageID,
		Size:              inspect.Docker.Size,
		Volumes:           inspect.Docker.Config.Volumes,
	}, nil
}

func (backend *BuildahBackend) Rmi(ctx context.Context, ref string, opts RmiOpts) error {
	var logWriter io.Writer
	if logboek.Context(ctx).Info().IsAccepted() {
		logWriter = logboek.Context(ctx).OutStream()
	}

	if err := backend.buildah.Rmi(ctx, ref, buildah.RmiOpts{
		Force:      true,
		CommonOpts: backend.getBuildahCommonOpts(ctx, false, logWriter, opts.TargetPlatform),
	}); err != nil {
		return err
	}

	if opts.TargetPlatform != "" {
		backend.pulledImageIDs.Delete(pulledImageKey{ref, opts.TargetPlatform})
	}

	return nil
}

func (backend *BuildahBackend) Pull(ctx context.Context, ref string, opts PullOpts) error {
	// libimage pulls into shared containers storage and then looks the image up by
	// name right after copying it (libimage/pull.go). Concurrent pulls of the same
	// ref race on that storage name and intermittently fail with "image not known".
	// Serialize pulls per ref so that different base images still pull in parallel.
	// The lock key is intentionally ref only (not ref+platform): the race is on the
	// storage name, which is derived from ref, so pulls of the same ref for different
	// platforms must still be serialized.
	mu := backend.getPullMutex(ref)
	mu.Lock()
	defer mu.Unlock()

	var logWriter io.Writer
	if logboek.Context(ctx).Info().IsAccepted() {
		logWriter = logboek.Context(ctx).OutStream()
	}

	imageID, err := backend.buildah.Pull(
		ctx, ref,
		buildah.PullOpts(backend.getBuildahCommonOpts(ctx, false, logWriter, opts.TargetPlatform)),
	)
	if err != nil {
		return err
	}

	if opts.TargetPlatform != "" && imageID != "" {
		backend.storePulledImageID(ref, opts.TargetPlatform, imageID)
	}

	return nil
}

func (backend *BuildahBackend) Tag(ctx context.Context, ref, newRef string, opts TagOpts) error {
	var logWriter io.Writer
	if logboek.Context(ctx).Info().IsAccepted() {
		logWriter = logboek.Context(ctx).OutStream()
	}

	return backend.buildah.Tag(
		ctx, ref, newRef,
		buildah.TagOpts(backend.getBuildahCommonOpts(ctx, false, logWriter, opts.TargetPlatform)),
	)
}

func (backend *BuildahBackend) Push(ctx context.Context, ref string, opts PushOpts) error {
	var logWriter io.Writer
	if logboek.Context(ctx).Info().IsAccepted() {
		logWriter = logboek.Context(ctx).OutStream()
	} else {
		logWriter = io.Discard
	}

	return backend.buildah.Push(ctx, ref, buildah.PushOpts{
		CommonOpts:       backend.getBuildahCommonOpts(ctx, false, logWriter, opts.TargetPlatform),
		LayerCompression: opts.LayerCompression,
	})
}

func (backend *BuildahBackend) TagImageByName(ctx context.Context, img LegacyImageInterface) error {
	if img.BuiltID() != "" {
		if err := backend.Tag(ctx, img.BuiltID(), img.Name(), TagOpts{}); err != nil {
			return fmt.Errorf("unable to tag %q as %s: %w", img.BuiltID(), img.Name(), err)
		}
	} else {
		if err := backend.RefreshImageObject(ctx, img); err != nil {
			return err
		}
	}
	return nil
}

func (backend *BuildahBackend) BuildDockerfile(ctx context.Context, dockerfileContent []byte, opts BuildDockerfileOpts) (string, error) {
	buildArgs := make(map[string]string)
	for _, argStr := range opts.BuildArgs {
		argParts := strings.SplitN(argStr, "=", 2)
		if len(argParts) < 2 {
			return "", fmt.Errorf("invalid build argument %q given, expected string in the key=value format", argStr)
		}
		buildArgs[argParts[0]] = argParts[1]
	}

	buildContextTmpDir, err := opts.BuildContextArchive.ExtractOrGetExtractedDir(ctx)
	if err != nil {
		return "", fmt.Errorf("unable to extract build context: %w", err)
	}

	dockerfileDir, err := tmp_manager.TempDir("dockerfile-*")
	if err != nil {
		return "", fmt.Errorf("error creating temporary dockerfile dir: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dockerfileDir); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporary dockerfile dir %s: %s\n", dockerfileDir, err)
		}
	}()

	dockerfilePath := filepath.Join(dockerfileDir, "Dockerfile")
	if err := os.WriteFile(dockerfilePath, dockerfileContent, 0o600); err != nil {
		return "", fmt.Errorf("error writing temporary dockerfile %s: %w", dockerfilePath, err)
	}

	// buildah reads the ignore file next to the dockerfile and only falls back to the ignore
	// files of the context when there is none. The build context has already been filtered by
	// werf, so a fallback would apply the patterns a second time and undo contextAddFiles and
	// the ignore file selection made by werf.
	ignorePath := dockerfilePath + ".dockerignore"
	if err := os.WriteFile(ignorePath, []byte("# the build context is already filtered by werf\n"), 0o600); err != nil {
		return "", fmt.Errorf("error writing temporary dockerignore %s: %w", ignorePath, err)
	}

	return backend.buildah.BuildFromDockerfile(ctx, dockerfilePath, buildah.BuildFromDockerfileOpts{
		CommonOpts:  backend.getBuildahCommonOpts(ctx, false, nil, opts.TargetPlatform),
		ContextDir:  buildContextTmpDir,
		BuildArgs:   buildArgs,
		Target:      opts.Target,
		Labels:      opts.Labels,
		Secrets:     opts.Secrets,
		SSH:         opts.SSH,
		NetworkType: opts.Network,
	})
}

func (backend *BuildahBackend) RefreshImageObject(ctx context.Context, img LegacyImageInterface) error {
	if info, err := backend.GetImageInfo(ctx, img.Name(), GetImageInfoOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
		return err
	} else {
		img.SetInfo(info)
	}
	return nil
}

func (backend *BuildahBackend) PullImageFromRegistry(ctx context.Context, img LegacyImageInterface) error {
	if err := backend.Pull(ctx, img.Name(), PullOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
		return fmt.Errorf("unable to pull image %s: %w", img.Name(), err)
	}

	if info, err := backend.GetImageInfo(ctx, img.Name(), GetImageInfoOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
		return fmt.Errorf("unable to get inspect of image %s: %w", img.Name(), err)
	} else {
		img.SetInfo(info)
	}

	return nil
}

func (backend *BuildahBackend) RenameImage(ctx context.Context, img LegacyImageInterface, newImageName string, removeOldName bool) error {
	if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Tagging image %s by name %s", img.Name(), newImageName)).DoError(func() error {
		if err := backend.Tag(ctx, img.Name(), newImageName, TagOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
			return fmt.Errorf("unable to tag image %s by name %s: %w", img.Name(), newImageName, err)
		}
		return nil
	}); err != nil {
		return err
	}

	if removeOldName {
		if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Removing old image tag %s", img.Name())).DoError(func() error {
			if err := backend.Rmi(ctx, img.Name(), RmiOpts{
				CommonOpts: CommonOpts{TargetPlatform: img.GetTargetPlatform()},
			}); err != nil {
				return fmt.Errorf("unable to remove image %q: %w", img.Name(), err)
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

func (backend *BuildahBackend) RemoveImage(ctx context.Context, img LegacyImageInterface) error {
	if err := logboek.Context(ctx).Info().LogProcess(fmt.Sprintf("Removing image tag %s", img.Name())).DoError(func() error {
		if err := backend.Rmi(ctx, img.Name(), RmiOpts{
			CommonOpts: CommonOpts{TargetPlatform: img.GetTargetPlatform()},
		}); err != nil {
			return fmt.Errorf("unable to remove image %q: %w", img.Name(), err)
		}
		return nil
	}); err != nil {
		return err
	}

	return nil
}

func (backend *BuildahBackend) String() string {
	return "buildah-backend"
}

func (backend *BuildahBackend) RemoveHostDirs(ctx context.Context, mountDir string, dirs []string) error {
	serviceImage, rmPath := getHostCleanupService(ctx)
	var container *containerDesc
	if c, err := backend.createContainers(ctx, []string{serviceImage}, CommonOpts{}); err != nil {
		return fmt.Errorf("unable to create container based on %q: %w", serviceImage, err)
	} else {
		container = c[0]
	}
	defer func() {
		if err := backend.removeContainers(ctx, []*containerDesc{container}, CommonOpts{}); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporal container %q: %s\n", container.Name, err)
		}
	}()
	var containerDirs []string
	for _, dir := range dirs {
		containerDirs = append(containerDirs, util.ToLinuxContainerPath(dir))
	}

	return backend.buildah.RunCommand(ctx, container.Name, append([]string{rmPath, "-rf", "--"}, containerDirs...), buildah.RunCommandOpts{
		User:       "0:0",
		WorkingDir: "/",
		GlobalMounts: []*specs.Mount{
			{
				Type:        "bind",
				Source:      mountDir,
				Destination: util.ToLinuxContainerPath(mountDir),
			},
		},
	})
}

func parseVolume(volume string) (string, string, string, error) {
	volumeParts := strings.Split(volume, ":")

	switch len(volumeParts) {
	case 2:
		return volumeParts[0], volumeParts[1], "", nil
	case 3:
		return volumeParts[0], volumeParts[1], volumeParts[2], nil
	default:
		return "", "", "", fmt.Errorf("expected SOURCE:DESTINATION[:OPTIONS] format")
	}
}

func makeBuildahMounts(volumes []string) ([]*specs.Mount, error) {
	var mounts []*specs.Mount

	for _, volume := range volumes {
		from, to, mode, err := parseVolume(volume)
		if err != nil {
			return nil, fmt.Errorf("invalid volume %q: %w", volume, err)
		}

		mounts = append(mounts, &specs.Mount{
			Type:        "bind",
			Source:      from,
			Destination: to,
			Options:     []string{mode},
		})
	}

	return mounts, nil
}

func makeBuildahEnvs(envs map[string]string) []string {
	env := make([]string, 0, len(envs))
	for k, v := range envs {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	return env
}

func getUIDAndGID(userNameOrUID, groupNameOrGID, fsRoot string) (*uint32, *uint32, error) {
	uid, err := getUID(userNameOrUID, fsRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("error getting UID: %w", err)
	}

	gid, err := getGID(groupNameOrGID, fsRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("error getting GID: %w", err)
	}

	// chown(2) takes (uid_t)-1 as "leave unchanged", so this ID would silently set nothing.
	if uid != nil && *uid == math.MaxUint32 {
		return nil, nil, fmt.Errorf("invalid UID %d", *uid)
	}
	if gid != nil && *gid == math.MaxUint32 {
		return nil, nil, fmt.Errorf("invalid GID %d", *gid)
	}

	return uid, gid, nil
}

// Returns nil pointer if username/UID is empty string.
func getUID(userNameOrUID, fsRoot string) (*uint32, error) {
	var uid *uint32
	if userNameOrUID != "" {
		if parsed, err := strconv.ParseUint(userNameOrUID, 10, 32); errors.Is(err, strconv.ErrSyntax) {
			etcPasswdPath, err := resolveContainerRootPath(fsRoot, "etc/passwd")
			if err != nil {
				return nil, err
			}
			result, err := getUIDFromUserName(userNameOrUID, etcPasswdPath)
			if err != nil {
				return nil, fmt.Errorf("error getting UID from user name: %w", err)
			}
			uid = &result
		} else if err != nil {
			return nil, fmt.Errorf("error parsing user ID: %w", err)
		} else {
			result := uint32(parsed)
			uid = &result
		}
	}
	return uid, nil
}

// Returns nil pointer if groupname/GID is empty string.
func getGID(groupNameOrGID, fsRoot string) (*uint32, error) {
	var gid *uint32
	if groupNameOrGID != "" {
		if parsed, err := strconv.ParseUint(groupNameOrGID, 10, 32); errors.Is(err, strconv.ErrSyntax) {
			etcGroupPath, err := resolveContainerRootPath(fsRoot, "etc/group")
			if err != nil {
				return nil, err
			}
			result, err := getGIDFromGroupName(groupNameOrGID, etcGroupPath)
			if err != nil {
				return nil, fmt.Errorf("error getting GID from group name: %w", err)
			}
			gid = &result
		} else if err != nil {
			return nil, fmt.Errorf("error parsing group ID: %w", err)
		} else {
			result := uint32(parsed)
			gid = &result
		}
	}
	return gid, nil
}

func getUIDFromUserName(user, etcPasswdPath string) (uint32, error) {
	passwd, err := os.Open(etcPasswdPath)
	if err != nil {
		return 0, fmt.Errorf("error opening passwd file: %w", err)
	}
	defer passwd.Close()

	scanner := bufio.NewScanner(passwd)
	for scanner.Scan() {
		userParams := strings.Split(scanner.Text(), ":")
		if len(userParams) < 3 {
			continue
		}

		if userParams[0] == user {
			uid, err := strconv.ParseUint(userParams[2], 10, 32)
			if err != nil {
				return 0, fmt.Errorf("unexpected UID in passwd file, can't parse to uint: %w", err)
			}
			return uint32(uid), nil
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("error scanning passwd file: %w", err)
	}

	return 0, fmt.Errorf("could not find UID for user %q in passwd file %q", user, etcPasswdPath)
}

func getGIDFromGroupName(group, etcGroupPath string) (uint32, error) {
	etcGroup, err := os.Open(etcGroupPath)
	if err != nil {
		return 0, fmt.Errorf("error opening group file: %w", err)
	}
	defer etcGroup.Close()

	scanner := bufio.NewScanner(etcGroup)
	for scanner.Scan() {
		groupParams := strings.Split(scanner.Text(), ":")
		if len(groupParams) < 3 {
			continue
		}

		if groupParams[0] == group {
			gid, err := strconv.ParseUint(groupParams[2], 10, 32)
			if err != nil {
				return 0, fmt.Errorf("unexpected GID in group file, can't parse to uint: %w", err)
			}
			return uint32(gid), nil
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("error scanning group file: %w", err)
	}

	return 0, fmt.Errorf("could not find GID for group %q in passwd file %q", group, etcGroupPath)
}

// Can return nil pointer to BuildahHealthConfig
func newHealthConfigFromString(healthcheck string) (*thirdparty.BuildahHealthConfig, error) {
	if healthcheck == "" {
		return nil, nil
	}

	dockerfile, err := parser.Parse(bytes.NewBufferString(fmt.Sprintf("HEALTHCHECK %s", healthcheck)))
	if err != nil {
		return nil, fmt.Errorf("unable to parse healthcheck instruction: %w", err)
	}

	var healthCheckNode *parser.Node
	for _, n := range dockerfile.AST.Children {
		if strings.ToLower(n.Value) == "healthcheck" {
			healthCheckNode = n
		}
	}
	if healthCheckNode == nil {
		return nil, fmt.Errorf("no valid healthcheck instruction found, got %q", healthcheck)
	}

	cmd, err := instructions.ParseCommand(healthCheckNode)
	if err != nil {
		return nil, fmt.Errorf("cannot parse healthcheck instruction: %w", err)
	}

	healthcheckcmd := cmd.(*instructions.HealthCheckCommand)
	healthconfig := &thirdparty.BuildahHealthConfig{
		Test:        healthcheckcmd.Health.Test,
		Interval:    healthcheckcmd.Health.Interval,
		Timeout:     healthcheckcmd.Health.Timeout,
		StartPeriod: healthcheckcmd.Health.StartPeriod,
		Retries:     healthcheckcmd.Health.Retries,
	}

	return healthconfig, nil
}

func (backend *BuildahBackend) Images(ctx context.Context, opts ImagesOptions) (image.ImagesList, error) {
	imagesOpts := buildah.ImagesOptions{Filters: opts.Filters}
	return backend.buildah.Images(ctx, imagesOpts)
}

func (backend *BuildahBackend) Containers(ctx context.Context, opts ContainersOptions) (image.ContainerList, error) {
	containersOpts := buildah.ContainersOptions{Filters: opts.Filters}
	return backend.buildah.Containers(ctx, containersOpts)
}

func (backend *BuildahBackend) Rm(ctx context.Context, name string, opts RmOpts) error {
	return backend.buildah.Rm(ctx, name, buildah.RmOpts{})
}

// MutateAndPushImageNative applies newConfig to src via a native buildah build+commit
// (create container from src, mutate its config, commit to dest), without the
// save-to-tar/load-from-tar roundtrip used by MutateAndPushImage. It implements the
// NativeConfigMutator interface used by storage.LocalStagesStorage.
func (backend *BuildahBackend) MutateAndPushImageNative(ctx context.Context, src, dest string, newConfig image.SpecConfig, targetPlatform string) error {
	containerID := uuid.New().String()

	if _, err := backend.buildah.FromCommand(ctx, containerID, src, buildah.FromCommandOpts(backend.getBuildahCommonOpts(ctx, true, nil, targetPlatform))); err != nil {
		return fmt.Errorf("unable to create container from image %q: %w", src, err)
	}
	defer func() {
		if err := backend.buildah.Rm(ctx, containerID, buildah.RmOpts{}); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporary mutation container %q: %s\n", containerID, err)
		}
	}()

	if err := backend.buildah.MutateConfig(ctx, containerID, newConfig, backend.getBuildahCommonOpts(ctx, true, nil, targetPlatform)); err != nil {
		return fmt.Errorf("unable to mutate config for container %q: %w", containerID, err)
	}

	var created *time.Time
	if newConfig.Created != "" {
		parsed, err := time.Parse(time.RFC3339, newConfig.Created)
		if err != nil {
			return fmt.Errorf("unable to parse created timestamp %q: %w", newConfig.Created, err)
		}
		created = &parsed
	}

	if _, err := backend.buildah.CommitMutation(ctx, containerID, buildah.CommitOpts{
		CommonOpts:   backend.getBuildahCommonOpts(ctx, true, nil, targetPlatform),
		Image:        dest,
		ClearHistory: newConfig.ClearHistory,
		Created:      created,
	}); err != nil {
		return fmt.Errorf("unable to commit mutated container %q as %q: %w", containerID, dest, err)
	}

	return nil
}

func (backend *BuildahBackend) PostManifest(ctx context.Context, ref string, opts PostManifestOpts) error {
	containerID := uuid.New().String()
	_, err := backend.buildah.FromCommand(ctx, containerID, "", buildah.FromCommandOpts(backend.getBuildahCommonOpts(ctx, true, nil, opts.TargetPlatform)))
	if err != nil {
		return fmt.Errorf("unable to create container using scratch base image: %w", err)
	}
	defer func() {
		if err := backend.buildah.Rm(ctx, containerID, buildah.RmOpts{}); err != nil {
			logboek.Context(ctx).Error().LogF("ERROR: unable to remove temporary container %q: %s\n", containerID, err)
		}
	}()

	if err := backend.buildah.Config(ctx, containerID, buildah.ConfigOpts{Labels: opts.Labels}); err != nil {
		return fmt.Errorf("unable to configure container %q labels: %w", containerID, err)
	}

	if _, err := backend.buildah.Commit(ctx, containerID, buildah.CommitOpts{Image: ref}); err != nil {
		return fmt.Errorf("unable to commit container %q: %w", containerID, err)
	}
	return nil
}

func (backend *BuildahBackend) PruneImages(ctx context.Context, options prune.Options) (prune.Report, error) {
	report, err := backend.buildah.PruneImages(ctx, buildah.PruneImagesOptions{
		Filters: options.Filters,
	})
	if err != nil {
		return prune.Report{}, fmt.Errorf("unable to prune images: %w", err)
	}
	return prune.Report(report), nil
}

func (backend *BuildahBackend) PruneVolumes(_ context.Context, _ prune.Options) (prune.Report, error) {
	return prune.Report{}, ErrUnsupportedFeature
}

func (backend *BuildahBackend) SaveImageToStream(ctx context.Context, imageName string) (io.ReadCloser, error) {
	rc, err := backend.buildah.SaveImageToStream(ctx, imageName)
	if err != nil {
		return nil, fmt.Errorf("unable to save image %q to stream: %w", imageName, err)
	}
	return rc, nil
}

func (backend *BuildahBackend) LoadImageFromStream(ctx context.Context, input io.Reader) (string, error) {
	imageID, err := backend.buildah.LoadImageFromStream(ctx, input)
	if err != nil {
		return "", fmt.Errorf("unable to load image from stream: %w", err)
	}
	return imageID, nil
}

// lchownIfSet applies ownership to a path when uid or gid is explicitly requested.
// Tar archives produced by git don't include an entry for the root destination
// directory itself (e.g. /srv/app), only for its contents. Because os.MkdirAll
// creates that directory as root:root, we must chown it separately — otherwise
// git.add with owner/group applies ownership to files but not to the destination.
func lchownIfSet(path string, uid, gid *uint32) error {
	if uid == nil && gid == nil {
		return nil
	}

	numUID, numGID := -1, -1
	if uid != nil {
		numUID = int(*uid)
	}
	if gid != nil {
		numGID = int(*gid)
	}

	if err := os.Lchown(path, numUID, numGID); err != nil {
		return fmt.Errorf("chown %q: %w", path, err)
	}

	return nil
}

func lchownContainerPathIfSet(rootMount, containerPath string, uid, gid *uint32) error {
	if uid == nil && gid == nil {
		return nil
	}

	path, err := resolveContainerRootPathNoFollow(rootMount, containerPath)
	if err != nil {
		return err
	}
	return lchownIfSet(path, uid, gid)
}

// parentDirsWithin returns the ancestors of path located strictly inside root,
// outermost first. Incremental patch archives carry no tar.TypeDir entries, so
// directories created implicitly while extracting a file have to be chowned too.
func parentDirsWithin(root, path string) []string {
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}

	var dirs []string
	for dir := filepath.Dir(path); dir != root && strings.HasPrefix(dir, prefix); dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
	}
	slices.Reverse(dirs)
	return dirs
}

// extractTarWithChown extracts the archive into containerDstDir inside rootMount. Entry paths
// are resolved within the container root, so symlinks already present in the image cannot
// redirect writes to the host filesystem.
func extractTarWithChown(tarFileReader io.Reader, rootMount, containerDstDir string, uid, gid *uint32) error {
	dstDir, err := resolveContainerRootPath(rootMount, containerDstDir)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dstDir, os.ModePerm); err != nil {
		return fmt.Errorf("create dir %q: %w", dstDir, err)
	}

	if err := lchownIfSet(dstDir, uid, gid); err != nil {
		return err
	}

	chownedDirs := make(map[string]bool)

	tarReader := tar.NewReader(tarFileReader)
	for {
		hdr, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}

		containerEntryPath := filepath.Join(containerDstDir, hdr.Name)
		resolveEntryPath := resolveContainerRootPath
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			resolveEntryPath = resolveContainerRootPathNoFollow
		}
		entryPath, err := resolveEntryPath(rootMount, containerEntryPath)
		if err != nil {
			return err
		}
		fi := hdr.FileInfo()

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(entryPath, fi.Mode()); err != nil {
				return fmt.Errorf("create dir %q: %w", entryPath, err)
			}
		case tar.TypeBlock, tar.TypeChar, tar.TypeReg, tar.TypeFifo:
			if err := os.MkdirAll(filepath.Dir(entryPath), os.ModePerm); err != nil {
				return fmt.Errorf("create dir %q: %w", filepath.Dir(entryPath), err)
			}
			f, err := os.OpenFile(entryPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, fi.Mode())
			if err != nil {
				return fmt.Errorf("create file %q: %w", entryPath, err)
			}
			if _, err := io.Copy(f, tarReader); err != nil {
				f.Close()
				return fmt.Errorf("write file %q: %w", entryPath, err)
			}
			f.Close()
		case tar.TypeLink:
			if err := os.MkdirAll(filepath.Dir(entryPath), os.ModePerm); err != nil {
				return fmt.Errorf("create dir %q: %w", filepath.Dir(entryPath), err)
			}
			linkTarget, err := resolveContainerRootPath(rootMount, filepath.Join(containerDstDir, hdr.Linkname))
			if err != nil {
				return err
			}
			if err := os.Link(linkTarget, entryPath); err != nil {
				return fmt.Errorf("create hard link %q: %w", entryPath, err)
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(entryPath), os.ModePerm); err != nil {
				return fmt.Errorf("create dir %q: %w", filepath.Dir(entryPath), err)
			}
			if err := os.Symlink(hdr.Linkname, entryPath); err != nil {
				return fmt.Errorf("create symlink %q: %w", entryPath, err)
			}
		default:
			return fmt.Errorf("tar entry %q has unexpected type %d", hdr.Name, hdr.Typeflag)
		}

		// Ownership goes to the entry's own path components, not to what image symlinks point to.
		for _, dir := range parentDirsWithin(filepath.Clean(containerDstDir), containerEntryPath) {
			if chownedDirs[dir] {
				continue
			}
			chownedDirs[dir] = true

			if err := lchownContainerPathIfSet(rootMount, dir, uid, gid); err != nil {
				return err
			}
		}

		if err := lchownContainerPathIfSet(rootMount, containerEntryPath, uid, gid); err != nil {
			return err
		}
	}

	return nil
}

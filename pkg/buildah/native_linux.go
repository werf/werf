//go:build linux
// +build linux

package buildah

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"io/ioutil"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	"github.com/containerd/containerd/platforms"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	imgspecv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"go.podman.io/buildah"
	"go.podman.io/buildah/define"
	"go.podman.io/buildah/docker"
	"go.podman.io/buildah/imagebuildah"
	"go.podman.io/buildah/pkg/parse"
	"go.podman.io/buildah/pkg/sshagent"
	"go.podman.io/common/libimage"
	"go.podman.io/common/pkg/retry"
	imgimage "go.podman.io/image/v5/image"
	"go.podman.io/image/v5/manifest"
	imgstor "go.podman.io/image/v5/storage"
	storageTransport "go.podman.io/image/v5/storage"
	"go.podman.io/image/v5/transports/alltransports"
	"go.podman.io/image/v5/types"
	imgtypes "go.podman.io/image/v5/types"
	"go.podman.io/storage"
	graphdriver "go.podman.io/storage/drivers"
	"go.podman.io/storage/drivers/overlay"
	"go.podman.io/storage/pkg/archive"
	"go.podman.io/storage/pkg/homedir"
	"go.podman.io/storage/pkg/lockfile"
	"go.podman.io/storage/pkg/reexec"
	"go.podman.io/storage/pkg/system"
	"go.podman.io/storage/pkg/unshare"
	"golang.org/x/sys/unix"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/buildah/thirdparty"
	"github.com/werf/werf/v3/pkg/container_backend/filter"
	"github.com/werf/werf/v3/pkg/container_backend/info"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/opstats"
	"github.com/werf/werf/v3/pkg/ssh_agent"
	"github.com/werf/werf/v3/pkg/werf/global_warnings"
)

const (
	MaxPullPushRetries = 10
	PullPushRetryDelay = 5 * time.Second

	// The overlay driver keeps its choice of a mount program in this file and does not expose it otherwise.
	mountProgramFlagFileName = ".has-mount-program"
	// The overlay driver caches a failed native OverlayFS check in this file of the run root and never repeats it there.
	overlayCheckFailureFileName = "overlay-false"
	// The driver reads this file first: next to it a cached failure has no effect.
	overlayCheckSuccessFileName = "overlay-true"

	mountProgramFlagReadAttempts = 5
	mountProgramFlagRereadDelay  = 10 * time.Millisecond
)

type overlayStorageMode string

const (
	overlayStorageModeFuseOverlayfs overlayStorageMode = "fuse-overlayfs"
	overlayStorageModeNative        overlayStorageMode = "native"
	overlayStorageModeNoLayers      overlayStorageMode = "no-layers"
	overlayStorageModeUnknown       overlayStorageMode = "unknown"
)

var DefaultShell = []string{"/bin/sh", "-c"}

func NativeProcessStartupHook() bool {
	if reexec.Init() {
		return true
	}

	if debug() {
		logrus.SetLevel(logrus.TraceLevel)
	}
	unshare.MaybeReexecUsingUserNamespace(false)

	return false
}

type NativeBuildah struct {
	Isolation               thirdparty.Isolation
	TmpDir                  string
	InstanceTmpDir          string
	ConfigTmpDir            string
	SignaturePolicyPath     string
	ContainersConfigPath    string
	RegistriesConfigPath    string
	RegistriesConfigDirPath string
	Insecure                bool
	InsecureRegistries      []string

	pushCompression pushCompression

	Store storage.Store

	defaultCommonBuildOptions    define.CommonBuildOptions
	defaultSystemContext         imgtypes.SystemContext
	defaultPlatform              string
	defaultPlatformOverrideSpecs []struct{ OS, Arch, Variant string }
	runtimePlatform              string
}

func (b *NativeBuildah) Info(ctx context.Context) (info.Info, error) {
	return info.Info{
		StoreGraphRoot: b.Store.GraphRoot(),
	}, nil
}

func NewNativeBuildah(ctx context.Context, commonOpts CommonBuildahOpts, opts NativeModeOpts) (*NativeBuildah, error) {
	pushCompression, err := newPushCompression(commonOpts.LayerCompression)
	if err != nil {
		return nil, fmt.Errorf("unable to configure layer compression: %w", err)
	}

	b := &NativeBuildah{
		Isolation:          *commonOpts.Isolation,
		TmpDir:             commonOpts.TmpDir,
		Insecure:           commonOpts.Insecure,
		InsecureRegistries: commonOpts.InsecureRegistries,
		pushCompression:    pushCompression,
	}

	if err := os.MkdirAll(b.TmpDir, os.ModePerm); err != nil {
		return nil, fmt.Errorf("unable to create dir %q: %w", b.TmpDir, err)
	}

	b.InstanceTmpDir, err = ioutil.TempDir(b.TmpDir, "instance")
	if err != nil {
		return nil, fmt.Errorf("unable to create instance tmp dir: %w", err)
	}

	b.ConfigTmpDir = filepath.Join(b.InstanceTmpDir, "config")
	if err := os.MkdirAll(b.ConfigTmpDir, os.ModePerm); err != nil {
		return nil, fmt.Errorf("unable to create dir %q: %w", b.ConfigTmpDir, err)
	}

	b.SignaturePolicyPath = filepath.Join(b.ConfigTmpDir, "policy.json")
	if err := ioutil.WriteFile(b.SignaturePolicyPath, []byte(DefaultSignaturePolicy), os.ModePerm); err != nil {
		return nil, fmt.Errorf("unable to write file %q: %w", b.SignaturePolicyPath, err)
	}

	b.ContainersConfigPath = filepath.Join(b.ConfigTmpDir, "containers.conf")
	if err := ioutil.WriteFile(b.ContainersConfigPath, []byte(DefaultContainersConfig), os.ModePerm); err != nil {
		return nil, fmt.Errorf("unable to write file %q: %w", b.ContainersConfigPath, err)
	}

	if err := os.Setenv("CONTAINERS_CONF", b.ContainersConfigPath); err != nil {
		return nil, fmt.Errorf("unable to set env var CONTAINERS_CONF: %w", err)
	}

	registriesConfig, err := generateRegistriesConfig(commonOpts.RegistryMirrors, commonOpts.InsecureRegistries, commonOpts.StandaloneInsecureRegistries)
	if err != nil {
		return nil, fmt.Errorf("unable to generate registries config: %w", err)
	}

	b.RegistriesConfigPath = filepath.Join(b.ConfigTmpDir, "registries.conf")
	if err := ioutil.WriteFile(b.RegistriesConfigPath, []byte(registriesConfig), os.ModePerm); err != nil {
		return nil, fmt.Errorf("unable to write file %q: %w", b.RegistriesConfigPath, err)
	}

	b.RegistriesConfigDirPath = filepath.Join(b.ConfigTmpDir, "registries.conf.d")
	if err := os.MkdirAll(b.RegistriesConfigDirPath, os.ModePerm); err != nil {
		return nil, fmt.Errorf("unable to create dir %q: %w", b.RegistriesConfigDirPath, err)
	}

	storeOpts, err := NewNativeStoreOptions(unshare.GetRootlessUID(), *commonOpts.StorageDriver)
	if err != nil {
		return nil, fmt.Errorf("unable to initialize storage opts: %w", err)
	}

	b.Store, err = openStorage(ctx, storeOpts)
	if err != nil {
		return nil, fmt.Errorf("unable to get storage: %w", err)
	}

	dockerInsecureSkipTLSVerify := imgtypes.OptionalBoolUndefined
	if b.Insecure {
		dockerInsecureSkipTLSVerify = imgtypes.OptionalBoolTrue
	}

	b.defaultSystemContext = imgtypes.SystemContext{
		SignaturePolicyPath:               b.SignaturePolicyPath,
		SystemRegistriesConfPath:          b.RegistriesConfigPath,
		SystemRegistriesConfDirPath:       b.RegistriesConfigDirPath,
		OCIInsecureSkipTLSVerify:          b.Insecure,
		DockerInsecureSkipTLSVerify:       dockerInsecureSkipTLSVerify,
		DockerDaemonInsecureSkipTLSVerify: b.Insecure,
	}

	b.runtimePlatform = platforms.Format(platforms.DefaultSpec())
	b.defaultSystemContext.DockerRegistryPushPrecomputeDigests = true
	if opts.DefaultPlatform != "" {
		b.defaultPlatform = opts.DefaultPlatform

		os, arch, variant, err := parse.Platform(opts.DefaultPlatform)
		if err != nil {
			return nil, fmt.Errorf("unable to parse platform %q: %w", opts.DefaultPlatform, err)
		}

		b.defaultSystemContext.OSChoice = os
		b.defaultSystemContext.ArchitectureChoice = arch
		b.defaultSystemContext.VariantChoice = variant

		b.defaultPlatformOverrideSpecs = []struct{ OS, Arch, Variant string }{
			{os, arch, variant},
		}
	} else {
		b.defaultPlatform = b.runtimePlatform
	}

	var ulimit []string
	if ulmt := os.Getenv("WERF_BUILDAH_ULIMIT"); ulmt != "" {
		ulimit = strings.Split(ulmt, ",")
	} else {
		rlimits, err := currentRlimits()
		if err != nil {
			return nil, fmt.Errorf("error getting current rlimits: %w", err)
		}
		ulimit = rlimitsToBuildahUlimits(rlimits)
	}

	b.defaultCommonBuildOptions = define.CommonBuildOptions{
		ShmSize: DefaultShmSize,
		Ulimit:  ulimit,
	}

	imgstor.Transport.SetStore(b.Store)

	return b, nil
}

func (b *NativeBuildah) getSystemContext(targetPlatform string) (*imgtypes.SystemContext, error) {
	systemContext := new(imgtypes.SystemContext)
	*systemContext = b.defaultSystemContext

	if targetPlatform != "" {
		os, arch, variant, err := parse.Platform(targetPlatform)
		if err != nil {
			return nil, fmt.Errorf("unable to parse platform %q: %w", targetPlatform, err)
		}

		systemContext.OSChoice = os
		systemContext.ArchitectureChoice = arch
		systemContext.VariantChoice = variant
	}

	return systemContext, nil
}

func generateRegistriesConfig(mirrors, insecureRegistries, standaloneInsecureRegistries []string) (string, error) {
	type mirrorEntry struct {
		Location string
		Insecure bool
	}

	insecureHosts := make(map[string]bool, len(insecureRegistries))
	for _, h := range insecureRegistries {
		h = strings.TrimPrefix(h, "https://")
		h = strings.TrimPrefix(h, "http://")
		if h != "" {
			insecureHosts[h] = true
		}
	}

	mirrorSeen := make(map[string]bool)
	var mrs []mirrorEntry
	for _, mirror := range mirrors {
		isHTTP := strings.HasPrefix(mirror, "http://")
		mirror = strings.TrimPrefix(mirror, "https://")
		mirror = strings.TrimPrefix(mirror, "http://")
		mirror = strings.TrimSuffix(mirror, "/")
		if mirror == "" || mirrorSeen[mirror] {
			continue
		}
		mirrorSeen[mirror] = true
		mrs = append(mrs, mirrorEntry{
			Location: mirror,
			Insecure: isHTTP || insecureHosts[mirror],
		})
	}

	standaloneSeen := make(map[string]bool)
	var standaloneInsecure []string
	for _, host := range standaloneInsecureRegistries {
		host = strings.TrimPrefix(host, "https://")
		host = strings.TrimPrefix(host, "http://")
		host = strings.TrimSuffix(host, "/")
		if host != "" && !standaloneSeen[host] {
			standaloneSeen[host] = true
			standaloneInsecure = append(standaloneInsecure, host)
		}
	}
	sort.Strings(standaloneInsecure)

	type templateData struct {
		Mirrors            []mirrorEntry
		InsecureRegistries []string
	}

	tpl := `
unqualified-search-registries = ["docker.io"]

[[registry]]
prefix = "docker.io"
location = "docker.io"

{{ range .Mirrors -}}
[[registry.mirror]]
location = "{{ .Location }}"
insecure = {{ .Insecure }}

{{ end -}}
{{ range .InsecureRegistries -}}
[[registry]]
location = "{{ . }}"
insecure = true

{{ end -}}
`
	tmpl, err := template.New("tmp").Parse(tpl)
	if err != nil {
		return "", err
	}

	var result bytes.Buffer
	if err = tmpl.Execute(&result, templateData{Mirrors: mrs, InsecureRegistries: standaloneInsecure}); err != nil {
		return "", err
	}

	return result.String(), nil
}

func (b *NativeBuildah) getRuntime(systemContext *imgtypes.SystemContext) (*libimage.Runtime, error) {
	return libimage.RuntimeFromStore(b.Store, &libimage.RuntimeOptions{
		SystemContext: systemContext,
	})
}

func (b *NativeBuildah) GetRuntimePlatform() string {
	return b.runtimePlatform
}

func (b *NativeBuildah) GetDefaultPlatform() string {
	return b.defaultPlatform
}

// Inspect returns nil, nil if image not found.
func (b *NativeBuildah) Inspect(ctx context.Context, ref string) (*thirdparty.BuilderInfo, error) {
	defer opstats.Observe(ctx, "buildah: image inspect")()
	builder, err := b.getBuilderFromImage(ctx, ref, CommonOpts{})
	if err != nil {
		return nil, fmt.Errorf("error doing inspect: %w", err)
	}
	if builder == nil {
		return nil, nil
	}

	buildInfo := thirdparty.BuilderInfo(buildah.GetBuildInfo(builder))

	return &buildInfo, nil
}

func (b *NativeBuildah) Tag(ctx context.Context, ref, newRef string, opts TagOpts) error {
	defer opstats.Observe(ctx, "buildah: image tag")()
	image, err := b.getImage(ref, CommonOpts(opts))
	if err != nil {
		return err
	}

	if err := image.Tag(newRef); err != nil {
		return fmt.Errorf("error tagging image: %w", err)
	}

	return nil
}

func (b *NativeBuildah) Push(ctx context.Context, ref string, opts PushOpts) error {
	defer opstats.Observe(ctx, "buildah: image push")()
	// NOTICE: targetPlatform specified for push causes buildah to fail for some unknown reason
	sysCtx, err := b.getSystemContext("")
	if err != nil {
		return err
	}

	pushCompression := b.pushCompression
	if opts.LayerCompression.IsSet() {
		if pushCompression, err = newPushCompression(opts.LayerCompression); err != nil {
			return err
		}
	}

	if pushCompression.ManifestType == imgspecv1.MediaTypeImageManifest {
		if err := b.checkImageIsRepresentableAsOCI(ctx, ref, sysCtx, pushCompression.Format); err != nil {
			return err
		}
	}

	pushOpts := buildah.PushOptions{
		SignaturePolicyPath:    b.SignaturePolicyPath,
		ReportWriter:           opts.LogWriter,
		Store:                  b.Store,
		SystemContext:          sysCtx,
		ManifestType:           pushCompression.ManifestType,
		CompressionFormat:      pushCompression.Algorithm,
		CompressionLevel:       pushCompression.Level,
		ForceCompressionFormat: pushCompression.Force,
		MaxRetries:             MaxPullPushRetries,
		RetryDelay:             PullPushRetryDelay,
	}
	if pushCompression.Format == image.LayerCompressionNone {
		pushOpts.DestinationLookupReferenceFunc = lookupUncompressedDestination
	}

	imageRef, err := alltransports.ParseImageName(fmt.Sprintf("docker://%s", ref))
	if err != nil {
		return fmt.Errorf("error parsing image ref from %q: %w", ref, err)
	}

	if _, _, err = buildah.Push(ctx, ref, imageRef, pushOpts); err != nil {
		return fmt.Errorf("error pushing image %q: %w", ref, err)
	}

	return nil
}

// checkImageIsRepresentableAsOCI fails for images whose stored Docker config uses fields that the
// OCI image format has no place for: pushing such an image as OCI would silently drop them.
func (b *NativeBuildah) checkImageIsRepresentableAsOCI(ctx context.Context, ref string, sysCtx *imgtypes.SystemContext, compressionFormat string) error {
	storeRef, err := storageTransport.Transport.ParseStoreReference(b.Store, ref)
	if err != nil {
		return fmt.Errorf("error parsing store reference from %q: %w", ref, err)
	}

	src, err := storeRef.NewImageSource(ctx, sysCtx)
	if err != nil {
		return fmt.Errorf("error opening image source for %q: %w", ref, err)
	}
	defer src.Close()

	img, err := imgimage.FromUnparsedImage(ctx, sysCtx, imgimage.UnparsedInstance(src, nil))
	if err != nil {
		return fmt.Errorf("error reading image %q: %w", ref, err)
	}

	_, manifestType, err := img.Manifest(ctx)
	if err != nil {
		return fmt.Errorf("error reading manifest of image %q: %w", ref, err)
	}

	if manifestType != manifest.DockerV2Schema2MediaType {
		return nil
	}

	rawConfig, err := img.ConfigBlob(ctx)
	if err != nil {
		return fmt.Errorf("error reading config of image %q: %w", ref, err)
	}

	storedImage := docker.V2Image{}
	if err := json.Unmarshal(rawConfig, &storedImage); err != nil {
		return fmt.Errorf("error unmarshalling config of image %q: %w", ref, err)
	}

	var dockerOnlyFields []string
	if config := storedImage.Config; config != nil {
		if config.Healthcheck != nil {
			dockerOnlyFields = append(dockerOnlyFields, "HEALTHCHECK")
		}
		if len(config.OnBuild) > 0 {
			dockerOnlyFields = append(dockerOnlyFields, "ONBUILD")
		}
		if len(config.Shell) > 0 {
			dockerOnlyFields = append(dockerOnlyFields, "SHELL")
		}
	}

	if len(dockerOnlyFields) > 0 {
		return fmt.Errorf("unable to push image %q with compression format %q: this format requires the OCI image format, which has no %s, so these image config fields would be silently dropped; use the %q compression format for this image", ref, compressionFormat, strings.Join(dockerOnlyFields, ", "), image.LayerCompressionGzip)
	}

	return nil
}

func (b *NativeBuildah) BuildFromDockerfile(ctx context.Context, dockerfile string, opts BuildFromDockerfileOpts) (string, error) {
	defer opstats.Observe(ctx, "buildah: image build")()
	var targetPlatform string
	var targetPlatforms []struct{ OS, Arch, Variant string }
	if opts.TargetPlatform != "" {
		os, arch, variant, err := parse.Platform(opts.TargetPlatform)
		if err != nil {
			return "", fmt.Errorf("unable to parse target platform %q: %w", opts.TargetPlatform, err)
		}

		targetPlatform = opts.TargetPlatform
		targetPlatforms = []struct{ OS, Arch, Variant string }{
			{os, arch, variant},
		}
	} else {
		targetPlatform = b.defaultPlatform
		targetPlatforms = b.defaultPlatformOverrideSpecs
	}

	// FIXME(multiarch): Fix warning in the build log:
	// FIXME(multiarch):  [Warning] one or more build args were not consumed: [TARGETARCH TARGETOS TARGETPLATFORM]

	sysCtx, err := b.getSystemContext(targetPlatform)
	if err != nil {
		return "", err
	}

	nsOpts, netPolicy, err := generateNamespaceOptionsAndNetworkPolicy(opts.NetworkType)
	if err != nil {
		return "", fmt.Errorf("configure Dockerfile build network: %w", err)
	}

	commonBuildOpts := b.defaultCommonBuildOptions
	buildOpts := define.BuildOptions{
		Isolation:              define.Isolation(b.Isolation),
		Args:                   opts.BuildArgs,
		SignaturePolicyPath:    b.SignaturePolicyPath,
		ReportWriter:           opts.LogWriter,
		OutputFormat:           buildah.Dockerv2ImageManifest,
		SystemContext:          sysCtx,
		NamespaceOptions:       nsOpts,
		ConfigureNetwork:       netPolicy,
		CommonBuildOpts:        &commonBuildOpts,
		Target:                 opts.Target,
		Platforms:              targetPlatforms,
		MaxPullPushRetries:     MaxPullPushRetries,
		PullPushRetryDelay:     PullPushRetryDelay,
		Layers:                 true,
		LayerLabels:            opts.Labels,
		RemoveIntermediateCtrs: true,
		// With Layers, buildah keeps the working container of a failed build for manual
		// debugging; werf never exposes it, so it would only pin images in the storage.
		ForceRmIntermediateCtrs: true,
		NoCache:                 false,
		Labels:                  opts.Labels,
	}

	if len(opts.Secrets) > 0 {
		buildOpts.CommonBuildOpts.Secrets = opts.Secrets
		if buildOpts.Isolation.String() == thirdparty.IsolationOCIRootless.String() {
			// WA until buildah version upgrade
			return "", fmt.Errorf("secrets in rootless mode are not supported yet")
		}
	}

	buildOpts.CommonBuildOpts.SSHSources = getSSHAgentSock(opts.SSH)

	if targetPlatform != b.GetRuntimePlatform() {
		// Prevent local cache collisions in multiplatform build mode:
		//   allow local cache only for the current runtime platform.
		buildOpts.NoCache = true
	}

	var stderrBuf *lockedBuffer
	buildOpts.Out, buildOpts.Err, stderrBuf = generateStdoutStderr(opts.LogWriter)
	buildOpts.ContextDirectory = opts.ContextDir

	imageId, _, err := imagebuildah.BuildDockerfiles(ctx, b.Store, buildOpts, dockerfile)
	if err != nil {
		return "", wrapStderrError(fmt.Sprintf("unable to build Dockerfile %q", dockerfile), stderrBuf, err)
	}

	return imageId, nil
}

func (b *NativeBuildah) Mount(ctx context.Context, container string, opts MountOpts) (string, error) {
	defer opstats.Observe(ctx, "buildah: container mount")()
	builder, err := b.openContainerBuilder(ctx, container)
	if err != nil {
		return "", fmt.Errorf("unable to open container %q builder: %w", container, err)
	}

	return builder.Mount("")
}

func (b *NativeBuildah) Umount(ctx context.Context, container string, opts UmountOpts) error {
	defer opstats.Observe(ctx, "buildah: container unmount")()
	builder, err := b.openContainerBuilder(ctx, container)
	if err != nil {
		return fmt.Errorf("unable to open container %q builder: %w", container, err)
	}

	return builder.Unmount()
}

func (b *NativeBuildah) RunCommand(ctx context.Context, container string, command []string, opts RunCommandOpts) error {
	defer opstats.Observe(ctx, "buildah: container run")()
	builder, err := b.openContainerBuilder(ctx, container)
	if err != nil {
		return fmt.Errorf("unable to open container %q builder: %w", container, err)
	}

	contextDir := generateContextDir(opts.ContextDir, opts.RunMounts)
	nsOpts, netPolicy, err := generateNamespaceOptionsAndNetworkPolicy(opts.NetworkType)
	if err != nil {
		return fmt.Errorf("configure run command network: %w", err)
	}
	globalMounts := generateGlobalMounts(opts.GlobalMounts)
	runMounts := generateRunMounts(opts.RunMounts)
	stdout, stderr, stderrBuf := generateStdoutStderr(opts.LogWriter)
	command = prependShellToCommand(opts.PrependShell, opts.Shell, command, builder)

	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return err
	}

	buildahSecrets, err := parse.Secrets(opts.Secrets)
	if err != nil {
		return fmt.Errorf("unable to parse secrets: %w", err)
	}

	var sshSources map[string]*sshagent.Source
	if s := getSSHAgentSock(opts.SSH); len(s) > 0 {
		sshSources, err = parse.SSH(getSSHAgentSock(opts.SSH))
		if err != nil {
			return fmt.Errorf("unable to parse ssh sources: %w", err)
		}
	}

	runOpts := buildah.RunOptions{
		Logger:           logrus.StandardLogger(),
		Env:              opts.Envs,
		ContextDir:       contextDir,
		AddCapabilities:  opts.AddCapabilities,
		DropCapabilities: opts.DropCapabilities,
		Stdout:           stdout,
		Stderr:           stderr,
		NamespaceOptions: nsOpts,
		ConfigureNetwork: netPolicy,
		Isolation:        define.Isolation(b.Isolation),
		SystemContext:    sysCtx,
		WorkingDir:       opts.WorkingDir,
		User:             opts.User,
		Entrypoint:       []string{},
		Cmd:              []string{},
		Mounts:           globalMounts,
		RunMounts:        runMounts,
		Secrets:          buildahSecrets,
		SSHSources:       sshSources,
	}

	if err := builder.Run(command, runOpts); err != nil {
		return wrapStderrError("RunCommand failed", stderrBuf, err)
	}

	return nil
}

func (b *NativeBuildah) FromCommand(ctx context.Context, container, image string, opts FromCommandOpts) (string, error) {
	defer opstats.Observe(ctx, "buildah: container create")()
	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return "", err
	}

	commonBuildOpts := b.defaultCommonBuildOptions
	builder, err := buildah.NewBuilder(ctx, b.Store, buildah.BuilderOptions{
		FromImage:           image,
		Container:           container,
		SignaturePolicyPath: b.SignaturePolicyPath,
		ReportWriter:        opts.LogWriter,
		SystemContext:       sysCtx,
		Isolation:           define.Isolation(b.Isolation),
		ConfigureNetwork:    define.NetworkEnabled,
		CommonBuildOpts:     &commonBuildOpts,
		Format:              buildah.Dockerv2ImageManifest,
		MaxPullRetries:      MaxPullPushRetries,
		PullRetryDelay:      PullPushRetryDelay,
		Capabilities:        define.DefaultCapabilities,
	})
	if err != nil {
		return "", fmt.Errorf("unable to create builder: %w", err)
	}

	return builder.Container, builder.Save()
}

// A pull reuses layers that are already in the storage. If another process removes the last image that holds such
// a layer before the pulled image is created, the pull fails and only a new pull downloads the layer again.
// Buildah does the same on commit, see retryCopyImage there.
func retryOnLayerUnknown(ctx context.Context, delay time.Duration, operation func() error) error {
	return retry.IfNecessary(ctx, operation, &retry.Options{
		MaxRetry: MaxPullPushRetries,
		Delay:    delay,
		IsErrorRetryable: func(err error) bool {
			return errors.Is(err, storage.ErrLayerUnknown)
		},
	})
}

func (b *NativeBuildah) Pull(ctx context.Context, ref string, opts PullOpts) (string, error) {
	defer opstats.Observe(ctx, "buildah: image pull")()
	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return "", err
	}

	pullOpts := buildah.PullOptions{
		SignaturePolicyPath: b.SignaturePolicyPath,
		ReportWriter:        opts.LogWriter,
		Store:               b.Store,
		SystemContext:       sysCtx,
		MaxRetries:          MaxPullPushRetries,
		RetryDelay:          PullPushRetryDelay,
		PullPolicy:          define.PullIfNewer,
	}

	var imageID string
	if err := retryOnLayerUnknown(ctx, PullPushRetryDelay, func() error {
		var err error
		imageID, err = buildah.Pull(ctx, ref, pullOpts)
		return err
	}); err != nil {
		return "", fmt.Errorf("error pulling image %q: %w", ref, err)
	}

	imageInspect, err := b.Inspect(ctx, imageID)
	if err != nil {
		return "", fmt.Errorf("unable to inspect pulled image %q: %w", imageID, err)
	}

	platformMismatch := false
	if sysCtx.OSChoice != "" && sysCtx.OSChoice != imageInspect.OCIv1.OS {
		platformMismatch = true
	}
	if sysCtx.ArchitectureChoice != "" && sysCtx.ArchitectureChoice != imageInspect.OCIv1.Architecture {
		platformMismatch = true
	}

	if platformMismatch {
		imagePlatform := fmt.Sprintf("%s/%s", imageInspect.OCIv1.OS, imageInspect.OCIv1.Architecture)
		if imageInspect.OCIv1.Variant != "" {
			imagePlatform = fmt.Sprintf("%s/%s", imagePlatform, imageInspect.OCIv1.Variant)
		}
		expectedPlatform := fmt.Sprintf("%s/%s", sysCtx.OSChoice, sysCtx.ArchitectureChoice)
		if sysCtx.VariantChoice != "" {
			expectedPlatform = fmt.Sprintf("%s/%s", expectedPlatform, sysCtx.VariantChoice)
		}
		return "", fmt.Errorf("image platform mismatch: image uses %s, expecting %s platform", imagePlatform, expectedPlatform)
	}

	return imageID, nil
}

func (b *NativeBuildah) Rm(ctx context.Context, ref string, opts RmOpts) error {
	defer opstats.Observe(ctx, "buildah: container remove")()
	builder, err := b.openContainerBuilder(ctx, ref)
	if err != nil {
		return fmt.Errorf("unable to open container %q builder: %w", ref, err)
	}

	return builder.Delete()
}

func (b *NativeBuildah) Rmi(ctx context.Context, ref string, opts RmiOpts) error {
	defer opstats.Observe(ctx, "buildah: image remove")()
	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return err
	}

	runtime, err := b.getRuntime(sysCtx)
	if err != nil {
		return err
	}

	_, rmiErrors := runtime.RemoveImages(ctx, []string{ref}, &libimage.RemoveImagesOptions{
		Force: opts.Force,
		// Filters: []string{"readonly=false", "intermediate=false", "dangling=true"},
	})

	return errors.Join(rmiErrors...)
}

// PruneImages removes dangling images but not touches containers.
func (b *NativeBuildah) PruneImages(ctx context.Context, opts PruneImagesOptions) (PruneImagesReport, error) {
	defer opstats.Observe(ctx, "buildah: image prune")()
	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return PruneImagesReport{}, err
	}

	runtime, err := b.getRuntime(sysCtx)
	if err != nil {
		return PruneImagesReport{}, err
	}

	// ensure dangling=true
	filters := opts.Filters
	filters.Remove(filter.DanglingFalse)
	filters.Add(filter.DanglingTrue)

	imageReports, rmiErrors := runtime.RemoveImages(ctx, []string{}, &libimage.RemoveImagesOptions{
		Force:    false, // not remove containers
		Filters:  mapBackendOldFiltersToBuildahImageFilters(filters.ToPairs()),
		WithSize: true,
		NoPrune:  false,
	})

	if len(rmiErrors) > 0 {
		return PruneImagesReport{}, errors.Join(rmiErrors...)
	}

	return mapImageReportsToPruneImagesReport(imageReports), nil
}

func (b *NativeBuildah) Commit(ctx context.Context, container string, opts CommitOpts) (string, error) {
	// Switching "build with registry" from Docker to Buildah causes Buildah's history error:
	// "internal error: history lists 1 non-empty layers, but we have 7 layers on disk".
	// To prevent the error we disable the history for regular build commits.
	return b.commit(ctx, container, opts, true)
}

func (b *NativeBuildah) CommitMutation(ctx context.Context, container string, opts CommitOpts) (string, error) {
	return b.commit(ctx, container, opts, !opts.ClearHistory)
}

func (b *NativeBuildah) commit(ctx context.Context, container string, opts CommitOpts, omitHistory bool) (string, error) {
	defer opstats.Observe(ctx, "buildah: container commit")()
	builder, err := b.openContainerBuilder(ctx, container)
	if err != nil {
		return "", fmt.Errorf("unable to open container %q builder: %w", container, err)
	}

	var imageRef types.ImageReference
	if opts.Image != "" {
		normalizedImage, err := libimage.NormalizeName(opts.Image)
		if err != nil {
			return "", fmt.Errorf("normalizing target image name %q: %w", opts.Image, err)
		}
		imageRef, err = storageTransport.Transport.ParseStoreReference(b.Store, normalizedImage.String())
		if err != nil {
			return "", fmt.Errorf("parsing target image name %q: %w", opts.Image, err)
		}
	}

	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return "", err
	}

	imgID, _, _, err := builder.Commit(ctx, imageRef, buildah.CommitOptions{
		OmitHistory:           omitHistory,
		HistoryTimestamp:      opts.Created,
		PreferredManifestType: buildah.Dockerv2ImageManifest,
		SignaturePolicyPath:   b.SignaturePolicyPath,
		ReportWriter:          opts.LogWriter,
		SystemContext:         sysCtx,
		MaxRetries:            MaxPullPushRetries,
		RetryDelay:            PullPushRetryDelay,
	})
	if err != nil {
		return "", fmt.Errorf("error doing commit: %w", err)
	}

	return imgID, nil
}

func (b *NativeBuildah) Config(ctx context.Context, container string, opts ConfigOpts) error {
	defer opstats.Observe(ctx, "buildah: container config")()
	builder, err := b.openContainerBuilder(ctx, container)
	if err != nil {
		return fmt.Errorf("unable to open container %q builder: %w", container, err)
	}

	for _, label := range opts.Labels {
		labelSlice := strings.SplitN(label, "=", 2)
		switch {
		case len(labelSlice) > 1:
			builder.SetLabel(labelSlice[0], labelSlice[1])
		case labelSlice[0] == "-":
			builder.ClearLabels()
		case strings.HasSuffix(labelSlice[0], "-"):
			builder.UnsetLabel(strings.TrimSuffix(labelSlice[0], "-"))
		default:
			builder.SetLabel(labelSlice[0], "")
		}
	}

	if opts.Maintainer != "" {
		builder.SetMaintainer(opts.Maintainer)
	}

	for name, value := range opts.Envs {
		builder.SetEnv(name, value)
	}

	for _, volume := range opts.Volumes {
		builder.AddVolume(volume)
	}

	for _, expose := range opts.Expose {
		builder.SetPort(expose)
	}

	if len(opts.Shell) > 0 {
		builder.SetShell(opts.Shell)
	}

	if opts.EntrypointResetCMD {
		builder.SetCmd(nil)
	}

	if len(opts.Cmd) > 0 {
		var cmd []string
		if opts.CmdPrependShell {
			if len(builder.Shell()) > 0 {
				cmd = builder.Shell()
			} else {
				cmd = DefaultShell
			}

			cmd = append(cmd, opts.Cmd...)
		} else {
			cmd = opts.Cmd
		}

		builder.SetCmd(cmd)
	}

	if len(opts.Entrypoint) > 0 {
		var entrypoint []string
		if opts.EntrypointPrependShell {
			if len(builder.Shell()) > 0 {
				entrypoint = builder.Shell()
			} else {
				entrypoint = DefaultShell
			}

			entrypoint = append(entrypoint, opts.Entrypoint...)
		} else {
			entrypoint = opts.Entrypoint
		}

		builder.SetEntrypoint(entrypoint)
	}

	if opts.User != "" {
		builder.SetUser(opts.User)
	}

	if opts.Workdir != "" {
		builder.SetWorkDir(opts.Workdir)
	}

	if opts.Healthcheck != nil {
		builder.SetHealthcheck((*docker.HealthConfig)(opts.Healthcheck))
	}

	if opts.StopSignal != "" {
		builder.SetStopSignal(opts.StopSignal)
	}

	if opts.OnBuild != "" {
		builder.SetOnBuild(opts.OnBuild)
	}

	return builder.Save()
}

// MutateConfig applies newConfig to container using full-replace semantics matching
// image.UpdateConfigFile: Labels/Env/Volumes are always fully replaced with the resolved final
// values (not merged additively), and Clear* flags reset fields to their zero value.
func (b *NativeBuildah) MutateConfig(ctx context.Context, container string, newConfig image.SpecConfig, opts CommonOpts) error {
	defer opstats.Observe(ctx, "buildah: container config")()
	builder, err := b.openContainerBuilder(ctx, container)
	if err != nil {
		return fmt.Errorf("unable to open container %q builder: %w", container, err)
	}

	if newConfig.Author != "" {
		builder.SetMaintainer(newConfig.Author)
	}

	// Labels/Volumes/ExposedPorts are replaced only when non-nil, matching UpdateConfigFile:
	// a nil value keeps the base image's values (an additive content-tag mutation passes nil).
	if newConfig.Labels != nil {
		builder.ClearLabels()
		for key, value := range newConfig.Labels {
			builder.SetLabel(key, value)
		}
	}

	builder.ClearEnv()
	for _, entry := range newConfig.Env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		builder.SetEnv(key, value)
	}

	if newConfig.Volumes != nil {
		builder.ClearVolumes()
		for volume := range newConfig.Volumes {
			builder.AddVolume(volume)
		}
	}

	if newConfig.ExposedPorts != nil {
		builder.ClearPorts()
		for expose := range newConfig.ExposedPorts {
			builder.SetPort(expose)
		}
	}

	if newConfig.ClearUser {
		builder.SetUser("")
	}
	if newConfig.User != "" {
		builder.SetUser(newConfig.User)
	}

	if newConfig.ClearCmd {
		builder.SetCmd(nil)
	}
	if len(newConfig.Cmd) > 0 {
		builder.SetCmd(newConfig.Cmd)
	}

	if newConfig.ClearEntrypoint {
		builder.SetEntrypoint(nil)
	}
	if len(newConfig.Entrypoint) > 0 {
		builder.SetEntrypoint(newConfig.Entrypoint)
	}

	if newConfig.ClearWorkingDir {
		builder.SetWorkDir("")
	}
	if newConfig.WorkingDir != "" {
		builder.SetWorkDir(newConfig.WorkingDir)
	}

	if newConfig.StopSignal != "" {
		builder.SetStopSignal(newConfig.StopSignal)
	}

	if newConfig.HealthConfig != nil {
		builder.SetHealthcheck(&docker.HealthConfig{
			Test:        newConfig.HealthConfig.Test,
			Interval:    newConfig.HealthConfig.Interval,
			Timeout:     newConfig.HealthConfig.Timeout,
			StartPeriod: newConfig.HealthConfig.StartPeriod,
			Retries:     newConfig.HealthConfig.Retries,
		})
	}

	if opts.TargetPlatform != "" {
		os, arch, variant, err := parse.Platform(opts.TargetPlatform)
		if err != nil {
			return fmt.Errorf("unable to parse platform %q: %w", opts.TargetPlatform, err)
		}
		builder.SetOS(os)
		builder.SetArchitecture(arch)
		builder.SetVariant(variant)
	}

	return builder.Save()
}

func (b *NativeBuildah) Copy(ctx context.Context, container, contextDir string, src []string, dst string, opts CopyOpts) error {
	defer opstats.Observe(ctx, "buildah: container copy")()
	builder, err := b.openContainerBuilder(ctx, container)
	if err != nil {
		return fmt.Errorf("unable to open container %q builder: %w", container, err)
	}

	var absSrc []string
	for _, s := range src {
		// filepath.Join cleans away the "/./" pivot point which --parents relies on
		if prefix, suffix, found := strings.Cut(s, "/./"); found && opts.Parents {
			absSrc = append(absSrc, filepath.Join(contextDir, prefix)+"/./"+filepath.Clean(suffix))
			continue
		}
		absSrc = append(absSrc, filepath.Join(contextDir, s))
	}

	// with --parents the source path is kept under the destination, so the destination is always
	// a directory: without the trailing separator buildah copies a single file source onto it
	if opts.Parents && !strings.HasSuffix(dst, string(filepath.Separator)) {
		dst += string(filepath.Separator)
	}

	if err := builder.Add(dst, false, buildah.AddAndCopyOptions{
		Chown:             opts.Chown,
		Chmod:             opts.Chmod,
		Parents:           opts.Parents,
		PreserveOwnership: false,
		ContextDir:        contextDir,
		Excludes:          opts.Ignores,
	}, absSrc...); err != nil {
		return fmt.Errorf("error copying files to %q: %w", dst, err)
	}

	return nil
}

func (b *NativeBuildah) Add(ctx context.Context, container string, src []string, dst string, opts AddOpts) error {
	defer opstats.Observe(ctx, "buildah: container add")()
	builder, err := b.openContainerBuilder(ctx, container)
	if err != nil {
		return fmt.Errorf("unable to open container %q builder: %w", container, err)
	}

	var expandedSrc []string
	for _, s := range src {
		if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
			expandedSrc = append(expandedSrc, s)
			continue
		}

		if opts.ContextDir == "" {
			return fmt.Errorf("context dir is required for adding local files")
		}

		expandedSrc = append(expandedSrc, filepath.Join(opts.ContextDir, s))
	}

	if err := builder.Add(dst, true, buildah.AddAndCopyOptions{
		Chmod:             opts.Chmod,
		Chown:             opts.Chown,
		PreserveOwnership: false,
		ContextDir:        opts.ContextDir,
		Excludes:          opts.Ignores,
	}, expandedSrc...); err != nil {
		return fmt.Errorf("error adding files to %q: %w", dst, err)
	}

	return nil
}

func (b *NativeBuildah) getImage(ref string, opts CommonOpts) (*libimage.Image, error) {
	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return nil, err
	}

	runtime, err := b.getRuntime(sysCtx)
	if err != nil {
		return nil, err
	}

	image, _, err := runtime.LookupImage(ref, &libimage.LookupImageOptions{
		ManifestList: true,
	})
	if err != nil {
		return nil, fmt.Errorf("error looking up image %q: %w", ref, err)
	}

	return image, nil
}

// getBuilderFromImage returns nil, nil if image not found.
func (b *NativeBuildah) getBuilderFromImage(ctx context.Context, imgName string, opts CommonOpts) (builder *buildah.Builder, err error) {
	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return nil, err
	}

	builder, err = buildah.ImportBuilderFromImage(ctx, b.Store, buildah.ImportFromImageOptions{
		Image:               imgName,
		SignaturePolicyPath: b.SignaturePolicyPath,
		SystemContext:       sysCtx,
	})
	switch {
	case err != nil && strings.HasSuffix(err.Error(), storage.ErrImageUnknown.Error()):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("error getting builder from image %q: %w", imgName, err)
	case builder == nil:
		panic("error mocking up build configuration")
	}

	return builder, nil
}

func (b *NativeBuildah) openContainerBuilder(ctx context.Context, container string) (*buildah.Builder, error) {
	builder, err := buildah.OpenBuilder(b.Store, container)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		builder, err = buildah.ImportBuilder(ctx, b.Store, buildah.ImportOptions{
			Container:           container,
			SignaturePolicyPath: b.SignaturePolicyPath,
		})
		if err != nil {
			return nil, fmt.Errorf("unable to import builder for container %q: %w", container, err)
		}
	case err != nil:
		return nil, fmt.Errorf("unable to open builder for container %q: %w", container, err)
	}

	return builder, err
}

func (b *NativeBuildah) NewSessionTmpDir() (string, error) {
	sessionTmpDir, err := ioutil.TempDir(b.TmpDir, "session")
	if err != nil {
		return "", fmt.Errorf("unable to create session tmp dir: %w", err)
	}

	return sessionTmpDir, nil
}

func (b *NativeBuildah) Images(ctx context.Context, opts ImagesOptions) (image.ImagesList, error) {
	defer opstats.Observe(ctx, opstats.OperationBuildahImageList)()
	sysCtx, err := b.getSystemContext(opts.TargetPlatform)
	if err != nil {
		return nil, err
	}

	runtime, err := b.getRuntime(sysCtx)
	if err != nil {
		return nil, err
	}

	listOpts := &libimage.ListImagesOptions{
		Filters: mapBackendOldFiltersToBuildahImageFilters(opts.Filters),
	}
	images, err := runtime.ListImages(ctx, listOpts)
	if err != nil {
		return nil, err
	}

	res := make(image.ImagesList, len(images))
	for i, img := range images {
		repoTags, err := img.RepoTags()
		if err != nil {
			return nil, fmt.Errorf("unable to get image %s repo tags: %w", img.ID(), err)
		}
		repoDigests, err := img.RepoDigests()
		if err != nil {
			return nil, fmt.Errorf("unable to get image %s repo digests: %w", img.ID(), err)
		}
		size, err := img.Size()
		if err != nil {
			return nil, fmt.Errorf("unable to get image %s size: %w", img.ID(), err)
		}
		labels, err := img.Labels(ctx)
		if err != nil {
			return nil, fmt.Errorf("unable to get image %s labels: %w", img.ID(), err)
		}
		res[i] = image.Summary{
			ID:          img.ID(),
			RepoTags:    repoTags,
			RepoDigests: repoDigests,
			Labels:      labels,
			Created:     img.Created(),
			Size:        size,
		}
	}

	return res, nil
}

// mapBackendOldFiltersToBuildahImageFilters returns filters in key=value format
func mapBackendOldFiltersToBuildahImageFilters(filters []util.Pair[string, string]) []string {
	return lo.Map(filters, func(pair util.Pair[string, string], _ int) string {
		return fmt.Sprintf("%s=%s", pair.First, pair.Second)
	})
}

func (b *NativeBuildah) Containers(ctx context.Context, opts ContainersOptions) (image.ContainerList, error) {
	defer opstats.Observe(ctx, "buildah: container list")()
	builders, err := buildah.OpenAllBuilders(b.Store)
	if err != nil {
		return nil, err
	}

	seenImages := make(map[string]string)
	imageNameForID := func(id string) string {
		if id == "" {
			return buildah.BaseImageFakeName
		}
		imageName, ok := seenImages[id]
		if ok {
			return imageName
		}
		img, err2 := b.Store.Image(id)
		if err2 == nil && len(img.Names) > 0 {
			seenImages[id] = img.Names[0]
		}
		return seenImages[id]
	}

	var res image.ContainerList
SelectContainers:
	for _, builder := range builders {
		imgID := builder.FromImageID
		imgName := imageNameForID(builder.FromImageID)

		for _, filter := range opts.Filters {
			if filter.ID != "" && !thirdparty.MatchesID(builder.ContainerID, filter.ID) {
				continue SelectContainers
			}
			if filter.Name != "" && !thirdparty.MatchesCtrName(builder.Container, filter.Name) {
				continue SelectContainers
			}
			if filter.Ancestor != "" && !thirdparty.MatchesAncestor(imgName, imgID, filter.Ancestor) {
				continue SelectContainers
			}
		}

		res = append(res, image.Container{
			ID:      builder.ContainerID,
			ImageID: builder.FromImageID,
			Names:   []string{builder.Container},
		})
	}

	return res, nil
}

func (b *NativeBuildah) SaveImageToStream(ctx context.Context, imageName string) (io.ReadCloser, error) {
	done := opstats.Observe(ctx, "buildah: image save")

	// NOTICE: targetPlatform specified for push causes buildah to fail for some unknown reason
	sysCtx, err := b.getSystemContext("")
	if err != nil {
		done()
		return nil, err
	}

	tmpFile, err := os.CreateTemp("", "buildah-img-*.tar")
	if err != nil {
		done()
		return nil, err
	}

	pushOpts := buildah.PushOptions{
		Compression:         define.Uncompressed,
		SignaturePolicyPath: b.SignaturePolicyPath,
		ReportWriter:        io.Discard,
		Store:               b.Store,
		SystemContext:       sysCtx,
		ManifestType:        manifest.DockerV2Schema2MediaType,
	}

	destinationRef, err := alltransports.ParseImageName(formatPathWithDockerArchiveTransport(tmpFile.Name()))
	if err != nil {
		done()
		return nil, fmt.Errorf("error parsing destination ref from %q: %w", tmpFile.Name(), err)
	}

	if _, _, err = buildah.Push(ctx, imageName, destinationRef, pushOpts); err != nil {
		done()
		return nil, fmt.Errorf("error pushing image %q: %w", imageName, err)
	}

	return opstats.NewObservedReadCloser(&fileRemoveOnClose{tmpFile}, done), nil
}

func (b *NativeBuildah) LoadImageFromStream(ctx context.Context, input io.Reader) (string, error) {
	defer opstats.Observe(ctx, "buildah: image load")()
	tmpFile, err := os.CreateTemp("", "buildah-img-*.tar")
	if err != nil {
		return "", err
	}
	defer tmpFile.Close()
	defer os.Remove(tmpFile.Name())

	if _, err = io.Copy(tmpFile, input); err != nil {
		return "", fmt.Errorf("error copying image to %q: %w", tmpFile.Name(), err)
	}

	sysCtx, err := b.getSystemContext("")
	if err != nil {
		return "", err
	}

	pullOpts := buildah.PullOptions{
		SignaturePolicyPath: b.SignaturePolicyPath,
		ReportWriter:        io.Discard,
		Store:               b.Store,
		SystemContext:       sysCtx,
		MaxRetries:          MaxPullPushRetries,
		RetryDelay:          PullPushRetryDelay,
		PullPolicy:          define.PullIfNewer,
	}

	destinationPath := formatPathWithDockerArchiveTransport(tmpFile.Name())

	imageID, err := buildah.Pull(ctx, destinationPath, pullOpts)
	if err != nil {
		return "", fmt.Errorf("error pulling image %q: %w", destinationPath, err)
	}

	return imageID, nil
}

func formatPathWithDockerArchiveTransport(fileName string) string {
	// NOTE: Here we use "docker-archive" transport on buildah@1.35.2 to disable gzip compression.
	// Is there any way to disable gzip compression with "oci-archive" transport using go code?
	// In e2e this approach works with Buildah CLI.
	return fmt.Sprintf("docker-archive:%s", fileName)
}

func NewNativeStoreOptions(rootlessUID int, driver StorageDriver) (*thirdparty.StoreOptions, error) {
	return newNativeStoreOptions(rootlessUID, driver, overlay.SupportsNativeOverlay, time.Sleep, lockGraphRoot)
}

func newNativeStoreOptions(
	rootlessUID int,
	driver StorageDriver,
	supportsNativeOverlay func(home, runhome string) (bool, error),
	waitBeforeFlagReread func(time.Duration),
	lockStorage func(graphRoot string) (func(), error),
) (*thirdparty.StoreOptions, error) {
	var (
		runRoot string
		err     error
	)

	if rootlessUID == 0 {
		runRoot = "/run/containers/storage"
	} else {
		runRoot, err = homedir.GetRuntimeDir()
		if err != nil {
			return nil, fmt.Errorf("unable to get runtime dir: %w", err)
		}
	}

	home, err := homedir.GetDataHome()
	if err != nil {
		return nil, fmt.Errorf("unable to get HOME data dir: %w", err)
	}

	rootlessStoragePath := filepath.Join(home, "containers", "storage")

	var graphRoot string
	if rootlessUID == 0 {
		graphRoot = "/var/lib/containers/storage"
	} else {
		graphRoot = rootlessStoragePath
	}

	var graphDriverOptions []string
	if driver == StorageDriverOverlay {
		// The driver flag decides first: the graph root flag may say native while the driver still runs fuse-overlayfs.
		usesMountProgram, err := overlayStorageUsesMountProgram(graphRoot, waitBeforeFlagReread, lockStorage)
		if err != nil {
			return nil, fmt.Errorf("check overlay storage for fuse-overlayfs usage: %w", err)
		}

		supportsNative := false
		if !usesMountProgram {
			supportsNative, err = supportsNativeOverlay(graphRoot, runRoot)
			if err != nil {
				return nil, fmt.Errorf("unable to check native overlayfs support: %w", err)
			}
		}

		if !supportsNative {
			fuseOpts, err := GetFuseOverlayfsOptions()
			if err != nil {
				return nil, fmt.Errorf("unable to get fuse overlayfs options: %w", err)
			}

			graphDriverOptions = append(graphDriverOptions, fuseOpts...)
		}
	}

	return &thirdparty.StoreOptions{
		RunRoot:            runRoot,
		GraphRoot:          graphRoot,
		GraphDriverName:    string(driver),
		GraphDriverOptions: graphDriverOptions,
	}, nil
}

func overlayDriverHome(graphRoot string) string {
	return filepath.Join(graphRoot, string(StorageDriverOverlay))
}

func openStorage(ctx context.Context, storeOpts *thirdparty.StoreOptions) (storage.Store, error) {
	// A failed check only costs the warning: it must not refuse a storage which works.
	checkFuseOverlayfs := storeOpts.GraphDriverName == string(StorageDriverOverlay)

	var mountProgramRemembered bool
	if checkFuseOverlayfs {
		var flagErr error
		mountProgramRemembered, flagErr = hasMountProgramFlag(storeOpts.GraphRoot, overlayDriverHome(storeOpts.GraphRoot))
		if flagErr != nil {
			logboek.Context(ctx).Debug().LogF("Unable to check Buildah storage for previous fuse-overlayfs usage: %s\n", flagErr)
			checkFuseOverlayfs = false
		}
	}

	store, err := storage.GetStore(storage.StoreOptions(*storeOpts))
	if err != nil {
		return nil, fmt.Errorf("open %s store in %q: %w", storeOpts.GraphDriverName, storeOpts.GraphRoot, err)
	}

	if checkFuseOverlayfs {
		warnAboutFuseOverlayfs(ctx, storeOpts.GraphRoot, storeOpts.RunRoot, mountProgramRemembered)
	}

	return store, nil
}

func hasMountProgramFlag(dirs ...string) (bool, error) {
	for _, dir := range dirs {
		flag, err := os.ReadFile(filepath.Join(dir, mountProgramFlagFileName))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read mount program flag: %w", err)
		}

		switch content := strings.TrimSpace(string(flag)); content {
		case "true":
			return true, nil
		case "false":
		default:
			// The driver rewrites the file in place, so a concurrent process can see it empty.
			return false, fmt.Errorf("unexpected content %q of mount program flag in %q", content, dir)
		}
	}

	return false, nil
}

func overlayStorageUsesMountProgram(
	graphRoot string,
	waitBeforeFlagReread func(time.Duration),
	lockStorage func(graphRoot string) (func(), error),
) (bool, error) {
	driverHome := overlayDriverHome(graphRoot)
	flagPath := filepath.Join(driverHome, mountProgramFlagFileName)

	flag, exists, err := readSettledMountProgramFlag(flagPath, waitBeforeFlagReread)
	if err != nil {
		return false, err
	}

	if usesMountProgram, decided := flagDecision(flag, exists); decided {
		return usesMountProgram, nil
	}

	// Without a driver directory there is no storage yet: the first run probes native OverlayFS.
	if _, err := os.Lstat(driverHome); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("stat overlay driver directory: %w", err)
	}

	unlock, err := lockStorage(graphRoot)
	if err != nil {
		return false, fmt.Errorf("lock storage to check mount program flag %q: %w", flagPath, err)
	}
	defer unlock()

	// The flag changes only under this lock: another process may have set it since the reads above.
	flag, exists, err = readMountProgramFlag(flagPath)
	if err != nil {
		return false, err
	}
	if usesMountProgram, decided := flagDecision(flag, exists); decided {
		return usesMountProgram, nil
	}

	mode, err := detectOverlayStorageMode(driverHome)
	if err != nil {
		return false, fmt.Errorf("scan storage with mount program flag %q: %w", flagPath, err)
	}

	switch mode {
	case overlayStorageModeFuseOverlayfs:
		return true, nil
	case overlayStorageModeNative:
		return false, nil
	default:
		return false, nil
	}
}

// Decides by the flag alone; a missing or damaged flag is left to the layers.
func flagDecision(flag string, exists bool) (bool, bool) {
	switch {
	case flag == "true":
		return true, true
	case exists && flag == "false":
		return false, true
	}

	return false, false
}

func readMountProgramFlag(path string) (string, bool, error) {
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read mount program flag %q: %w", path, err)
	}

	return strings.TrimSpace(string(content)), true, nil
}

// The driver rewrites the flag in place, so an empty read is usually transient.
func readSettledMountProgramFlag(flagPath string, waitBeforeFlagReread func(time.Duration)) (string, bool, error) {
	flag, exists, err := readMountProgramFlag(flagPath)
	for attempt := 1; err == nil && exists && flag == "" && attempt < mountProgramFlagReadAttempts; attempt++ {
		waitBeforeFlagReread(mountProgramFlagRereadDelay)
		flag, exists, err = readMountProgramFlag(flagPath)
	}

	return flag, exists, err
}

// The storage library initializes the overlay driver, and so rewrites its flag, only under this lock.
func lockGraphRoot(graphRoot string) (func(), error) {
	lock, err := lockfile.GetLockFile(filepath.Join(graphRoot, "storage.lock"))
	if err != nil {
		return nil, fmt.Errorf("get lock file: %w", err)
	}

	lock.Lock()

	return lock.Unlock, nil
}

func detectOverlayStorageMode(driverHome string) (overlayStorageMode, error) {
	layers, err := os.ReadDir(driverHome)
	if err != nil {
		return "", err
	}

	var hasLayers, hasNativeTraces, hasFuseOverlayfsTraces bool

	for _, layer := range layers {
		if !layer.IsDir() {
			continue
		}
		switch layer.Name() {
		case "l", "staging", "tempdirs":
			continue
		}

		diff := filepath.Join(driverHome, layer.Name(), "diff")
		err := filepath.WalkDir(diff, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if isOverlayEntryGone(err) {
					return nil
				}
				return err
			}

			if path == diff {
				if !entry.IsDir() {
					return nil
				}
				hasLayers = true
			}

			if strings.HasPrefix(entry.Name(), archive.WhiteoutPrefix) {
				hasFuseOverlayfsTraces = true
				return fs.SkipAll
			}

			xattrs, err := system.Llistxattr(path)
			if isOverlayEntryGone(err) {
				if entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if err != nil && !errors.Is(err, system.ENOTSUP) {
				return fmt.Errorf("list xattrs of %q: %w", path, err)
			}

			for _, xattr := range xattrs {
				switch {
				case strings.HasPrefix(xattr, "user.fuseoverlayfs."), strings.HasPrefix(xattr, "user.containers."):
					hasFuseOverlayfsTraces = true
					return fs.SkipAll
				case strings.HasPrefix(xattr, "trusted.overlay."), strings.HasPrefix(xattr, "user.overlay."):
					hasNativeTraces = true
				}
			}

			if !entry.IsDir() {
				if entry.Type()&fs.ModeCharDevice == 0 {
					return nil
				}

				var stat unix.Stat_t
				if err := unix.Lstat(path, &stat); err != nil {
					if isOverlayEntryGone(err) {
						return nil
					}
					return fmt.Errorf("stat %q: %w", path, err)
				}
				if stat.Mode&unix.S_IFMT == unix.S_IFCHR && stat.Rdev == 0 {
					hasNativeTraces = true
				}

				return nil
			}

			return nil
		})
		if err != nil {
			return "", err
		}
		if hasFuseOverlayfsTraces {
			return overlayStorageModeFuseOverlayfs, nil
		}
	}

	switch {
	case hasNativeTraces:
		return overlayStorageModeNative, nil
	case !hasLayers:
		return overlayStorageModeNoLayers, nil
	default:
		return overlayStorageModeUnknown, nil
	}
}

func isOverlayEntryGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR)
}

func warnAboutFuseOverlayfs(ctx context.Context, graphRoot, runRoot string, mountProgramRemembered bool) {
	warning, err := getFuseOverlayfsWarning(graphRoot, runRoot, mountProgramRemembered)
	switch {
	case err != nil:
		logboek.Context(ctx).Debug().LogF("Unable to check Buildah storage for fuse-overlayfs usage: %s\n", err)
	case warning != "":
		global_warnings.GlobalWarningLn(ctx, warning)
	}
}

// Call it after the storage is opened: the overlay driver may pick fuse-overlayfs on its own.
func getFuseOverlayfsWarning(graphRoot, runRoot string, mountProgramRemembered bool) (string, error) {
	driverHome := overlayDriverHome(graphRoot)

	hasFlag, err := hasMountProgramFlag(driverHome)
	if err != nil {
		return "", err
	}

	// The driver ignores the flag left by previous runs when there is no fuse-overlayfs to run.
	_, lookPathErr := exec.LookPath("fuse-overlayfs")
	if !hasFlag || lookPathErr != nil {
		return "", nil
	}

	dirOnOverlayfs, err := findStorageDirOnFilesystem(graphdriver.FsMagicOverlay, graphRoot)
	if err != nil {
		return "", fmt.Errorf("detect storage filesystem: %w", err)
	}

	return formatFuseOverlayfsWarning(fuseOverlayfsUsage{
		GraphRoot:              graphRoot,
		DirOnOverlayfs:         dirOnOverlayfs,
		MountProgramRemembered: mountProgramRemembered,
		CachedCheckFailure:     findCachedOverlayCheckFailure(runRoot),
	}), nil
}

// Native OverlayFS is probed in both directories: by werf in the graph root, by the driver in its home.
func findStorageDirOnFilesystem(fsMagic graphdriver.FsMagic, graphRoot string) (string, error) {
	for _, dir := range []string{graphRoot, overlayDriverHome(graphRoot)} {
		dirFSMagic, err := statFSMagic(dir)
		if err != nil {
			return "", err
		}

		if dirFSMagic == fsMagic {
			return dir, nil
		}
	}

	return "", nil
}

// Unlike graphdriver.GetFSMagic, reports the filesystem of dir itself, not of its parent.
func statFSMagic(dir string) (graphdriver.FsMagic, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return 0, fmt.Errorf("statfs %q: %w", dir, err)
	}

	return graphdriver.FsMagic(stat.Type), nil
}

// Both werf and the driver run the check, each caching the result in its own place of the run root.
// As for the driver, a cached result counts only when its file can be read.
func findCachedOverlayCheckFailure(runRoot string) string {
	for _, dir := range []string{runRoot, filepath.Join(runRoot, string(StorageDriverOverlay))} {
		if _, err := os.ReadFile(filepath.Join(dir, overlayCheckSuccessFileName)); err == nil {
			continue
		}

		failurePath := filepath.Join(dir, overlayCheckFailureFileName)
		if _, err := os.ReadFile(failurePath); err == nil {
			return failurePath
		}
	}

	return ""
}

type fuseOverlayfsUsage struct {
	GraphRoot string
	// Empty when neither of the checked directories is on overlayfs.
	DirOnOverlayfs         string
	MountProgramRemembered bool
	// Path of the cache file, empty when there is none.
	CachedCheckFailure string
}

func formatFuseOverlayfsWarning(usage fuseOverlayfsUsage) string {
	warning := fmt.Sprintf("Buildah storage %s uses fuse-overlayfs instead of native OverlayFS, which makes builds slower.\n", usage.GraphRoot)

	switch {
	case usage.DirOnOverlayfs != "":
		warning += fmt.Sprintf("%s is located on overlayfs (typically the root filesystem of a container), where native OverlayFS does not work.", usage.DirOnOverlayfs)
	case usage.MountProgramRemembered:
		warning += "The storage was used with fuse-overlayfs before and keeps using it."
	case usage.CachedCheckFailure != "":
		warning += "The native OverlayFS check failed, in this run or earlier, so the storage was set up with fuse-overlayfs and keeps using it."
	default:
		return warning + "Native OverlayFS is not supported for the storage directory."
	}

	// Layer metadata lives next to the driver directory, so only the whole storage can be replaced safely.
	warning += fmt.Sprintf(" To switch to native OverlayFS, start with a new empty storage in a location which supports it: mount a new empty volume to %s itself, not to its subdirectories.", usage.GraphRoot)
	if usage.CachedCheckFailure != "" {
		warning += fmt.Sprintf(" Do it in a new container (on a host, after a reboot): the failed native OverlayFS check is cached in %s and is not repeated until then.", usage.CachedCheckFailure)
	}
	warning += " Images and containers of the current storage are not carried over, so keep it until they are no longer needed."
	if usage.DirOnOverlayfs != "" {
		warning += " Dockerfile builds also need a volume or tmpfs mounted to the temporary directory: $TMPDIR, /var/tmp by default."
	}

	return warning
}

func currentRlimits() (map[int]*syscall.Rlimit, error) {
	result := map[int]*syscall.Rlimit{
		syscall.RLIMIT_CORE:   {},
		syscall.RLIMIT_CPU:    {},
		syscall.RLIMIT_DATA:   {},
		syscall.RLIMIT_FSIZE:  {},
		syscall.RLIMIT_NOFILE: {},
		syscall.RLIMIT_STACK:  {},
	}

	for k, v := range result {
		if err := syscall.Getrlimit(k, v); err != nil {
			return nil, fmt.Errorf("error getting rlimit: %w", err)
		}
	}

	return result, nil
}

func rlimitsToBuildahUlimits(rlimits map[int]*syscall.Rlimit) []string {
	rlimitToBuildahUlimitFn := func(rlimitKey int, buildahKey string) string {
		rlimitUintToStrFn := func(val uint64) string {
			if int64(val) < 0 {
				return strconv.FormatInt(int64(val), 10)
			} else {
				return strconv.FormatUint(val, 10)
			}
		}

		cur := rlimitUintToStrFn(rlimits[rlimitKey].Cur)
		max := rlimitUintToStrFn(rlimits[rlimitKey].Max)
		return fmt.Sprintf("%s=%s:%s", buildahKey, cur, max)
	}

	return []string{
		rlimitToBuildahUlimitFn(syscall.RLIMIT_CORE, "core"),
		rlimitToBuildahUlimitFn(syscall.RLIMIT_CPU, "cpu"),
		rlimitToBuildahUlimitFn(syscall.RLIMIT_DATA, "data"),
		rlimitToBuildahUlimitFn(syscall.RLIMIT_FSIZE, "fsize"),
		rlimitToBuildahUlimitFn(syscall.RLIMIT_NOFILE, "nofile"),
		rlimitToBuildahUlimitFn(syscall.RLIMIT_STACK, "stack"),
	}
}

func generateNamespaceOptionsAndNetworkPolicy(network string) (define.NamespaceOptions, define.NetworkConfigurationPolicy, error) {
	var netPolicy define.NetworkConfigurationPolicy
	nsOpts := define.NamespaceOptions{}

	switch network {
	case "default", "":
		netPolicy = define.NetworkDefault
		nsOpts.AddOrReplace(define.NamespaceOption{
			Name: string(specs.NetworkNamespace),
		})
	case "host":
		netPolicy = define.NetworkEnabled
		nsOpts.AddOrReplace(define.NamespaceOption{
			Name: string(specs.NetworkNamespace),
			Host: true,
		})
	case "none":
		netPolicy = define.NetworkDisabled
		nsOpts.AddOrReplace(define.NamespaceOption{
			Name: string(specs.NetworkNamespace),
		})
	default:
		return nil, netPolicy, fmt.Errorf("unsupported network mode %q for the native Buildah backend (supported: default, host, none)", network)
	}

	return nsOpts, netPolicy, nil
}

func generateRunMounts(mounts []*instructions.Mount) []string {
	var runMounts []string

	for _, mount := range mounts {
		var options []string

		switch mount.Type {
		case instructions.MountTypeBind:
			options = append(
				options,
				fmt.Sprintf("type=%s", mount.Type),
				fmt.Sprintf("target=%s", mount.Target),
			)
			if mount.Source != "" {
				options = append(options, fmt.Sprintf("source=%s", mount.Source))
			}
			if mount.From != "" {
				options = append(options, fmt.Sprintf("from=%s", mount.From))
			}
			if mount.ReadOnly {
				options = append(options, "ro")
			} else {
				options = append(options, "rw")
			}
		case instructions.MountTypeCache:
			options = append(
				options,
				fmt.Sprintf("type=%s", mount.Type),
				fmt.Sprintf("target=%s", mount.Target),
			)
			if mount.CacheID != "" {
				options = append(options, fmt.Sprintf("id=%s", mount.CacheID))
			}
			if mount.ReadOnly {
				// Common Options:
				// · ro, read-only: (default true for `type=bind`, false for `type=tmpfs`, `type=cache`).
				// Options specific to cache:
				// · ro, readonly: read only cache if set.
				// rw is default, and if you specify it explicitly, it will not work
				// Ref: https://github.com/containers/buildah/blob/main/docs/buildah-run.1.md
				// possibly buildah bug
				options = append(options, "ro")
			}
			if mount.CacheSharing != "" {
				options = append(options, fmt.Sprintf("sharing=%s", mount.CacheSharing))
			}
			if mount.From != "" {
				options = append(options, fmt.Sprintf("from=%s", mount.From))
			}
			if mount.Source != "" {
				options = append(options, fmt.Sprintf("source=%s", mount.Source))
			}
			if mount.Mode != nil {
				options = append(options, fmt.Sprintf("mode=%#o", *mount.Mode))
			}
			if mount.UID != nil {
				options = append(options, fmt.Sprintf("uid=%d", *mount.UID))
			}
			if mount.GID != nil {
				options = append(options, fmt.Sprintf("gid=%d", *mount.GID))
			}
		case instructions.MountTypeTmpfs:
			options = append(
				options,
				fmt.Sprintf("type=%s", mount.Type),
				fmt.Sprintf("target=%s", mount.Target),
			)
		case instructions.MountTypeSecret:
			options = append(
				options,
				fmt.Sprintf("type=%s", mount.Type),
			)
			if mount.CacheID != "" {
				options = append(options, fmt.Sprintf("id=%s", mount.CacheID))
			}
			if mount.Target != "" {
				options = append(options, fmt.Sprintf("target=%s", mount.Target))
			}
			if mount.Required {
				options = append(options, "required=true")
			}
			if mount.Mode != nil {
				options = append(options, fmt.Sprintf("mode=%#o", *mount.Mode))
			}
			if mount.UID != nil {
				options = append(options, fmt.Sprintf("uid=%d", *mount.UID))
			}
			if mount.GID != nil {
				options = append(options, fmt.Sprintf("gid=%d", *mount.GID))
			}
		case instructions.MountTypeSSH:
			options = append(
				options,
				fmt.Sprintf("type=%s", mount.Type),
			)
			if mount.CacheID != "" {
				options = append(options, fmt.Sprintf("id=%s", mount.CacheID))
			}
			if mount.Target != "" {
				options = append(options, fmt.Sprintf("target=%s", mount.Target))
			}
			if mount.Required {
				options = append(options, "required=true")
			}
			if mount.Mode != nil {
				options = append(options, fmt.Sprintf("mode=%#o", *mount.Mode))
			}
			if mount.UID != nil {
				options = append(options, fmt.Sprintf("uid=%d", *mount.UID))
			}
			if mount.GID != nil {
				options = append(options, fmt.Sprintf("gid=%d", *mount.GID))
			}
		default:
			panic(fmt.Sprintf("unexpected mount type %q", mount.Type))
		}

		runMounts = append(runMounts, strings.Join(options, ","))
	}

	return runMounts
}

func generateContextDir(rawContextDir string, runMounts []*instructions.Mount) string {
	usesBuildContext := false
	for _, mount := range runMounts {
		if mount.Type == instructions.MountTypeBind && mount.From == "" {
			usesBuildContext = true
			break
		}
	}

	var contextDir string
	if !usesBuildContext && rawContextDir == "" {
		// Buildah API requires ContextDir even if not actually used. In this case we will pass a dummy value.
		contextDir = strconv.Itoa(rand.Int())
	} else {
		contextDir = rawContextDir
	}

	return contextDir
}

type lockedBuffer struct {
	mux    sync.Mutex
	buffer bytes.Buffer
}

var _ io.Writer = (*lockedBuffer)(nil)

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mux.Lock()
	defer b.mux.Unlock()

	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mux.Lock()
	defer b.mux.Unlock()

	return b.buffer.String()
}

// Stderr is captured into the buffer only when nothing else receives it, so the
// returned errors do not repeat output already streamed to the log. The caller
// passes nil when nothing would be shown, so stdout is dropped instead of leaking
// to the process stdout as buildah does for a nil writer.
func generateStdoutStderr(optionalLogWriter io.Writer) (io.Writer, io.Writer, *lockedBuffer) {
	stderrBuf := &lockedBuffer{}
	if optionalLogWriter != nil {
		return optionalLogWriter, optionalLogWriter, stderrBuf
	}

	return io.Discard, stderrBuf, stderrBuf
}

func wrapStderrError(msg string, stderrBuf *lockedBuffer, err error) error {
	stderr := stderrBuf.String()
	if stderr == "" {
		return fmt.Errorf("%s: %w", msg, err)
	}

	return fmt.Errorf("%s:\n%s\n%w", msg, stderr, err)
}

func prependShellToCommand(prependShell bool, shell, command []string, builder *buildah.Builder) []string {
	if !prependShell {
		return command
	}

	if len(shell) > 0 {
		command = append(shell, command...)
	} else if len(builder.Shell()) > 0 {
		command = append(builder.Shell(), command...)
	} else {
		command = append(DefaultShell, command...)
	}

	return command
}

func generateGlobalMounts(rawGlobalMounts []*specs.Mount) []specs.Mount {
	var globalMounts []specs.Mount
	for _, mount := range rawGlobalMounts {
		globalMounts = append(globalMounts, *mount)
	}

	return globalMounts
}

func getSSHAgentSock(sock string) []string {
	if len(sock) > 0 {
		return []string{sock}
	} else if sock == "" && ssh_agent.SSHAuthSock != "" {
		return []string{"default"}
	} else {
		return []string{}
	}
}

func mapImageReportsToPruneImagesReport(reports []*libimage.RemoveImageReport) PruneImagesReport {
	report := PruneImagesReport{
		ItemsDeleted: make([]string, 0, len(reports)),
	}

	for _, imageReport := range reports {
		if imageReport.Removed {
			report.ItemsDeleted = append(report.ItemsDeleted, imageReport.ID)
			report.SpaceReclaimed += uint64(imageReport.Size)
		}
	}

	return report
}

type fileRemoveOnClose struct {
	*os.File
}

// Close closes the file and removes it from the filesystem.
func (f *fileRemoveOnClose) Close() error {
	if err := f.File.Close(); err != nil {
		return fmt.Errorf("unable to close file %q: %w", f.Name(), err)
	}
	if os.Remove(f.Name()) != nil {
		return fmt.Errorf("unable to remove file %q", f.Name())
	}
	return nil
}

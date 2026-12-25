package docker_registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	dockerReference "github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/werf/logboek"
	registry_api "github.com/werf/werf/v3/pkg/docker_registry/api"
	"github.com/werf/werf/v3/pkg/docker_registry/container_registry_extensions"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/tmp_manager"
	"github.com/werf/werf/v3/pkg/werf"
)

type api struct {
	InsecureRegistry      bool
	SkipTlsVerifyRegistry bool

	insecureRegistryHosts map[string]bool
	insecureRegistryCIDRs []*net.IPNet

	httpTransport         http.RoundTripper
	insecureHttpTransport http.RoundTripper
	bearerTokens          *bearerTokenCache

	useLibraryTagsPageSize bool
}

type apiOptions struct {
	InsecureRegistry      bool
	SkipTlsVerifyRegistry bool
	RegistryMirrors       []string
	InsecureRegistryHosts []string
}

func newAPI(options apiOptions) *api {
	insecureHosts := make(map[string]bool)
	var insecureCIDRs []*net.IPNet

	normalizeHost := func(h string) string {
		h = strings.TrimPrefix(h, "https://")
		h = strings.TrimPrefix(h, "http://")
		h = strings.TrimSuffix(h, "/")
		return h
	}

	for _, h := range options.InsecureRegistryHosts {
		h = normalizeHost(h)
		_, cidr, err := net.ParseCIDR(h)
		if err == nil {
			insecureCIDRs = append(insecureCIDRs, cidr)
			continue
		}
		if h != "" {
			insecureHosts[h] = true
		}
	}

	return &api{
		InsecureRegistry:      options.InsecureRegistry,
		SkipTlsVerifyRegistry: options.SkipTlsVerifyRegistry,
		insecureRegistryHosts: insecureHosts,
		insecureRegistryCIDRs: insecureCIDRs,
		httpTransport:         newHttpTransport(options.SkipTlsVerifyRegistry),
		insecureHttpTransport: newHttpTransport(true),
		bearerTokens:          newBearerTokenCache(),
	}
}

func (api *api) isInsecureHost(host string) bool {
	if api.InsecureRegistry {
		return true
	}

	if api.insecureRegistryHosts[host] {
		return true
	}

	hostOnly := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostOnly = h
	}

	if hostOnly != host && api.insecureRegistryHosts[hostOnly] {
		return true
	}

	ip := net.ParseIP(hostOnly)
	if ip != nil {
		for _, cidr := range api.insecureRegistryCIDRs {
			if cidr.Contains(ip) {
				return true
			}
		}
	}

	return false
}

func (api *api) Tags(ctx context.Context, reference string, _ ...Option) ([]string, error) {
	return api.tags(ctx, reference)
}

func (api *api) tags(ctx context.Context, reference string) ([]string, error) {
	tags, err := api.list(ctx, reference)
	if err != nil {
		if IsStatusNotFoundErr(err) {
			return []string{}, nil
		}

		return nil, err
	}

	return tags, nil
}

func (api *api) tagImage(ctx context.Context, reference, tag string) error {
	ref, err := name.ParseReference(reference, api.parseReferenceOptionsForHost(reference)...)
	if err != nil {
		return fmt.Errorf("parsing reference %q: %w", reference, err)
	}

	desc, err := remote.Get(ref, api.defaultRemoteOptionsForHost(ctx, reference)...)
	if err != nil {
		return fmt.Errorf("getting reference %q: %w", reference, err)
	}

	dst := ref.Context().Tag(tag)

	return remote.Tag(dst, desc, api.defaultRemoteOptionsForHost(ctx, reference)...)
}

func (api *api) IsRepoImageExists(ctx context.Context, reference string) (bool, error) {
	if imgInfo, err := api.TryGetRepoImage(ctx, reference); err != nil {
		return false, err
	} else {
		return imgInfo != nil, nil
	}
}

func (api *api) tryGetRepoImage(ctx context.Context, reference, implementation string) (*image.Info, error) {
	if imgInfo, err := api.GetRepoImage(ctx, reference); err != nil {
		if implementation != "" {
			if IsQuayTagExpiredErr(err) && implementation != QuayImplementationName {
				logboek.Context(ctx).Error().LogF("WARNING: Detected error specific for quay container registry implementation!\n")
				logboek.Context(ctx).Error().LogF("WARNING: Use --repo-container-registry=quay option (or WERF_CONTAINER_REGISTRY env var)\n")
				logboek.Context(ctx).Error().LogF("WARNING:  to instruct werf to use quay driver.\n")
			}
		}
		if IsImageNotFoundError(err) || IsBrokenImageError(err) {
			// TODO: 1. make sure werf never ever creates rejected image records for name-unknown errors.
			// TODO: 2. werf-cleanup should remove broken images
			if debugDockerRegistry() {
				logboek.Context(ctx).Error().LogF("WARNING: Got an error when inspecting repo image %q: %s\n", reference, err)
			}
			return nil, nil
		}
		return imgInfo, err
	} else {
		return imgInfo, nil
	}
}

func (api *api) TryGetRepoImage(ctx context.Context, reference string) (*image.Info, error) {
	return api.tryGetRepoImage(ctx, reference, "")
}

func (api *api) GetRepoImage(ctx context.Context, reference string) (*image.Info, error) {
	desc, ref, err := api.getImageDesc(ctx, reference)
	if err != nil {
		return nil, err
	}

	referenceParts, err := api.parseReferenceParts(ref.Name())
	if err != nil {
		return nil, fmt.Errorf("unable to parse reference %q: %w", ref.Name(), err)
	}

	return api.getRepoImageByDesc(ctx, referenceParts.tag, desc, ref)
}

func (api *api) getRepoImageByDesc(ctx context.Context, originalTag string, desc *remote.Descriptor, ref name.Reference) (*image.Info, error) {
	referenceParts, err := api.parseReferenceParts(ref.Name())
	if err != nil {
		return nil, fmt.Errorf("unable to parse reference %q: %w", ref.Name(), err)
	}

	repoImage := &image.Info{
		Name:       ref.Name(),
		Repository: strings.Join([]string{referenceParts.registry, referenceParts.repository}, "/"),
		Tag:        originalTag,
	}

	if desc.MediaType.IsIndex() {
		repoImage.IsIndex = true

		ii, err := desc.ImageIndex()
		if err != nil {
			return nil, fmt.Errorf("error getting image index: %w", err)
		}

		digest, err := ii.Digest()
		if err != nil {
			return nil, fmt.Errorf("error getting image index digest: %w", err)
		}
		repoImage.ID = digest.String()
		repoImage.RepoDigest = fmt.Sprintf("%s@%s", image.NormalizeRepository(repoImage.Repository), digest.String())

		im, err := ii.IndexManifest()
		if err != nil {
			return nil, fmt.Errorf("error getting image manifest: %w", err)
		}

		for _, desc := range im.Manifests {
			subref := fmt.Sprintf("%s@%s", repoImage.Repository, desc.Digest)
			subdesc, r, err := api.getImageDesc(ctx, subref)
			if err != nil {
				return nil, fmt.Errorf("error getting image %s manifest: %w", subref, err)
			}

			subInfo, err := api.getRepoImageByDesc(ctx, originalTag, subdesc, r)
			if err != nil {
				return nil, fmt.Errorf("error getting image %s descriptor: %w", subref, err)
			}
			repoImage.Index = append(repoImage.Index, subInfo)
		}
	} else {
		imageInfo, err := desc.Image()
		if err != nil {
			return nil, fmt.Errorf("error getting image manifest: %w", err)
		}

		digest, err := imageInfo.Digest()
		if err != nil {
			return nil, err
		}
		repoImage.RepoDigest = fmt.Sprintf("%s@%s", image.NormalizeRepository(repoImage.Repository), digest.String())

		manifest, err := imageInfo.Manifest()
		if err != nil {
			return nil, err
		}
		repoImage.ID = manifest.Config.Digest.String()
		if manifest.Config.Size <= 0 {
			return nil, fmt.Errorf("%s: image %s config %s has invalid size %d", transport.ManifestInvalidErrorCode, ref.Name(), manifest.Config.Digest, manifest.Config.Size)
		}

		configFile, err := imageInfo.ConfigFile()
		if err != nil {
			return nil, err
		}
		repoImage.Labels = configFile.Config.Labels
		repoImage.OnBuild = configFile.Config.OnBuild
		repoImage.Env = configFile.Config.Env
		repoImage.SetCreatedAtUnix(configFile.Created.Unix())
		repoImage.Volumes = configFile.Config.Volumes

		var totalSize int64
		if layers, err := imageInfo.Layers(); err != nil {
			return nil, err
		} else {
			for _, l := range layers {
				if lSize, err := l.Size(); err != nil {
					return nil, err
				} else {
					totalSize += lSize
				}
			}
		}
		repoImage.Size = totalSize
	}

	return repoImage, nil
}

func (api *api) list(ctx context.Context, reference string) ([]string, error) {
	repo, err := name.NewRepository(reference, api.newRepositoryOptionsForHost(reference)...)
	if err != nil {
		return nil, fmt.Errorf("parsing repo %q: %w", reference, err)
	}

	registryHost := strings.ToLower(repo.RegistryStr())
	pageSize, err := tagsPageSizeForRegistryHost(registryHost, api.useLibraryTagsPageSize)
	if err != nil {
		return nil, err
	}

	listOptions := func(pageSize int) []remote.Option {
		options := api.defaultRemoteOptionsForHost(ctx, reference)
		if pageSize != libraryTagsPageSize {
			options = append(options, remote.WithPageSize(pageSize))
		}
		return options
	}

	tags, err := remote.List(repo, listOptions(pageSize)...)
	if err == nil {
		return tags, nil
	}

	if pageSize == libraryTagsPageSize || !isTagsPageSizeRejectedErr(err) {
		return nil, fmt.Errorf("reading tags for %q: %w", repo, err)
	}

	tags, err = remote.List(repo, listOptions(libraryTagsPageSize)...)
	if err != nil {
		return nil, fmt.Errorf("reading tags for %q with the page size of the client library: %w", repo, err)
	}

	libraryTagsPageSizeHosts.Store(registryHost, struct{}{})

	return tags, nil
}

func (api *api) deleteImageByReference(ctx context.Context, reference string) error {
	r, err := name.ParseReference(reference, api.parseReferenceOptionsForHost(reference)...)
	if err != nil {
		return fmt.Errorf("parsing reference %q: %w", reference, err)
	}

	if err := remote.Delete(r, api.defaultRemoteOptionsForHost(ctx, reference)...); err != nil {
		return fmt.Errorf("deleting image %q: %w", r, err)
	}

	return nil
}

func (api *api) deleteImageByTag(ctx context.Context, reference string) error {
	r, err := name.NewTag(reference, api.parseReferenceOptions()...)
	if err != nil {
		return fmt.Errorf("parsing tag reference %q: %w", reference, err)
	}

	if err := remote.Delete(r, api.defaultRemoteOptions(ctx, reference)...); err != nil {
		return fmt.Errorf("deleting tag %q: %w", r, err)
	}

	return nil
}

func (api *api) MutateAndPushImage(ctx context.Context, sourceReference, destinationReference string, opts ...registry_api.MutateOption) error {
	return api.mutateAndPushImage(ctx, sourceReference, destinationReference, opts...)
}

func (api *api) mutateAndPushImage(ctx context.Context, sourceReference, destinationReference string, opts ...registry_api.MutateOption) error {
	dstRef, err := name.ParseReference(destinationReference, api.parseReferenceOptionsForHost(destinationReference)...)
	if err != nil {
		return fmt.Errorf("parsing reference %q: %w", destinationReference, err)
	}
	_, isDstDigest := dstRef.(name.Digest)

	desc, _, err := api.getImageDesc(ctx, sourceReference)
	if err != nil {
		return fmt.Errorf("error reading image %q: %w", sourceReference, err)
	}
	var (
		newImage interface{}
		dest     name.Reference
	)
	// mutate image or index
	switch {
	case desc.MediaType.IsIndex():
		index, err := desc.ImageIndex()
		if err != nil {
			return fmt.Errorf("getting image index: %w", err)
		}
		newImage, dest, err = registry_api.MutateImageOrIndex(ctx, registry_api.MutateImageOrIndexOpts{
			ImageOrIndex:      index,
			Dest:              dstRef,
			IsDestRefByDigest: isDstDigest,
			MutateOptions:     opts,
		})
		if err != nil {
			return fmt.Errorf("error mutating image index: %w", err)
		}
	case desc.MediaType.IsImage():
		img, err := desc.Image()
		if err != nil {
			return fmt.Errorf("error getting image manifest: %w", err)
		}
		newImage, dest, err = registry_api.MutateImageOrIndex(ctx, registry_api.MutateImageOrIndexOpts{
			ImageOrIndex:      img,
			Dest:              dstRef,
			IsDestRefByDigest: isDstDigest,
			MutateOptions:     opts,
		})
		if err != nil {
			return fmt.Errorf("error mutating image manifest: %w", err)
		}
	default:
		return fmt.Errorf("unsupported media type %q: %w", desc.MediaType, err)
	}

	// push mutated image or index
	if err := api.writeToRemote(ctx, dest, newImage); err != nil {
		return fmt.Errorf("unable to write image: %w", err)
	}

	return nil
}

func (api *api) CopyImage(ctx context.Context, sourceReference, destinationReference string, _ CopyImageOptions) error {
	dstRef, err := name.ParseReference(destinationReference, api.parseReferenceOptionsForHost(destinationReference)...)
	if err != nil {
		return fmt.Errorf("parsing reference %q: %w", destinationReference, err)
	}
	desc, _, err := api.getImageDesc(ctx, sourceReference)
	if err != nil {
		return fmt.Errorf("unable to get image %s: %w", sourceReference, err)
	}
	switch {
	case desc.MediaType.IsIndex():
		ii, err := desc.ImageIndex()
		if err != nil {
			return fmt.Errorf("getting image index %s: %w", sourceReference, err)
		}
		digest, err := ii.Digest()
		if err != nil {
			return fmt.Errorf("getting image index %s digest: %w", sourceReference, err)
		}
		logboek.Context(ctx).Debug().LogF("-- CopyImage writing index ref:%q digest:%q\n", dstRef, digest)
		if err := api.writeToRemote(ctx, dstRef, ii); err != nil {
			return fmt.Errorf("unable to write %s: %w", dstRef, err)
		}
	case desc.MediaType.IsImage():
		img, err := desc.Image()
		if err != nil {
			return fmt.Errorf("getting image manifest %s: %w", sourceReference, err)
		}
		digest, err := img.Digest()
		if err != nil {
			return fmt.Errorf("getting image %s digest: %w", sourceReference, err)
		}
		logboek.Context(ctx).Debug().LogF("-- CopyImage writing image ref:%q digest:%q\n", dstRef, digest)
		if err := api.writeToRemote(ctx, dstRef, img); err != nil {
			return fmt.Errorf("unable to write %s: %w", dstRef, err)
		}
	default:
		return fmt.Errorf("unsupported media type %q: %w", desc.MediaType, err)
	}
	return nil
}

type PushImageOptions struct {
	LayerCompression image.LayerCompression
	Labels           map[string]string
	// ManifestFormat defaults to container_registry_extensions.ManifestFormatDocker.
	ManifestFormat container_registry_extensions.ManifestFormat
}

func (api *api) PushImage(ctx context.Context, reference string, opts *PushImageOptions) error {
	return api.pushWithRetry(ctx, func() error {
		return api.pushImage(ctx, reference, opts)
	})
}

func (api *api) pushImage(ctx context.Context, reference string, opts *PushImageOptions) error {
	ref, err := name.ParseReference(reference, api.parseReferenceOptionsForHost(reference)...)
	if err != nil {
		return fmt.Errorf("parsing reference %q: %w", reference, err)
	}

	labels := map[string]string{}
	format := container_registry_extensions.ManifestFormatDocker
	var layerCompression image.LayerCompression
	if opts != nil {
		labels = opts.Labels
		layerCompression = opts.LayerCompression
		if opts.ManifestFormat != "" {
			format = opts.ManifestFormat
		}
	}
	img, err := container_registry_extensions.NewManifestOnlyImage(ctx, labels, format, layerCompression)
	if err != nil {
		return fmt.Errorf("create manifest image for %s: %w", reference, err)
	}

	if err := api.writeToRemote(ctx, ref, img); err != nil {
		return fmt.Errorf("write to the remote %s have failed: %w", ref.String(), err)
	}

	return nil
}

func (api *api) getImageDesc(ctx context.Context, reference string) (*remote.Descriptor, name.Reference, error) {
	ref, err := name.ParseReference(reference, api.parseReferenceOptionsForHost(reference)...)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing reference %q: %w", reference, err)
	}

	desc, err := remote.Get(ref, api.defaultRemoteOptionsForHost(ctx, reference)...)
	if err != nil {
		return nil, nil, fmt.Errorf("getting %s: %w", ref, err)
	}
	return desc, ref, nil
}

func (api *api) newRepositoryOptionsForHost(reference string) []name.Option {
	return api.parseReferenceOptionsForHost(reference)
}

func (api *api) parseReferenceOptions() []name.Option {
	var options []name.Option
	options = append(options, name.WeakValidation)

	if api.InsecureRegistry {
		options = append(options, name.Insecure)
	}

	return options
}

func (api *api) defaultRemoteOptions(ctx context.Context, reference string) []remote.Option {
	return []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithTransport(newBearerTokenTransport(api.httpTransport, api.bearerTokens, api.extractRegistryHost(reference), api.SkipTlsVerifyRegistry)),
		remote.WithUserAgent(werf.UserAgent),
	}
}

func (api *api) defaultRemoteOptionsForHost(ctx context.Context, reference string) []remote.Option {
	if api.InsecureRegistry || api.SkipTlsVerifyRegistry {
		return api.defaultRemoteOptions(ctx, reference)
	}

	if api.shouldUseInsecureRegistry(reference) {
		return []remote.Option{
			remote.WithContext(ctx),
			remote.WithAuthFromKeychain(authn.DefaultKeychain),
			remote.WithTransport(newBearerTokenTransport(api.insecureHttpTransport, api.bearerTokens, api.extractRegistryHost(reference), true)),
			remote.WithUserAgent(werf.UserAgent),
		}
	}

	return api.defaultRemoteOptions(ctx, reference)
}

func (api *api) shouldUseInsecureRegistry(reference string) bool {
	if api.InsecureRegistry {
		return true
	}

	registryHost := api.extractRegistryHost(reference)
	return registryHost != "" && api.isInsecureHost(registryHost)
}

func (api *api) extractRegistryHost(reference string) string {
	if ref, err := name.ParseReference(reference, name.WeakValidation, name.Insecure); err == nil {
		return ref.Context().RegistryStr()
	}
	if repo, err := name.NewRepository(reference, name.WeakValidation, name.Insecure); err == nil {
		return repo.RegistryStr()
	}
	return ""
}

func (api *api) parseReferenceOptionsForHost(reference string) []name.Option {
	options := api.parseReferenceOptions()

	if api.shouldUseInsecureRegistry(reference) {
		options = append(options, name.Insecure)
	}

	return options
}

type referenceParts struct {
	registry   string
	repository string
	tag        string
	digest     string
}

func (api *api) parseReferenceParts(reference string) (referenceParts, error) {
	parsedReference, err := name.ParseReference(reference, api.parseReferenceOptionsForHost(reference)...)
	if err != nil {
		return referenceParts{}, err
	}

	// res[0] full match
	// res[1] repository
	// res[2] tag
	// res[3] digest
	res := dockerReference.ReferenceRegexp.FindStringSubmatch(reference)
	if len(res) != 4 {
		return referenceParts{}, fmt.Errorf("unexpected reference %q", reference)
	}

	referenceParts := referenceParts{}
	referenceParts.registry = parsedReference.Context().RegistryStr()
	referenceParts.repository = parsedReference.Context().RepositoryStr()
	referenceParts.tag = res[2]
	if referenceParts.tag == "" {
		referenceParts.tag = name.DefaultTag
	}
	referenceParts.digest = res[3]

	return referenceParts, nil
}

func (api *api) PushImageArchive(ctx context.Context, archiveOpener ArchiveOpener, reference string) error {
	tag, err := name.NewTag(reference, api.parseReferenceOptionsForHost(reference)...)
	if err != nil {
		return fmt.Errorf("unable to parse reference %q: %w", reference, err)
	}

	isIndex, err := isIndexArchive(archiveOpener)
	if err != nil {
		return fmt.Errorf("unable to detect archive format: %w", err)
	}

	var imageOrIndex interface{}
	if isIndex {
		dir, err := tmp_manager.TempDir(indexArchiveTmpDirPattern)
		if err != nil {
			return fmt.Errorf("unable to create temp dir: %w", err)
		}
		defer removeIndexArchiveTmpDir(ctx, dir)

		imageOrIndex, err = readIndexArchive(archiveOpener, dir)
		if err != nil {
			return fmt.Errorf("unable to read image index archive: %w", err)
		}
	} else {
		imageOrIndex, err = tarball.Image(archiveOpener.Open, nil)
		if err != nil {
			return fmt.Errorf("unable to open tarball image: %w", err)
		}
	}

	return api.pushWithRetry(ctx, func() error {
		if err := api.writeToRemote(ctx, tag, imageOrIndex); err != nil {
			if isIndex && errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("a layer of image index %s is neither in the archive nor in the repo: %w", tag.String(), err)
			}
			return fmt.Errorf("write to the remote %s have failed: %w", tag.String(), err)
		}
		return nil
	})
}

func (api *api) pushWithRetry(ctx context.Context, pusher func() error) error {
	const retriesLimit = 5
	var err error

attemptLoop:
	for attempt := 1; attempt <= retriesLimit; attempt++ {
		err = pusher()
		if err != nil {
			for _, substr := range []string{
				"REDACTED: UNKNOWN",
				"http2: server sent GOAWAY and closed the connection",
				"http2: Transport received Server's graceful shutdown GOAWAY",
			} {
				if strings.Contains(err.Error(), substr) {
					seconds := rand.Intn(5) + 1

					msg := fmt.Sprintf("Retrying publishing in %d seconds (%d/%d) ...\n", seconds, attempt, retriesLimit)
					logboek.Context(ctx).Warn().LogLn(msg)

					time.Sleep(time.Duration(seconds) * time.Second)
					continue attemptLoop
				}
			}

			return err
		}

		return nil
	}

	return fmt.Errorf("retries limit reached: %w", err)
}

func (api *api) writeToRemote(ctx context.Context, ref name.Reference, imageOrIndex interface{}) error {
	return logboek.Context(ctx).Info().LogProcess("Pushing reference %s to remote repo", ref).DoError(func() error {
		c := make(chan v1.Update, 200)

		remoteOpts := append(api.defaultRemoteOptionsForHost(ctx, ref.String()), remote.WithProgress(c))
		switch i := imageOrIndex.(type) {
		case v1.Image:
			go remote.Write(ref, i, remoteOpts...)
		case v1.ImageIndex:
			go remote.WriteIndex(ref, i, remoteOpts...)
		default:
			panic(fmt.Sprintf("unexpected object type %#v", i))
		}

		for upd := range c {
			switch {
			case upd.Error != nil:
				return fmt.Errorf("error pushing image: %w", upd.Error)
			default:
				if debugDockerRegistry() {
					logboek.Context(ctx).Debug().LogF("(%d/%d) pushing image %s is in progress\n", upd.Complete, upd.Total, ref.String())
				}
			}
		}
		return nil
	})
}

func (api *api) PullImageArchive(ctx context.Context, archiveWriter io.Writer, reference string, archivedLayers ArchivedLayers) error {
	ref, err := name.ParseReference(reference, api.parseReferenceOptionsForHost(reference)...)
	if err != nil {
		return fmt.Errorf("unable to parse reference %q: %w", reference, err)
	}

	desc, err := remote.Get(ref, api.defaultRemoteOptionsForHost(ctx, reference)...)
	if err != nil {
		return fmt.Errorf("getting reference %q: %w", reference, err)
	}

	if desc.MediaType.IsIndex() {
		index, err := desc.ImageIndex()
		if err != nil {
			return fmt.Errorf("unable to resolve image index for reference %q: %w", reference, err)
		}
		if err := writeIndexArchive(ctx, index, archiveWriter, archivedLayers); err != nil {
			return fmt.Errorf("unable to save image index %q to an archive: %w", reference, err)
		}
		return nil
	}

	img, err := desc.Image()
	if err != nil {
		return fmt.Errorf("unable to resolve image manifest for reference %q: %w", reference, err)
	}

	// The docker archive format has no media types: tarball.Image() reports every layer of a
	// restored archive as a gzipped docker layer, which would turn zstd layers into a broken image
	// and silently compress uncompressed ones.
	manifest, err := img.Manifest()
	if err != nil {
		return fmt.Errorf("unable to read image manifest for reference %q: %w", reference, err)
	}
	uncompressed := 0
	for _, layer := range manifest.Layers {
		switch layer.MediaType {
		case types.OCILayerZStd:
			return fmt.Errorf("unable to save image %q to a docker archive: zstd-compressed layers are not supported by this format, copy the image directly between registries or rebuild it with gzip compression", reference)
		case types.DockerUncompressedLayer, types.OCIUncompressedLayer:
			if layer.MediaType != types.DockerUncompressedLayer || manifest.MediaType != types.DockerManifestSchema2 {
				return fmt.Errorf("unable to save image %q to a docker archive: uncompressed layers would be published gzip-compressed when the archive is restored, copy the image directly between registries or rebuild it with gzip compression", reference)
			}
			uncompressed++
		}
	}
	if uncompressed > 0 {
		// Older Buildah caches can contain raw Docker layers even without compression settings.
		// The archive reader detects compression once for all layers, so a mixed image is unsafe.
		if uncompressed != len(manifest.Layers) {
			return fmt.Errorf("unable to save image %q to a docker archive: mixed compressed and uncompressed layers cannot be restored safely, copy the image directly between registries", reference)
		}
		logboek.Context(ctx).Warn().LogF("Restoring Docker image %q from this archive will gzip its uncompressed layers.\n", reference)
	} else {
		for _, layer := range manifest.Layers {
			archivedLayers[layer.Digest] = struct{}{}
		}
	}

	c := make(chan v1.Update, 200)

	go tarball.Write(ref, img, archiveWriter, tarball.WithProgress(c))

	for upd := range c {
		switch {
		case upd.Error != nil && errors.Is(upd.Error, io.EOF):
			logboek.Context(ctx).Debug().LogF("(%d/%d) done pulling image %s to archive\n", upd.Complete, upd.Total, reference)
			return nil
		case upd.Error != nil:
			return fmt.Errorf("error receiving image data: %w", upd.Error)
		default:
			if debugDockerRegistry() {
				logboek.Context(ctx).Debug().LogF("(%d/%d) pulling image %s is in progress\n", upd.Complete, upd.Total, reference)
			}
		}
	}

	return nil
}

func (api *api) PushManifestList(ctx context.Context, reference string, opts ManifestListOptions) error {
	if len(opts.Manifests) == 0 {
		panic("unexpected empty manifests list")
	}

	manifestListRef, err := name.ParseReference(reference, api.parseReferenceOptionsForHost(reference)...)
	if err != nil {
		return fmt.Errorf("unable to parse reference %q: %w", reference, err)
	}

	// FIXME(multiarch): Check manifest list already exists and do not republish in this case.
	// FIXME(multiarch): If custom tag, then we should check by digest => we need to get each manifest from registry.
	// FIXME(multiarch): If checksum tag, then we could simply check existing.
	// FIXME(multiarch): ^^ This behavior should be controlled by an option.

	adds := make([]mutate.IndexAddendum, 0, len(opts.Manifests))

	for _, info := range opts.Manifests {
		ref, err := name.ParseReference(info.Name, api.parseReferenceOptionsForHost(info.Name)...)
		if err != nil {
			return fmt.Errorf("unable to parse reference %q: %w", info.Name, err)
		}

		// FIXME(multiarch): Optimize: do not get manifest, save v1.Image into the image.Info (optional)
		// FIXME(multiarch): add platform to image.Info.
		var pl *v1.Platform
		var desc *remote.Descriptor
		var img v1.Image
		for _, p := range opts.Platforms {
			pl, err = v1.ParsePlatform(p)
			if err != nil {
				return fmt.Errorf("unable to parse platform %q: %w", p, err)
			}

			options := append(api.defaultRemoteOptionsForHost(ctx, info.Name), remote.WithPlatform(*pl))
			desc, err = remote.Get(ref, options...)
			if err != nil {
				return fmt.Errorf("unable to get manifest of %q: %w", info.Name, err)
			}

			img, err = desc.Image()
			if err == nil {
				break
			}
		}
		if err != nil {
			return fmt.Errorf("unable to get image descriptor of %q: %w", info.Name, err)
		}

		cf, err := img.ConfigFile()
		if err != nil {
			return fmt.Errorf("unable to get config file of %q: %w", info.Name, err)
		}
		newdesc, err := partial.Descriptor(img)
		if err != nil {
			return fmt.Errorf("unable to create image descriptor of %q: %w", info.Name, err)
		}
		newdesc.Platform = cf.Platform()
		if len(opts.Annotations) > 0 {
			// An annotated index entry must not repeat the child manifest annotations.
			newdesc.Annotations = nil
		}

		adds = append(adds, mutate.IndexAddendum{
			Add:        img,
			Descriptor: *newdesc,
		})
	}

	// TODO(multiarch): research whether we could use digest-only manifest writing mode
	// digest, err := ii.Digest()
	// if err != nil {
	// 	return fmt.Errorf("unable to calculate manifest list digest: %w", err)
	// }
	//  if _, ok := ref.(name.Digest); ok {
	// 		ref = ref.Context().Digest(digest.String())
	// }

	ii := mutate.IndexMediaType(empty.Index, types.DockerManifestList)
	if len(opts.Annotations) > 0 {
		ii = mutate.IndexMediaType(ii, types.OCIImageIndex)
		ii = mutate.Annotations(ii, opts.Annotations).(v1.ImageIndex)
	}
	ii, err = registry_api.AppendManifests(ctx, ii, adds)
	if err != nil {
		return fmt.Errorf("append manifests to %q: %w", reference, err)
	}

	digest, err := ii.Digest()
	if err != nil {
		return fmt.Errorf("error getting image index digest: %w", err)
	}
	logboek.Context(ctx).Debug().LogF("-- PushManifestList ref:%q digest:%q\n", manifestListRef, digest)

	if err := api.writeToRemote(ctx, manifestListRef, ii); err != nil {
		return fmt.Errorf("unable to write manifest %q: %w", manifestListRef, err)
	}
	return nil
}

func ValidateRepositoryReference(reference string) error {
	reg := regexp.MustCompile(`^` + dockerReference.NameRegexp.String() + `$`)
	if !reg.MatchString(reference) {
		return fmt.Errorf("invalid repository address %q", reference)
	}

	return nil
}

func IsStatusNotFoundErr(err error) bool {
	var transportError *transport.Error
	if errors.As(err, &transportError) && transportError.StatusCode == 404 {
		return true
	}

	return false
}

func IsStatusForbiddenErr(err error) bool {
	var transportError *transport.Error
	if errors.As(err, &transportError) && transportError.StatusCode == http.StatusForbidden {
		return true
	}

	return false
}

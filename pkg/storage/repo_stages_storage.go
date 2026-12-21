package storage

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/platforms"
	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/docker_registry"
	"github.com/werf/werf/v3/pkg/docker_registry/api"
	"github.com/werf/werf/v3/pkg/docker_registry/container_registry_extensions"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/opstats"
	"github.com/werf/werf/v3/pkg/slug"
)

const (
	RepoStage_ImageFormatWithCreationTs = "%s:%s-%d"
	RepoStage_ImageFormat               = "%s:%s"

	RepoManagedImageRecord_ImageTagPrefix  = "managed-image-"
	RepoManagedImageRecord_ImageNameFormat = "%s:managed-image-%s"

	RepoRejectedStageImageRecord_ImageTagSuffix  = "-rejected"
	RepoRejectedStageImageRecord_ImageNameFormat = "%s:%s-%d-rejected"

	RepoImageMetadataByCommitRecord_ImageTagPrefix = "meta-"
	RepoImageMetadataByCommitRecord_TagFormat      = "meta-%s_%s_%s"

	RepoCustomTagMetadata_ImageTagPrefix  = "custom-tag-meta-"
	RepoCustomTagMetadata_ImageNameFormat = "%s:custom-tag-meta-%s"

	RepoClientIDRecord_ImageTagPrefix  = "client-id-"
	RepoClientIDRecord_ImageNameFormat = "%s:client-id-%s-%d"

	RepoSyncServerRecord_ImageTagPrefix  = "sync-server"
	RepoSyncServerRecord_ImageNameFormat = "%s:sync-server"

	RepoSyncServerRecord_LabelAddress   = "syncserver"
	RepoSyncServerRecord_LabelTimestamp = "syncservertimestamp"

	UnexpectedTagFormatErrorPrefix = "unexpected tag format"

	RepoCleanUpRecord_ImageTagPrefix  = "cleanup"
	RepoCleanUpRecord_ImageNameFormat = "%s:cleanup"
	RepoCleanUpRecord_LabelTimestamp  = "lastcleanuptimestamp"
)

func getDigestAndCreationTsFromRepoStageImageTag(repoStageImageTag string) (string, int64, error) {
	parts := strings.SplitN(repoStageImageTag, "-", 2)

	if len(parts) == 1 {
		if len(parts[0]) != 56 {
			return "", 0, fmt.Errorf("%s: sha3-224 hash expected, got %q", UnexpectedTagFormatErrorPrefix, parts[0])
		}
		return parts[0], 0, nil
	} else if len(parts) != 2 {
		return "", 0, fmt.Errorf("%s %s", UnexpectedTagFormatErrorPrefix, repoStageImageTag)
	}

	if creationTs, err := image.ParseCreationTs(parts[1]); err != nil {
		return "", 0, fmt.Errorf("%s %s: unable to parse unique id %s as timestamp: %w", UnexpectedTagFormatErrorPrefix, repoStageImageTag, parts[1], err)
	} else {
		return parts[0], creationTs, nil
	}
}

func isUnexpectedTagFormatError(err error) bool {
	return strings.HasPrefix(err.Error(), UnexpectedTagFormatErrorPrefix)
}

type RepoStagesStorage struct {
	RepoAddress      string
	DockerRegistry   docker_registry.Interface
	ContainerBackend container_backend.ContainerBackend

	warnMetaTagsOverflowOnce sync.Map // map[storage.RepoAddress]*sync.Once

	cleanupDisabled                bool
	gitHistoryBasedCleanupDisabled bool
	skipMetaCheck                  bool

	// A stage tag is in at most one of these maps, with the latest observation of the stage, see
	// NewStageObservation: the end of its publication or the start of a read. A later observation
	// replaces an earlier one, and an earlier one that arrives late is ignored. Tags of stages found
	// unavailable are left out of every tags listing, including one started before.
	stageTagsMu          sync.RWMutex
	stageTagsAvailable   map[string]uint64
	stageTagsUnavailable map[string]uint64
}

type NewRepoStagesStorageOptions struct {
	RepoAddress                    string
	ContainerBackend               container_backend.ContainerBackend
	DockerRegistry                 docker_registry.Interface
	CleanupDisabled                bool
	GitHistoryBasedCleanupDisabled bool
	SkipMetaCheck                  bool
}

func NewRepoStagesStorage(opts *NewRepoStagesStorageOptions) *RepoStagesStorage {
	return &RepoStagesStorage{
		RepoAddress:                    opts.RepoAddress,
		DockerRegistry:                 opts.DockerRegistry,
		ContainerBackend:               opts.ContainerBackend,
		cleanupDisabled:                opts.CleanupDisabled,
		gitHistoryBasedCleanupDisabled: opts.GitHistoryBasedCleanupDisabled,
		skipMetaCheck:                  opts.SkipMetaCheck,
	}
}

func (storage *RepoStagesStorage) ConstructStageImageName(_, digest string, creationTs int64) string {
	if creationTs == 0 {
		return fmt.Sprintf(RepoStage_ImageFormat, storage.RepoAddress, digest)
	}
	return fmt.Sprintf(RepoStage_ImageFormatWithCreationTs, storage.RepoAddress, digest, creationTs)
}

func (storage *RepoStagesStorage) GetStagesIDs(ctx context.Context, _ string, opts ...Option) ([]image.StageID, error) {
	var res []image.StageID

	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to fetch tags for repo %q: %w", storage.RepoAddress, err)
	}

	logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetStagesIDs fetched %d tags for %q\n", len(tags), storage.RepoAddress)

	for _, tag := range tags {
		isRegularStage := (len(tag) == 70 && len(strings.Split(tag, "-")) == 2) // 2604b86b2c7a1c6d19c62601aadb19e7d5c6bb8f17bc2bf26a390ea7-1611836746968
		isMultiplatformStage := (len(tag) == 56)                                // 2604b86b2c7a1c6d19c62601aadb19e7d5c6bb8f17bc2bf26a390ea7
		if !isRegularStage && !isMultiplatformStage {
			continue
		}

		if strings.HasPrefix(tag, RepoManagedImageRecord_ImageTagPrefix) || strings.HasPrefix(tag, RepoImageMetadataByCommitRecord_ImageTagPrefix) || strings.HasSuffix(tag, RepoRejectedStageImageRecord_ImageTagSuffix) {
			continue
		}

		if digest, creationTs, err := getDigestAndCreationTsFromRepoStageImageTag(tag); err != nil {
			if isUnexpectedTagFormatError(err) {
				logboek.Context(ctx).Debug().LogLn(err.Error())
				continue
			}
			return nil, err
		} else {
			res = append(res, *image.NewStageID(digest, creationTs))

			if debugStagesStorage() {
				logboek.Context(ctx).Debug().LogF("Selected stage by digest %q creation timestamp %d\n", digest, creationTs)
			}
		}
	}

	return res, nil
}

func (storage *RepoStagesStorage) ExportStage(ctx context.Context, stageDesc *image.StageDesc, destinationReference string, mutateConfigFunc func(config v1.Config) (v1.Config, error)) error {
	return storage.DockerRegistry.MutateAndPushImage(ctx, stageDesc.Info.Name, destinationReference, api.WithConfigMutation(mutateExportStageConfig(mutateConfigFunc)))
}

func mutateExportStageConfig(mutateConfigFunc func(config v1.Config) (v1.Config, error)) func(ctx context.Context, config v1.Config) (v1.Config, error) {
	return func(ctx context.Context, config v1.Config) (v1.Config, error) {
		for name := range config.Labels {
			if strings.HasPrefix(name, image.WerfLabelPrefix) {
				delete(config.Labels, name)
			}
		}

		if mutateConfigFunc != nil {
			return mutateConfigFunc(config)
		}

		return config, nil
	}
}

func (storage *RepoStagesStorage) DeleteStage(ctx context.Context, stageDesc *image.StageDesc, _ DeleteImageOptions) error {
	if err := storage.DockerRegistry.DeleteRepoImage(ctx, stageDesc.Info); err != nil {
		return fmt.Errorf("unable to remove repo image %s: %w", stageDesc.Info.Name, err)
	}
	return nil
}

func (storage *RepoStagesStorage) deleteRejectedImageRecord(ctx context.Context, digest string, creationTs int64) error {
	rejectedImageName := makeRepoRejectedStageImageRecord(storage.RepoAddress, digest, creationTs)
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.deleteRejectedImageRecord full image name: %s\n", rejectedImageName)
	}

	rejectedImgInfo, err := storage.DockerRegistry.TryGetRepoImage(ctx, rejectedImageName)
	if err != nil {
		return fmt.Errorf("unable to get rejected image record %q: %w", rejectedImageName, err)
	}
	if rejectedImgInfo == nil {
		return nil
	}

	if err := storage.DockerRegistry.DeleteRepoImage(ctx, rejectedImgInfo); err != nil {
		return fmt.Errorf("unable to remove rejected image record %q: %w", rejectedImageName, err)
	}
	return nil
}

func (storage *RepoStagesStorage) deleteRepoImageWithBrokenFallback(ctx context.Context, imgInfo *image.Info, fullImageName string) error {
	origErr := storage.DockerRegistry.DeleteRepoImage(ctx, imgInfo)
	if origErr == nil {
		return nil
	}
	if !docker_registry.IsBrokenImageError(origErr) {
		return origErr
	}

	logboek.Context(ctx).Warn().LogF("WARNING: Image %q is broken (%s); overwriting with dummy image before retrying delete\n", fullImageName, origErr)

	if pushErr := storage.DockerRegistry.PushImage(ctx, fullImageName, &docker_registry.PushImageOptions{}); pushErr != nil {
		return fmt.Errorf("unable to overwrite broken image %q with dummy: %w (original delete error: %s)", fullImageName, pushErr, origErr)
	}

	freshInfo, getErr := storage.DockerRegistry.TryGetRepoImage(ctx, fullImageName)
	if getErr != nil {
		return fmt.Errorf("unable to refresh image info %q after dummy overwrite: %w (original delete error: %s)", fullImageName, getErr, origErr)
	}
	if freshInfo == nil {
		logboek.Context(ctx).Debug().LogF("-- deleteRepoImageWithBrokenFallback: image %q vanished after dummy push, treating as deleted\n", fullImageName)
		return nil
	}

	if retryErr := storage.DockerRegistry.DeleteRepoImage(ctx, freshInfo); retryErr != nil {
		return fmt.Errorf("unable to delete image %q after dummy overwrite: %w (original delete error: %s)", fullImageName, retryErr, origErr)
	}
	return nil
}

var rejectedStageTagRegexp = regexp.MustCompile(`^([0-9a-f]{56})-([0-9]+)-rejected$`)

func (storage *RepoStagesStorage) GetRejectedStageIDs(ctx context.Context, opts ...Option) ([]image.StageID, error) {
	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to fetch tags for repo %q: %w", storage.RepoAddress, err)
	}

	var res []image.StageID
	for _, tag := range tags {
		match := rejectedStageTagRegexp.FindStringSubmatch(tag)
		if match == nil {
			if strings.HasSuffix(tag, RepoRejectedStageImageRecord_ImageTagSuffix) {
				if debugStagesStorage() {
					logboek.Context(ctx).Debug().LogF("Skipping tag %q: does not match werf rejected-stage format\n", tag)
				}
			}
			continue
		}

		creationTs, err := image.ParseCreationTs(match[2])
		if err != nil {
			if debugStagesStorage() {
				logboek.Context(ctx).Debug().LogF("Skipping rejected tag %q: cannot parse creation timestamp %q: %s\n", tag, match[2], err)
			}
			continue
		}

		res = append(res, *image.NewStageID(match[1], creationTs))
	}

	return res, nil
}

func (storage *RepoStagesStorage) DeleteRejectedStageImage(ctx context.Context, stageID image.StageID, _ DeleteImageOptions) error {
	stageName := storage.ConstructStageImageName("", stageID.Digest, stageID.CreationTs)
	stageImgInfo, err := storage.DockerRegistry.TryGetRepoImage(ctx, stageName)
	if err != nil {
		return fmt.Errorf("unable to get stage image info %q: %w", stageName, err)
	}
	if stageImgInfo == nil {
		return nil
	}
	if err := storage.deleteRepoImageWithBrokenFallback(ctx, stageImgInfo, stageName); err != nil {
		return fmt.Errorf("unable to remove rejected stage image %q: %w", stageName, err)
	}
	return nil
}

func (storage *RepoStagesStorage) DeleteRejectedStageRecord(ctx context.Context, stageID image.StageID, _ DeleteImageOptions) error {
	return storage.deleteRejectedImageRecord(ctx, stageID.Digest, stageID.CreationTs)
}

func makeRepoRejectedStageImageRecord(repoAddress, digest string, creationTs int64) string {
	return fmt.Sprintf(RepoRejectedStageImageRecord_ImageNameFormat, repoAddress, digest, creationTs)
}

func (storage *RepoStagesStorage) RejectStage(ctx context.Context, projectName, digest string, creationTs int64) error {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.RejectStage %s %s %d\n", projectName, digest, creationTs)
	}

	rejectedImageName := makeRepoRejectedStageImageRecord(storage.RepoAddress, digest, creationTs)

	opts := &docker_registry.PushImageOptions{Labels: map[string]string{image.WerfLabel: projectName}}
	if err := storage.DockerRegistry.PushImage(ctx, rejectedImageName, opts); err != nil {
		return fmt.Errorf("unable to push rejected stage image record %s: %w", rejectedImageName, err)
	}

	storage.addCachedTag(ctx, rejectedImageName)

	logboek.Context(ctx).Info().LogF("Rejected stage by digest %s creation timestamp %d\n", digest, creationTs)
	return nil
}

func (storage *RepoStagesStorage) ForgetStage(ctx context.Context, projectName, digest string, creationTs int64, readStarted uint64) {
	storage.observeStageTag(ctx, storage.ConstructStageImageName(projectName, digest, creationTs), false, readStarted)
}

// addCachedTag records a reference published to the repository in the cached tags listing and as
// available.
func (storage *RepoStagesStorage) addCachedTag(ctx context.Context, reference string) {
	docker_registry.AddCachedTag(ctx, storage.DockerRegistry, reference)
	storage.observeStageTag(ctx, reference, true, NewStageObservation())
}

// observeStageTag records whether a reference of this repository was found available by the given
// observation, unless a later observation is already recorded.
func (storage *RepoStagesStorage) observeStageTag(ctx context.Context, reference string, available bool, observation uint64) {
	tag, ok := strings.CutPrefix(reference, storage.RepoAddress+":")
	if !ok {
		return
	}

	storage.stageTagsMu.Lock()
	defer storage.stageTagsMu.Unlock()

	if storage.stageTagsAvailable[tag] > observation || storage.stageTagsUnavailable[tag] > observation {
		logboek.Context(ctx).Debug().LogF("Ignoring an earlier observation of stage tag %q of %q\n", tag, storage.RepoAddress)
		return
	}
	if storage.stageTagsAvailable == nil {
		storage.stageTagsAvailable = map[string]uint64{}
		storage.stageTagsUnavailable = map[string]uint64{}
	}

	if available {
		delete(storage.stageTagsUnavailable, tag)
		storage.stageTagsAvailable[tag] = observation
	} else {
		delete(storage.stageTagsAvailable, tag)
		storage.stageTagsUnavailable[tag] = observation
		logboek.Context(ctx).Debug().LogF("Excluding unavailable stage tag %q from the tags listings of %q\n", tag, storage.RepoAddress)
	}
}

func (storage *RepoStagesStorage) withoutUnavailableStageTags(tags []string) []string {
	storage.stageTagsMu.RLock()
	defer storage.stageTagsMu.RUnlock()

	if len(storage.stageTagsUnavailable) == 0 {
		return tags
	}

	// The listing may be the cached slice, so it is not modified in place.
	return slices.DeleteFunc(slices.Clone(tags), func(tag string) bool {
		_, ok := storage.stageTagsUnavailable[tag]
		return ok
	})
}

func (storage *RepoStagesStorage) CreateRepo(ctx context.Context) error {
	return storage.DockerRegistry.CreateRepo(ctx, storage.RepoAddress)
}

func (storage *RepoStagesStorage) DeleteRepo(ctx context.Context) error {
	return storage.DockerRegistry.DeleteRepo(ctx, storage.RepoAddress)
}

func (storage *RepoStagesStorage) GetStagesIDsByDigest(ctx context.Context, _, digest string, parentStageCreationTs int64, opts ...Option) ([]image.StageID, error) {
	var res []image.StageID

	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to fetch tags for repo %q: %w", storage.RepoAddress, err)
	}

	var rejectedStages []image.StageID

	for _, tag := range tags {
		if !strings.HasSuffix(tag, RepoRejectedStageImageRecord_ImageTagSuffix) {
			continue
		}

		realTag := strings.TrimSuffix(tag, RepoRejectedStageImageRecord_ImageTagSuffix)

		if _, creationTs, err := getDigestAndCreationTsFromRepoStageImageTag(realTag); err != nil {
			if isUnexpectedTagFormatError(err) {
				logboek.Context(ctx).Info().LogF("Unexpected tag %q format: %s\n", realTag, err)
				continue
			}
			return nil, fmt.Errorf("unable to get digest and creation timestamp from rejected stage tag %q: %w", tag, err)
		} else {
			logboek.Context(ctx).Info().LogF("Found rejected stage %q\n", tag)
			rejectedStages = append(rejectedStages, *image.NewStageID(digest, creationTs))
		}
	}

FindSuitableStages:
	for _, tag := range tags {
		if !strings.HasPrefix(tag, digest) {
			continue
		}

		if strings.HasSuffix(tag, RepoRejectedStageImageRecord_ImageTagSuffix) {
			continue
		}

		if _, creationTs, err := getDigestAndCreationTsFromRepoStageImageTag(tag); err != nil {
			if isUnexpectedTagFormatError(err) {
				logboek.Context(ctx).Debug().LogLn(err.Error())
				logboek.Context(ctx).Info().LogF("Unexpected tag %q format: %s\n", tag, err)
				continue
			}
			return nil, fmt.Errorf("unable to get digest and creation timestamp from tag %q: %w", tag, err)
		} else if parentStageCreationTs > creationTs {
			if debugStagesStorage() {
				logboek.Context(ctx).Debug().LogF("Skip stage %s (parent stage creation timestamp %d is greater than the stage creation timestamp %d)\n", tag, parentStageCreationTs, creationTs)
			}
			continue
		} else {
			stageID := image.NewStageID(digest, creationTs)
			// The stage is published, read and left out of tag listings by this tag only.
			if tag != stageID.String() {
				logboek.Context(ctx).Info().LogF("Unexpected tag %q format: %q expected\n", tag, stageID.String())
				continue
			}

			for _, rejectedStage := range rejectedStages {
				if rejectedStage.Digest == stageID.Digest && rejectedStage.CreationTs == stageID.CreationTs {
					logboek.Context(ctx).Info().LogF("Discarding rejected stage %q\n", tag)
					continue FindSuitableStages
				}
			}

			if debugStagesStorage() {
				logboek.Context(ctx).Debug().LogF("Stage %q is suitable for digest %q\n", tag, digest)
			}
			res = append(res, *stageID)
		}
	}

	return res, nil
}

// NOTE: Do we need a special option for multiplatform image description getter?
// NOTE: go-containerregistry has a special method to get an v1.ImageIndex manifest, instead of v1.Image,
// NOTE:   should we utilize this method in GetStageDesc also?
// NOTE: Current version always tries to get v1.Image manifest and it works without errors though.
func (storage *RepoStagesStorage) GetStageDesc(ctx context.Context, projectName string, stageID image.StageID) (*image.StageDesc, error) {
	stageImageName := storage.ConstructStageImageName(projectName, stageID.Digest, stageID.CreationTs)

	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage GetStageDesc %s %s %d\n", projectName, stageID.Digest, stageID.CreationTs)
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage stageImageName = %q\n", stageImageName)
	}

	imgInfo, err := storage.DockerRegistry.GetRepoImage(ctx, stageImageName)
	if docker_registry.IsImageNotFoundError(err) {
		return nil, fmt.Errorf("%w: inspect repo image %s: %w", ErrStageNotFound, stageImageName, err)
	}
	if docker_registry.IsBrokenImageError(err) {
		opstats.CountEvent(ctx, opstats.EventStageBroken)
		return nil, ErrBrokenImage
	}
	if err != nil {
		return nil, fmt.Errorf("unable to inspect repo image %s: %w", stageImageName, err)
	}

	rejectedImageName := makeRepoRejectedStageImageRecord(storage.RepoAddress, stageID.Digest, stageID.CreationTs)
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetStageDesc check rejected image name: %s\n", rejectedImageName)
	}

	if rejected, err := storage.DockerRegistry.IsTagExist(ctx, rejectedImageName, docker_registry.WithCachedTags()); err != nil {
		return nil, fmt.Errorf("unable to check rejected image record %q: %w", rejectedImageName, err)
	} else if rejected {
		logboek.Context(ctx).Info().LogF("Stage digest %s creation timestamp %d image is rejected: ignore stage image\n", stageID.Digest, stageID.CreationTs)
		return nil, ErrStageRejected
	}

	return &image.StageDesc{
		StageID: image.NewStageID(stageID.Digest, stageID.CreationTs),
		Info:    imgInfo,
	}, nil
}

func (storage *RepoStagesStorage) CheckStageCustomTag(ctx context.Context, stageDesc *image.StageDesc, tag string) error {
	fullImageName := strings.Join([]string{storage.RepoAddress, tag}, ":")
	customTagImgInfo, err := storage.DockerRegistry.TryGetRepoImage(ctx, fullImageName)
	if err != nil {
		return err
	}

	if customTagImgInfo == nil {
		return fmt.Errorf("custom tag %q not found", tag)
	}

	if customTagImgInfo.ID != stageDesc.Info.ID {
		return fmt.Errorf("custom tag %q image must be the same as associated content-based tag %q image", tag, stageDesc.StageID.String())
	}

	return nil
}

func (storage *RepoStagesStorage) AddStageCustomTag(ctx context.Context, stageDesc *image.StageDesc, tag string) error {
	if err := storage.DockerRegistry.TagRepoImage(ctx, stageDesc.Info, tag); err != nil {
		return fmt.Errorf("unable to tag repo image %s as %q: %w", stageDesc.Info.Name, tag, err)
	}

	storage.addCachedTag(ctx, strings.Join([]string{stageDesc.Info.Repository, tag}, ":"))

	return nil
}

func (storage *RepoStagesStorage) DeleteStageCustomTag(ctx context.Context, tag string) error {
	fullImageName := strings.Join([]string{storage.RepoAddress, tag}, ":")
	imgInfo, err := storage.DockerRegistry.TryGetRepoImage(ctx, fullImageName)
	if err != nil {
		return fmt.Errorf("unable to get repo image %q info: %w", fullImageName, err)
	}

	if imgInfo == nil {
		return nil
	}

	if err := storage.DockerRegistry.DeleteRepoImage(ctx, imgInfo); err != nil {
		return fmt.Errorf("unable to delete image %q from repo: %w", fullImageName, err)
	}

	return nil
}

func (storage *RepoStagesStorage) addStageCustomTagMetadata(ctx context.Context, projectName string, stageDesc *image.StageDesc, tag string) error {
	fullImageName := makeRepoCustomTagMetadataRecord(storage.RepoAddress, tag)
	metadata := newCustomTagMetadata(stageDesc.StageID.String(), tag)
	opts := &docker_registry.PushImageOptions{
		Labels: metadata.ToLabels(),
	}
	opts.Labels[image.WerfLabel] = projectName

	if err := storage.DockerRegistry.PushImage(ctx, fullImageName, opts); err != nil {
		return fmt.Errorf("unable to push image %s: %w", fullImageName, err)
	}

	storage.addCachedTag(ctx, fullImageName)

	return nil
}

func (storage *RepoStagesStorage) deleteStageCustomTagMetadata(ctx context.Context, tagOrID string) error {
	fullImageName := makeRepoCustomTagMetadataRecord(storage.RepoAddress, tagOrID)
	imgInfo, err := storage.DockerRegistry.GetRepoImage(ctx, fullImageName)
	if err != nil {
		return fmt.Errorf("unable to get repo image %q info: %w", fullImageName, err)
	}

	if imgInfo == nil {
		panic("unexpected condition")
	}

	if err := storage.DockerRegistry.DeleteRepoImage(ctx, imgInfo); err != nil {
		return fmt.Errorf("unable to delete image %q from repo: %w", fullImageName, err)
	}

	return nil
}

func (storage *RepoStagesStorage) GetStageCustomTagMetadata(ctx context.Context, tagOrID string) (*CustomTagMetadata, error) {
	fullImageName := makeRepoCustomTagMetadataRecord(storage.RepoAddress, tagOrID)
	img, err := storage.DockerRegistry.GetRepoImage(ctx, fullImageName)
	if err != nil {
		if docker_registry.IsImageNotFoundError(err) {
			return nil, ErrCustomTagMetadataNotFound
		}
		if docker_registry.IsBrokenImageError(err) {
			return nil, ErrBrokenImage
		}

		return nil, fmt.Errorf("unable to get repo image %s: %w", fullImageName, err)
	}

	if img == nil {
		panic("unexpected condition")
	}

	return newCustomTagMetadataFromLabels(img.Labels), nil
}

func (storage *RepoStagesStorage) GetStageCustomTagMetadataIDs(ctx context.Context, opts ...Option) ([]string, error) {
	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to get repo %s tags: %w", storage.RepoAddress, err)
	}

	var res []string
	for _, tag := range tags {
		if !strings.HasPrefix(tag, RepoCustomTagMetadata_ImageTagPrefix) {
			continue
		}

		id := strings.TrimPrefix(tag, RepoCustomTagMetadata_ImageTagPrefix)
		res = append(res, id)
	}

	return res, nil
}

func (storage *RepoStagesStorage) RegisterStageCustomTag(ctx context.Context, projectName string, stageDesc *image.StageDesc, tag string) error {
	if err := storage.addStageCustomTagMetadata(ctx, projectName, stageDesc, tag); err != nil {
		return fmt.Errorf("unable to add stage custom tag metadata: %w", err)
	}
	return nil
}

func (storage *RepoStagesStorage) UnregisterStageCustomTag(ctx context.Context, tag string) error {
	if err := storage.deleteStageCustomTagMetadata(ctx, tag); err != nil {
		return fmt.Errorf("unable to delete stage custom tag metadata: %w", err)
	}
	return nil
}

func (storage *RepoStagesStorage) AddManagedImage(ctx context.Context, projectName, imageNameOrManagedImageName string) error {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.AddManagedImage %s %s\n", projectName, imageNameOrManagedImageName)
	}

	fullImageName := makeRepoManagedImageRecord(storage.RepoAddress, imageNameOrManagedImageName)

	opts := &docker_registry.PushImageOptions{Labels: map[string]string{image.WerfLabel: projectName}}
	if err := storage.DockerRegistry.PushImage(ctx, fullImageName, opts); err != nil {
		return fmt.Errorf("unable to push image %s: %w", fullImageName, err)
	}

	storage.addCachedTag(ctx, fullImageName)

	return nil
}

func (storage *RepoStagesStorage) RmManagedImage(ctx context.Context, projectName, imageNameOrManagedImageName string) error {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.RmManagedImage %s %s\n", projectName, imageNameOrManagedImageName)
	}

	fullImageName := makeRepoManagedImageRecord(storage.RepoAddress, imageNameOrManagedImageName)

	imgInfo, err := storage.DockerRegistry.TryGetRepoImage(ctx, fullImageName)
	if err != nil {
		return fmt.Errorf("unable to get repo image %q info: %w", fullImageName, err)
	}

	if imgInfo == nil {
		if debugStagesStorage() {
			logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.RmManagedImage record %q does not exist => exiting\n", fullImageName)
		}
		return nil
	}

	if err := storage.DockerRegistry.DeleteRepoImage(ctx, imgInfo); err != nil {
		return fmt.Errorf("unable to delete image %q from repo: %w", fullImageName, err)
	}

	return nil
}

func (storage *RepoStagesStorage) IsManagedImageExist(ctx context.Context, _, imageNameOrManagedImageName string, opts ...Option) (bool, error) {
	fullImageName := makeRepoManagedImageRecord(storage.RepoAddress, imageNameOrManagedImageName)
	o := makeOptions(opts...)
	return storage.DockerRegistry.IsTagExist(ctx, fullImageName, o.dockerRegistryOptions...)
}

func (storage *RepoStagesStorage) GetManagedImages(ctx context.Context, projectName string, opts ...Option) ([]string, error) {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetManagedImages %s\n", projectName)
	}

	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to get repo %s tags: %w", storage.RepoAddress, err)
	}

	var res []string
	for _, tag := range tags {
		if !strings.HasPrefix(tag, RepoManagedImageRecord_ImageTagPrefix) {
			continue
		}

		managedImageName := getManagedImageNameFromManagedImageID(strings.TrimPrefix(tag, RepoManagedImageRecord_ImageTagPrefix))
		res = append(res, managedImageName)
	}

	return res, nil
}

func (storage *RepoStagesStorage) FetchImage(ctx context.Context, img container_backend.LegacyImageInterface) error {
	if err := container_backend.PullImageFromRegistry(ctx, storage.ContainerBackend, img); err != nil {
		if strings.HasSuffix(err.Error(), "unknown blob") {
			opstats.CountEvent(ctx, opstats.EventStageBroken)
			return ErrBrokenImage
		}
		return err
	}

	return nil
}

// FIXME(stapel-to-buildah): use ImageInterface instead of LegacyImageInterface
// FIXME(stapel-to-buildah): possible optimization would be to push buildah container directly into registry wihtout committing a local image
func (storage *RepoStagesStorage) StoreImage(ctx context.Context, img container_backend.LegacyImageInterface) error {
	if img.BuiltID() != "" {
		if err := storage.ContainerBackend.Tag(ctx, img.BuiltID(), img.Name(), container_backend.TagOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
			return fmt.Errorf("unable to tag built image %q by %q: %w", img.BuiltID(), img.Name(), err)
		}
	}

	if err := storage.ContainerBackend.Push(ctx, img.Name(), container_backend.PushOpts{
		CommonOpts:       container_backend.CommonOpts{TargetPlatform: img.GetTargetPlatform()},
		LayerCompression: img.GetLayerCompression(),
	}); err != nil {
		return fmt.Errorf("unable to push image %q: %w", img.Name(), err)
	}

	storage.addCachedTag(ctx, img.Name())

	return nil
}

func (storage *RepoStagesStorage) ShouldFetchImage(ctx context.Context, img container_backend.LegacyImageInterface) (bool, error) {
	if info, err := storage.ContainerBackend.GetImageInfo(ctx, img.Name(), container_backend.GetImageInfoOpts{TargetPlatform: img.GetTargetPlatform()}); err != nil {
		return false, fmt.Errorf("unable to get inspect for image %s: %w", img.Name(), err)
	} else if info != nil {
		img.SetInfo(info)
		return false, nil
	}
	return true, nil
}

func (storage *RepoStagesStorage) PutImageMetadata(ctx context.Context, projectName, imageNameOrManagedImageName, commit, stageID string) error {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.PutImageMetadata %s %s %s %s\n", projectName, imageNameOrManagedImageName, commit, stageID)
	}

	fullImageName := makeRepoImageMetadataName(storage.RepoAddress, imageNameOrManagedImageName, commit, stageID)

	opts := &docker_registry.PushImageOptions{Labels: map[string]string{image.WerfLabel: projectName}}

	if err := storage.DockerRegistry.PushImage(ctx, fullImageName, opts); err != nil {
		if docker_registry.IsStatusForbiddenErr(err) {
			logboek.Context(ctx).Warn().LogF("WARNING: Failed to push meta tag image %s\n", fullImageName)

			return nil
		}

		return fmt.Errorf("unable to push image %s: %w", fullImageName, err)
	}

	storage.addCachedTag(ctx, fullImageName)

	logboek.Context(ctx).Info().LogF("Put image %s commit %s stage ID %s\n", imageNameOrManagedImageName, commit, stageID)

	return nil
}

func (storage *RepoStagesStorage) RmImageMetadata(ctx context.Context, projectName, imageNameOrManagedImageNameOrImageMetadataID, commit, stageID string) error {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.RmImageMetadata %s %s %s %s\n", projectName, imageNameOrManagedImageNameOrImageMetadataID, commit, stageID)
	}

	img, err := storage.selectMetadataNameImage(ctx, imageNameOrManagedImageNameOrImageMetadataID, commit, stageID)
	if err != nil {
		return err
	}

	if img == nil {
		return nil
	}

	if err := storage.DockerRegistry.DeleteRepoImage(ctx, img); err != nil {
		return fmt.Errorf("unable to remove repo image %s: %w", img.Tag, err)
	}

	logboek.Context(ctx).Info().LogF("Removed image %s commit %s stage ID %s\n", imageNameOrManagedImageNameOrImageMetadataID, commit, stageID)

	return nil
}

func (storage *RepoStagesStorage) selectMetadataNameImage(ctx context.Context, imageNameOrManagedImageNameImageMetadataID, commit, stageID string) (*image.Info, error) {
	tryGetRepoImageFunc := func(fullImageName string) (*image.Info, error) {
		img, err := storage.DockerRegistry.TryGetRepoImage(ctx, fullImageName)
		if err != nil {
			return nil, fmt.Errorf("unable to get repo image %s: %w", fullImageName, err)
		}

		return img, nil
	}

	// try as imageName or managedImageName
	{
		dockerImageName := makeRepoImageMetadataName(storage.RepoAddress, imageNameOrManagedImageNameImageMetadataID, commit, stageID)
		img, err := tryGetRepoImageFunc(dockerImageName)
		if err != nil {
			return nil, err
		}

		if img != nil {
			return img, nil
		}
	}

	// try as imageMetadataID
	{
		dockerImageTag := makeRepoImageMetadataTagNameByImageMetadataID(imageNameOrManagedImageNameImageMetadataID, commit, stageID)
		if !slug.IsValidDockerTag(dockerImageTag) { // it is not imageMetadataID
			return nil, nil
		}

		dockerImageName := makeRepoImageMetadataNameByImageMetadataID(storage.RepoAddress, imageNameOrManagedImageNameImageMetadataID, commit, stageID)
		return tryGetRepoImageFunc(dockerImageName)
	}
}

func (storage *RepoStagesStorage) IsImageMetadataExist(ctx context.Context, projectName, imageNameOrManagedImageName, commit, stageID string, opts ...Option) (bool, error) {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.IsImageMetadataExist %s %s %s %s\n", projectName, imageNameOrManagedImageName, commit, stageID)
	}

	fullImageName := makeRepoImageMetadataName(storage.RepoAddress, imageNameOrManagedImageName, commit, stageID)

	o := makeOptions(opts...)
	return storage.DockerRegistry.IsTagExist(ctx, fullImageName, o.dockerRegistryOptions...)
}

func (storage *RepoStagesStorage) GetAllAndGroupImageMetadataByImageName(ctx context.Context, projectName string, imageNameOrManagedImageList []string, opts ...Option) (map[string]map[string][]string, map[string]map[string][]string, error) {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetImageNameStageIDCommitList %s\n", projectName)
	}

	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to get repo %s tags: %w", storage.RepoAddress, err)
	}

	return groupImageMetadataTagsByImageName(ctx, imageNameOrManagedImageList, tags, RepoImageMetadataByCommitRecord_ImageTagPrefix)
}

func groupImageMetadataTagsByImageName(ctx context.Context, imageNameOrManagedImageList, tags []string, imageTagPrefix string) (map[string]map[string][]string, map[string]map[string][]string, error) {
	imageMetadataIDImageNameOrManagedImageName := map[string]string{}
	for _, imageNameOrManagedImageName := range imageNameOrManagedImageList {
		imageMetadataIDImageNameOrManagedImageName[getImageMetadataID(imageNameOrManagedImageName)] = imageNameOrManagedImageName
	}

	result := map[string]map[string][]string{}
	resultNotManagedImageName := map[string]map[string][]string{}
	for _, tag := range tags {
		var res map[string]map[string][]string

		if !strings.HasPrefix(tag, imageTagPrefix) {
			continue
		}

		sluggedImageAndCommit := strings.TrimPrefix(tag, imageTagPrefix)
		sluggedImageAndCommitParts := strings.Split(sluggedImageAndCommit, "_")
		if len(sluggedImageAndCommitParts) != 3 {
			// unexpected
			continue
		}

		tagImageNameID := sluggedImageAndCommitParts[0]
		tagCommit := sluggedImageAndCommitParts[1]
		tagStageID := sluggedImageAndCommitParts[2]

		if debugStagesStorage() {
			logboek.Context(ctx).Debug().LogF("Found image ID %s commit %s stage ID %s\n", tagImageNameID, tagCommit, tagStageID)
		}

		imageName, ok := imageMetadataIDImageNameOrManagedImageName[tagImageNameID]
		if !ok {
			res = resultNotManagedImageName
			imageName = tagImageNameID
		} else {
			res = result
		}

		stageIDCommitList, ok := res[imageName]
		if !ok {
			stageIDCommitList = map[string][]string{}
		}

		stageIDCommitList[tagStageID] = append(stageIDCommitList[tagStageID], tagCommit)
		res[imageName] = stageIDCommitList
	}

	return result, resultNotManagedImageName, nil
}

func makeRepoImageMetadataName(repoAddress, imageNameOrManagedImageName, commit, stageID string) string {
	return strings.Join([]string{repoAddress, makeRepoImageMetadataTagName(imageNameOrManagedImageName, commit, stageID)}, ":")
}

func makeRepoImageMetadataNameByImageMetadataID(repoAddress, imageMetadataID, commit, stageID string) string {
	return strings.Join([]string{repoAddress, makeRepoImageMetadataTagNameByImageMetadataID(imageMetadataID, commit, stageID)}, ":")
}

func makeRepoImageMetadataTagName(imageNameOrManagedImageName, commit, stageID string) string {
	return makeRepoImageMetadataTagNameByImageMetadataID(getImageMetadataID(imageNameOrManagedImageName), commit, stageID)
}

func makeRepoImageMetadataTagNameByImageMetadataID(imageMetadataID, commit, stageID string) string {
	return fmt.Sprintf(RepoImageMetadataByCommitRecord_TagFormat, imageMetadataID, commit, stageID)
}

func (storage *RepoStagesStorage) String() string {
	return storage.RepoAddress
}

func (storage *RepoStagesStorage) Address() string {
	return storage.RepoAddress
}

func makeRepoCustomTagMetadataRecord(repoAddress, tag string) string {
	return fmt.Sprintf(RepoCustomTagMetadata_ImageNameFormat, repoAddress, slug.LimitedSlug(tag, 48))
}

func makeRepoManagedImageRecord(repoAddress, imageNameOrManagedImageName string) string {
	return fmt.Sprintf(RepoManagedImageRecord_ImageNameFormat, repoAddress, getManagedImageID(imageNameOrManagedImageName))
}

func getManagedImageID(imageNameOrManagedImageName string) string {
	imageNameOrManagedImageName = slugImageName(imageNameOrManagedImageName)
	if !slug.IsValidDockerTag(imageNameOrManagedImageName) {
		imageNameOrManagedImageName = slug.LimitedSlug(imageNameOrManagedImageName, slug.DockerTagMaxSize-len(RepoManagedImageRecord_ImageTagPrefix))
	}

	return imageNameOrManagedImageName
}

func getManagedImageNameFromManagedImageID(managedImageID string) string {
	return unslugImageName(managedImageID)
}

func getImageMetadataID(imageNameOrManagedImageName string) string {
	return util.LegacyMurmurHash(getManagedImageNameByImageNameOrManagedImage(imageNameOrManagedImageName))
}

func getManagedImageNameByImageNameOrManagedImage(imageNameOrManagedImageName string) string {
	return getManagedImageNameFromManagedImageID(getManagedImageID(imageNameOrManagedImageName))
}

func slugImageName(imageName string) string {
	res := imageName
	res = strings.ReplaceAll(res, " ", "__space__")
	res = strings.ReplaceAll(res, "/", "__slash__")
	res = strings.ReplaceAll(res, "+", "__plus__")

	return res
}

func unslugImageName(tag string) string {
	res := tag
	res = strings.ReplaceAll(res, "__space__", " ")
	res = strings.ReplaceAll(res, "__slash__", "/")
	res = strings.ReplaceAll(res, "__plus__", "+")

	return res
}

func (storage *RepoStagesStorage) GetClientIDRecords(ctx context.Context, projectName string, opts ...Option) ([]*ClientIDRecord, error) {
	logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetClientIDRecords for project %s\n", projectName)

	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to get repo %s tags: %w", storage.RepoAddress, err)
	}

	var res []*ClientIDRecord
	for _, tag := range tags {
		if !strings.HasPrefix(tag, RepoClientIDRecord_ImageTagPrefix) {
			continue
		}

		tagWithoutPrefix := strings.TrimPrefix(tag, RepoClientIDRecord_ImageTagPrefix)
		dataParts := strings.SplitN(util.Reverse(tagWithoutPrefix), "-", 2)
		if len(dataParts) != 2 {
			continue
		}

		clientID, timestampMillisecStr := util.Reverse(dataParts[1]), util.Reverse(dataParts[0])

		timestampMillisec, err := strconv.ParseInt(timestampMillisecStr, 10, 64)
		if err != nil {
			continue
		}

		rec := &ClientIDRecord{ClientID: clientID, TimestampMillisec: timestampMillisec}
		res = append(res, rec)

		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetClientIDRecords got clientID record: %s\n", rec)
	}

	return res, nil
}

func (storage *RepoStagesStorage) PostClientIDRecord(ctx context.Context, projectName string, rec *ClientIDRecord) error {
	logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.PostClientID %s for project %s\n", rec.ClientID, projectName)

	fullImageName := fmt.Sprintf(RepoClientIDRecord_ImageNameFormat, storage.RepoAddress, rec.ClientID, rec.TimestampMillisec)

	logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.PostClientID full image name: %s\n", fullImageName)

	opts := &docker_registry.PushImageOptions{Labels: map[string]string{image.WerfLabel: projectName}}

	if err := storage.DockerRegistry.PushImage(ctx, fullImageName, opts); err != nil {
		return fmt.Errorf("unable to push image %s: %w", fullImageName, err)
	}

	logboek.Context(ctx).Info().LogF("Posted new clientID %q for project %s\n", rec.ClientID, projectName)

	return nil
}

func (storage *RepoStagesStorage) PostMultiplatformImage(ctx context.Context, projectName, tag string, allPlatformsImages []*image.Info, platforms []string, opts PostMultiplatformImageOptions) error {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.PostMultiplatformImage by tag %s for project %s\n", tag, projectName)
	}

	fullImageName := fmt.Sprintf("%s:%s", storage.RepoAddress, tag)

	listOpts := docker_registry.ManifestListOptions{Manifests: allPlatformsImages, Platforms: platforms, Annotations: opts.ManifestAnnotations}
	if err := storage.DockerRegistry.PushManifestList(ctx, fullImageName, listOpts); err != nil {
		return fmt.Errorf("unable to push image %s: %w", fullImageName, err)
	}

	logboek.Context(ctx).Info().LogF("Posted manifest list %s for project %s\n", fullImageName, projectName)

	return nil
}

// GetPublishedStageDesc describes a stage the storage has, or returns nil if the storage does not have it.
// A stage it finds is listed again if it was left out, see StagesStorage.ForgetStage.
func (storage *RepoStagesStorage) GetPublishedStageDesc(ctx context.Context, projectName string, stageID image.StageID) (*image.StageDesc, error) {
	ref := storage.ConstructStageImageName(projectName, stageID.Digest, stageID.CreationTs)
	readStarted := NewStageObservation()
	desc, err := storage.GetStageDesc(ctx, projectName, stageID)
	if err != nil && !IsErrStageUnavailable(err) {
		return nil, fmt.Errorf("unable to get stage %s description: %w", stageID, err)
	}
	if desc != nil {
		storage.observeStageTag(ctx, ref, true, readStarted)
	}
	return desc, nil
}

func (storage *RepoStagesStorage) CopyFromStorage(ctx context.Context, src StagesStorage, projectName string, stageID image.StageID, opts CopyFromStorageOptions) (*image.StageDesc, error) {
	// Published by another process meanwhile.
	if desc, err := storage.GetPublishedStageDesc(ctx, projectName, stageID); err != nil || desc != nil {
		return desc, err
	}

	dstRef := storage.ConstructStageImageName(projectName, stageID.Digest, stageID.CreationTs)
	srcRef := src.ConstructStageImageName(projectName, stageID.Digest, stageID.CreationTs)
	if err := storage.DockerRegistry.CopyImage(ctx, srcRef, dstRef, docker_registry.CopyImageOptions{}); err != nil {
		return nil, fmt.Errorf("unable to copy image into registry: %w", err)
	}
	storage.addCachedTag(ctx, dstRef)

	desc, err := storage.GetStageDesc(ctx, projectName, stageID)
	if err != nil {
		return nil, fmt.Errorf("unable to get stage %s description: %w", stageID, err)
	}
	return desc, nil
}

func (storage *RepoStagesStorage) FilterStageDescSetAndProcessRelatedData(_ context.Context, stageDescSet image.StageDescSet, _ FilterStagesAndProcessRelatedDataOptions) (image.StageDescSet, error) {
	return stageDescSet, nil
}

// GetSyncServerRecords gets sync server address from repo
func (storage *RepoStagesStorage) GetSyncServerRecords(ctx context.Context, projectName string, opts ...Option) ([]*SyncServerRecord, error) {
	logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetSyncServerRecords for project %s\n", projectName)

	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to get repo %s tags: %w", storage.RepoAddress, err)
	}

	var res []*SyncServerRecord
	for _, tag := range tags {
		if !strings.HasPrefix(tag, RepoSyncServerRecord_ImageTagPrefix) {
			continue
		}

		img, err := storage.DockerRegistry.GetRepoImage(ctx, fmt.Sprintf("%s:%s", storage.RepoAddress, tag))
		if err != nil {
			return nil, err
		}

		if _, ok := img.Labels[RepoSyncServerRecord_LabelAddress]; !ok {
			continue
		}

		timestampMillisec, err := strconv.ParseInt(img.Labels[RepoSyncServerRecord_LabelTimestamp], 10, 64)
		if err != nil {
			continue
		}

		rec := &SyncServerRecord{Server: img.Labels[RepoSyncServerRecord_LabelAddress], TimestampMillisec: timestampMillisec}
		res = append(res, rec)

		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetSyncServerRecords got clientID record: %s\n", rec)
	}

	return res, nil
}

// PostSyncServerRecord posts sync server address to repo
func (storage *RepoStagesStorage) PostSyncServerRecord(ctx context.Context, projectName string, rec *SyncServerRecord) error {
	logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.PostSyncServer %s for project %s\n", rec.Server, projectName)

	fullImageName := fmt.Sprintf(RepoSyncServerRecord_ImageNameFormat, storage.RepoAddress)

	logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.PostSyncServer full image name: %s\n", fullImageName)

	opts := &docker_registry.PushImageOptions{
		Labels: map[string]string{
			image.WerfLabel:                     projectName,
			RepoSyncServerRecord_LabelAddress:   rec.Server,
			RepoSyncServerRecord_LabelTimestamp: fmt.Sprint(rec.TimestampMillisec),
		},
	}

	if err := storage.DockerRegistry.PushImage(ctx, fullImageName, opts); err != nil {
		return fmt.Errorf("unable to push image %s: %w", fullImageName, err)
	}

	logboek.Context(ctx).Info().LogF("Posted new synchronization server %q for project %s\n", rec.Server, projectName)

	return nil
}

func (storage *RepoStagesStorage) Tags(ctx context.Context, reference string, opts ...docker_registry.Option) ([]string, error) {
	tags, err := storage.DockerRegistry.Tags(ctx, reference, opts...)
	if err != nil {
		return nil, err
	}

	if !storage.skipMetaCheck {
		if err := storage.checkMeta(ctx, tags, opts...); err != nil {
			logboek.Context(ctx).Warn().LogF("unable to check meta tags: %s\n", err)
		}
	}

	return storage.withoutUnavailableStageTags(tags), nil
}

func (storage *RepoStagesStorage) GetLastCleanupRecord(ctx context.Context, projectName string, opts ...Option) (*CleanupRecord, error) {
	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetLastCleanupRecord for project %s\n", projectName)
	}

	o := makeOptions(opts...)
	tags, err := storage.Tags(ctx, storage.RepoAddress, o.dockerRegistryOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to get repo %s tags: %w", storage.RepoAddress, err)
	}

	res, err := getLastCleanupRecord(ctx, storage.DockerRegistry, storage.RepoAddress, tags)
	if err != nil {
		return nil, fmt.Errorf("unable to get last cleanup record: %w", err)
	}

	return res, nil
}

func getLastCleanupRecord(ctx context.Context, registry docker_registry.Interface, repoAddress string, tags []string) (*CleanupRecord, error) {
	for _, tag := range tags {
		if strings.HasPrefix(tag, RepoCleanUpRecord_ImageTagPrefix) {
			img, err := registry.GetRepoImage(ctx, fmt.Sprintf("%s:%s", repoAddress, tag))
			if err != nil {
				return nil, err
			}

			if _, ok := img.Labels[RepoCleanUpRecord_LabelTimestamp]; !ok {
				continue
			}

			timestampMillisec, err := strconv.ParseInt(img.Labels[RepoCleanUpRecord_LabelTimestamp], 10, 64)
			if err != nil {
				fmt.Println("Error parsing timestamp:", err)
				continue
			}

			rec := &CleanupRecord{
				TimestampMillisec: timestampMillisec,
			}

			if debugStagesStorage() {
				logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetLastCleanupRecord got record: %s\n", rec)
			}
			return rec, nil

		}
	}

	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.GetLastCleanupRecord no records found\n")
	}

	return nil, nil
}

func (storage *RepoStagesStorage) PostLastCleanupRecord(ctx context.Context, projectName string) error {
	if storage.cleanupDisabled {
		if debugStagesStorage() {
			logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.PostLastCleanupRecord cleanup is disabled for project %s\n", projectName)
		}
		return nil
	}

	if debugStagesStorage() {
		logboek.Context(ctx).Debug().LogF("-- RepoStagesStorage.PostLastCleanupRecord for project %s\n", projectName)
	}

	fullImageName := fmt.Sprintf(RepoCleanUpRecord_ImageNameFormat, storage.RepoAddress)
	now := time.Now()
	timestampMillisec := now.UnixMilli()

	opts := &docker_registry.PushImageOptions{
		Labels: map[string]string{
			image.WerfLabel:                  projectName,
			RepoCleanUpRecord_LabelTimestamp: fmt.Sprint(timestampMillisec),
		},
	}

	if err := storage.DockerRegistry.PushImage(ctx, fullImageName, opts); err != nil {
		return fmt.Errorf("unable to push image %s: %w", fullImageName, err)
	}

	storage.addCachedTag(ctx, fullImageName)

	logboek.Context(ctx).Info().LogF("-- Posted new cleanup record for project %s\n", projectName)

	return nil
}

func (storage *RepoStagesStorage) PostManifest(ctx context.Context, ref string, opts container_backend.PostManifestOpts) error {
	if len(opts.Manifests) > 0 {
		return fmt.Errorf("post manifest %s: unsupported manifests option for repo stages storage", ref)
	}

	labels := map[string]string{}
	for _, label := range opts.Labels {
		parts := strings.SplitN(label, "=", 2)
		if len(parts) != 2 || parts[0] == "" {
			return fmt.Errorf("parse manifest label %q: expected KEY=VALUE", label)
		}
		labels[parts[0]] = parts[1]
	}

	// The scratch stage is the base of its descendants, and the docker backend with the containerd
	// image store keeps its layer descriptor under the OCI manifests it assembles for them.
	if err := storage.DockerRegistry.PushImage(ctx, ref, &docker_registry.PushImageOptions{
		Labels:           labels,
		ManifestFormat:   container_registry_extensions.ManifestFormatOCI,
		LayerCompression: opts.LayerCompression,
	}); err != nil {
		return fmt.Errorf("push manifest image %s: %w", ref, err)
	}

	storage.addCachedTag(ctx, ref)

	return nil
}

func (storage *RepoStagesStorage) MutateAndPushImage(ctx context.Context, src, dest string, newConfig image.SpecConfig, stageImage container_backend.LegacyImageInterface, opts MutateAndPushImageOptions) error {
	mutateOptions := []api.MutateOption{api.WithConfigFileMutation(func(ctx context.Context, config *v1.ConfigFile) (*v1.ConfigFile, error) {
		if targetPlatform := stageImage.GetTargetPlatform(); targetPlatform != "" {
			platformSpec, err := platforms.Parse(targetPlatform)
			if err != nil {
				return nil, fmt.Errorf("parse target platform %q: %w", targetPlatform, err)
			}

			config.OS = platformSpec.OS
			config.Architecture = platformSpec.Architecture
			config.Variant = platformSpec.Variant
		}

		image.UpdateConfigFile(newConfig, config)

		return config, nil
	})}
	if len(opts.ManifestAnnotations) > 0 {
		mutateOptions = append(mutateOptions, api.WithManifestAnnotationsFunc(func(_ context.Context, _ *v1.Manifest) (map[string]string, error) {
			return opts.ManifestAnnotations, nil
		}))
	}

	if err := storage.DockerRegistry.MutateAndPushImage(ctx, src, dest, mutateOptions...); err != nil {
		if docker_registry.IsBrokenImageError(err) {
			opstats.CountEvent(ctx, opstats.EventStageBroken)
			return ErrBrokenImage
		}

		return err
	}

	storage.addCachedTag(ctx, dest)

	return nil
}

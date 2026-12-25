package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/image"
)

func debugStagesStorage() bool {
	return os.Getenv("WERF_DEBUG_STAGES_STORAGE") == "1"
}

func debugImageSpec() bool {
	return os.Getenv("WERF_DEBUG_IMAGE_SPEC") == "1"
}

var stageObservations atomic.Uint64

// NewStageObservation numbers an observation of a stage: an observation numbered greater was made later
// in the process. Take it before reading a stage and after publishing one.
func NewStageObservation() uint64 {
	return stageObservations.Add(1)
}

const (
	LocalStorageAddress             = ":local"
	DefaultKubernetesStorageAddress = "kubernetes://werf-synchronization"
	NamelessImageRecordTag          = "__nameless__"
)

var (
	ErrBrokenImage               = errors.New("broken image")
	ErrStageNotFound             = errors.New("stage not found")
	ErrStageRejected             = errors.New("stage rejected")
	ErrCustomTagMetadataNotFound = errors.New("custom tag metadata not found")
)

func IsErrBrokenImage(err error) bool {
	return errors.Is(err, ErrBrokenImage)
}

func IsErrStageNotFound(err error) bool {
	return errors.Is(err, ErrStageNotFound)
}

func IsErrStageUnavailable(err error) bool {
	return errors.Is(err, ErrStageNotFound) || errors.Is(err, ErrBrokenImage) || errors.Is(err, ErrStageRejected)
}

func IsErrCustomTagMetadataNotFound(err error) bool {
	return errors.Is(err, ErrCustomTagMetadataNotFound)
}

type FilterStagesAndProcessRelatedDataOptions struct {
	SkipUsedImage            bool
	RmForce                  bool
	RmContainersThatUseImage bool
}

type ExportStageOptions struct {
	MutateConfigFunc func(config v1.Config) (v1.Config, error)
	LayerCompression image.LayerCompression
}

type StagesStorage interface {
	GetStagesIDs(ctx context.Context, projectName string, opts ...Option) ([]image.StageID, error)
	GetStagesIDsByDigest(ctx context.Context, projectName, digest string, parentStageCreationTs int64, opts ...Option) ([]image.StageID, error)
	GetStageDesc(ctx context.Context, projectName string, stageID image.StageID) (*image.StageDesc, error)
	ExportStage(ctx context.Context, stageDesc *image.StageDesc, destinationReference string, opts ExportStageOptions) error
	DeleteStage(ctx context.Context, stageDesc *image.StageDesc, options DeleteImageOptions) error

	AddStageCustomTag(ctx context.Context, stageDesc *image.StageDesc, tag string) error
	CheckStageCustomTag(ctx context.Context, stageDesc *image.StageDesc, tag string) error
	DeleteStageCustomTag(ctx context.Context, tag string) error

	RejectStage(ctx context.Context, projectName, digest string, creationTs int64) error
	// ForgetStage leaves a stage the storage lists but does not have out of the tag listings of this
	// storage, including ones already in progress, until the stage is published to the storage again.
	// readStarted is the NewStageObservation taken before the read that found the stage unavailable;
	// a stage the storage published or found available after it is not left out. Nothing is written
	// to the storage.
	ForgetStage(ctx context.Context, projectName, digest string, creationTs int64, readStarted uint64)
	GetRejectedStageIDs(ctx context.Context, opts ...Option) ([]image.StageID, error)
	DeleteRejectedStageImage(ctx context.Context, stageID image.StageID, options DeleteImageOptions) error
	DeleteRejectedStageRecord(ctx context.Context, stageID image.StageID, options DeleteImageOptions) error

	ConstructStageImageName(projectName, digest string, creationTs int64) string

	// FetchImage will create a local image in the container-runtime
	FetchImage(ctx context.Context, img container_backend.LegacyImageInterface) error
	// StoreImage will store a local image into the container-runtime, local built image should exist prior running store
	StoreImage(ctx context.Context, img container_backend.LegacyImageInterface) error
	ShouldFetchImage(ctx context.Context, img container_backend.LegacyImageInterface) (bool, error)
	CopyFromStorage(ctx context.Context, src StagesStorage, projectName string, stageID image.StageID, opts CopyFromStorageOptions) (*image.StageDesc, error)
	MutateAndPushImage(ctx context.Context, src, dest string, newConfig image.SpecConfig, stageImage container_backend.LegacyImageInterface, opts MutateAndPushImageOptions) error
	PostManifest(ctx context.Context, ref string, opts container_backend.PostManifestOpts) error

	CreateRepo(ctx context.Context) error
	DeleteRepo(ctx context.Context) error

	// AddManagedImage adds managed image.
	AddManagedImage(ctx context.Context, projectName, imageNameOrManagedImageName string) error
	// RmManagedImage removes managed image by imageName or managedImageName.
	// Typically, the managedImageName is the same as the imageName, but may be different
	// if the name contains unsupported special characters, or
	// if the name exceeds the docker tag limit.
	RmManagedImage(ctx context.Context, projectName, imageNameOrManagedImageName string) error
	IsManagedImageExist(ctx context.Context, projectName, imageNameOrManagedImageName string, opts ...Option) (bool, error)
	// GetManagedImages returns the list of managedImageName.
	GetManagedImages(ctx context.Context, projectName string, opts ...Option) ([]string, error)

	PutImageMetadata(ctx context.Context, projectName, imageNameOrManagedImageName, commit, stageID string) error
	RmImageMetadata(ctx context.Context, projectName, imageNameOrManagedImageNameOrImageMetadataID, commit, stageID string) error
	IsImageMetadataExist(ctx context.Context, projectName, imageNameOrManagedImageName, commit, stageID string, opts ...Option) (bool, error)
	GetAllAndGroupImageMetadataByImageName(ctx context.Context, projectName string, imageNameOrManagedImageList []string, opts ...Option) (map[string]map[string][]string, map[string]map[string][]string, error)

	GetClientIDRecords(ctx context.Context, projectName string, opts ...Option) ([]*ClientIDRecord, error)
	PostClientIDRecord(ctx context.Context, projectName string, rec *ClientIDRecord) error
	GetSyncServerRecords(ctx context.Context, projectName string, opts ...Option) ([]*SyncServerRecord, error)
	PostSyncServerRecord(ctx context.Context, projectName string, rec *SyncServerRecord) error
	PostMultiplatformImage(ctx context.Context, projectName, tag string, allPlatformsImages []*image.Info, platforms []string, opts PostMultiplatformImageOptions) error
	FilterStageDescSetAndProcessRelatedData(ctx context.Context, stageDescSet image.StageDescSet, options FilterStagesAndProcessRelatedDataOptions) (image.StageDescSet, error)
	GetLastCleanupRecord(ctx context.Context, projectName string, opts ...Option) (*CleanupRecord, error)
	PostLastCleanupRecord(ctx context.Context, projectName string) error

	String() string
	Address() string
}

type ClientIDRecord struct {
	ClientID          string
	TimestampMillisec int64
}

func (rec *ClientIDRecord) String() string {
	return fmt.Sprintf("clientID:%s tsMillisec:%d", rec.ClientID, rec.TimestampMillisec)
}

type ImageMetadata struct {
	ContentDigest string
}

type MutateAndPushImageOptions struct {
	ManifestAnnotations map[string]string
}

type PostMultiplatformImageOptions struct {
	ManifestAnnotations map[string]string
}

type CopyFromStorageOptions struct {
	IsMultiplatformImage bool
}

type SyncServerRecord struct {
	Server            string
	TimestampMillisec int64
}

type CleanupRecord struct {
	TimestampMillisec int64
}

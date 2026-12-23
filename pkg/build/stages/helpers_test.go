package stages

import (
	"context"
	"io"

	"github.com/werf/werf/v3/pkg/docker_registry"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/storage"
)

var _ storage.PrimaryStagesStorage = (*stagesStorageStub)(nil)

type stagesStorageStub struct {
	storage.PrimaryStagesStorage
	stageIDs []image.StageID
}

func (s *stagesStorageStub) GetStagesIDs(_ context.Context, _ string, _ ...storage.Option) ([]image.StageID, error) {
	return s.stageIDs, nil
}

func (s *stagesStorageStub) GetStageDesc(_ context.Context, _ string, stageID image.StageID) (*image.StageDesc, error) {
	return &image.StageDesc{StageID: &stageID, Info: &image.Info{Name: "repo:" + stageID.String(), Tag: stageID.String()}}, nil
}

var _ docker_registry.Interface = (*registryStub)(nil)

type registryStub struct {
	docker_registry.Interface
}

func (r *registryStub) PullImageArchive(_ context.Context, _ io.Writer, _ string, _ docker_registry.ArchivedLayers) error {
	return nil
}

var _ ArchiveStorageWriter = (*archiveWriterStub)(nil)

type archiveWriterStub struct {
	tags []string
}

func (w *archiveWriterStub) WriteStageArchive(tag string, pull func(io.Writer) error) error {
	w.tags = append(w.tags, tag)
	return pull(io.Discard)
}

func (w *archiveWriterStub) WithTask(_ context.Context, task func(ArchiveStorageWriter) error) error {
	return task(w)
}

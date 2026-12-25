package stages

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/storage/manager"
)

var _ = ginkgo.Describe("Archive of all stages", func() {
	ginkgo.It("stores multi-platform images after the stages their layers come from", func(ctx ginkgo.SpecContext) {
		from := &RemoteStorage{
			RegistryClient: &registryStub{},
			StorageManager: &manager.StorageManager{StagesStorage: &stagesStorageStub{stageIDs: []image.StageID{
				*image.NewStageID("common-a", 0),
				*image.NewStageID("stage-a", 1),
				*image.NewStageID("common-b", 0),
				*image.NewStageID("stage-b", 2),
			}}},
		}
		writer := &archiveWriterStub{}

		gomega.Expect(NewArchiveStorage(nil, writer).CopyFromRemote(ctx, from, copyToOptions{All: true})).To(gomega.Succeed())
		gomega.Expect(writer.tags).To(gomega.Equal([]string{"stage-a-1", "stage-b-2", "common-a", "common-b"}))
	})
})

package manager

import (
	"context"
	"errors"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/storage"
	"github.com/werf/werf/v3/pkg/werf"
	"github.com/werf/werf/v3/test/mock"
)

var _ = ginkgo.Describe("Copying a stage from a secondary storage", func() {
	var (
		manager        *StorageManager
		secondary      storage.StagesStorage
		stageID        *image.StageID
		secondaryDesc  *image.StageDesc
		manifestDigest string
	)

	ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
		gomega.Expect(werf.Init(ginkgo.GinkgoT().TempDir(), "")).To(gomega.Succeed())
		previousCache := image.CommonManifestCache
		image.CommonManifestCache = image.NewManifestCache(ginkgo.GinkgoT().TempDir())
		ginkgo.DeferCleanup(func() { image.CommonManifestCache = previousCache })

		manager = newManifestStorageManager(ctx)
		secondary = newManifestStorageManager(ctx).StagesStorage
		backend := mock.NewMockContainerBackend(gomock.NewController(ginkgo.GinkgoT()))
		manager.StagesStorage.(*storage.RepoStagesStorage).ContainerBackend = backend
		secondary.(*storage.RepoStagesStorage).ContainerBackend = backend
		stageID = image.NewStageID(strings.Repeat("a", 56), 1611836746968)

		ginkgo.By("publishing a stage whose manifest is serialized differently from what a container backend would push")
		sourceRef, err := name.NewTag(secondary.ConstructStageImageName(manager.ProjectName, stageID.Digest, stageID.CreationTs))
		gomega.Expect(err).To(gomega.Succeed())
		manifestDigest = pushIndentedManifestImage(ctx, sourceRef)

		secondaryDesc, err = secondary.GetStageDesc(ctx, manager.ProjectName, *stageID)
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(secondaryDesc.Info.GetDigest()).To(gomega.Equal(manifestDigest))
	})

	// cacheStaleDesc puts a description of the stage in the primary repository with another manifest digest
	// into the local manifest cache.
	cacheStaleDesc := func(ctx context.Context) {
		staleDesc := &image.StageDesc{StageID: stageID, Info: &image.Info{
			Name:       manager.StagesStorage.ConstructStageImageName(manager.ProjectName, stageID.Digest, stageID.CreationTs),
			RepoDigest: manager.StagesStorage.Address() + "@sha256:" + strings.Repeat("b", 64),
		}}
		gomega.Expect(storeStageDescIntoLocalManifestCache(ctx, manager.ProjectName, *stageID, manager.StagesStorage, staleDesc)).To(gomega.Succeed())
	}
	cachedDigest := func(ctx context.Context) string {
		desc, err := getStageDesc(ctx, manager.ProjectName, *stageID, manager.StagesStorage, nil, getStageDescOptions{WithLocalManifestCache: true})
		gomega.Expect(err).To(gomega.Succeed())
		return desc.Info.GetDigest()
	}

	ginkgo.It("keeps the manifest digest when both storages are registries", func(ctx ginkgo.SpecContext) {
		desc, err := manager.CopySuitableStageDescByDigest(ctx, secondaryDesc, secondary, manager.StagesStorage, manager.StagesStorage.(*storage.RepoStagesStorage).ContainerBackend, "linux/amd64", image.LayerCompression{})
		gomega.Expect(err).To(gomega.Succeed())

		destinationName := manager.StagesStorage.ConstructStageImageName(manager.ProjectName, stageID.Digest, stageID.CreationTs)
		gomega.Expect(desc.Info.Name).To(gomega.Equal(destinationName))
		gomega.Expect(desc.Info.GetDigest()).To(gomega.Equal(manifestDigest))

		destinationRef, err := name.NewTag(destinationName)
		gomega.Expect(err).To(gomega.Succeed())
		published, err := remote.Get(destinationRef, remote.WithContext(ctx))
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(published.Digest.String()).To(gomega.Equal(manifestDigest))
	})

	ginkgo.It("replaces a stale description of the stage in the local manifest cache", func(ctx ginkgo.SpecContext) {
		cacheStaleDesc(ctx)
		_, err := manager.CopySuitableStageDescByDigest(ctx, secondaryDesc, secondary, manager.StagesStorage, manager.StagesStorage.(*storage.RepoStagesStorage).ContainerBackend, "linux/amd64", image.LayerCompression{})
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(cachedDigest(ctx)).To(gomega.Equal(manifestDigest))
	})

	ginkgo.It("goes through the container backend when the source storage is local", func(ctx ginkgo.SpecContext) {
		backend := manager.StagesStorage.(*storage.RepoStagesStorage).ContainerBackend.(*mock.MockContainerBackend)
		destinationName := manager.StagesStorage.ConstructStageImageName(manager.ProjectName, stageID.Digest, stageID.CreationTs)
		backend.EXPECT().RenameImage(gomock.Any(), gomock.Any(), destinationName, false).Return(errors.New("rename refused"))

		_, err := manager.CopySuitableStageDescByDigest(ctx, secondaryDesc, storage.NewLocalStagesStorage(backend), manager.StagesStorage, backend, "linux/amd64", image.LayerCompression{})
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("rename refused")))
	})

	ginkgo.It("describes a stage of the local storage by the local storage, not by a cache repository that has it", func(ctx ginkgo.SpecContext) {
		backend := manager.StagesStorage.(*storage.RepoStagesStorage).ContainerBackend.(*mock.MockContainerBackend)
		local := storage.NewLocalStagesStorage(backend)
		localName := local.ConstructStageImageName(manager.ProjectName, stageID.Digest, stageID.CreationTs)
		backend.EXPECT().GetImageInfo(gomock.Any(), localName, gomock.Any()).Return(&image.Info{Name: localName}, nil)

		desc, err := getStageDesc(ctx, manager.ProjectName, *stageID, local, []storage.StagesStorage{secondary}, getStageDescOptions{WithLocalManifestCache: true})
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(desc.Info.Name).To(gomega.Equal(localName))

		ginkgo.By("describing a stage of a repository that lacks it by the cache repository")
		desc, err = getStageDesc(ctx, manager.ProjectName, *stageID, manager.StagesStorage, []storage.StagesStorage{secondary}, getStageDescOptions{})
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(desc.Info.Name).To(gomega.Equal(manager.StagesStorage.ConstructStageImageName(manager.ProjectName, stageID.Digest, stageID.CreationTs)))
	})

	ginkgo.It("describes a stage pushed from the local storage as pushed, not as a cache repository has it", func(ctx ginkgo.SpecContext) {
		manager.CacheStagesStorageList = []storage.StagesStorage{secondary}
		backend := manager.StagesStorage.(*storage.RepoStagesStorage).ContainerBackend.(*mock.MockContainerBackend)
		destinationName := manager.StagesStorage.ConstructStageImageName(manager.ProjectName, stageID.Digest, stageID.CreationTs)
		backend.EXPECT().RenameImage(gomock.Any(), gomock.Any(), destinationName, false).DoAndReturn(func(_ context.Context, img container_backend.LegacyImageInterface, newName string, _ bool) error {
			img.SetName(newName)
			return nil
		})
		var pushedDigest string
		compression := image.LayerCompression{Format: image.LayerCompressionZstd}
		backend.EXPECT().Push(gomock.Any(), destinationName, gomock.Any()).DoAndReturn(func(ctx context.Context, ref string, opts container_backend.PushOpts) error {
			gomega.Expect(opts.LayerCompression).To(gomega.Equal(compression))
			tag, err := name.NewTag(ref)
			gomega.Expect(err).To(gomega.Succeed())
			img, err := random.Image(1, 1)
			gomega.Expect(err).To(gomega.Succeed())
			digest, err := img.Digest()
			gomega.Expect(err).To(gomega.Succeed())
			pushedDigest = digest.String()
			return remote.Write(tag, img, remote.WithContext(ctx))
		})

		cacheStaleDesc(ctx)
		desc, err := manager.CopySuitableStageDescByDigest(ctx, secondaryDesc, storage.NewLocalStagesStorage(backend), manager.StagesStorage, backend, "linux/amd64", compression)
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(desc.Info.Name).To(gomega.Equal(destinationName))
		gomega.Expect(pushedDigest).NotTo(gomega.Equal(manifestDigest))
		gomega.Expect(desc.Info.GetDigest()).To(gomega.Equal(pushedDigest))
		gomega.Expect(cachedDigest(ctx)).To(gomega.Equal(pushedDigest))
	})

	ginkgo.It("keeps the stage the repository already has when the source storage is local, and lists it again", func(ctx ginkgo.SpecContext) {
		backend := manager.StagesStorage.(*storage.RepoStagesStorage).ContainerBackend.(*mock.MockContainerBackend)
		_, err := manager.StagesStorage.CopyFromStorage(ctx, secondary, manager.ProjectName, *stageID, storage.CopyFromStorageOptions{})
		gomega.Expect(err).To(gomega.Succeed())
		manager.StagesStorage.ForgetStage(ctx, manager.ProjectName, stageID.Digest, stageID.CreationTs, storage.NewStageObservation())
		gomega.Expect(manager.StagesStorage.GetStagesIDsByDigest(ctx, manager.ProjectName, stageID.Digest, 0)).To(gomega.BeEmpty())

		// The container backend expects no calls: nothing is pushed.
		cacheStaleDesc(ctx)
		desc, err := manager.CopySuitableStageDescByDigest(ctx, secondaryDesc, storage.NewLocalStagesStorage(backend), manager.StagesStorage, backend, "linux/amd64", image.LayerCompression{})
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(desc.Info.Name).To(gomega.Equal(manager.StagesStorage.ConstructStageImageName(manager.ProjectName, stageID.Digest, stageID.CreationTs)))
		gomega.Expect(desc.Info.GetDigest()).To(gomega.Equal(manifestDigest))
		gomega.Expect(cachedDigest(ctx)).To(gomega.Equal(manifestDigest))
		gomega.Expect(manager.StagesStorage.GetStagesIDsByDigest(ctx, manager.ProjectName, stageID.Digest, 0)).To(gomega.ConsistOf(*stageID))
	})
})

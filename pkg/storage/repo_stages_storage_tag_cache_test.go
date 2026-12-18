package storage

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/docker_registry"
	"github.com/werf/werf/v3/pkg/image"
)

var _ = ginkgo.Describe("RepoStagesStorage published stage tags", func() {
	ginkgo.It("makes a stored stage visible to cached lookups without another tags listing", func(ctx ginkgo.SpecContext) {
		storage, tagsListRequests := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000)
		stageImageName := storage.ConstructStageImageName("", stageID.Digest, stageID.CreationTs)

		stageIDs, err := storage.GetStagesIDsByDigest(ctx, "", tagCacheStageDigest, 0)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(stageIDs).To(gomega.BeEmpty())
		gomega.Expect(tagsListRequests.Load()).To(gomega.Equal(int32(1)))

		gomega.Expect(storage.StoreImage(ctx, container_backend.NewLegacyStageImage(nil, stageImageName, storage.ContainerBackend, ""))).To(gomega.Succeed())

		gomega.Expect(cachedStageIDs(ctx, storage)).To(gomega.Equal([]string{stageID.String()}))
		gomega.Expect(tagsListRequests.Load()).To(gomega.Equal(int32(1)))
	})

	ginkgo.It("does not make a stage visible when the push fails", func(ctx ginkgo.SpecContext) {
		storage, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{pushErr: errors.New("push refused")})
		stageImageName := storage.ConstructStageImageName("", tagCacheStageDigest, 1700000000)

		_, err := storage.GetStagesIDsByDigest(ctx, "", tagCacheStageDigest, 0)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		err = storage.StoreImage(ctx, container_backend.NewLegacyStageImage(nil, stageImageName, storage.ContainerBackend, ""))
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("push refused")))

		gomega.Expect(cachedStageIDs(ctx, storage)).To(gomega.BeEmpty())
	})

	ginkgo.It("makes a mutated stage visible to cached lookups without another tags listing", func(ctx ginkgo.SpecContext) {
		storage, tagsListRequests := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000)
		sourceReference := fmt.Sprintf("%s:source", storage.RepoAddress)
		pushRandomImage(sourceReference)

		stageIDs, err := storage.GetStagesIDsByDigest(ctx, "", tagCacheStageDigest, 0)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(stageIDs).To(gomega.BeEmpty())
		gomega.Expect(tagsListRequests.Load()).To(gomega.Equal(int32(1)))

		destinationReference := storage.ConstructStageImageName("", stageID.Digest, stageID.CreationTs)
		stageImage := container_backend.NewLegacyStageImage(nil, destinationReference, storage.ContainerBackend, "")
		gomega.Expect(storage.MutateAndPushImage(ctx, sourceReference, destinationReference, image.SpecConfig{}, stageImage, MutateAndPushImageOptions{})).To(gomega.Succeed())

		gomega.Expect(cachedStageIDs(ctx, storage)).To(gomega.Equal([]string{stageID.String()}))
		gomega.Expect(tagsListRequests.Load()).To(gomega.Equal(int32(1)))
	})

	ginkgo.It("makes a rejected stage visible to cached lookups without another tags listing", func(ctx ginkgo.SpecContext) {
		storage, tagsListRequests := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000)
		stageImageName := storage.ConstructStageImageName("", stageID.Digest, stageID.CreationTs)
		pushRandomImage(stageImageName)

		stageIDs, err := storage.GetStagesIDsByDigest(ctx, "", tagCacheStageDigest, 0)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(stageStrings(stageIDs)).To(gomega.Equal([]string{stageID.String()}))
		gomega.Expect(tagsListRequests.Load()).To(gomega.Equal(int32(1)))

		gomega.Expect(storage.RejectStage(ctx, "", stageID.Digest, stageID.CreationTs)).To(gomega.Succeed())

		_, err = storage.GetStageDesc(ctx, "", *stageID)
		gomega.Expect(err).To(gomega.MatchError(ErrStageRejected))
		gomega.Expect(tagsListRequests.Load()).To(gomega.Equal(int32(1)))
	})

	ginkgo.It("does not make a mutated stage visible when the mutation fails", func(ctx ginkgo.SpecContext) {
		storage, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		destinationReference := storage.ConstructStageImageName("", tagCacheStageDigest, 1700000000)

		_, err := storage.GetStagesIDsByDigest(ctx, "", tagCacheStageDigest, 0)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		stageImage := container_backend.NewLegacyStageImage(nil, destinationReference, storage.ContainerBackend, "")
		err = storage.MutateAndPushImage(ctx, fmt.Sprintf("%s:missing", storage.RepoAddress), destinationReference, image.SpecConfig{}, stageImage, MutateAndPushImageOptions{})
		gomega.Expect(err).To(gomega.HaveOccurred())

		gomega.Expect(cachedStageIDs(ctx, storage)).To(gomega.BeEmpty())
	})

	ginkgo.It("makes a stage copied from another registry visible to cached lookups without another tags listing", func(ctx ginkgo.SpecContext) {
		storage, tagsListRequests := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		source, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000)
		pushRandomImage(source.ConstructStageImageName("", stageID.Digest, stageID.CreationTs))

		stageIDs, err := storage.GetStagesIDsByDigest(ctx, "", tagCacheStageDigest, 0)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(stageIDs).To(gomega.BeEmpty())
		gomega.Expect(tagsListRequests.Load()).To(gomega.Equal(int32(1)))

		_, err = storage.CopyFromStorage(ctx, source, "", *stageID, CopyFromStorageOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Expect(cachedStageIDs(ctx, storage)).To(gomega.Equal([]string{stageID.String()}))
		gomega.Expect(tagsListRequests.Load()).To(gomega.Equal(int32(1)))
	})

	ginkgo.It("does not make a stage visible when copying it from another registry fails", func(ctx ginkgo.SpecContext) {
		storage, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		source, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000)

		_, err := storage.GetStagesIDsByDigest(ctx, "", tagCacheStageDigest, 0)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		_, err = storage.CopyFromStorage(ctx, source, "", *stageID, CopyFromStorageOptions{})
		gomega.Expect(err).To(gomega.HaveOccurred())

		gomega.Expect(cachedStageIDs(ctx, storage)).To(gomega.BeEmpty())
	})
})

var _ = ginkgo.Describe("RepoStagesStorage unavailable stage tags", func() {
	// observation is a finding about the stage of index stage: available or not, by the observation at
	// after a base one.
	type observation struct {
		stage     int
		available bool
		at        uint64
	}
	available := func(at uint64) observation { return observation{available: true, at: at} }
	unavailable := func(at uint64) observation { return observation{at: at} }

	newRepoStagesStorage := func(ctx context.Context, repoAddress string) *RepoStagesStorage {
		dockerRegistry, err := docker_registry.NewDockerRegistry(ctx, repoAddress, docker_registry.DefaultImplementationName, docker_registry.DockerRegistryOptions{InsecureRegistry: true})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return NewRepoStagesStorage(&NewRepoStagesStorageOptions{RepoAddress: repoAddress, DockerRegistry: dockerRegistry, ContainerBackend: &pushStageBackendStub{}})
	}
	stageReference := func(storage *RepoStagesStorage, stage int) string {
		return storage.ConstructStageImageName("", tagCacheStageDigest, 1700000000+int64(stage))
	}
	deleteImage := func(reference string) {
		ref, err := name.ParseReference(reference, name.Insecure)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(remote.Delete(ref)).To(gomega.Succeed())
	}

	// newListedStagesStorage returns a stages storage that lists the given number of stages, with the
	// stages, and the listings to check: the cached one, as the previous listing left it, and a fresh one.
	newListedStagesStorage := func(ctx context.Context, count int) (*RepoStagesStorage, []string, func(*RepoStagesStorage) [][]string) {
		storage, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		var stages []string
		for i := range count {
			pushRandomImage(stageReference(storage, i))
			stages = append(stages, image.NewStageID(tagCacheStageDigest, 1700000000+int64(i)).String())
		}
		listings := func(storage *RepoStagesStorage) [][]string {
			var res [][]string
			for _, opts := range [][]docker_registry.Option{{docker_registry.WithCachedTags()}, nil} {
				tags, err := storage.Tags(ctx, storage.RepoAddress, opts...)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				res = append(res, tags)
			}
			return res
		}
		gomega.Expect(listings(storage)).To(gomega.HaveEach(gomega.ConsistOf(stages)))
		return storage, stages, listings
	}

	observe := func(ctx context.Context, storage *RepoStagesStorage, base uint64, o observation) {
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000+int64(o.stage))
		if o.available {
			storage.observeStageTag(ctx, stageReference(storage, o.stage), true, base+o.at)
		} else {
			storage.ForgetStage(ctx, "", stageID.Digest, stageID.CreationTs, base+o.at)
		}
	}

	ginkgo.DescribeTable("lists a stage unless its latest observation found it unavailable, whatever the order in which observations arrive",
		func(ctx ginkgo.SpecContext, listed bool, observations ...observation) {
			storage, stages, listings := newListedStagesStorage(ctx, 2)
			base := NewStageObservation()
			for _, o := range observations {
				observe(ctx, storage, base, o)
				// A listing between observations must not change the cached listing.
				listings(storage)
			}

			expected := stages[1:]
			if listed {
				expected = stages
			}
			gomega.Expect(listings(storage)).To(gomega.HaveEach(gomega.ConsistOf(expected)))
		},
		ginkgo.Entry("found unavailable", false, unavailable(1)),
		ginkgo.Entry("found available after a read found it unavailable", true, unavailable(1), available(2)),
		ginkgo.Entry("found unavailable again after it was found available", false, unavailable(1), available(2), unavailable(3)),
		ginkgo.Entry("found unavailable by a read that started before it was published and returned after it", true, available(2), unavailable(1)),
		ginkgo.Entry("found available by a read that started before a read that found it unavailable and returned after it", false, unavailable(2), available(1)),
		ginkgo.Entry("found unavailable by a read that returned after a later read found it unavailable", false, unavailable(3), unavailable(1), available(2)),
		ginkgo.Entry("found available by a read that returned after a later publication", true, available(3), available(1), unavailable(2)),
	)

	ginkgo.DescribeTable("lists a stage found unavailable again once the storage publishes it, until it is found unavailable again",
		func(ctx ginkgo.SpecContext, publish func(ctx context.Context, storage *RepoStagesStorage, reference string) error) {
			storage, stages, listings := newListedStagesStorage(ctx, 2)
			stageID := image.NewStageID(tagCacheStageDigest, 1700000000)
			storage.ForgetStage(ctx, "", stageID.Digest, stageID.CreationTs, NewStageObservation())
			gomega.Expect(listings(storage)).To(gomega.HaveEach(gomega.ConsistOf(stages[1:])))

			gomega.Expect(publish(ctx, storage, stageReference(storage, 0))).To(gomega.Succeed())
			gomega.Expect(listings(storage)).To(gomega.HaveEach(gomega.ConsistOf(stages)))

			// The cached listing has the tags the storage published, which must be left out as well.
			storage.ForgetStage(ctx, "", stageID.Digest, stageID.CreationTs, NewStageObservation())
			gomega.Expect(listings(storage)).To(gomega.HaveEach(gomega.ConsistOf(stages[1:])))
		},
		ginkgo.Entry("by storing it", func(ctx context.Context, storage *RepoStagesStorage, reference string) error {
			return storage.StoreImage(ctx, container_backend.NewLegacyStageImage(nil, reference, storage.ContainerBackend, ""))
		}),
		ginkgo.Entry("by mutating an image into it", func(ctx context.Context, storage *RepoStagesStorage, reference string) error {
			// Another repository, so that the source is not in the listings.
			source := strings.TrimSuffix(storage.RepoAddress, "/werf") + "/source:latest"
			pushRandomImage(source)
			return storage.MutateAndPushImage(ctx, source, reference, image.SpecConfig{}, container_backend.NewLegacyStageImage(nil, reference, storage.ContainerBackend, ""), MutateAndPushImageOptions{})
		}),
		ginkgo.Entry("by posting its manifest", func(ctx context.Context, storage *RepoStagesStorage, reference string) error {
			return storage.PostManifest(ctx, reference, container_backend.PostManifestOpts{})
		}),
		ginkgo.Entry("by copying it from another storage", func(ctx context.Context, storage *RepoStagesStorage, reference string) error {
			source, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
			pushRandomImage(stageReference(source, 0))
			deleteImage(reference)
			_, err := storage.CopyFromStorage(ctx, source, "", *image.NewStageID(tagCacheStageDigest, 1700000000), CopyFromStorageOptions{})
			return err
		}),
		ginkgo.Entry("when about to copy it, by finding it already published", func(ctx context.Context, storage *RepoStagesStorage, reference string) error {
			source, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
			_, err := storage.CopyFromStorage(ctx, source, "", *image.NewStageID(tagCacheStageDigest, 1700000000), CopyFromStorageOptions{})
			return err
		}),
	)

	ginkgo.It("does not leave a stage out in another storage of the same repository", func(ctx ginkgo.SpecContext) {
		storage, stages, listings := newListedStagesStorage(ctx, 2)
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000)
		storage.ForgetStage(ctx, "", stageID.Digest, stageID.CreationTs, NewStageObservation())
		gomega.Expect(listings(storage)).To(gomega.HaveEach(gomega.ConsistOf(stages[1:])))

		gomega.Expect(listings(newRepoStagesStorage(ctx, storage.RepoAddress))).To(gomega.HaveEach(gomega.ConsistOf(stages)))
	})

	ginkgo.It("selects a stage only by the tag the storage publishes and reads it by", func(ctx ginkgo.SpecContext) {
		storage, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000)
		pushRandomImage(stageReference(storage, 0))
		// Tags of the same digest and creation timestamp in another form.
		pushRandomImage(fmt.Sprintf("%s:%s-0%d", storage.RepoAddress, stageID.Digest, stageID.CreationTs))
		pushRandomImage(fmt.Sprintf("%s:%sx-%d", storage.RepoAddress, stageID.Digest, stageID.CreationTs))

		gomega.Expect(storage.GetStagesIDsByDigest(ctx, "", stageID.Digest, 0)).To(gomega.ConsistOf(*stageID))

		storage.ForgetStage(ctx, "", stageID.Digest, stageID.CreationTs, NewStageObservation())
		gomega.Expect(storage.GetStagesIDsByDigest(ctx, "", stageID.Digest, 0)).To(gomega.BeEmpty())
	})

	// Checked by the race detector: one goroutine keeps observing the stage while another keeps filtering
	// a listing.
	ginkgo.It("filters a listing while the stage is observed", func(ctx ginkgo.SpecContext) {
		storage, stages, _ := newListedStagesStorage(ctx, 1)
		reference := stageReference(storage, 0)
		base := NewStageObservation()
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range 1000 {
				storage.observeStageTag(ctx, reference, i%2 == 0, base+uint64(i)+1)
			}
		})
		wg.Go(func() {
			for range 1000 {
				storage.withoutUnavailableStageTags(stages)
			}
		})
		wg.Wait()
	})

	ginkgo.It("lists each stage by its latest observation when observations and listings run concurrently", func(ctx ginkgo.SpecContext) {
		const stagesCount, observationsCount, listingsCount = 4, 200, 20
		storage, stages, listings := newListedStagesStorage(ctx, stagesCount)

		rnd := rand.New(rand.NewSource(ginkgo.GinkgoRandomSeed()))
		latest := map[int]observation{}
		var observations []observation
		for i, at := range rnd.Perm(observationsCount) {
			o := observation{stage: i % stagesCount, available: rnd.Intn(2) == 0, at: uint64(at) + 1}
			if o.at > latest[o.stage].at {
				latest[o.stage] = o
			}
			observations = append(observations, o)
		}
		var expected []string
		for i, stage := range stages {
			if latest[i].available {
				expected = append(expected, stage)
			}
		}

		base := NewStageObservation()
		var wg sync.WaitGroup
		for _, o := range observations {
			wg.Go(func() {
				defer ginkgo.GinkgoRecover()
				observe(ctx, storage, base, o)
			})
		}
		for range listingsCount {
			wg.Go(func() {
				defer ginkgo.GinkgoRecover()
				listings(storage)
			})
		}
		wg.Wait()

		gomega.Expect(listings(storage)).To(gomega.HaveEach(gomega.ConsistOf(expected)))
	})
})

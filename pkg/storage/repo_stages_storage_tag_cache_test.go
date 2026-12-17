package storage

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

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
		gomega.Expect(storage.MutateAndPushImage(ctx, sourceReference, destinationReference, image.SpecConfig{}, stageImage)).To(gomega.Succeed())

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
		err = storage.MutateAndPushImage(ctx, fmt.Sprintf("%s:missing", storage.RepoAddress), destinationReference, image.SpecConfig{}, stageImage)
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
	// observation is a finding about the stage of index stage: available or not, at second at after a base time.
	type observation struct {
		stage     int
		available bool
		at        time.Duration
	}
	available := func(at int) observation { return observation{available: true, at: time.Duration(at) * time.Second} }
	unavailable := func(at int) observation { return observation{at: time.Duration(at) * time.Second} }

	// newListedStagesStorage returns a stages storage that lists the given number of stages, with the
	// stages, and the listings to check: a fresh one and a cached one.
	newListedStagesStorage := func(ctx context.Context, count int) (*RepoStagesStorage, []string, func() [][]string) {
		storage, _ := newTagCacheRepoStagesStorage(ctx, &pushStageBackendStub{})
		var stages []string
		for i := range count {
			stageID := image.NewStageID(tagCacheStageDigest, 1700000000+int64(i))
			pushRandomImage(storage.ConstructStageImageName("", stageID.Digest, stageID.CreationTs))
			stages = append(stages, stageID.String())
		}
		listings := func() [][]string {
			var res [][]string
			for _, opts := range [][]docker_registry.Option{nil, {docker_registry.WithCachedTags()}} {
				tags, err := storage.Tags(ctx, storage.RepoAddress, opts...)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				res = append(res, tags)
			}
			return res
		}
		gomega.Expect(listings()).To(gomega.HaveEach(gomega.ConsistOf(stages)))
		return storage, stages, listings
	}

	observe := func(ctx context.Context, storage *RepoStagesStorage, base time.Time, o observation) {
		stageID := image.NewStageID(tagCacheStageDigest, 1700000000+int64(o.stage))
		if o.available {
			storage.addCachedTagAvailableAt(ctx, storage.ConstructStageImageName("", stageID.Digest, stageID.CreationTs), base.Add(o.at))
		} else {
			storage.ForgetStage(ctx, "", stageID.Digest, stageID.CreationTs, base.Add(o.at))
		}
	}

	ginkgo.DescribeTable("lists a stage unless its latest observation found it unavailable, whatever the order in which observations arrive",
		func(ctx ginkgo.SpecContext, listed bool, observations ...observation) {
			storage, stages, listings := newListedStagesStorage(ctx, 2)
			base := time.Now()
			for _, o := range observations {
				observe(ctx, storage, base, o)
				// A listing between observations must not change the cached listing.
				listings()
			}

			expected := stages[1:]
			if listed {
				expected = stages
			}
			gomega.Expect(listings()).To(gomega.HaveEach(gomega.ConsistOf(expected)))
		},
		ginkgo.Entry("found unavailable", false, unavailable(1)),
		ginkgo.Entry("published after a read found it unavailable", true, unavailable(1), available(2)),
		ginkgo.Entry("found unavailable again after it was published", false, unavailable(1), available(2), unavailable(3)),
		ginkgo.Entry("found unavailable by a read that started before a publication and returned after it", true, available(2), unavailable(1)),
		ginkgo.Entry("found available by a read that started before a read that found it unavailable and returned after it", false, unavailable(2), available(1)),
		ginkgo.Entry("found unavailable by a read that returned after a later read found it unavailable", false, unavailable(3), unavailable(1), available(2)),
		ginkgo.Entry("found available by a read that returned after a later publication", true, available(3), available(1), unavailable(2)),
		ginkgo.Entry("found unavailable and published at the same time, in this order", true, unavailable(1), available(1)),
		ginkgo.Entry("published and found unavailable at the same time, in this order", false, available(1), unavailable(1)),
	)

	ginkgo.It("lists each stage by its latest observation when observations and listings run concurrently", func(ctx ginkgo.SpecContext) {
		const stagesCount, observationsCount, listingsCount = 4, 200, 20
		storage, stages, listings := newListedStagesStorage(ctx, stagesCount)

		rnd := rand.New(rand.NewSource(ginkgo.GinkgoRandomSeed()))
		latest := map[int]observation{}
		var observations []observation
		for i, at := range rnd.Perm(observationsCount) {
			o := observation{stage: i % stagesCount, available: rnd.Intn(2) == 0, at: time.Duration(at) * time.Millisecond}
			if o.at >= latest[o.stage].at {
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

		base := time.Now()
		var wg sync.WaitGroup
		for _, o := range observations {
			wg.Go(func() { observe(ctx, storage, base, o) })
		}
		for range listingsCount {
			wg.Go(func() { listings() })
		}
		wg.Wait()

		gomega.Expect(listings()).To(gomega.HaveEach(gomega.ConsistOf(expected)))
	})
})

package lock_manager

import (
	"errors"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/storage"
)

var _ = ginkgo.Describe("Synchronization server record", func() {
	unavailable := errors.New("registry unavailable")

	ginkgo.It("registers the specified server in a new repo", func(ctx ginkgo.SpecContext) {
		repo := &syncServerRecordStorage{}
		server, err := GetOrCreateSyncServer(ctx, "project", "https://specified", repo)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(server).To(gomega.Equal("https://specified"))
		gomega.Expect(repo.servers()).To(gomega.Equal([]string{"https://specified"}))
		gomega.Expect(repo.records[0].TimestampMillisec).To(gomega.BeNumerically(">", 0))
	})

	ginkgo.It("prefers the oldest registered server to the specified one", func(ctx ginkgo.SpecContext) {
		repo := &syncServerRecordStorage{records: []*storage.SyncServerRecord{
			{Server: "https://new", TimestampMillisec: 20},
			{Server: "https://old", TimestampMillisec: 10},
		}}
		server, err := GetOrCreateSyncServer(ctx, "project", "https://specified", repo)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(server).To(gomega.Equal("https://old"))
		gomega.Expect(CreateSyncServerRecord(ctx, "project", "https://specified", repo)).To(gomega.Succeed())
		gomega.Expect(repo.servers()).To(gomega.Equal([]string{"https://new", "https://old"}))
	})

	ginkgo.It("does not register a server when the records cannot be read", func(ctx ginkgo.SpecContext) {
		repo := &syncServerRecordStorage{readErr: unavailable}
		_, err := GetOrCreateSyncServer(ctx, "project", "https://specified", repo)
		gomega.Expect(err).To(gomega.MatchError(unavailable))
		gomega.Expect(CreateSyncServerRecord(ctx, "project", "https://specified", repo)).To(gomega.MatchError(unavailable))
		gomega.Expect(repo.records).To(gomega.BeEmpty())
	})

	ginkgo.It("does not return a server that could not be registered", func(ctx ginkgo.SpecContext) {
		repo := &syncServerRecordStorage{writeErr: unavailable}
		server, err := GetOrCreateSyncServer(ctx, "project", "https://specified", repo)
		gomega.Expect(err).To(gomega.MatchError(unavailable))
		gomega.Expect(server).To(gomega.BeEmpty())
		gomega.Expect(OverwriteSyncServerRepo(ctx, "project", "https://specified", repo)).To(gomega.MatchError(unavailable))
	})
})

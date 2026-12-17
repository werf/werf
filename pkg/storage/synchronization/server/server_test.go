package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/lockgate/pkg/distributed_locker"
	"github.com/werf/lockgate/pkg/distributed_locker/optimistic_locking_store"
)

func TestServer(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "Synchronization server")
}

var _ = ginkgo.Describe("Landing page", func() {
	ginkgo.DescribeTable("writes the configured address literally", func(address string) {
		original := DefaultAddress
		DefaultAddress = address
		ginkgo.DeferCleanup(func() { DefaultAddress = original })
		response := httptest.NewRecorder()
		server := &handler{}
		server.handleLanding(response, httptest.NewRequest("GET", "/", nil))
		gomega.Expect(response.Code).To(gomega.Equal(200))
		gomega.Expect(response.Body.String()).To(gomega.ContainSubstring("--synchronization=" + address))
		gomega.Expect(response.Body.String()).NotTo(gomega.ContainSubstring("%!"))
	},
		ginkgo.Entry("default", "https://synchronization.werf.io"),
		ginkgo.Entry("percent-encoded path", "https://example.com/path%20segment"),
	)
})

// The fields werf 1.2 (v1.2.0-v1.2.76) and werf 1.1 (v1.1.23-v1.1.36) stages storage cache clients
// decode, as declared in their pkg/storage/synchronization_server and pkg/image packages.
type oldClientStageID struct {
	Digest    string `json:"digest"`
	Signature string `json:"signature"`
	UniqueID  int64  `json:"uniqueID"`
}

type oldClientResponse struct {
	Err    util.SerializableError `json:"err"`
	Found  bool                   `json:"found"`
	Stages []oldClientStageID     `json:"stages"`
}

var _ = ginkgo.Describe("Stages storage cache API of werf 1.1 and 1.2 clients", func() {
	ginkgo.It("answers reads with a cache miss and writes with success, storing nothing", func() {
		server := httptest.NewServer(newHandler(func(string) (distributed_locker.DistributedLockerBackend, error) {
			return distributed_locker.NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore()), nil
		}))
		ginkgo.DeferCleanup(server.Close)

		const cacheMiss, done = "{\"err\":\"\",\"found\":false,\"stages\":null}\n", "{\"err\":\"\"}\n"
		// Each store comes before the reads of the same stages, so the reads show that nothing was stored.
		for _, call := range []struct{ path, request, response string }{
			{"/stages-storage-cache/v1/store-stages-by-digest", `{"projectName":"demo","digest":"d1","stages":[{"digest":"d1","uniqueID":1}]}`, done},
			{"/stages-storage-cache/v1/get-stages-by-digest", `{"projectName":"demo","digest":"d1"}`, cacheMiss},
			{"/stages-storage-cache/v1/get-all-stages", `{"projectName":"demo"}`, cacheMiss},
			{"/stages-storage-cache/v1/delete-stages-by-digest", `{"projectName":"demo","digest":"d1"}`, done},
			{"/stages-storage-cache/v1/delete-all-stages", `{"projectName":"demo"}`, done},
			{"/stages-storage-cache/store-stages-by-signature", `{"projectName":"demo","signature":"s1","stages":[{"signature":"s1","uniqueID":1}]}`, done},
			{"/stages-storage-cache/get-stages-by-signature", `{"projectName":"demo","signature":"s1"}`, cacheMiss},
			{"/stages-storage-cache/get-all-stages", `{"projectName":"demo"}`, cacheMiss},
			{"/stages-storage-cache/delete-stages-by-signature", `{"projectName":"demo","signature":"s1"}`, done},
			{"/stages-storage-cache/delete-all-stages", `{"projectName":"demo"}`, done},
		} {
			response, err := http.Post(server.URL+"/4d2c8f0e-8a1b-4c55-9d3e-0f6a7b8c9d10"+call.path, "", strings.NewReader(call.request))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(response.StatusCode).To(gomega.Equal(http.StatusOK), call.path)
			gomega.Expect(string(body)).To(gomega.Equal(call.response), call.path)

			var decoded oldClientResponse
			gomega.Expect(json.Unmarshal(body, &decoded)).To(gomega.Succeed(), call.path)
			gomega.Expect(decoded.Err.Error).NotTo(gomega.HaveOccurred(), call.path)
		}
	})

	ginkgo.It("does not answer other stages storage cache paths", func() {
		server := httptest.NewServer(newHandler(func(string) (distributed_locker.DistributedLockerBackend, error) {
			return distributed_locker.NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore()), nil
		}))
		ginkgo.DeferCleanup(server.Close)

		for _, path := range []string{"/stages-storage-cache/v1/get-images", "/stages-storage-cache/get-images"} {
			response, err := http.Post(server.URL+"/4d2c8f0e-8a1b-4c55-9d3e-0f6a7b8c9d10"+path, "", strings.NewReader(`{"projectName":"demo"}`))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			response.Body.Close()
			gomega.Expect(response.StatusCode).To(gomega.Equal(http.StatusNotFound), path)
		}
	})
})

package server

import (
	"encoding/json"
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

// The fields the stages storage cache clients of werf 1.1 (from v1.1.21+fix11) and werf 1.2 before v1.2.77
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
	const clientID = "/client-id-set-by-hand"

	post := func(server http.Handler, path, request string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader(request)))
		return response
	}

	ginkgo.It("answers reads with a cache miss and writes with success, storing nothing and creating no client handler", func() {
		server := newHandler(func(string) (distributed_locker.DistributedLockerBackend, error) {
			ginkgo.Fail("stub requests must not create a client handler")
			return nil, nil
		})

		const cacheMiss, done = "{\"err\":\"\",\"found\":false,\"stages\":null}\n", "{\"err\":\"\"}\n"
		// Clients read before they store; the reads after a store show that nothing was stored.
		for _, call := range []struct{ path, request, response string }{
			{"/stages-storage-cache/v1/get-all-stages", `{"projectName":"demo"}`, cacheMiss},
			{"/stages-storage-cache/get-all-stages", `{"projectName":"demo"}`, cacheMiss},
			{"/stages-storage-cache/v1/delete-stages-by-digest", `{"projectName":"demo","digest":"d0"}`, done},
			{"/stages-storage-cache/delete-stages-by-signature", `{"projectName":"demo","signature":"s0"}`, done},
			{"/stages-storage-cache/v1/get-stages-by-digest", `{"projectName":"demo","digest":"d1"}`, cacheMiss},
			{"/stages-storage-cache/v1/store-stages-by-digest", `{"projectName":"demo","digest":"d1","stages":[{"digest":"d1","uniqueID":1}]}`, done},
			{"/stages-storage-cache/v1/store-stages-by-digest", `{"projectName":"demo","digest":"d2","stages":null}`, done},
			{"/stages-storage-cache/v1/get-stages-by-digest", `{"projectName":"demo","digest":"d1"}`, cacheMiss},
			{"/stages-storage-cache/v1/get-stages-by-digest", `{"projectName":"demo","digest":"d2"}`, cacheMiss},
			{"/stages-storage-cache/v1/get-all-stages", `{"projectName":"demo"}`, cacheMiss},
			{"/stages-storage-cache/v1/delete-stages-by-digest", `{"projectName":"demo","digest":"d1"}`, done},
			{"/stages-storage-cache/v1/delete-all-stages", `{"projectName":"demo"}`, done},
			{"/stages-storage-cache/get-stages-by-signature", `{"projectName":"demo","signature":"s1"}`, cacheMiss},
			{"/stages-storage-cache/store-stages-by-signature", `{"projectName":"demo","signature":"s1","stages":[{"signature":"s1","uniqueID":1}]}`, done},
			{"/stages-storage-cache/store-stages-by-signature", `{"projectName":"demo","signature":"s2","stages":null}`, done},
			{"/stages-storage-cache/get-stages-by-signature", `{"projectName":"demo","signature":"s1"}`, cacheMiss},
			{"/stages-storage-cache/get-stages-by-signature", `{"projectName":"demo","signature":"s2"}`, cacheMiss},
			{"/stages-storage-cache/get-all-stages", `{"projectName":"demo"}`, cacheMiss},
			{"/stages-storage-cache/delete-stages-by-signature", `{"projectName":"demo","signature":"s1"}`, done},
			{"/stages-storage-cache/delete-all-stages", `{"projectName":"demo"}`, done},
		} {
			response := post(server, clientID+call.path, call.request)
			gomega.Expect(response.Code).To(gomega.Equal(http.StatusOK), call.path)
			gomega.Expect(response.Header().Get("Content-Type")).To(gomega.Equal("text/plain; charset=utf-8"), call.path)
			gomega.Expect(response.Result().ContentLength).To(gomega.BeElementOf(int64(-1), int64(len(call.response))), call.path)
			gomega.Expect(response.Body.String()).To(gomega.Equal(call.response), call.path)

			var decoded oldClientResponse
			gomega.Expect(json.Unmarshal(response.Body.Bytes(), &decoded)).To(gomega.Succeed(), call.path)
			gomega.Expect(decoded.Err.Error).NotTo(gomega.HaveOccurred(), call.path)
		}
	})

	ginkgo.It("leaves other paths to the client handler", func() {
		server := newHandler(func(string) (distributed_locker.DistributedLockerBackend, error) {
			return distributed_locker.NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore()), nil
		})

		response := post(server, "/health", `{"echo":"ping"}`)
		gomega.Expect(response.Code).To(gomega.Equal(http.StatusOK))
		var health healthResponse
		gomega.Expect(json.Unmarshal(response.Body.Bytes(), &health)).To(gomega.Succeed())
		gomega.Expect(health.Status).To(gomega.Equal("OK"))
		gomega.Expect(health.Echo).To(gomega.Equal("ping"))

		response = post(server, "/new-client-id", `{}`)
		gomega.Expect(response.Code).To(gomega.Equal(http.StatusOK))
		var newClientID NewClientIDResponse
		gomega.Expect(json.Unmarshal(response.Body.Bytes(), &newClientID)).To(gomega.Succeed())
		gomega.Expect(newClientID.ClientID).NotTo(gomega.BeEmpty())

		response = post(server, clientID+"/locker/acquire", `{"lockName":"demo","opts":{"shared":false}}`)
		gomega.Expect(response.Code).To(gomega.Equal(http.StatusOK))
		var acquired distributed_locker.AcquireResponse
		gomega.Expect(json.Unmarshal(response.Body.Bytes(), &acquired)).To(gomega.Succeed())
		gomega.Expect(acquired.Err.Error).NotTo(gomega.HaveOccurred())
		gomega.Expect(acquired.LockHandle.LockName).To(gomega.Equal("demo"))
		gomega.Expect(acquired.LockHandle.UUID).NotTo(gomega.BeEmpty())

		for _, path := range []string{
			clientID + "/stages-storage-cache/v2/get-all-stages",
			clientID + "/stages-storage-cache/v1/get-images",
			clientID + "/stages-storage-cache/get-images",
			clientID + "/stages-storage-cache/v1/get-stages-by-signature",
			clientID + "/stages-storage-cache/get-stages-by-digest",
			clientID + "/stages-storage-cache/v1/store-stages-by-signature",
			clientID + "/stages-storage-cache/v1/delete-stages-by-signature",
			clientID + "/stages-storage-cache/store-stages-by-digest",
			clientID + "/stages-storage-cache/delete-stages-by-digest",
			clientID + "/stages-storage-cache/v1/get-all-stages/",
			clientID + "/stages-storage-cache/v1/get-all-stages/extra",
			"/stages-storage-cache/v1/get-all-stages",
			"/stages-storage-cache/get-all-stages",
		} {
			gomega.Expect(post(server, path, `{"projectName":"demo"}`).Code).To(gomega.Equal(http.StatusNotFound), path)
		}
	})
})

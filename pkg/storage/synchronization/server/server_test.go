package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/distributed_locker"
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

var _ = ginkgo.Describe("Handler", func() {
	var (
		url      string
		backends map[string]*lockerBackendStub
	)

	ginkgo.BeforeEach(func() {
		backends = map[string]*lockerBackendStub{}
		server := httptest.NewServer(newHandler(func(clientID string) (distributed_locker.DistributedLockerBackend, error) {
			if clientID == "broken" {
				return nil, errors.New("no backend")
			}
			backends[clientID] = &lockerBackendStub{}
			return backends[clientID], nil
		}))
		ginkgo.DeferCleanup(server.Close)
		url = server.URL
	})

	ginkgo.It("keeps the locks of every client in its own backend", func() {
		first := distributed_locker.NewHttpBackend(url + "/first/locker")
		second := distributed_locker.NewHttpBackend(url + "/second/locker")

		handle, err := first.Acquire("a", distributed_locker.AcquireOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(handle).To(gomega.Equal(lockgate.LockHandle{UUID: "uuid", LockName: "a"}))
		_, err = second.Acquire("b", distributed_locker.AcquireOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(first.RenewLease(handle)).To(gomega.Succeed())
		gomega.Expect(first.Release(handle)).To(gomega.Succeed())

		gomega.Expect(backends["first"].calls).To(gomega.Equal([]string{"acquire a", "renew a", "release a"}))
		gomega.Expect(backends["second"].calls).To(gomega.Equal([]string{"acquire b"}))
	})

	ginkgo.It("gives every client its own id", func() {
		ids := map[string]struct{}{}
		for range 2 {
			var response NewClientIDResponse
			gomega.Expect(post(url+"/new-client-id", "{}", &response)).To(gomega.Equal(http.StatusOK))
			gomega.Expect(response.ClientID).NotTo(gomega.BeEmpty())
			ids[response.ClientID] = struct{}{}
		}
		gomega.Expect(ids).To(gomega.HaveLen(2))
	})

	ginkgo.It("reports its health", func() {
		var response healthResponse
		gomega.Expect(post(url+"/health", `{"echo":"ping"}`, &response)).To(gomega.Equal(http.StatusOK))
		gomega.Expect(response.Status).To(gomega.Equal("OK"))
		gomega.Expect(response.Echo).To(gomega.Equal("ping"))
	})

	ginkgo.DescribeTable("rejects invalid requests", func(path, body string, expected int) {
		gomega.Expect(post(url+path, body, nil)).To(gomega.Equal(expected))
	},
		ginkgo.Entry("malformed body", "/health", "{", http.StatusBadRequest),
		ginkgo.Entry("client whose backend cannot be created", "/broken/locker/acquire", "{}", http.StatusInternalServerError),
		ginkgo.Entry("unknown client endpoint", "/first/unknown", "{}", http.StatusNotFound),
	)
})

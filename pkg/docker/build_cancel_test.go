package docker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"golang.org/x/net/http2"

	"github.com/werf/logboek"
)

var _ = ginkgo.It("returns from a canceled build that still reports its status", func(ctx ginkgo.SpecContext) {
	solving, canceled := make(chan struct{}), make(chan struct{})
	var solves, statuses atomic.Int32
	emptyMessage := make([]byte, 5)
	buildkit := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		// buildx probes the daemon with a separate solve before the build itself.
		if r.URL.Path == "/moby.buildkit.v1.Control/Solve" && solves.Add(1) == 2 {
			close(solving)
			<-r.Context().Done()
			close(canceled)
			return
		}
		if r.URL.Path == "/moby.buildkit.v1.Control/Status" && statuses.Add(1) == 2 {
			<-canceled
			for range 100 {
				if _, err := w.Write(emptyMessage); err != nil {
					return
				}
			}
		}
		if _, err := w.Write(emptyMessage); err != nil {
			return
		}
		w.Header().Set("Grpc-Status", "0")
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer ginkgo.GinkgoRecover()
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("API-Version", "1.47")
			w.Header().Set("OSType", "linux")
		case strings.HasSuffix(r.URL.Path, "/grpc"), strings.HasSuffix(r.URL.Path, "/session"):
			conn, _, err := http.NewResponseController(w).Hijack()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			defer conn.Close()
			_, err = io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			if strings.HasSuffix(r.URL.Path, "/session") {
				// The daemon calls back over the session connection, which this build never needs.
				<-ctx.Done()
				return
			}
			(&http2.Server{}).ServeConn(conn, &http2.ServeConnOpts{Handler: buildkit})
		default:
			w.Header().Set("Content-Type", "application/json")
			_, err := io.WriteString(w, "{}")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		}
	}))
	ginkgo.DeferCleanup(server.Close)
	ginkgo.DeferCleanup(server.CloseClientConnections)
	for _, key := range []string{"DOCKER_CONTEXT", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "DOCKER_API_VERSION", "BUILDX_BUILDER"} {
		ginkgo.GinkgoT().Setenv(key, "")
	}
	ginkgo.GinkgoT().Setenv("BUILDX_CONFIG", ginkgo.GinkgoT().TempDir())
	ginkgo.GinkgoT().Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())

	buildCtx, cancel := context.WithCancel(logboek.NewContext(ctx, logboek.NewLogger(io.Discard, io.Discard)))
	defer cancel()
	dockerCtx, err := NewContextWithStreams(buildCtx, io.Discard, io.Discard)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	result := make(chan error, 1)
	go func() {
		_, err := CliBuild_LiveOutputWithCustomIn(dockerCtx, io.NopCloser(strings.NewReader("FROM scratch\n")), CliBuildOptions{ContextPath: "-"})
		result <- err
	}()
	select {
	case <-solving:
	case err := <-result:
		ginkgo.Fail("the build ended before it was canceled: " + err.Error())
	}
	cancel()
	gomega.Eventually(result, 20*time.Second).Should(gomega.Receive(gomega.MatchError(gomega.ContainSubstring("canceled"))))
}, ginkgo.NodeTimeout(time.Minute))

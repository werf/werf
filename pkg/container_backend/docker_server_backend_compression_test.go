package container_backend

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	"github.com/prashantv/gostub"
	"github.com/samber/lo"

	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/file_locker"
	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/docker"
	"github.com/werf/werf/v3/pkg/image"
)

var _ = ginkgo.DescribeTable("Docker layer compression exporter attributes", func(format string, level *int, expected map[string]string) {
	gomega.Expect(compressionExportAttrs(image.LayerCompression{Format: format, Level: level})).To(gomega.Equal(expected))
},
	ginkgo.Entry("no options keep the daemon default", "", nil, nil),
	ginkgo.Entry("explicit gzip is forced", "gzip", nil, map[string]string{"compression": "gzip", "force-compression": "true"}),
	ginkgo.Entry("gzip level", "gzip", lo.ToPtr(1), map[string]string{"compression": "gzip", "compression-level": "1", "force-compression": "true"}),
	ginkgo.Entry("level without format is gzip", "", lo.ToPtr(0), map[string]string{"compression": "gzip", "compression-level": "0", "force-compression": "true"}),
	ginkgo.Entry("zstd with level", "zstd", lo.ToPtr(19), map[string]string{"compression": "zstd", "compression-level": "19", "force-compression": "true", "oci-mediatypes": "true"}),
	ginkgo.Entry("none", "none", nil, map[string]string{"compression": "uncompressed", "force-compression": "true", "oci-mediatypes": "true"}),
)

var _ = ginkgo.DescribeTable("Docker layer compression requires the containerd image store", func(driver string, driverStatus [][2]string, expectedError string) {
	var infoRequests atomic.Int32
	var importRef atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer ginkgo.GinkgoRecover()
		if r.URL.Path == "/_ping" {
			w.Header().Set("API-Version", "1.47")
			w.Header().Set("OSType", "linux")
			return
		}
		if r.URL.Path == "/v1.47/images/create" {
			importRef.Store(r.URL.Query().Get("repo"))
			http.Error(w, "stop at import", http.StatusInternalServerError)
			return
		}
		if r.Method == http.MethodDelete {
			http.Error(w, `{"message":"No such image"}`, http.StatusNotFound)
			return
		}
		gomega.Expect(r.URL.Path).To(gomega.Equal("/v1.47/info"))
		infoRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		gomega.Expect(json.NewEncoder(w).Encode(map[string]any{"Driver": driver, "DriverStatus": driverStatus})).To(gomega.Succeed())
	}))
	ginkgo.DeferCleanup(server.Close)
	stubLateCompressionTagTimeout(0)
	ctx := newDockerServerContext(context.Background(), server)
	locker, err := file_locker.NewFileLocker(ginkgo.GinkgoT().TempDir())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	backend := NewDockerServerBackend(locker, DockerServerBackendOptions{CompressionFormat: "zstd"})
	for range 2 {
		err = backend.checkLayerCompressionSupported(ctx)
		if expectedError == "" {
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		} else {
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(expectedError)))
		}
	}
	recompress, err := backend.needsRecompression(ctx, image.LayerCompression{Format: image.LayerCompressionGzip})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(recompress).To(gomega.Equal(expectedError == ""))
	if recompress {
		const stageRef = "test-project:stage"
		err = backend.PostManifest(ctx, stageRef, PostManifestOpts{LayerCompression: image.LayerCompression{Format: image.LayerCompressionZstd}})
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("stop at import")))
		gomega.Expect(importRef.Load()).To(gomega.HavePrefix("werf-layer-compression-"))
	}
	gomega.Expect(infoRequests.Load()).To(gomega.Equal(int32(1)))
},
	ginkgo.Entry("containerd image store", "overlayfs", [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}, ""),
	ginkgo.Entry("classic image store", "overlay2", [][2]string{{"Backing Filesystem", "extfs"}, {"Supports d_type", "true"}}, `require the containerd image store with the Docker container backend, but the Docker daemon uses the "overlay2" storage driver`),
)

var _ = ginkgo.DescribeTable("Docker compression keeps its temporary tag locked and removes it",
	func(scratch bool, failure temporaryTagFailure, late bool) {
		locksDir := ginkgo.GinkgoT().TempDir()
		locker, err := file_locker.NewFileLocker(locksDir)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		// Host cleanup runs in another process, so it checks the lock through its own locker.
		cleanupLocker, err := file_locker.NewFileLocker(locksDir)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		tagIsLocked := func(ref string) bool {
			acquired, lock, err := cleanupLocker.Acquire(ImageLockName(ref), lockgate.AcquireOptions{NonBlocking: true})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			if acquired {
				gomega.Expect(cleanupLocker.Release(lock)).To(gomega.Succeed())
			}
			return !acquired
		}

		baseCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var mu sync.Mutex
		var requestedRef, existingRef, lateRef string
		var missedRemovals int
		var lockedOnCreate, lockedOnBuild, lockedOnRemove bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer ginkgo.GinkgoRecover()
			mu.Lock()
			defer mu.Unlock()
			query := r.URL.Query()
			switch {
			case r.URL.Path == "/_ping":
				w.Header().Set("API-Version", "1.47")
				w.Header().Set("OSType", "linux")
			case r.URL.Path == "/v1.47/info":
				w.Header().Set("Content-Type", "application/json")
				gomega.Expect(json.NewEncoder(w).Encode(map[string]any{"DriverStatus": [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}})).To(gomega.Succeed())
			case r.URL.Path == "/v1.47/images/create", strings.HasSuffix(r.URL.Path, "/tag"):
				requestedRef = strings.TrimPrefix(query.Get("repo"), "docker.io/library/")
				if tag := query.Get("tag"); tag != "" {
					requestedRef += ":" + tag
				}
				lockedOnCreate = tagIsLocked(requestedRef)
				if failure == temporaryTagFailureRejected {
					http.Error(w, `{"message":"tagging rejected"}`, http.StatusInternalServerError)
					return
				}
				if late {
					lateRef = requestedRef
				} else {
					existingRef = requestedRef
				}
				switch failure {
				case temporaryTagFailureCanceled:
					_, err := io.Copy(io.Discard, r.Body)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					cancel()
					<-r.Context().Done()
					return
				case temporaryTagFailureBuild:
					w.WriteHeader(http.StatusCreated)
					return
				}
				if scratch {
					// The server drops the connection when a handler sends less than it declared.
					w.Header().Set("Content-Length", "100")
					w.WriteHeader(http.StatusCreated)
					return
				}
				conn, _, err := http.NewResponseController(w).Hijack()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(conn.Close()).To(gomega.Succeed())
			case r.Method == http.MethodDelete:
				ref := strings.TrimPrefix(r.URL.Path, "/v1.47/images/")
				lockedOnRemove = tagIsLocked(ref)
				if existingRef != ref {
					// The daemon finishes the interrupted request only after several removal attempts.
					if missedRemovals++; missedRemovals == 3 {
						existingRef, lateRef = lateRef, ""
						// The wait expires while this response is on its way.
						lateCompressionTagTimeout = 0
					}
					http.Error(w, `{"message":"No such image"}`, http.StatusNotFound)
					return
				}
				existingRef = ""
				w.Header().Set("Content-Type", "application/json")
				gomega.Expect(json.NewEncoder(w).Encode([]map[string]string{{"Untagged": ref}})).To(gomega.Succeed())
			default:
				lockedOnBuild = tagIsLocked(requestedRef)
				http.Error(w, `{"message":"build rejected"}`, http.StatusInternalServerError)
			}
		}))
		ginkgo.DeferCleanup(server.Close)

		if failure == temporaryTagFailureRejected {
			stubLateCompressionTagTimeout(0)
		} else {
			stubLateCompressionTagTimeout(lateCompressionTagTimeout)
		}
		var output bytes.Buffer
		ctx := newDockerServerContext(logboek.NewContext(baseCtx, logboek.NewLogger(&output, &output)), server)
		backend := NewDockerServerBackend(locker, DockerServerBackendOptions{})
		compression := image.LayerCompression{Format: image.LayerCompressionZstd}
		if scratch {
			err = backend.PostManifest(ctx, "test-project:stage", PostManifestOpts{LayerCompression: compression})
		} else {
			_, err = backend.recompressImage(ctx, "sha256:source", compression, "")
		}

		mu.Lock()
		defer mu.Unlock()
		gomega.Expect(requestedRef).To(gomega.HavePrefix("werf-layer-compression-"))
		switch failure {
		case temporaryTagFailureRejected:
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("tagging rejected")))
		case temporaryTagFailureBuild:
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("unable to compress the layers of image")))
			gomega.Expect(lockedOnBuild).To(gomega.BeTrue())
		case temporaryTagFailureCanceled:
			gomega.Expect(err).To(gomega.MatchError(context.Canceled))
		case temporaryTagFailureLostResponse:
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("EOF")))
		}
		gomega.Expect(lateRef).To(gomega.BeEmpty())
		gomega.Expect(existingRef).To(gomega.BeEmpty())
		gomega.Expect(lockedOnCreate).To(gomega.BeTrue())
		gomega.Expect(lockedOnRemove).To(gomega.BeTrue())
		gomega.Expect(tagIsLocked(requestedRef)).To(gomega.BeFalse())
		gomega.Expect(output.String()).NotTo(gomega.Or(gomega.ContainSubstring("ERROR"), gomega.ContainSubstring("No such image")))
	},
	ginkgo.Entry("scratch import whose response is lost", true, temporaryTagFailureLostResponse, false),
	ginkgo.Entry("scratch import interrupted by cancellation", true, temporaryTagFailureCanceled, false),
	ginkgo.Entry("scratch import rejected without a tag", true, temporaryTagFailureRejected, false),
	ginkgo.Entry("scratch build failure", true, temporaryTagFailureBuild, false),
	ginkgo.Entry("stage tag rejected without a tag", false, temporaryTagFailureRejected, false),
	ginkgo.Entry("stage tag whose response is lost", false, temporaryTagFailureLostResponse, false),
	ginkgo.Entry("stage tag interrupted by cancellation", false, temporaryTagFailureCanceled, false),
	ginkgo.Entry("stage build failure", false, temporaryTagFailureBuild, false),
	ginkgo.Entry("scratch import finished after its response is lost", true, temporaryTagFailureLostResponse, true),
	ginkgo.Entry("scratch import finished after cancellation", true, temporaryTagFailureCanceled, true),
	ginkgo.Entry("stage tag created after its response is lost", false, temporaryTagFailureLostResponse, true),
	ginkgo.Entry("stage tag created after cancellation", false, temporaryTagFailureCanceled, true),
)

type temporaryTagFailure string

const (
	temporaryTagFailureLostResponse temporaryTagFailure = "lost-response"
	temporaryTagFailureCanceled     temporaryTagFailure = "canceled"
	temporaryTagFailureRejected     temporaryTagFailure = "rejected"
	temporaryTagFailureBuild        temporaryTagFailure = "build"
)

func stubLateCompressionTagTimeout(timeout time.Duration) {
	ginkgo.DeferCleanup(gostub.Stub(&lateCompressionTagTimeout, timeout).Reset)
}

func newDockerServerContext(ctx context.Context, server *httptest.Server) context.Context {
	for _, key := range []string{"DOCKER_CONTEXT", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "DOCKER_API_VERSION", "BUILDX_BUILDER"} {
		ginkgo.GinkgoT().Setenv(key, "")
	}
	// buildx saves the current builder in its config directory.
	ginkgo.GinkgoT().Setenv("BUILDX_CONFIG", ginkgo.GinkgoT().TempDir())
	ginkgo.GinkgoT().Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
	dockerCtx, err := docker.NewContextWithStreams(ctx, io.Discard, io.Discard)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return dockerCtx
}

var _ = ginkgo.It("retains the format and level when copying a stage for publication", func() {
	stage := NewLegacyStageImage(nil, "repo:tag", NewDockerServerBackend(nil, DockerServerBackendOptions{}), "linux/amd64")
	compression := image.LayerCompression{Format: image.LayerCompressionZstd, Level: lo.ToPtr(7)}
	stage.SetLayerCompression(compression)
	gomega.Expect(stage.GetCopy().GetLayerCompression()).To(gomega.Equal(compression))
})

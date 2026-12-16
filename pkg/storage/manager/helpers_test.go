package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/docker_registry"
	"github.com/werf/werf/v3/pkg/storage"
)

func newManifestStorageManager(ctx context.Context) *StorageManager {
	server := httptest.NewServer(registry.New())
	ginkgo.DeferCleanup(server.Close)
	repoAddress := strings.TrimPrefix(server.URL, "http://") + "/project/werf"
	dockerRegistry, err := docker_registry.NewDockerRegistry(ctx, repoAddress, docker_registry.DefaultImplementationName, docker_registry.DockerRegistryOptions{InsecureRegistry: true})
	gomega.Expect(err).To(gomega.Succeed())
	return &StorageManager{
		ProjectName: "test-project",
		StagesStorage: storage.NewRepoStagesStorage(&storage.NewRepoStagesStorageOptions{
			RepoAddress: repoAddress, DockerRegistry: dockerRegistry,
		}),
	}
}

func newTagsListStorageManager(tagsListStatus int) (*StorageManager, *atomic.Int32) {
	var tagsListRequests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer ginkgo.GinkgoRecover()

		if request.URL.Path == "/v2/" {
			writer.WriteHeader(http.StatusOK)
			return
		}

		gomega.Expect(request.URL.Path).To(gomega.HaveSuffix("/tags/list"))
		tagsListRequests.Add(1)

		if tagsListStatus != http.StatusOK {
			writer.WriteHeader(tagsListStatus)
			return
		}

		writer.WriteHeader(http.StatusOK)
		_, err := fmt.Fprint(writer, `{"name":"project/werf","tags":[]}`)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}))
	ginkgo.DeferCleanup(server.Close)

	repoAddress := strings.TrimPrefix(server.URL, "http://") + "/project/werf"
	dockerRegistry, err := docker_registry.NewDockerRegistry(context.Background(), repoAddress, docker_registry.DefaultImplementationName, docker_registry.DockerRegistryOptions{InsecureRegistry: true})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	return &StorageManager{
		ProjectName: "test-project",
		StagesStorage: storage.NewRepoStagesStorage(&storage.NewRepoStagesStorageOptions{
			RepoAddress:    repoAddress,
			DockerRegistry: dockerRegistry,
		}),
	}, &tagsListRequests
}

func newBlockedTagsStorageManager(ctx context.Context) (*StorageManager, <-chan struct{}, func()) {
	return newTagsStorageManagerBlockingListing(ctx, 1)
}

// newTagsStorageManagerBlockingListing serves an empty tags listing for every request but holds the
// blockedListing-th one until the returned release is called, so that a listing started before a
// publication can still be in flight when the publication is already visible to a new one.
func newTagsStorageManagerBlockingListing(ctx context.Context, blockedListing int32) (*StorageManager, <-chan struct{}, func()) {
	listingStarted, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseListing := func() { releaseOnce.Do(func() { close(release) }) }
	var listings atomic.Int32
	backend := registry.New()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer ginkgo.GinkgoRecover()
		if strings.HasSuffix(request.URL.Path, "/tags/list") && listings.Add(1) == blockedListing {
			close(listingStarted)
			<-release
			_, err := fmt.Fprint(writer, `{"name":"project/werf","tags":[]}`)
			gomega.Expect(err).To(gomega.Succeed())
			return
		}
		backend.ServeHTTP(writer, request)
	}))
	ginkgo.DeferCleanup(server.Close)
	repoAddress := strings.TrimPrefix(server.URL, "http://") + "/project/werf"
	dockerRegistry, err := docker_registry.NewDockerRegistry(ctx, repoAddress, docker_registry.DefaultImplementationName, docker_registry.DockerRegistryOptions{InsecureRegistry: true})
	gomega.Expect(err).To(gomega.Succeed())
	return &StorageManager{
		ProjectName:   "test-project",
		StagesStorage: storage.NewRepoStagesStorage(&storage.NewRepoStagesStorageOptions{RepoAddress: repoAddress, DockerRegistry: dockerRegistry}),
	}, listingStarted, releaseListing
}

// pushIndentedManifestImage publishes an image whose manifest is indented differently from the compact
// JSON written by go-containerregistry and returns the digest of that manifest.
func pushIndentedManifestImage(ctx context.Context, ref name.Tag) string {
	img, err := random.Image(1, 1)
	gomega.Expect(err).To(gomega.Succeed())
	gomega.Expect(remote.Write(ref, img, remote.WithContext(ctx))).To(gomega.Succeed())

	rawManifest, err := img.RawManifest()
	gomega.Expect(err).To(gomega.Succeed())
	mediaType, err := img.MediaType()
	gomega.Expect(err).To(gomega.Succeed())

	var indented bytes.Buffer
	gomega.Expect(json.Indent(&indented, rawManifest, "", "   ")).To(gomega.Succeed())
	gomega.Expect(remote.Put(ref, &rawManifestTaggable{raw: indented.Bytes(), mediaType: mediaType}, remote.WithContext(ctx))).To(gomega.Succeed())

	digest, _, err := v1.SHA256(bytes.NewReader(indented.Bytes()))
	gomega.Expect(err).To(gomega.Succeed())

	return digest.String()
}

var _ remote.Taggable = (*rawManifestTaggable)(nil)

type rawManifestTaggable struct {
	raw       []byte
	mediaType types.MediaType
}

func (t *rawManifestTaggable) RawManifest() ([]byte, error) {
	return t.raw, nil
}

func (t *rawManifestTaggable) MediaType() (types.MediaType, error) {
	return t.mediaType, nil
}

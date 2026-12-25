package build

import (
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	buildImage "github.com/werf/werf/v3/pkg/build/image"
	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/config"
	imagePkg "github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/storage"
	"github.com/werf/werf/v3/pkg/storage/manager"
)

var _ = ginkgo.Describe("Content tag of an image whose digest other images import", func() {
	newDependencyImage := func(ctx ginkgo.SpecContext) (*BuildPhase, *buildImage.Image) {
		phase, storageManager := newFinalRepoBuildPhase(ctx, nil)
		dep := publishFinalRepoTestImage(ctx, storageManager, "amd64", *imagePkg.NewStageID(strings.Repeat("a", 56), 1611836746968))
		phase.Conveyor.imagesTree.AppendImageForTests(dep)
		return phase, dep
	}

	anchorWithDesc := func(dep *buildImage.Image, desc *imagePkg.StageDesc) stage.Interface {
		anchor := stage.NewBaseStage(stage.ImageSpec, &stage.BaseStageOptions{ImageName: dep.Name})
		anchor.SetContentAnchor(true)
		anchor.SetStageImage(&stage.StageImage{Image: &exportLegacyImageStub{stageDesc: desc}})
		return anchor
	}

	ginkgo.DescribeTable("takes the manifest digest from the primary repository",
		func(ctx ginkgo.SpecContext, newConsumer func(depName string) *buildImage.Image, expectPrimaryDigest bool) {
			phase, dep := newDependencyImage(ctx)
			primaryDigest := dep.GetContentTagDesc().Info.GetDigest()
			phase.Conveyor.imagesTree.AppendImageForTests(newConsumer(dep.Name))

			ginkgo.By("resolving the dependency to a cached description of another serialization of its manifest")
			cachedDesc := *dep.GetContentTagDesc()
			cachedInfo := *cachedDesc.Info
			cachedInfo.RepoDigest = cachedInfo.Repository + "@sha256:" + strings.Repeat("b", 64)
			cachedDesc.Info = &cachedInfo

			gomega.Expect(phase.afterImageStage(ctx, dep, anchorWithDesc(dep, &cachedDesc))).To(gomega.Succeed())

			if expectPrimaryDigest {
				gomega.Expect(dep.GetContentTagDesc().Info.GetDigest()).To(gomega.Equal(primaryDigest))
			} else {
				gomega.Expect(dep.GetContentTagDesc()).To(gomega.BeIdenticalTo(&cachedDesc))
			}
		},
		ginkgo.Entry("when a Dockerfile image imports the digest", func(depName string) *buildImage.Image {
			return newDockerfileConsumer("linux/amd64", depName, config.ImageDigestImport)
		}, true),
		ginkgo.Entry("when a Stapel image imports the digest", func(depName string) *buildImage.Image {
			consumer := newImage("consumer", buildImage.NoBaseImage, buildImage.ImageOptions{})
			consumer.StapelImageConfig = &config.StapelImage{StapelImageBase: &config.StapelImageBase{Dependencies: []*config.Dependency{{
				From:    depName,
				Imports: []*config.DependencyImport{{Type: config.ImageDigestImport, TargetEnv: "DEP"}},
			}}}}
			return consumer
		}, true),
		ginkgo.Entry("not when only the name is imported", func(depName string) *buildImage.Image {
			return newDockerfileConsumer("linux/amd64", depName, config.ImageNameImport)
		}, false),
		ginkgo.Entry("not when the digest of another image is imported", func(string) *buildImage.Image {
			return newDockerfileConsumer("linux/amd64", "other", config.ImageDigestImport)
		}, false),
		ginkgo.Entry("not when the digest is imported for another platform", func(depName string) *buildImage.Image {
			return newDockerfileConsumer("linux/arm64", depName, config.ImageDigestImport)
		}, false),
	)

	ginkgo.Context("when the primary repository lost the stage and a cache repository still has it", func() {
		lostStageID := *imagePkg.NewStageID(strings.Repeat("c", 56), 1611836746968)
		otherStageID := *imagePkg.NewStageID(lostStageID.Digest, lostStageID.CreationTs+1)

		newLostStageImage := func(ctx ginkgo.SpecContext, wrapPrimary func(http.Handler) http.Handler) (*BuildPhase, *manager.StorageManager, *buildImage.Image) {
			previousCache := imagePkg.CommonManifestCache
			imagePkg.CommonManifestCache = imagePkg.NewManifestCache(ginkgo.GinkgoT().TempDir())
			ginkgo.DeferCleanup(func() { imagePkg.CommonManifestCache = previousCache })

			phase, storageManager := newFinalRepoBuildPhase(ctx, wrapPrimary)
			storageManager.CacheStagesStorageList = storageManager.FinalStagesStorageList[:1]
			pushTestStageImage(ctx, storageManager.StagesStorage.ConstructStageImageName("project", otherStageID.Digest, otherStageID.CreationTs), "amd64")
			pushTestStageImage(ctx, storageManager.CacheStagesStorageList[0].ConstructStageImageName("project", lostStageID.Digest, lostStageID.CreationTs), "amd64")
			dep := publishFinalRepoTestImage(ctx, storageManager, "amd64", lostStageID)
			phase.Conveyor.imagesTree.AppendImageForTests(dep)
			phase.Conveyor.imagesTree.AppendImageForTests(newDockerfileConsumer("linux/amd64", dep.Name, config.ImageDigestImport))
			return phase, storageManager, dep
		}

		stageIDsOf := func(stageDescSet imagePkg.StageDescSet, err error) []imagePkg.StageID {
			gomega.Expect(err).To(gomega.Succeed())
			var stageIDs []imagePkg.StageID
			for _, stageDesc := range stageDescSet.ToSlice() {
				stageIDs = append(stageIDs, *stageDesc.StageID)
			}
			return stageIDs
		}
		// selectCached selects the stages through the tags listing cached by the process, as a build does.
		selectCached := func(ctx ginkgo.SpecContext, storageManager *manager.StorageManager) []imagePkg.StageID {
			return stageIDsOf(storageManager.GetStageDescSetByDigestFromStagesStorageCached(ctx, "dep", lostStageID.Digest, 0, storageManager.StagesStorage))
		}
		// selectListed selects the stages through a new tags listing.
		selectListed := func(ctx ginkgo.SpecContext, storageManager *manager.StorageManager) []imagePkg.StageID {
			return stageIDsOf(storageManager.GetStageDescSetByDigest(ctx, "dep", lostStageID.Digest, 0))
		}

		findLost := func(ctx ginkgo.SpecContext, phase *BuildPhase, dep *buildImage.Image) {
			err := phase.afterImageStage(ctx, dep, anchorWithDesc(dep, dep.GetContentTagDesc()))
			gomega.Expect(err).To(gomega.MatchError(storage.ErrStageNotFound))
			gomega.Expect(manager.IsErrUnexpectedStagesStorageState(err)).To(gomega.BeTrue())
		}

		writeManifestUnknown := func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[{"code":"MANIFEST_UNKNOWN","message":"Unknown manifest"}]}`))
		}

		deleteLost := func(ctx ginkgo.SpecContext, storageManager *manager.StorageManager) {
			ref, err := name.NewTag(storageManager.StagesStorage.ConstructStageImageName("project", lostStageID.Digest, lostStageID.CreationTs))
			gomega.Expect(err).To(gomega.Succeed())
			gomega.Expect(remote.Delete(ref, remote.WithContext(ctx))).To(gomega.Succeed())
		}

		ginkgo.It("does not select the stage again from the cached tags listing", func(ctx ginkgo.SpecContext) {
			phase, storageManager, dep := newLostStageImage(ctx, nil)
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			deleteLost(ctx, storageManager)
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ContainElement(lostStageID))

			findLost(ctx, phase, dep)
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))

			ginkgo.By("writing nothing to the primary repository")
			gomega.Expect(storageManager.StagesStorage.GetRejectedStageIDs(ctx)).To(gomega.BeEmpty())
		})

		ginkgo.It("does not select the stage again when the primary repository has it broken", func(ctx ginkgo.SpecContext) {
			var broken atomic.Bool
			phase, storageManager, dep := newLostStageImage(ctx, func(next http.Handler) http.Handler {
				lostManifestPath := "/v2/project/manifests/" + lostStageID.String()
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == lostManifestPath && broken.Load() {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"errors":[{"code":"MANIFEST_BLOB_UNKNOWN","message":"blob unknown to registry"}]}`))
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			broken.Store(true)
			err := phase.afterImageStage(ctx, dep, anchorWithDesc(dep, dep.GetContentTagDesc()))
			gomega.Expect(err).To(gomega.MatchError(storage.ErrBrokenImage))
			gomega.Expect(manager.IsErrUnexpectedStagesStorageState(err)).To(gomega.BeTrue())
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))
		})

		ginkgo.It("asks for a retry when the stage is rejected after it was selected", func(ctx ginkgo.SpecContext) {
			phase, storageManager, dep := newLostStageImage(ctx, nil)
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			gomega.Expect(storageManager.StagesStorage.RejectStage(ctx, "project", lostStageID.Digest, lostStageID.CreationTs)).To(gomega.Succeed())
			err := phase.afterImageStage(ctx, dep, anchorWithDesc(dep, dep.GetContentTagDesc()))
			gomega.Expect(err).To(gomega.MatchError(storage.ErrStageRejected))
			gomega.Expect(manager.IsErrUnexpectedStagesStorageState(err)).To(gomega.BeTrue())
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))

			// The stage is left out of the listing itself, not only for its rejected tag, which a listing
			// that started earlier does not have.
			primary := storageManager.StagesStorage.(*storage.RepoStagesStorage)
			gomega.Expect(primary.Tags(ctx, primary.RepoAddress)).NotTo(gomega.ContainElement(lostStageID.String()))
		})

		ginkgo.DescribeTable("does not select the stage again while the primary repository lists its tag without a manifest, until the stage is published again", func(ctx ginkgo.SpecContext, restoredMeanwhile bool) {
			var manifestMissing atomic.Bool
			var writes atomic.Int32
			phase, storageManager, dep := newLostStageImage(ctx, func(next http.Handler) http.Handler {
				lostManifestPath := "/v2/project/manifests/" + lostStageID.String()
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet && r.Method != http.MethodHead {
						writes.Add(1)
					}
					if r.URL.Path == lostManifestPath {
						if r.Method == http.MethodPut {
							manifestMissing.Store(false)
						} else if manifestMissing.Load() {
							writeManifestUnknown(w)
							return
						}
					}
					next.ServeHTTP(w, r)
				})
			})
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			manifestMissing.Store(true)
			writes.Store(0)
			findLost(ctx, phase, dep)
			gomega.Expect(selectListed(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))
			gomega.Expect(writes.Load()).To(gomega.BeZero(), "requests that write to the primary repository")

			ginkgo.By("selecting the stage again once it is copied back from the cache repository")
			if restoredMeanwhile {
				manifestMissing.Store(false)
			}
			_, err := storageManager.StagesStorage.CopyFromStorage(ctx, storageManager.CacheStagesStorageList[0], "project", lostStageID, storage.CopyFromStorageOptions{})
			gomega.Expect(err).To(gomega.Succeed())
			gomega.Expect(selectListed(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			ginkgo.By("not selecting the stage again once it is lost again")
			manifestMissing.Store(true)
			findLost(ctx, phase, dep)
			gomega.Expect(selectListed(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))
		},
			ginkgo.Entry("by this process", false),
			ginkgo.Entry("when another process restored it meanwhile", true),
		)

		ginkgo.It("selects the stage that is copied back while a read that finds it missing is in progress", func(ctx ginkgo.SpecContext) {
			var manifestMissing, holdMissing atomic.Bool
			missingHeld := make(chan struct{})
			releaseMissing := make(chan struct{})
			phase, storageManager, dep := newLostStageImage(ctx, func(next http.Handler) http.Handler {
				lostManifestPath := "/v2/project/manifests/" + lostStageID.String()
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == lostManifestPath {
						if r.Method == http.MethodPut {
							manifestMissing.Store(false)
						} else if manifestMissing.Load() {
							if holdMissing.CompareAndSwap(true, false) {
								close(missingHeld)
								<-releaseMissing
							}
							writeManifestUnknown(w)
							return
						}
					}
					next.ServeHTTP(w, r)
				})
			})
			// Registered after the registry servers, so that it runs before they are closed.
			release := sync.OnceFunc(func() { close(releaseMissing) })
			ginkgo.DeferCleanup(release)
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			ginkgo.By("starting a read that finds the stage missing")
			manifestMissing.Store(true)
			holdMissing.Store(true)
			found := make(chan struct{})
			go func() {
				defer ginkgo.GinkgoRecover()
				defer close(found)
				findLost(ctx, phase, dep)
			}()
			gomega.Eventually(missingHeld, 5*time.Second).Should(gomega.BeClosed())

			ginkgo.By("copying the stage back from the cache repository before that read returns")
			_, err := storageManager.StagesStorage.CopyFromStorage(ctx, storageManager.CacheStagesStorageList[0], "project", lostStageID, storage.CopyFromStorageOptions{})
			gomega.Expect(err).To(gomega.Succeed())
			release()
			gomega.Eventually(found, 5*time.Second).Should(gomega.BeClosed())

			gomega.Expect(selectListed(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))
		})

		ginkgo.It("selects the stage copied back when a read that finds it missing starts during the copy", func(ctx ginkgo.SpecContext) {
			var manifestMissing, holdPut atomic.Bool
			putHeld := make(chan struct{})
			releasePut := make(chan struct{})
			phase, storageManager, dep := newLostStageImage(ctx, func(next http.Handler) http.Handler {
				lostManifestPath := "/v2/project/manifests/" + lostStageID.String()
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == lostManifestPath {
						if r.Method == http.MethodPut {
							if holdPut.CompareAndSwap(true, false) {
								close(putHeld)
								<-releasePut
							}
							manifestMissing.Store(false)
						} else if manifestMissing.Load() {
							writeManifestUnknown(w)
							return
						}
					}
					next.ServeHTTP(w, r)
				})
			})
			// Registered after the registry servers, so that it runs before they are closed.
			release := sync.OnceFunc(func() { close(releasePut) })
			ginkgo.DeferCleanup(release)
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			ginkgo.By("starting to copy the stage back from the cache repository")
			manifestMissing.Store(true)
			holdPut.Store(true)
			copied := make(chan struct{})
			go func() {
				defer ginkgo.GinkgoRecover()
				defer close(copied)
				_, err := storageManager.StagesStorage.CopyFromStorage(ctx, storageManager.CacheStagesStorageList[0], "project", lostStageID, storage.CopyFromStorageOptions{})
				gomega.Expect(err).To(gomega.Succeed())
			}()
			gomega.Eventually(putHeld, 5*time.Second).Should(gomega.BeClosed())

			ginkgo.By("finding the stage missing before the copy pushes its manifest")
			findLost(ctx, phase, dep)
			release()
			gomega.Eventually(copied, 5*time.Second).Should(gomega.BeClosed())

			gomega.Expect(selectListed(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))
		})

		ginkgo.It("does not select the stage again when a read that found it available returns after a later read found it missing", func(ctx ginkgo.SpecContext) {
			var manifestMissing, holdFound atomic.Bool
			foundHeld := make(chan struct{})
			releaseFound := make(chan struct{})
			phase, storageManager, dep := newLostStageImage(ctx, func(next http.Handler) http.Handler {
				lostManifestPath := "/v2/project/manifests/" + lostStageID.String()
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path != lostManifestPath || r.Method == http.MethodPut:
						next.ServeHTTP(w, r)
					case manifestMissing.Load():
						writeManifestUnknown(w)
					case holdFound.CompareAndSwap(true, false):
						found := httptest.NewRecorder()
						next.ServeHTTP(found, r)
						close(foundHeld)
						<-releaseFound
						maps.Copy(w.Header(), found.Header())
						w.WriteHeader(found.Code)
						_, _ = w.Write(found.Body.Bytes())
					default:
						next.ServeHTTP(w, r)
					}
				})
			})
			// Registered after the registry servers, so that it runs before they are closed.
			release := sync.OnceFunc(func() { close(releaseFound) })
			ginkgo.DeferCleanup(release)
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			ginkgo.By("starting a read that finds the stage available")
			holdFound.Store(true)
			copied := make(chan struct{})
			go func() {
				defer ginkgo.GinkgoRecover()
				defer close(copied)
				_, err := storageManager.StagesStorage.CopyFromStorage(ctx, storageManager.CacheStagesStorageList[0], "project", lostStageID, storage.CopyFromStorageOptions{})
				gomega.Expect(err).To(gomega.Succeed())
			}()
			gomega.Eventually(foundHeld, 5*time.Second).Should(gomega.BeClosed())

			ginkgo.By("finding the stage missing before that read returns")
			manifestMissing.Store(true)
			findLost(ctx, phase, dep)
			release()
			gomega.Eventually(copied, 5*time.Second).Should(gomega.BeClosed())

			gomega.Expect(selectListed(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))
		})

		ginkgo.It("does not select the stage again from a tags listing that started before the stage was found lost", func(ctx ginkgo.SpecContext) {
			var holdListing atomic.Bool
			listingHeld := make(chan struct{})
			releaseListing := make(chan struct{})
			phase, storageManager, dep := newLostStageImage(ctx, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v2/project/tags/list" || !holdListing.CompareAndSwap(true, false) {
						next.ServeHTTP(w, r)
						return
					}
					listing := httptest.NewRecorder()
					next.ServeHTTP(listing, r)
					close(listingHeld)
					<-releaseListing
					maps.Copy(w.Header(), listing.Header())
					w.WriteHeader(listing.Code)
					_, _ = w.Write(listing.Body.Bytes())
				})
			})
			// Registered after the registry servers, so that it runs before they are closed.
			release := sync.OnceFunc(func() { close(releaseListing) })
			ginkgo.DeferCleanup(release)
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(lostStageID, otherStageID))

			ginkgo.By("starting a tags listing that sees the stage")
			holdListing.Store(true)
			listed := make(chan []imagePkg.StageID, 1)
			go func() {
				defer ginkgo.GinkgoRecover()
				listed <- selectListed(ctx, storageManager)
			}()
			gomega.Eventually(listingHeld, 5*time.Second).Should(gomega.BeClosed())

			deleteLost(ctx, storageManager)
			findLost(ctx, phase, dep)

			release()
			var listedStageIDs []imagePkg.StageID
			gomega.Eventually(listed, 5*time.Second).Should(gomega.Receive(&listedStageIDs))
			gomega.Expect(listedStageIDs).To(gomega.ConsistOf(otherStageID))
			gomega.Expect(selectCached(ctx, storageManager)).To(gomega.ConsistOf(otherStageID))
		})
	})

	ginkgo.It("takes the manifest digest from the primary repository when the image is reused by its content-based tag", func(ctx ginkgo.SpecContext) {
		cachedDesc := &imagePkg.StageDesc{
			StageID: imagePkg.NewStageID("anchor0", 1),
			Info: &imagePkg.Info{
				Name:       "registry.example.com/project:anchor0-1",
				RepoDigest: "registry.example.com/project@sha256:" + strings.Repeat("b", 64),
				Labels:     map[string]string{imagePkg.WerfStageContentDigestLabel: "content"},
			},
		}
		primaryDesc := &imagePkg.StageDesc{StageID: cachedDesc.StageID, Info: &imagePkg.Info{
			Name:       cachedDesc.Info.Name,
			RepoDigest: "registry.example.com/project@sha256:" + strings.Repeat("c", 64),
			Labels:     cachedDesc.Info.Labels,
		}}
		storageManager := &anchorLookupStorageManager{
			primaryStagesStorage:   &primaryDescStagesStorage{desc: primaryDesc},
			secondaryStagesStorage: &fakeStagesStorage{},
			inPrimary:              imagePkg.NewStageDescSet(cachedDesc),
			inSecondary:            imagePkg.NewStageDescSet(),
		}
		phase := newTestBuildPhase(storageManager, nil)
		phase.Conveyor.werfConfig = &config.WerfConfig{Meta: &config.Meta{Project: "project"}}

		dep := newTestImage("dep", true)
		dep.Conveyor = phase.Conveyor
		dep.ForceTargetPlatformLogging = true
		dep.SetAnchorDigest("anchor0")
		anchor := stage.NewBaseStage(stage.ImageSpec, &stage.BaseStageOptions{ImageName: dep.Name})
		anchor.SetContentAnchor(true)
		dep.SetStages([]stage.Interface{anchor})
		phase.Conveyor.imagesTree.SetImagesGraphForTests(newTestImagesGraph(dep))

		phase.Conveyor.imagesTree.AppendImageForTests(newDockerfileConsumer("linux/amd64", dep.Name, config.ImageDigestImport))

		phase.StagesIterator = NewStagesIterator(phase.Conveyor)
		gomega.Expect(phase.resolveContentAnchor(ctx, dep, true)).To(gomega.Succeed())
		gomega.Expect(dep.AnchorReused).To(gomega.BeTrue())
		gomega.Expect(dep.GetContentTagDesc()).To(gomega.Equal(primaryDesc))
	})

	ginkgo.It("fails when the primary repository cannot be read", func(ctx ginkgo.SpecContext) {
		phase, dep := newDependencyImage(ctx)
		phase.Conveyor.imagesTree.AppendImageForTests(newDockerfileConsumer("linux/amd64", dep.Name, config.ImageDigestImport))
		phase.Conveyor.StorageManager = &anchorLookupStorageManager{primaryStagesStorage: &primaryDescStagesStorage{err: errors.New("registry unavailable")}}

		err := phase.afterImageStage(ctx, dep, anchorWithDesc(dep, dep.GetContentTagDesc()))
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("registry unavailable")))
		gomega.Expect(manager.IsErrUnexpectedStagesStorageState(err)).To(gomega.BeFalse())
	})
})

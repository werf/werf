package build

import (
	"errors"
	"strings"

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
	"github.com/werf/werf/v3/pkg/werf"
)

var _ = ginkgo.Describe("Content tag of an image whose digest other images import", func() {
	newDependencyImage := func(ctx ginkgo.SpecContext) (*BuildPhase, *buildImage.Image) {
		phase, storageManager := newFinalRepoBuildPhase(ctx)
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

	ginkgo.It("does not select the stage again when the primary repository lost it and a cache repository still has it", func(ctx ginkgo.SpecContext) {
		gomega.Expect(werf.Init(ginkgo.GinkgoT().TempDir(), "")).To(gomega.Succeed())
		previousCache := imagePkg.CommonManifestCache
		imagePkg.CommonManifestCache = imagePkg.NewManifestCache(ginkgo.GinkgoT().TempDir())
		ginkgo.DeferCleanup(func() { imagePkg.CommonManifestCache = previousCache })

		phase, storageManager := newFinalRepoBuildPhase(ctx)
		storageManager.CacheStagesStorageList = storageManager.FinalStagesStorageList[:1]
		cacheStorage := storageManager.CacheStagesStorageList[0]

		lostStageID := *imagePkg.NewStageID(strings.Repeat("c", 56), 1611836746968)
		otherStageID := *imagePkg.NewStageID(lostStageID.Digest, lostStageID.CreationTs+1)
		pushTestStageImage(ctx, storageManager.StagesStorage.ConstructStageImageName("project", otherStageID.Digest, otherStageID.CreationTs), "amd64")
		pushTestStageImage(ctx, cacheStorage.ConstructStageImageName("project", lostStageID.Digest, lostStageID.CreationTs), "amd64")
		dep := publishFinalRepoTestImage(ctx, storageManager, "amd64", lostStageID)
		phase.Conveyor.imagesTree.AppendImageForTests(dep)
		phase.Conveyor.imagesTree.AppendImageForTests(newDockerfileConsumer("linux/amd64", dep.Name, config.ImageDigestImport))

		selectedStageIDs := func() []imagePkg.StageID {
			stageDescSet, err := storageManager.GetStageDescSetByDigestWithRecentCache(ctx, "dep", lostStageID.Digest, 0)
			gomega.Expect(err).To(gomega.Succeed())
			var stageIDs []imagePkg.StageID
			for _, stageDesc := range stageDescSet.ToSlice() {
				stageIDs = append(stageIDs, *stageDesc.StageID)
			}
			return stageIDs
		}
		gomega.Expect(selectedStageIDs()).To(gomega.ConsistOf(lostStageID, otherStageID))

		ginkgo.By("losing the stage from the primary repository while its tag stays in the cached tag list")
		lostStageRef, err := name.NewTag(storageManager.StagesStorage.ConstructStageImageName("project", lostStageID.Digest, lostStageID.CreationTs))
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(remote.Delete(lostStageRef, remote.WithContext(ctx))).To(gomega.Succeed())
		gomega.Expect(selectedStageIDs()).To(gomega.ContainElement(lostStageID))

		err = phase.afterImageStage(ctx, dep, anchorWithDesc(dep, dep.GetContentTagDesc()))
		gomega.Expect(err).To(gomega.MatchError(storage.ErrStageNotFound))
		gomega.Expect(manager.IsErrUnexpectedStagesStorageState(err)).To(gomega.BeTrue())

		gomega.Expect(selectedStageIDs()).To(gomega.ConsistOf(otherStageID))

		ginkgo.By("writing nothing to the primary repository")
		gomega.Expect(storageManager.StagesStorage.GetRejectedStageIDs(ctx)).To(gomega.BeEmpty())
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

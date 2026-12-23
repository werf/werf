package cleaning

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/cleaning/stage_manager"
	"github.com/werf/werf/v3/pkg/cleanup_report"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/storage"
)

const (
	testPrimaryRepo = "example.com/primary"
	testFinalRepo   = "example.com/final"
)

var _ = ginkgo.Describe("Kubernetes-based policy", func() {
	stageID := image.NewStageID("ff0011", 1748001122334)
	stageDigest := "sha256:aaaa"
	otherStageID := image.NewStageID("ff0022", 1748001122334)

	newTestCleanup := func(storageManager *fakeStorageManager, deployedImage string) *cleanupManager {
		return &cleanupManager{
			stageManager:             stage_manager.NewManager(),
			StorageManager:           storageManager,
			ProjectName:              "myproject",
			KubernetesContextClients: []*ContextClient{newFakeContextClient("dev", "dev", map[string][]string{"dev": {deployedImage}})},
			ConfigMetaCleanup:        config.MetaCleanup{DisableGitHistoryBasedPolicy: true},
			keepList:                 NewKeepList(),
			report:                   newTestReport(),
		}
	}

	newStageDesc := func(repository string, stageID *image.StageID, digest string) *image.StageDesc {
		stageDesc := newTestStageDesc(repository, stageID)
		stageDesc.Info.RepoDigest = repository + "@" + digest
		return stageDesc
	}

	ginkgo.DescribeTable("keeps only the stage that is deployed from the primary repo",
		func(ctx ginkgo.SpecContext, deployedImage string, expectKept bool) {
			stageDesc := newStageDesc(testPrimaryRepo, stageID, stageDigest)
			otherStageDesc := newStageDesc(testPrimaryRepo, otherStageID, "sha256:bbbb")

			storageManager := newFakeStorageManager()
			storageManager.stages.address = testPrimaryRepo
			storageManager.stageDescSet = image.NewStageDescSet(stageDesc, otherStageDesc)
			storageManager.meta.customTags = []*storage.CustomTagMetadata{{StageID: stageID.String(), Tag: "main"}}

			cleanup := newTestCleanup(storageManager, deployedImage)
			gomega.Expect(cleanup.run(ctx)).To(gomega.Succeed())

			if !expectKept {
				gomega.Expect(storageManager.deletedStages).To(gomega.ConsistOf(stageDesc, otherStageDesc))
				return
			}
			gomega.Expect(storageManager.deletedStages).To(gomega.ConsistOf(otherStageDesc))
			gomega.Expect(storageManager.stages.deletedTags).To(gomega.BeEmpty())
			gomega.Expect(cleanup.report.Kept).To(gomega.ContainElement(cleanup_report.Item{
				Type: cleanup_report.ItemTypeStage, Tag: stageID.String(), Reason: "used in Kubernetes",
			}))
		},
		ginkgo.Entry("by tag", testPrimaryRepo+":"+stageID.String(), true),
		ginkgo.Entry("by tag and digest", testPrimaryRepo+":"+stageID.String()+"@"+stageDigest, true),
		ginkgo.Entry("by digest", testPrimaryRepo+"@"+stageDigest, true),
		ginkgo.Entry("by custom tag", testPrimaryRepo+":main", true),
		ginkgo.Entry("by custom tag and digest", testPrimaryRepo+":main@"+stageDigest, true),
		ginkgo.Entry("not by the digest in another repo", "example.com/other@"+stageDigest, false),
		ginkgo.Entry("not by the same tag of another repo", "example.com/other:"+stageID.String(), false),
		ginkgo.Entry("not by an unknown digest", testPrimaryRepo+"@sha256:cccc", false),
	)

	ginkgo.DescribeTable("keeps only the stage that is deployed from the final repo",
		func(ctx ginkgo.SpecContext, deployedImage string, withPrimaryStage, expectCustomTagKept bool) {
			finalStageDesc := newStageDesc(testFinalRepo, stageID, stageDigest)
			otherFinalStageDesc := newStageDesc(testFinalRepo, otherStageID, "sha256:bbbb")

			storageManager := newFakeStorageManager()
			storageManager.stages.address = testPrimaryRepo
			final := newFakePrimaryStagesStorage()
			final.address = testFinalRepo
			storageManager.final = final
			storageManager.finalStageDescSet = image.NewStageDescSet(finalStageDesc, otherFinalStageDesc)
			storageManager.stageDescSet = image.NewStageDescSet()
			if withPrimaryStage {
				storageManager.stageDescSet.Add(newStageDesc(testPrimaryRepo, stageID, stageDigest))
			}
			storageManager.meta.customTags = []*storage.CustomTagMetadata{{StageID: stageID.String(), Tag: "main"}}

			cleanup := newTestCleanup(storageManager, deployedImage)
			gomega.Expect(cleanup.run(ctx)).To(gomega.Succeed())

			gomega.Expect(storageManager.deletedFinalStages).To(gomega.ConsistOf(otherFinalStageDesc))
			gomega.Expect(cleanup.report.Kept).To(gomega.ContainElement(cleanup_report.Item{
				Type: cleanup_report.ItemTypeFinalStage, Tag: stageID.String(), Reason: "used in Kubernetes",
			}))
			if expectCustomTagKept {
				gomega.Expect(cleanup.report.Deleted).NotTo(gomega.ContainElement(cleanup_report.Item{
					Type: cleanup_report.ItemTypeCustomTag, Tag: "main",
				}))
			}
			if !withPrimaryStage {
				return
			}
			if expectCustomTagKept {
				gomega.Expect(storageManager.deletedStages).To(gomega.BeEmpty())
			} else {
				gomega.Expect(storageManager.deletedStages).To(gomega.HaveLen(1), "a stage deployed by its own tag of the final repo is not needed in the primary repo")
			}
		},
		ginkgo.Entry("by tag", testFinalRepo+":"+stageID.String(), true, false),
		ginkgo.Entry("by tag and digest", testFinalRepo+":"+stageID.String()+"@"+stageDigest, true, false),
		ginkgo.Entry("by digest", testFinalRepo+"@"+stageDigest, true, false),
		ginkgo.Entry("by custom tag", testFinalRepo+":main", true, true),
		ginkgo.Entry("by custom tag without a primary stage", testFinalRepo+":main", false, true),
	)

	ginkgo.It("keeps the platform stages of a deployed multiplatform image", func(ctx ginkgo.SpecContext) {
		platformStageDesc := newStageDesc(testPrimaryRepo, stageID, stageDigest)
		unrelatedStageDesc := newStageDesc(testPrimaryRepo, otherStageID, "sha256:bbbb")
		indexStageDesc := newStageDesc(testPrimaryRepo, image.NewStageID("ff0033", 0), "sha256:dddd")
		indexStageDesc.Info.IsIndex = true
		indexStageDesc.Info.Index = []*image.Info{{RepoDigest: platformStageDesc.Info.RepoDigest}}

		storageManager := newFakeStorageManager()
		storageManager.stages.address = testPrimaryRepo
		storageManager.stageDescSet = image.NewStageDescSet(platformStageDesc, unrelatedStageDesc, indexStageDesc)

		cleanup := newTestCleanup(storageManager, indexStageDesc.Info.Name)
		gomega.Expect(cleanup.run(ctx)).To(gomega.Succeed())
		gomega.Expect(storageManager.deletedStages).To(gomega.ConsistOf(unrelatedStageDesc))
	})
})

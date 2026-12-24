package cleaning

import (
	"context"
	"fmt"
	"regexp"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/samber/lo"

	"github.com/werf/werf/v3/pkg/cleaning/stage_manager"
	"github.com/werf/werf/v3/pkg/cleanup_report"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/storage"
	"github.com/werf/werf/v3/pkg/storage/manager"
	"github.com/werf/werf/v3/pkg/werf"
	"github.com/werf/werf/v3/test/pkg/utils"
)

var (
	_ manager.StorageManagerInterface = (*metadataStorageManager)(nil)
	_ storage.PrimaryStagesStorage    = (*metadataMetaStorage)(nil)
	_ GitRepo                         = testGitRepo("")
)

type metadataStorageManager struct {
	*fakeStorageManager
	metadata metadataMetaStorage
}

func (m *metadataStorageManager) GetMetaStorage() storage.PrimaryStagesStorage { return &m.metadata }

func (m *metadataStorageManager) ForEachRmImageMetadata(ctx context.Context, _, _ string, stageIDCommitList map[string][]string, onDelete func(context.Context, string, string, error) error) error {
	for stageID, commits := range stageIDCommitList {
		for _, commit := range commits {
			if err := onDelete(ctx, commit, stageID, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

type metadataMetaStorage struct {
	*fakePrimaryStagesStorage
	managed, notManaged map[string]map[string][]string
}

func (s *metadataMetaStorage) GetAllAndGroupImageMetadataByImageName(context.Context, string, []string, ...storage.Option) (map[string]map[string][]string, map[string]map[string][]string, error) {
	return s.managed, s.notManaged, nil
}

type testGitRepo string

func (r testGitRepo) PlainOpen() (*git.Repository, error) { return git.PlainOpen(string(r)) }

func (r testGitRepo) IsCommitExists(_ context.Context, commit string) (bool, error) {
	repository, err := r.PlainOpen()
	if err != nil {
		return false, err
	}
	_, err = repository.CommitObject(plumbing.NewHash(commit))
	if err == plumbing.ErrObjectNotFound {
		return false, nil
	}
	return err == nil, err
}

var _ = ginkgo.Describe("Git history-based policy", func() {
	stageIDs := map[string]*image.StageID{
		"first":  image.NewStageID("ff0001", 1748001122334),
		"second": image.NewStageID("ff0002", 1748001122334),
		"third":  image.NewStageID("ff0003", 1748001122334),
	}

	var (
		repoDir        string
		commits        map[string]string
		storageManager *metadataStorageManager
		cleanup        *cleanupManager
	)

	runGit := func(ctx context.Context, day int, args ...string) {
		date := fmt.Sprintf("2024-01-%02dT00:00:00Z", day)
		_, err := utils.RunCommandWithOptions(ctx, repoDir, "git",
			append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...),
			utils.RunCommandOptions{ShouldSucceed: true, ExtraEnv: []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}

	ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
		gomega.Expect(werf.Init(ginkgo.GinkgoT().TempDir(), "")).To(gomega.Succeed())
		repoDir = ginkgo.GinkgoT().TempDir()
		runGit(ctx, 1, "init", "--initial-branch=main")

		storageManager = &metadataStorageManager{fakeStorageManager: newFakeStorageManager()}
		storageManager.metadata.fakePrimaryStagesStorage = storageManager.meta
		storageManager.stageDescSet = image.NewStageDescSet()

		commits = map[string]string{}
		stageIDCommitList := map[string][]string{}
		for day, name := range []string{"first", "second", "third"} {
			runGit(ctx, day+1, "commit", "--allow-empty", "-m", name)
			commits[name] = utils.GetHeadCommit(ctx, repoDir)
			stageIDCommitList[stageIDs[name].String()] = []string{commits[name]}
			storageManager.stageDescSet.Add(newTestStageDesc("example.com/primary", stageIDs[name]))
		}
		storageManager.metadata.managed = map[string]map[string][]string{"backend": stageIDCommitList}

		cleanup = &cleanupManager{
			stageManager:       stage_manager.NewManager(),
			StorageManager:     storageManager,
			LocalGit:           testGitRepo(repoDir),
			ProjectName:        "myproject",
			WithoutKube:        true,
			parallelTasksLimit: 1,
			keepList:           NewKeepList(),
			report:             newTestReport(),
		}
	})

	keptStages := func() []string {
		names := lo.PickBy(stageIDs, func(_ string, stageID *image.StageID) bool {
			return lo.Contains(cleanup.report.Kept, cleanup_report.Item{Type: cleanup_report.ItemTypeStage, Tag: stageID.String(), Reason: "git policy"})
		})
		return lo.Keys(names)
	}

	ginkgo.DescribeTable("keeps only the images of the commits that the selected git tags point to",
		func(ctx ginkgo.SpecContext, keepPolicies []*config.MetaCleanupKeepPolicy, expectedKept []string) {
			// The annotated tag is newer than the lightweight one, its commit is older.
			runGit(ctx, 10, "tag", "-a", "annotated", "-m", "annotated", commits["first"])
			runGit(ctx, 10, "tag", "lightweight", commits["second"])
			runGit(ctx, 3, "tag", "-a", "inner", "-m", "inner", commits["third"])
			runGit(ctx, 4, "tag", "-a", "nested", "-m", "nested", "inner")
			runGit(ctx, 4, "tag", "-d", "inner")
			runGit(ctx, 4, "commit", "--allow-empty", "-m", "unbuilt")
			runGit(ctx, 4, "tag", "unbuilt")

			cleanup.ConfigMetaCleanup.KeepPolicies = keepPolicies
			gomega.Expect(cleanup.run(ctx)).To(gomega.Succeed())

			gomega.Expect(keptStages()).To(gomega.ConsistOf(expectedKept))
			gomega.Expect(storageManager.deletedStages).To(gomega.HaveLen(len(stageIDs) - len(expectedKept)))
		},
		ginkgo.Entry("default policy keeps every tag", nil, []string{"first", "second", "third"}),
		ginkgo.Entry("annotated tag", tagKeepPolicy("^annotated$", -1), []string{"first"}),
		ginkgo.Entry("lightweight tag", tagKeepPolicy("^lightweight$", -1), []string{"second"}),
		ginkgo.Entry("tag of a commit without an image does not keep the image of its parent", tagKeepPolicy("^unbuilt$", -1), []string{}),
		ginkgo.Entry("tag of a tag", tagKeepPolicy("^nested$", -1), []string{"third"}),
		ginkgo.Entry("last tag by the date of an annotated tag, not of its commit", tagKeepPolicy(".*", 1), []string{"first"}),
	)

	ginkgo.It("keeps the last two images of the main branch by default", func(ctx ginkgo.SpecContext) {
		runGit(ctx, 4, "update-ref", "refs/remotes/origin/main", commits["third"])

		gomega.Expect(cleanup.run(ctx)).To(gomega.Succeed())

		gomega.Expect(keptStages()).To(gomega.ConsistOf("second", "third"))
		gomega.Expect(storageManager.deletedStages).To(gomega.HaveLen(1))
	})

	ginkgo.It("removes the metadata that refers to a missing stage, commit or image", func(ctx ginkgo.SpecContext) {
		runGit(ctx, 10, "tag", "release", commits["first"])
		const (
			missingStageID = "ff0009-1748001122334"
			missingCommit  = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
			missingImageID = "8c4a1f9b2d7e5a3c"
			managedImage   = "backend"
			metadataItem   = cleanup_report.ItemTypeImageMetadata
		)
		firstStageID, secondStageID := stageIDs["first"].String(), stageIDs["second"].String()
		storageManager.metadata.managed[managedImage] = map[string][]string{
			firstStageID:   {commits["first"], missingCommit},
			missingStageID: {commits["first"], missingCommit},
		}
		storageManager.metadata.notManaged = map[string]map[string][]string{missingImageID: {secondStageID: {commits["first"]}}}

		gomega.Expect(cleanup.run(ctx)).To(gomega.Succeed())

		gomega.Expect(lo.Filter(cleanup.report.Deleted, func(item cleanup_report.Item, _ int) bool { return item.Type == metadataItem })).To(gomega.ConsistOf(
			cleanup_report.Item{Type: metadataItem, ImageName: managedImage, StageID: firstStageID, Commit: missingCommit},
			cleanup_report.Item{Type: metadataItem, ImageName: managedImage, StageID: missingStageID, Commit: commits["first"]},
			cleanup_report.Item{Type: metadataItem, ImageName: managedImage, StageID: missingStageID, Commit: missingCommit},
			cleanup_report.Item{Type: metadataItem, ID: missingImageID, StageID: secondStageID, Commit: commits["first"]},
		))
		gomega.Expect(keptStages()).To(gomega.ConsistOf("first"), "a stage is not kept for an image that is no longer in the project")
	})
})

func tagKeepPolicy(tagRegexp string, last int) []*config.MetaCleanupKeepPolicy {
	return []*config.MetaCleanupKeepPolicy{{
		References: config.MetaCleanupKeepPolicyReferences{
			TagRegexp: regexp.MustCompile(tagRegexp),
			Limit:     config.NewMetaCleanupKeepPolicyReferencesLimit(&last, nil, nil),
		},
	}}
}

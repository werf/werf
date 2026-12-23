package e2e_stages_copy_test

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"

	"github.com/werf/werf/v3/pkg/build/stages"
	"github.com/werf/werf/v3/test/pkg/suite_init"
	"github.com/werf/werf/v3/test/pkg/utils"
)

const (
	artifactCacheVersion = "1"
	artifactData         = "1"
	archiveAddr          = "archive:copy-test-archive.tar.gz"
)

type commonTestOptions struct {
	All       *bool
	ExtraArgs []string
}

func setupEnv() {
	SuiteData.Stubs.SetEnv("WERF_ENV", "test")
	SuiteData.Stubs.SetEnv("ARTIFACT_CACHE_VERSION", artifactCacheVersion)
	SuiteData.Stubs.SetEnv("ARTIFACT_DATA", artifactData)

	SuiteData.Stubs.UnsetEnv("WERF_REPO")

	SuiteData.WerfFromAddr = suite_init.TestRepo(fmt.Sprintf("%s-%s", SuiteData.ProjectName, utils.GetRandomString(6)))
	SuiteData.WerfToAddr = suite_init.TestRepo(fmt.Sprintf("%s-%s", SuiteData.ProjectName, utils.GetRandomString(6)))
	SuiteData.WerfFromArchiveAddr = suite_init.TestRepo(fmt.Sprintf("%s-%s", SuiteData.ProjectName, utils.GetRandomString(6)))
	SuiteData.CleanupRepositories = []string{SuiteData.WerfFromAddr, SuiteData.WerfToAddr, SuiteData.WerfFromArchiveAddr}

	SuiteData.WerfArchiveAddr = archiveAddr
}

func getStagesCopyArgs(fromStorage, toStorage string, opts commonTestOptions) []string {
	stagesCopyArgs := []string{
		"--from",
		fromStorage,
		"--to",
		toStorage,
	}

	if opts.All != nil {
		stagesCopyArgs = append(stagesCopyArgs, fmt.Sprintf("--all=%t", *opts.All))
	}

	stagesCopyArgs = append(stagesCopyArgs, opts.ExtraArgs...)

	return stagesCopyArgs
}

var stageTagRegexp = regexp.MustCompile(`^[0-9a-f]{56}-\d+$`)

func listStageTags(ctx context.Context, repo string) []string {
	tags, err := crane.ListTags(repo, crane.Insecure, crane.WithContext(ctx))
	Expect(err).NotTo(HaveOccurred())

	stageTags := lo.Filter(tags, func(tag string, _ int) bool { return stageTagRegexp.MatchString(tag) })
	Expect(stageTags).NotTo(BeEmpty())

	return stageTags
}

func expectSameImages(ctx context.Context, fromRepo, toRepo string, tags []string) {
	for _, tag := range tags {
		fromConfig, err := crane.Config(fromRepo+":"+tag, crane.Insecure, crane.WithContext(ctx))
		Expect(err).NotTo(HaveOccurred())
		toConfig, err := crane.Config(toRepo+":"+tag, crane.Insecure, crane.WithContext(ctx))
		Expect(err).NotTo(HaveOccurred())
		Expect(toConfig).To(MatchJSON(fromConfig))
	}
}

func expectCopiedStages(ctx context.Context, fromRepo, toRepo string, all bool) {
	fromTags := listStageTags(ctx, fromRepo)
	toTags := listStageTags(ctx, toRepo)

	if all {
		Expect(toTags).To(ConsistOf(fromTags))
	} else {
		Expect(fromTags).To(ContainElements(toTags))
		Expect(len(toTags)).To(BeNumerically("<", len(fromTags)))
	}

	expectSameImages(ctx, fromRepo, toRepo, toTags)
}

var multiplatformTagRegexp = regexp.MustCompile(`^[0-9a-f]{56}$`)

func getMultiplatformTag(ctx context.Context, repo string) string {
	tags, err := crane.ListTags(repo, crane.Insecure, crane.WithContext(ctx))
	Expect(err).NotTo(HaveOccurred())

	multiplatformTags := lo.Filter(tags, func(tag string, _ int) bool { return multiplatformTagRegexp.MatchString(tag) })
	Expect(multiplatformTags).To(HaveLen(1))

	return multiplatformTags[0]
}

func listArchivedBlobs(ctx context.Context, archivePath, tag string) []string {
	archive, err := stages.NewArchiveStorageFileReader(archivePath).ReadArchiveStage(ctx, tag)
	Expect(err).NotTo(HaveOccurred())
	defer archive.Close()

	var blobs []string
	for tarReader := tar.NewReader(archive); ; {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return blobs
		}
		Expect(err).NotTo(HaveOccurred())
		if strings.HasPrefix(header.Name, "blobs/") {
			blobs = append(blobs, header.Name)
		}
	}
}

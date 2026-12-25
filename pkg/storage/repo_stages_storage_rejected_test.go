package storage

import (
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("RepoStagesStorage.GetStagesIDsByDigest", func() {
	digest := strings.Repeat("a", 56)
	otherDigest := strings.Repeat("b", 56)

	ginkgo.DescribeTable("leaves out only the rejected stage itself",
		func(ctx ginkgo.SpecContext, tags, expected []string) {
			registry := newFakeRegistry()
			registry.tags = tags
			storage := &RepoStagesStorage{RepoAddress: "registry.example/project", DockerRegistry: registry}

			stageIDs, err := storage.GetStagesIDsByDigest(ctx, "project", digest, 0)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(stageStrings(stageIDs)).To(gomega.Equal(expected))
		},
		ginkgo.Entry("rejected stage",
			[]string{digest + "-1748001122334", digest + "-1748001122335", digest + "-1748001122334-rejected"},
			[]string{digest + "-1748001122335"}),
		ginkgo.Entry("rejected stage of another digest created at the same moment",
			[]string{digest + "-1748001122334", otherDigest + "-1748001122334", otherDigest + "-1748001122334-rejected"},
			[]string{digest + "-1748001122334"}),
	)
})

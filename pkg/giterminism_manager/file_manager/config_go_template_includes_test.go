package filemanager_test

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.Describe("config template file checks with includes", func() {
	ginkgo.DescribeTable("resolve paths where the include puts them",
		func(ctx ginkgo.SpecContext, relPath string, expectedExists, expectedIsDir bool) {
			manager, _, _ := newChartFileManager(ctx, "/app/chart", false)

			exists, err := manager.ConfigGoTemplateFilesExists(ctx, relPath)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(exists).To(gomega.Equal(expectedExists), "Files.Exists")

			isDir, err := manager.ConfigGoTemplateFilesIsDir(ctx, relPath)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(isDir).To(gomega.Equal(expectedIsDir), "Files.IsDir")
		},
		ginkgo.Entry("local file", "werf-includes.yaml", true, false),
		ginkgo.Entry("included file", "app/chart/values.yaml", true, false),
		ginkgo.Entry("included directory", "app/chart/templates", true, true),
		ginkgo.Entry("included directory with a trailing slash", "app/chart/templates/", true, true),
		ginkgo.Entry("name prefix of an included directory", "app/chart/temp", false, false),
		ginkgo.Entry("file path in the source repository", "helm-chart/values.yaml", false, false),
		ginkgo.Entry("directory path in the source repository", "helm-chart/templates", false, false),
		ginkgo.Entry("missing path", "missing", false, false),
	)
})

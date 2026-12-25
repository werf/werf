package docker_registry

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/image"
)

var _ = ginkgo.Describe("GitHub Packages reference", func() {
	ginkgo.It("is rejected without a package name", func(ctx ginkgo.SpecContext) {
		registry, err := newGitHubPackages(gitHubPackagesOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		expected := "unexpected reference ghcr.io/org: cannot parse organization and package name"
		gomega.Expect(registry.DeleteRepo(ctx, "ghcr.io/org")).To(gomega.MatchError(expected))
		gomega.Expect(registry.DeleteRepoImage(ctx, &image.Info{Repository: "ghcr.io/org", Tag: "tag"})).To(gomega.MatchError(expected))
	})

	ginkgo.DescribeTable("is split into the owner and the escaped package name",
		func(reference, owner, packageName string) {
			actualOwner, actualPackageName, err := (&gitHubPackages{}).parseReference(reference)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(actualOwner).To(gomega.Equal(owner))
			gomega.Expect(actualPackageName).To(gomega.Equal(packageName))
		},
		ginkgo.Entry("package", "ghcr.io/org/app", "org", "app"),
		ginkgo.Entry("nested package", "ghcr.io/org/app/backend/web", "org", "app%2Fbackend%2Fweb"),
	)
})

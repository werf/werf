package docker_registry

import (
	"net/http"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/image"
)

var _ = ginkgo.Describe("GitHub Packages API", func() {
	const (
		versionsPage1 = "?page=1&per_page=100"
		versionsPage2 = "?page=2&per_page=100"
		versionsPage3 = "?page=3&per_page=100"
	)

	var (
		vendorAPI *fakeVendorAPI
		registry  *gitHubPackages
	)

	ginkgo.BeforeEach(func() {
		vendorAPI = newFakeVendorAPI("Bearer secret")
		vendorAPI.responses["GET https://api.github.com/users/user"] = fakeVendorResponse{http.StatusOK, `{"type":"User"}`}
		vendorAPI.responses["GET https://api.github.com/users/org"] = fakeVendorResponse{http.StatusOK, `{"type":"Organization"}`}

		var err error
		registry, err = newGitHubPackages(gitHubPackagesOptions{gitHubCredentials: gitHubCredentials{token: "secret"}})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		registry.httpClient = vendorAPI.client()
	})

	ginkgo.DescribeTable("deletes the package of its owner",
		func(ctx ginkgo.SpecContext, reference, expected string) {
			vendorAPI.responses[expected] = fakeVendorResponse{http.StatusNoContent, ""}
			gomega.Expect(registry.DeleteRepo(ctx, reference)).To(gomega.Succeed())
			gomega.Expect(vendorAPI.requests).To(gomega.HaveLen(2))
			gomega.Expect(vendorAPI.requests[1]).To(gomega.Equal(expected))
		},
		ginkgo.Entry("user", "ghcr.io/user/app", "DELETE https://api.github.com/user/packages/container/app"),
		ginkgo.Entry("organization", "ghcr.io/org/app", "DELETE https://api.github.com/orgs/org/packages/container/app"),
		ginkgo.Entry("nested package", "ghcr.io/org/app/backend", "DELETE https://api.github.com/orgs/org/packages/container/app%2Fbackend"),
	)

	ginkgo.DescribeTable("deletes the package version that holds the tag",
		func(ctx ginkgo.SpecContext, owner, packageURL string) {
			vendorAPI.responses["GET "+packageURL+"/versions"+versionsPage1] = fakeVendorResponse{http.StatusOK, `[{"id":1,"metadata":{"container":{"tags":["a"]}}}]`}
			vendorAPI.responses["GET "+packageURL+"/versions"+versionsPage2] = fakeVendorResponse{http.StatusOK, `[{"id":2,"metadata":{"container":{"tags":["b","c"]}}}]`}
			vendorAPI.responses["GET "+packageURL+"/versions"+versionsPage3] = fakeVendorResponse{http.StatusOK, `[]`}
			vendorAPI.responses["DELETE "+packageURL+"/versions/1"] = fakeVendorResponse{http.StatusNoContent, ""}
			vendorAPI.responses["DELETE "+packageURL+"/versions/2"] = fakeVendorResponse{http.StatusNoContent, ""}

			for _, tag := range []string{"c", "a"} {
				gomega.Expect(registry.DeleteRepoImage(ctx, &image.Info{Repository: "ghcr.io/" + owner + "/app", Tag: tag})).To(gomega.Succeed())
			}

			gomega.Expect(vendorAPI.requests).To(gomega.Equal([]string{
				"GET https://api.github.com/users/" + owner,
				"GET " + packageURL + "/versions" + versionsPage1,
				"GET " + packageURL + "/versions" + versionsPage2,
				"GET " + packageURL + "/versions" + versionsPage3,
				"DELETE " + packageURL + "/versions/2",
				"DELETE " + packageURL + "/versions/1",
			}))
		},
		ginkgo.Entry("user", "user", "https://api.github.com/user/packages/container/app"),
		ginkgo.Entry("organization", "org", "https://api.github.com/orgs/org/packages/container/app"),
	)

	ginkgo.It("deletes nothing when no version holds the tag", func(ctx ginkgo.SpecContext) {
		vendorAPI.responses["GET https://api.github.com/orgs/org/packages/container/app/versions"+versionsPage1] = fakeVendorResponse{http.StatusOK, `[]`}

		err := registry.DeleteRepoImage(ctx, &image.Info{Repository: "ghcr.io/org/app", Tag: "absent"})
		gomega.Expect(err).To(gomega.MatchError(`container package version id for tag "absent" not found`))
		gomega.Expect(vendorAPI.requests).NotTo(gomega.ContainElement(gomega.HavePrefix("DELETE")))
	})

	ginkgo.DescribeTable("classifies refused requests",
		func(ctx ginkgo.SpecContext, status int, unauthorized, forbidden bool) {
			vendorAPI.responses["DELETE https://api.github.com/orgs/org/packages/container/app"] = fakeVendorResponse{status, "refused"}
			vendorAPI.responses["GET https://api.github.com/orgs/org/packages/container/app/versions"+versionsPage1] = fakeVendorResponse{status, "refused"}

			for _, err := range []error{
				registry.DeleteRepo(ctx, "ghcr.io/org/app"),
				registry.DeleteRepoImage(ctx, &image.Info{Repository: "ghcr.io/org/app", Tag: "a"}),
			} {
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("refused")))
				gomega.Expect(IsGitHubPackagesUnauthorizedError(err)).To(gomega.Equal(unauthorized))
				gomega.Expect(IsGitHubPackagesForbiddenError(err)).To(gomega.Equal(forbidden))
			}
		},
		ginkgo.Entry("unauthorized", http.StatusUnauthorized, true, false),
		ginkgo.Entry("forbidden", http.StatusForbidden, false, true),
		ginkgo.Entry("server error", http.StatusInternalServerError, false, false),
	)
})

var _ = ginkgo.Describe("Docker Hub API", func() {
	const (
		login  = "POST https://hub.docker.com/v2/users/login/"
		repo   = "DELETE https://hub.docker.com/v2/repositories/account/app/"
		tagged = "DELETE https://hub.docker.com/v2/repositories/account/app/tags/a/"
	)

	var (
		vendorAPI *fakeVendorAPI
		registry  *dockerHub
	)

	ginkgo.BeforeEach(func() {
		vendorAPI = newFakeVendorAPI("JWT secret")
		vendorAPI.responses[login] = fakeVendorResponse{http.StatusOK, `{"token":"secret"}`}

		var err error
		registry, err = newDockerHub(dockerHubOptions{dockerHubCredentials: dockerHubCredentials{username: "user", password: "password"}})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		registry.httpClient = vendorAPI.client()
	})

	ginkgo.It("logs in once and deletes the tag and the repository", func(ctx ginkgo.SpecContext) {
		vendorAPI.responses[tagged] = fakeVendorResponse{http.StatusNoContent, ""}
		vendorAPI.responses[repo] = fakeVendorResponse{http.StatusAccepted, ""}

		gomega.Expect(registry.DeleteRepoImage(ctx, &image.Info{Repository: "account/app", Tag: "a"})).To(gomega.Succeed())
		gomega.Expect(registry.DeleteRepo(ctx, "account/app")).To(gomega.Succeed())

		gomega.Expect(vendorAPI.requests).To(gomega.Equal([]string{login, tagged, repo}))
		gomega.Expect(vendorAPI.loginBody).To(gomega.Equal(map[string]string{"username": "user", "password": "password"}))
	})

	ginkgo.It("does not log in when a token is configured", func(ctx ginkgo.SpecContext) {
		vendorAPI.responses[repo] = fakeVendorResponse{http.StatusAccepted, ""}
		registry.token = "secret"
		gomega.Expect(registry.DeleteRepo(ctx, "account/app")).To(gomega.Succeed())
		gomega.Expect(vendorAPI.requests).To(gomega.Equal([]string{repo}))
	})

	ginkgo.DescribeTable("deletes nothing without a token",
		func(ctx ginkgo.SpecContext, response fakeVendorResponse, unauthorized bool) {
			vendorAPI.responses[login] = response
			err := registry.DeleteRepo(ctx, "account/app")
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(IsDockerHubUnauthorizedError(err)).To(gomega.Equal(unauthorized))
			gomega.Expect(vendorAPI.requests).To(gomega.Equal([]string{login}))
		},
		ginkgo.Entry("wrong password", fakeVendorResponse{http.StatusUnauthorized, "refused"}, true),
		ginkgo.Entry("no token in the response", fakeVendorResponse{http.StatusOK, `{}`}, false),
	)

	ginkgo.DescribeTable("classifies refused requests",
		func(ctx ginkgo.SpecContext, status int, unauthorized, notFound bool) {
			vendorAPI.responses[repo] = fakeVendorResponse{status, "refused"}
			vendorAPI.responses[tagged] = fakeVendorResponse{status, "refused"}

			for _, err := range []error{
				registry.DeleteRepo(ctx, "account/app"),
				registry.DeleteRepoImage(ctx, &image.Info{Repository: "account/app", Tag: "a"}),
			} {
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("refused")))
				gomega.Expect(IsDockerHubUnauthorizedError(err)).To(gomega.Equal(unauthorized))
				gomega.Expect(IsDockerHubRepositoryNotFoundError(err)).To(gomega.Equal(notFound))
			}
		},
		ginkgo.Entry("unauthorized", http.StatusUnauthorized, true, false),
		ginkgo.Entry("not found", http.StatusNotFound, false, true),
		ginkgo.Entry("server error", http.StatusInternalServerError, false, false),
	)

	ginkgo.It("rejects a nested repository", func(ctx ginkgo.SpecContext) {
		gomega.Expect(registry.DeleteRepo(ctx, "account/app/nested")).To(gomega.MatchError("unexpected reference account/app/nested"))
	})
})

var _ = ginkgo.Describe("Quay and Harbor repository deletion", func() {
	ginkgo.DescribeTable("Quay",
		func(ctx ginkgo.SpecContext, status int, matchErr func(error) bool) {
			vendorAPI := newFakeVendorAPI("Bearer secret")
			vendorAPI.responses["DELETE https://quay.io/api/v1/repository/org/app"] = fakeVendorResponse{status, "refused"}
			registry, err := newQuay(quayOptions{quayCredentials: quayCredentials{token: "secret"}})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			registry.httpClient = vendorAPI.client()

			gomega.Expect(matchErr(registry.DeleteRepo(ctx, "quay.io/org/app"))).To(gomega.BeTrue())
			gomega.Expect(vendorAPI.requests).To(gomega.HaveLen(1))
		},
		ginkgo.Entry("deleted", http.StatusNoContent, func(err error) bool { return err == nil }),
		ginkgo.Entry("not found", http.StatusNotFound, IsQuayRepositoryNotFoundError),
		ginkgo.Entry("unauthorized", http.StatusUnauthorized, func(err error) bool { return err != nil && !IsQuayRepositoryNotFoundError(err) }),
	)

	ginkgo.DescribeTable("Harbor",
		func(ctx ginkgo.SpecContext, status int, matchErr func(error) bool) {
			vendorAPI := newFakeVendorAPI("Basic dXNlcjpwYXNzd29yZA==")
			vendorAPI.responses["DELETE https://harbor.example.com/api/v2.0/projects/project/repositories/app"] = fakeVendorResponse{status, "refused"}
			vendorAPI.responses["DELETE https://harbor.example.com/api/repositories/project/app"] = fakeVendorResponse{status, "refused"}
			registry, err := newHarbor(harborOptions{harborCredentials: harborCredentials{username: "user", password: "password"}})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			registry.httpClient = vendorAPI.client()

			gomega.Expect(matchErr(registry.DeleteRepo(ctx, "harbor.example.com/project/app"))).To(gomega.BeTrue())
		},
		ginkgo.Entry("deleted", http.StatusOK, func(err error) bool { return err == nil }),
		ginkgo.Entry("not found by both API versions", http.StatusNotFound, func(err error) bool { return err != nil && IsHarborRepositoryNotFoundError(err) }),
		ginkgo.Entry("unauthorized", http.StatusUnauthorized, func(err error) bool { return err != nil && !IsHarborRepositoryNotFoundError(err) }),
	)
})

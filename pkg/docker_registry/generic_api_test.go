package docker_registry

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.DescribeTable("Docker Hub mirror references",
	func(ctx ginkgo.SpecContext, mirror, reference string, expected []string) {
		api, err := newGenericApi(ctx, apiOptions{RegistryMirrors: []string{mirror}})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Expect(api.mirrorReferenceList(ctx, reference)).To(gomega.Equal(expected))
	},
	ginkgo.Entry("host", "https://mirror.example.com", "alpine:3.20", []string{"mirror.example.com/library/alpine:3.20"}),
	ginkgo.Entry("host with a trailing slash", "https://mirror.example.com/", "alpine:3.20", []string{"mirror.example.com/library/alpine:3.20"}),
	ginkgo.Entry("host with a path", "https://mirror.example.com/dockerhub", "alpine:3.20", []string{"mirror.example.com/dockerhub/library/alpine:3.20"}),
	ginkgo.Entry("host with a path and a trailing slash", "http://localhost:5000/proxy/dockerhub/", "org/app:v1", []string{"localhost:5000/proxy/dockerhub/org/app:v1"}),
	ginkgo.Entry("reference with a digest only", "https://mirror.example.com",
		"alpine@sha256:e69de29bb2d1d6434b8b29ae775ad8c2e48c5391e69de29bb2d1d6434b8b29ae",
		[]string{"mirror.example.com/library/alpine:latest@sha256:e69de29bb2d1d6434b8b29ae775ad8c2e48c5391e69de29bb2d1d6434b8b29ae"}),
	ginkgo.Entry("reference of another registry", "https://mirror.example.com", "registry.example.com/app:v1", nil),
)

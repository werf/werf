package storage

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/docker_registry"
)

type manifestListRegistryStub struct {
	docker_registry.Interface

	reference string
	opts      docker_registry.ManifestListOptions
}

func (r *manifestListRegistryStub) PushManifestList(_ context.Context, reference string, opts docker_registry.ManifestListOptions) error {
	r.reference = reference
	r.opts = opts
	return nil
}

var _ = Describe("RepoStagesStorage.PostMultiplatformImage manifest annotations", func() {
	It("passes the manifest annotations to the manifest list", func(ctx SpecContext) {
		registry := &manifestListRegistryStub{}
		storage := &RepoStagesStorage{RepoAddress: "registry.example.com/repo", DockerRegistry: registry}
		annotations := map[string]string{"com.example.channel": "pilot"}

		Expect(storage.PostMultiplatformImage(ctx, "project", "tag", nil, []string{"linux/amd64"}, PostMultiplatformImageOptions{ManifestAnnotations: annotations})).To(Succeed())
		Expect(registry.reference).To(Equal("registry.example.com/repo:tag"))
		Expect(registry.opts.Annotations).To(Equal(annotations))
	})
})

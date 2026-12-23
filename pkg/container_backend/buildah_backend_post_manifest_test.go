package container_backend

import (
	"context"
	"errors"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/buildah"
)

var _ buildah.Buildah = (*postManifestBuildah)(nil)

type postManifestBuildah struct {
	buildah.Buildah

	configErr, commitErr error
	containers           map[string]struct{}
	committed            []string
}

func (b *postManifestBuildah) FromCommand(_ context.Context, container, _ string, _ buildah.FromCommandOpts) (string, error) {
	b.containers[container] = struct{}{}
	return container, nil
}

func (b *postManifestBuildah) Config(context.Context, string, buildah.ConfigOpts) error {
	return b.configErr
}

func (b *postManifestBuildah) Commit(_ context.Context, container string, opts buildah.CommitOpts) (string, error) {
	gomega.Expect(b.containers).To(gomega.HaveKey(container))
	b.committed = append(b.committed, opts.Image)
	return "image-id", b.commitErr
}

func (b *postManifestBuildah) Rm(_ context.Context, container string, _ buildah.RmOpts) error {
	delete(b.containers, container)
	return nil
}

var _ = ginkgo.DescribeTable("BuildahBackend.PostManifest leaves no container behind",
	func(ctx ginkgo.SpecContext, configErr, commitErr error, expectedCommitted []string) {
		stub := &postManifestBuildah{configErr: configErr, commitErr: commitErr, containers: map[string]struct{}{}}

		err := NewBuildahBackend(stub, BuildahBackendOptions{}).PostManifest(ctx, "project:stage", PostManifestOpts{})
		if expectedErr := errors.Join(configErr, commitErr); expectedErr != nil {
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(expectedErr.Error())))
		} else {
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		}

		gomega.Expect(stub.committed).To(gomega.Equal(expectedCommitted))
		gomega.Expect(stub.containers).To(gomega.BeEmpty())
	},
	ginkgo.Entry("after a successful commit", nil, nil, []string{"project:stage"}),
	ginkgo.Entry("after a failed config", errors.New("config failed"), nil, nil),
	ginkgo.Entry("after a failed commit", nil, errors.New("commit failed"), []string{"project:stage"}),
)

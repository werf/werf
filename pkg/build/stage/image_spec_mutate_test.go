package stage

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/storage"
)

type recordingMutatorPusher struct {
	src, dest string
	opts      storage.MutateAndPushImageOptions
}

func (m *recordingMutatorPusher) MutateAndPushImage(_ context.Context, src, dest string, _ image.SpecConfig, _ container_backend.LegacyImageInterface, opts storage.MutateAndPushImageOptions) error {
	m.src = src
	m.dest = dest
	m.opts = opts
	return nil
}

var _ = Describe("ImageSpecStage.MutateImage manifest annotations", func() {
	It("passes the manifest annotations of the imageSpec to the mutator", func() {
		stage := &ImageSpecStage{imageSpec: &config.ImageSpec{ManifestAnnotations: map[string]string{"com.example.channel": "pilot"}}}
		mutator := &recordingMutatorPusher{}
		prev := &StageImage{Image: container_backend.NewLegacyStageImage(nil, "prev:tag", nil, "")}
		next := &StageImage{Image: container_backend.NewLegacyStageImage(nil, "next:tag", nil, "")}

		Expect(stage.MutateImage(context.Background(), mutator, prev, next)).To(Succeed())
		Expect(mutator.src).To(Equal("prev:tag"))
		Expect(mutator.dest).To(Equal("next:tag"))
		Expect(mutator.opts.ManifestAnnotations).To(Equal(map[string]string{"com.example.channel": "pilot"}))
	})
})

package build

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/build/stage"
	imagePkg "github.com/werf/werf/v3/pkg/image"
)

// anchorDigest is a thin wrapper that exercises the anchor branch of
// calculateDigest: pass HolisticInputs, get the platform-scoped hash.
func anchorDigest(targetPlatform string, deps []string) string {
	return anchorDigestWithOptions(calculateDigestOptions{
		BuildCacheVersion: imagePkg.BuildCacheVersion,
		TargetPlatform:    targetPlatform,
		Anchor:            true,
		HolisticInputs:    deps,
	})
}

func anchorDigestWithOptions(opts calculateDigestOptions) string {
	d, err := calculateDigest(context.Background(), "anchor", "", nil, nil, opts)
	if err != nil {
		panic(err)
	}
	return d
}

var _ = Describe("anchor holistic digest", func() {
	const targetPlatform = "linux/amd64"

	DescribeTable("includes the image compression in stage and anchor digests", func(ctx SpecContext, format string) {
		phase := newTestBuildPhase(&publicationStorageManager{primary: &publicationStorage{}}, nil)
		phase.StagesIterator = NewStagesIterator(phase.Conveyor)
		img := newTestImage("app", true)
		img.DefaultLayerCompression = imagePkg.LayerCompression{Format: format}
		stg := newIntrospectStageStub(stage.Install, "app", false, nil)
		_, unlock, err := phase.calculateStage(ctx, img, stg)
		Expect(err).NotTo(HaveOccurred())
		unlock()

		stageInputs := []string{targetPlatform}
		anchorInputs := []string{imagePkg.BuildCacheVersion, targetPlatform}
		if format != "" {
			stageInputs = append(stageInputs, "layer-compression:v1="+format)
			anchorInputs = append(anchorInputs, "layer-compression:v1="+format)
		}
		Expect(stg.GetDigest()).To(Equal(util.Sha3_224Hash(append(stageInputs, imagePkg.BuildCacheVersion, "install", "")...)))
		Expect(stg.GetContentDigest()).To(Equal(util.Sha3_224Hash(append(stageInputs, imagePkg.BuildCacheVersion, "install-content", "", stg.GetDigest(), "")...)))

		anchor := newContentDependenciesStub(stage.ImageSpec, "deps")
		anchor.SetContentAnchor(true)
		img.SetStages([]stage.Interface{anchor})
		Expect(phase.calculateAnchorDigest(ctx, img, nil, false)).To(Succeed())
		Expect(img.GetAnchorDigest()).To(Equal(util.Sha3_224Hash(append(anchorInputs, string(anchor.Name())+":deps")...)))
	},
		Entry("unset", ""),
		Entry("explicit gzip", "gzip"),
		Entry("zstd", "zstd"),
		Entry("none", "none"),
	)

	It("is deterministic for the same contributing stages", func() {
		deps := []string{"from-digest", "git-archive-digest", "run-digest"}
		Expect(anchorDigest(targetPlatform, deps)).
			To(Equal(anchorDigest(targetPlatform, deps)))
	})

	It("ignores empty stage contributions (gitCache/gitLatestPatch)", func() {
		withGitArchiveOnly := []string{"from-digest", "git-archive-digest"}
		withEmptyGitStages := []string{"from-digest", "git-archive-digest", "", ""}

		Expect(anchorDigest(targetPlatform, withGitArchiveOnly)).
			To(Equal(anchorDigest(targetPlatform, withEmptyGitStages)))
	})

	It("is unaffected by the position of empty contributions", func() {
		base := []string{"from-digest", "git-archive-digest", "run-digest"}
		withEmptyInterleaved := []string{"from-digest", "", "git-archive-digest", "", "run-digest", ""}

		Expect(anchorDigest(targetPlatform, base)).
			To(Equal(anchorDigest(targetPlatform, withEmptyInterleaved)))
	})

	It("is unaffected by absent optional empty stages (install/setup/dependencies)", func() {
		withoutOptional := []string{"from-digest", "git-archive-digest"}
		withOptionalEmpty := []string{"", "from-digest", "", "git-archive-digest", ""}

		Expect(anchorDigest(targetPlatform, withoutOptional)).
			To(Equal(anchorDigest(targetPlatform, withOptionalEmpty)))
	})

	It("changes when a contributing stage changes", func() {
		Expect(anchorDigest(targetPlatform, []string{"from-digest", "git-archive-v1"})).
			NotTo(Equal(anchorDigest(targetPlatform, []string{"from-digest", "git-archive-v2"})))
	})

	It("changes when the explicitly supplied build cache version changes", func() {
		base := calculateDigestOptions{
			TargetPlatform:    targetPlatform,
			BuildCacheVersion: "cache-v1",
			Anchor:            true,
			HolisticInputs:    []string{"from-digest"},
		}

		Expect(anchorDigestWithOptions(base)).To(Equal(anchorDigestWithOptions(base)))

		changed := base
		changed.BuildCacheVersion = "cache-v2"
		Expect(anchorDigestWithOptions(changed)).NotTo(Equal(anchorDigestWithOptions(base)))
	})

	It("keeps the digest for the default layer compression and changes it otherwise", func() {
		deps := []string{"from-digest"}
		base := calculateDigestOptions{BuildCacheVersion: imagePkg.BuildCacheVersion, TargetPlatform: targetPlatform, Anchor: true, HolisticInputs: deps}
		Expect(anchorDigestWithOptions(base)).To(Equal(util.Sha3_224Hash(imagePkg.BuildCacheVersion, targetPlatform, "from-digest")),
			"the default compression must not change existing digests")

		zstd := base
		zstd.LayerCompression = "zstd"
		Expect(anchorDigestWithOptions(zstd)).NotTo(Equal(anchorDigestWithOptions(base)))

		none := base
		none.LayerCompression = "none"
		Expect(anchorDigestWithOptions(none)).NotTo(Equal(anchorDigestWithOptions(zstd)))

		chainBase := calculateDigestOptions{BuildCacheVersion: imagePkg.BuildCacheVersion, TargetPlatform: targetPlatform}
		chainZstd := chainBase
		chainZstd.LayerCompression = "zstd"
		baseDigest, err := calculateDigest(context.Background(), "install", "deps", nil, nil, chainBase)
		Expect(err).NotTo(HaveOccurred())
		zstdDigest, err := calculateDigest(context.Background(), "install", "deps", nil, nil, chainZstd)
		Expect(err).NotTo(HaveOccurred())
		Expect(zstdDigest).NotTo(Equal(baseDigest))
	})

	It("changes when the target platform changes", func() {
		deps := []string{"from-digest", "git-archive-digest"}
		Expect(anchorDigest("linux/amd64", deps)).
			NotTo(Equal(anchorDigest("linux/arm64", deps)))
	})

	It("anchor path is engaged even when every input is empty", func() {
		nonAnchor, err := calculateDigest(context.Background(), "anchor", "", nil, nil, calculateDigestOptions{TargetPlatform: targetPlatform})
		Expect(err).NotTo(HaveOccurred())

		Expect(anchorDigest(targetPlatform, nil)).NotTo(Equal(nonAnchor),
			"anchor digest with no inputs must not silently fall back to the chain-based digest formula")
		Expect(anchorDigest(targetPlatform, nil)).
			To(Equal(anchorDigest(targetPlatform, []string{"", ""})),
				"anchor digest ignores empty inputs regardless of count")
	})
})

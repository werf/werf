package image

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werf/common-go/pkg/util"
	common_image "github.com/werf/werf/v3/pkg/image"
)

func newTestImage(t *testing.T, targetPlatform, name string) *Image {
	t.Helper()

	img, err := NewImage(context.Background(), targetPlatform, name, NoBaseImage, ImageOptions{})
	require.NoError(t, err)
	return img
}

func TestNewMultiplatformImage_PanicsWhenContentTagDescMissing(t *testing.T) {
	img := newTestImage(t, "linux/amd64", "app")

	require.PanicsWithValue(
		t,
		`content tag descriptor is not set for image "app" platform "linux/amd64"`,
		func() { NewMultiplatformImage("app", []*Image{img}, 0, 1) },
	)
}

func TestNewMultiplatformImage_TakesManifestAnnotationsFromImages(t *testing.T) {
	amd := newTestImage(t, "linux/amd64", "app")
	amd.SetContentTagDesc(&common_image.StageDesc{
		StageID: common_image.NewStageID("digest-amd", 1),
		Info:    &common_image.Info{},
	})
	amd.SetManifestAnnotationsForTests(map[string]string{"com.example.channel": "pilot"})

	arm := newTestImage(t, "linux/arm64", "app")
	arm.SetContentTagDesc(&common_image.StageDesc{
		StageID: common_image.NewStageID("digest-arm", 1),
		Info:    &common_image.Info{},
	})
	arm.SetManifestAnnotationsForTests(map[string]string{"com.example.channel": "pilot"})

	img := NewMultiplatformImage("app", []*Image{amd, arm}, 0, 1)
	require.Equal(t, map[string]string{"com.example.channel": "pilot"}, img.GetManifestAnnotations())
}

func TestNewMultiplatformImage_DeterministicDigestRegardlessOfPlatformOrder(t *testing.T) {
	amd := newTestImage(t, "linux/amd64", "app")
	amd.SetContentTagDesc(&common_image.StageDesc{
		StageID: common_image.NewStageID("digest-amd", 1),
		Info:    &common_image.Info{},
	})

	arm := newTestImage(t, "linux/arm64", "app")
	arm.SetContentTagDesc(&common_image.StageDesc{
		StageID: common_image.NewStageID("digest-arm", 1),
		Info:    &common_image.Info{},
	})

	first := NewMultiplatformImage("app", []*Image{amd, arm}, 0, 1)
	second := NewMultiplatformImage("app", []*Image{arm, amd}, 0, 1)

	require.Equal(t, first.GetDigest(), second.GetDigest())
}

func TestNewMultiplatformImage_DigestOrdersByPlatformName(t *testing.T) {
	amd := newTestImage(t, "linux/amd64", "app")
	amd.SetContentTagDesc(&common_image.StageDesc{
		StageID: common_image.NewStageID("615fdigest", 1),
		Info:    &common_image.Info{},
	})

	arm := newTestImage(t, "linux/arm64", "app")
	arm.SetContentTagDesc(&common_image.StageDesc{
		StageID: common_image.NewStageID("abcbdigest", 1),
		Info:    &common_image.Info{},
	})

	img := NewMultiplatformImage("app", []*Image{amd, arm}, 0, 1)

	platformTags := map[string]string{
		amd.TargetPlatform: amd.GetContentTagDesc().StageID.String(),
		arm.TargetPlatform: arm.GetContentTagDesc().StageID.String(),
	}
	platforms := util.MapKeys(platformTags)
	sort.Strings(platforms)
	ordered := util.MapFuncToSlice(platforms, func(p string) string { return platformTags[p] })

	require.Equal(t, util.Sha3_224Hash(ordered...), img.GetDigest())
}

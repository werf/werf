package image

import (
	"fmt"
	"sort"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/image"
	common_image "github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/logging"
)

type MultiplatformImage struct {
	Name    string
	IsFinal bool
	Images  []*Image

	calculatedDigest    string
	stageID             common_image.StageID
	stageDesc           *common_image.StageDesc
	finalStageDesc      *common_image.StageDesc
	manifestAnnotations map[string]string

	logImageIndex int
	logImageTotal int

	useCustomTag bool
}

func NewMultiplatformImage(name string, images []*Image, logImageIndex, logImageTotal int) *MultiplatformImage {
	if len(images) == 0 {
		panic("expected at least one image")
	}

	img := &MultiplatformImage{
		Name:                name,
		IsFinal:             images[0].IsFinal,
		useCustomTag:        images[0].useCustomTag,
		Images:              images,
		logImageIndex:       logImageIndex,
		logImageTotal:       logImageTotal,
		manifestAnnotations: images[0].GetManifestAnnotations(),
	}

	sortedImages := make([]*Image, len(images))
	copy(sortedImages, images)
	sort.Slice(sortedImages, func(i, j int) bool {
		return sortedImages[i].TargetPlatform < sortedImages[j].TargetPlatform
	})

	contentDeps := util.MapFuncToSlice(sortedImages, func(img *Image) string {
		desc := img.GetContentTagDesc()
		if desc == nil {
			panic(fmt.Sprintf("content tag descriptor is not set for image %q platform %q", img.Name, img.TargetPlatform))
		}
		return desc.StageID.String()
	})
	img.calculatedDigest = util.Sha3_224Hash(contentDeps...)
	img.stageID = *common_image.NewStageID(img.GetDigest(), 0)

	return img
}

func (img *MultiplatformImage) GetPlatforms() []string {
	return util.MapFuncToSlice(img.Images, func(img *Image) string { return img.TargetPlatform })
}

func (img *MultiplatformImage) GetDigest() string {
	return img.calculatedDigest
}

func (img *MultiplatformImage) GetManifestAnnotations() map[string]string {
	return img.manifestAnnotations
}

func (img *MultiplatformImage) GetStageID() common_image.StageID {
	return img.stageID
}

func (img *MultiplatformImage) GetImagesInfoList() []*common_image.Info {
	return util.MapFuncToSlice(img.Images, func(img *Image) *common_image.Info {
		desc := img.GetContentTagDesc()
		if desc == nil {
			panic(fmt.Sprintf("content tag descriptor is not set for image %q platform %q", img.Name, img.TargetPlatform))
		}
		return desc.Info
	})
}

func (img *MultiplatformImage) GetFinalStageDesc() *image.StageDesc {
	return img.finalStageDesc
}

func (img *MultiplatformImage) SetFinalStageDesc(stageDesc *common_image.StageDesc) {
	img.finalStageDesc = stageDesc
}

func (img *MultiplatformImage) GetStageDesc() *image.StageDesc {
	return img.stageDesc
}

func (img *MultiplatformImage) SetStageDesc(stageDesc *common_image.StageDesc) {
	img.stageDesc = stageDesc
}

func (img *MultiplatformImage) LogDetailedName() string {
	return logging.ImageLogProcessName(img.Name, img.IsFinal, "", logging.WithProgress(img.logImageIndex+1, img.logImageTotal))
}

func (img *MultiplatformImage) UseCustomTag() bool {
	return img.useCustomTag
}

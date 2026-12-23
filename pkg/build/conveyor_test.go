package build

import (
	"context"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/build/image"
	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/container_backend"
	imagePkg "github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/storage"
	"github.com/werf/werf/v3/pkg/storage/manager"
)

type manifestAnnotationsStorageManager struct {
	manager.StorageManagerInterface
	stagesStorage storage.PrimaryStagesStorage
}

func (m *manifestAnnotationsStorageManager) GetStagesStorage() storage.PrimaryStagesStorage {
	return m.stagesStorage
}

var _ = Describe("checkStapelCompressionSupported", func() {
	zero, six := 0, 6
	docker := &container_backend.DockerServerBackend{}
	gzip := imagePkg.LayerCompression{Format: imagePkg.LayerCompressionGzip, Level: &zero}
	DescribeTable("checks the effective level before building",
		func(backend container_backend.ContainerBackend, compression imagePkg.LayerCompression, dockerfile, manifestOnly, reject bool) {
			img := &image.Image{Name: "app", IsDockerfileImage: dockerfile}
			img.DefaultLayerCompression = compression
			img.SetStages([]stage.Interface{&stage.ImageSpecStage{}})
			if !manifestOnly {
				img.SetStages([]stage.Interface{&stage.FromStage{BaseStage: &stage.BaseStage{}}})
			}
			tree := &image.ImagesTree{}
			tree.AppendImageForTests(img)
			c := &Conveyor{ContainerBackend: backend, imagesTree: tree}
			err := c.checkStapelCompressionSupported()
			if reject {
				Expect(err).To(MatchError(And(ContainSubstring(`"app"`), ContainSubstring("gzip compression level"), ContainSubstring("Buildah"))))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
		},
		Entry("rejects explicit gzip level zero", docker, gzip, false, false, true),
		Entry("rejects a level without a format", docker, imagePkg.LayerCompression{Level: &six}, false, false, true),
		Entry("allows gzip without a level", docker, imagePkg.LayerCompression{Format: imagePkg.LayerCompressionGzip}, false, false, false),
		Entry("allows zstd levels", docker, imagePkg.LayerCompression{Format: imagePkg.LayerCompressionZstd, Level: &six}, false, false, false),
		Entry("allows Dockerfile builds", docker, gzip, true, false, false),
		Entry("allows manifest-only stages", docker, gzip, false, true, false),
		Entry("allows Buildah", &container_backend.BuildahBackend{}, gzip, false, false, false),
	)
})

var _ = Describe("checkManifestAnnotationsSupported", func() {
	newConveyor := func(stagesStorage storage.PrimaryStagesStorage, images ...*image.Image) *Conveyor {
		tree := &image.ImagesTree{}
		for _, img := range images {
			tree.AppendImageForTests(img)
		}
		return &Conveyor{
			StorageManager: &manifestAnnotationsStorageManager{stagesStorage: stagesStorage},
			imagesTree:     tree,
		}
	}

	newImage := func(annotations map[string]string) *image.Image {
		img, err := image.NewImage(context.Background(), "linux/amd64", "app", image.NoBaseImage, image.ImageOptions{})
		Expect(err).NotTo(HaveOccurred())
		img.SetManifestAnnotationsForTests(annotations)
		return img
	}

	It("rejects an annotated image on the local stages storage, naming the image and --repo", func() {
		conveyor := newConveyor(storage.NewLocalStagesStorage(nil), newImage(map[string]string{"com.example.channel": "pilot"}))
		Expect(conveyor.checkManifestAnnotationsSupported()).To(MatchError(And(ContainSubstring(`"app"`), ContainSubstring("--repo"))))
	})

	It("accepts images without annotations on the local stages storage", func() {
		conveyor := newConveyor(storage.NewLocalStagesStorage(nil), newImage(nil))
		Expect(conveyor.checkManifestAnnotationsSupported()).To(Succeed())
	})

	It("accepts annotated images on a repo stages storage", func() {
		conveyor := newConveyor(&checkModeStorage{}, newImage(map[string]string{"com.example.channel": "pilot"}))
		Expect(conveyor.checkManifestAnnotationsSupported()).To(Succeed())
	})
})

var _ = Describe("FindImage", func() {
	var conveyor *Conveyor

	BeforeEach(func() {
		conveyor = &Conveyor{
			imagesTree:       &image.ImagesTree{},
			stageImages:      make(map[string]*stage.StageImage),
			serviceRWMutex:   map[string]*sync.RWMutex{},
			stageDigestMutex: map[string]*sync.Mutex{},
		}
	})

	It("returns error when targetPlatform is empty", func() {
		img, err := conveyor.FindImage("", "myimage")
		Expect(err).To(MatchError(ContainSubstring("targetPlatform must not be empty")))
		Expect(img).To(BeNil())
	})

	It("returns error when image is not found", func() {
		img, err := conveyor.FindImage("linux/amd64", "nonexistent")
		Expect(err).To(MatchError(ContainSubstring(`image "nonexistent" not found`)))
		Expect(img).To(BeNil())
	})

	It("returns error with available platforms when platform is not supported", func() {
		conveyor.imagesTree.AppendImageForTests(&image.Image{Name: "myimage", TargetPlatform: "linux/amd64"})

		img, err := conveyor.FindImage("linux/arm64", "myimage")
		Expect(err).To(MatchError(And(
			ContainSubstring(`image "myimage" does not support platform "linux/arm64"`),
			ContainSubstring("linux/amd64"),
		)))
		Expect(img).To(BeNil())
	})

	It("returns the image when platform matches", func() {
		expected := &image.Image{Name: "myimage", TargetPlatform: "linux/amd64"}
		conveyor.imagesTree.AppendImageForTests(expected)

		got, err := conveyor.FindImage("linux/amd64", "myimage")
		Expect(err).To(Succeed())
		Expect(got).To(BeIdenticalTo(expected))
	})

	It("returns the correct image when multiple platforms are registered", func() {
		amd64 := &image.Image{Name: "myimage", TargetPlatform: "linux/amd64"}
		arm64 := &image.Image{Name: "myimage", TargetPlatform: "linux/arm64"}
		conveyor.imagesTree.AppendImageForTests(amd64)
		conveyor.imagesTree.AppendImageForTests(arm64)

		got, err := conveyor.FindImage("linux/arm64", "myimage")
		Expect(err).To(Succeed())
		Expect(got).To(BeIdenticalTo(arm64))

		got, err = conveyor.FindImage("linux/amd64", "myimage")
		Expect(err).To(Succeed())
		Expect(got).To(BeIdenticalTo(amd64))
	})
})

var _ = Describe("Conveyor stage image cache", func() {
	var conveyor *Conveyor

	BeforeEach(func() {
		conveyor = &Conveyor{
			stageImages:      make(map[string]*stage.StageImage),
			serviceRWMutex:   map[string]*sync.RWMutex{},
			stageDigestMutex: map[string]*sync.Mutex{},
		}
	})

	Describe("GetStageImageByPlatform", func() {
		It("returns the correct image per platform", func() {
			amd64Image := stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/amd64"))
			arm64Image := stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/arm64"))

			conveyor.SetStageImage(amd64Image)
			conveyor.SetStageImage(arm64Image)

			Expect(conveyor.GetStageImageByPlatform("alpine:3.22.3", "linux/amd64")).To(BeIdenticalTo(amd64Image))
			Expect(conveyor.GetStageImageByPlatform("alpine:3.22.3", "linux/arm64")).To(BeIdenticalTo(arm64Image))
			Expect(conveyor.GetStageImageByPlatform("alpine:3.22.3", "linux/amd64")).NotTo(BeIdenticalTo(arm64Image))
		})
	})

	Describe("getStageImage", func() {
		It("returns nil when multiple platforms are cached", func() {
			conveyor.SetStageImage(stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/amd64")))
			conveyor.SetStageImage(stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/arm64")))

			Expect(conveyor.getStageImage("alpine:3.22.3")).To(BeNil())
		})

		It("returns the image when only one platform is cached", func() {
			arm64Image := stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/arm64"))
			conveyor.SetStageImage(arm64Image)

			Expect(conveyor.getStageImage("alpine:3.22.3")).To(BeIdenticalTo(arm64Image))
		})
	})

	Describe("UnsetStageImageByPlatform", func() {
		It("removes only the specified platform, leaving others intact", func() {
			amd64Image := stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/amd64"))
			arm64Image := stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/arm64"))

			conveyor.SetStageImage(amd64Image)
			conveyor.SetStageImage(arm64Image)

			conveyor.UnsetStageImageByPlatform("alpine:3.22.3", "linux/amd64")

			Expect(conveyor.GetStageImageByPlatform("alpine:3.22.3", "linux/amd64")).To(BeNil())
			Expect(conveyor.GetStageImageByPlatform("alpine:3.22.3", "linux/arm64")).To(BeIdenticalTo(arm64Image))
		})
	})

	Describe("UnsetStageImage", func() {
		It("removes all platform variants", func() {
			conveyor.SetStageImage(stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/amd64")))
			conveyor.SetStageImage(stage.NewStageImage(nil, "", container_backend.NewLegacyStageImage(nil, "alpine:3.22.3", nil, "linux/arm64")))

			conveyor.UnsetStageImage("alpine:3.22.3")

			Expect(conveyor.GetStageImageByPlatform("alpine:3.22.3", "linux/amd64")).To(BeNil())
			Expect(conveyor.GetStageImageByPlatform("alpine:3.22.3", "linux/arm64")).To(BeNil())
		})
	})

	Describe("GetOrCreateStageImage", func() {
		It("creates separate stage image objects for each platform", func() {
			amd64Img := &image.Image{TargetPlatform: "linux/amd64"}
			arm64Img := &image.Image{TargetPlatform: "linux/arm64"}

			amd64StageImage := conveyor.GetOrCreateStageImage("alpine:3.22.3", nil, nil, amd64Img)
			arm64StageImage := conveyor.GetOrCreateStageImage("alpine:3.22.3", nil, nil, arm64Img)

			Expect(amd64StageImage).NotTo(BeIdenticalTo(arm64StageImage))
			Expect(amd64StageImage.Image.GetTargetPlatform()).To(Equal("linux/amd64"))
			Expect(arm64StageImage.Image.GetTargetPlatform()).To(Equal("linux/arm64"))
		})

		It("returns the cached image on repeated calls for the same platform", func() {
			img := &image.Image{TargetPlatform: "linux/amd64"}

			first := conveyor.GetOrCreateStageImage("alpine:3.22.3", nil, nil, img)
			second := conveyor.GetOrCreateStageImage("alpine:3.22.3", nil, nil, img)

			Expect(first).To(BeIdenticalTo(second))
		})

		// Regression test for the original bug: in a multiplatform build both platforms
		// share the same base image name. After the amd64 stage is built, build_phase.go
		// renames it via UnsetStageImageByPlatform(oldName, platform) + SetStageImage(newName).
		// The old, broken code used UnsetStageImage(oldName) which evicted ALL platforms,
		// so the arm64 stage image was silently lost and the next GetOrCreateStageImage call
		// for arm64 created a brand-new object — breaking the arm64 build pipeline.
		It("arm64 stage survives the amd64 stage rename that happens in build_phase", func() {
			amd64Img := &image.Image{TargetPlatform: "linux/amd64"}
			arm64Img := &image.Image{TargetPlatform: "linux/arm64"}

			amd64StageImage := conveyor.GetOrCreateStageImage("alpine:3.22.3", nil, nil, amd64Img)
			arm64StageImage := conveyor.GetOrCreateStageImage("alpine:3.22.3", nil, nil, arm64Img)

			// Simulate build_phase.go: amd64 stage built, rename to final digest name.
			conveyor.UnsetStageImageByPlatform(amd64StageImage.Image.Name(), "linux/amd64")
			amd64StageImage.Image.SetName("werf-stages-storage/abc123:linux-amd64")
			conveyor.SetStageImage(amd64StageImage)

			// arm64 stage must still be retrievable under the original name.
			Expect(conveyor.GetStageImageByPlatform("alpine:3.22.3", "linux/arm64")).To(BeIdenticalTo(arm64StageImage))
		})
	})
})

var _ = Describe("Image info getters of the current build", func() {
	stageDesc := func(tag string) *imagePkg.StageDesc {
		return &imagePkg.StageDesc{StageID: imagePkg.NewStageID(tag, 0), Info: &imagePkg.Info{Name: "repo:" + tag}}
	}

	newPlatformImage := func(platform string, tags ...string) *image.Image {
		img, err := image.NewImage(context.Background(), platform, "app", image.NoBaseImage, image.ImageOptions{})
		Expect(err).NotTo(HaveOccurred())
		var stages []stage.Interface
		for _, tag := range tags {
			stg := stage.NewBaseStage(stage.Install, &stage.BaseStageOptions{ImageName: "app"})
			stg.SetStageImage(&stage.StageImage{Image: &introspectImageStub{name: "repo:" + tag, stageDesc: stageDesc(tag)}})
			stages = append(stages, stg)
		}
		img.SetStages(stages)
		img.SetContentTagDesc(stageDesc(tags[len(tags)-1]))
		return img
	}

	DescribeTable("lists every tag once",
		func(images []*image.Image, commonTag string, expectedTags ...string) {
			tree := &image.ImagesTree{}
			for _, img := range images {
				tree.AppendImageForTests(img)
			}
			if commonTag != "" {
				multiplatformImage := image.NewMultiplatformImage("app", images, 0, 1)
				multiplatformImage.SetStageDesc(stageDesc(commonTag))
				tree.SetMultiplatformImage(multiplatformImage)
			}
			c := &Conveyor{
				StorageManager: &manager.StorageManager{StagesStorage: newExportStagesStorageStub("repo")},
				imagesTree:     tree,
			}

			getters, err := c.GetImageInfoGettersWithOpts(imagePkg.InfoGetterOptions{})
			Expect(err).NotTo(HaveOccurred())

			var tags []string
			for _, getter := range getters {
				tags = append(tags, getter.Tag)
			}
			Expect(tags).To(ConsistOf(expectedTags))
		},
		Entry("for one platform", []*image.Image{newPlatformImage("linux/amd64", "from", "install")}, "", "from", "install"),
		Entry("for several platforms, with the common tag",
			[]*image.Image{newPlatformImage("linux/amd64", "amd64-from", "amd64-install"), newPlatformImage("linux/arm64", "arm64-from", "arm64-install")},
			"common", "amd64-from", "amd64-install", "arm64-from", "arm64-install", "common"),
	)
})

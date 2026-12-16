package stage

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/container_backend/stage_builder"
	"github.com/werf/werf/v3/pkg/image"
)

var _ = Describe("DependenciesStage", func() {
	DescribeTable("configuring images dependencies for dependencies stage",
		func(ctx SpecContext, data TestDependencies) {
			conveyor := NewConveyorStubForDependencies(NewGiterminismManagerStub(NewLocalGitRepoStub("9d8059842b6fde712c58315ca0ab4713d90761c0"), NewGiterminismInspectorStub()), data.Dependencies)
			containerBackend := NewContainerBackendStub()

			stage := newDependenciesStage(nil, GetConfigDependencies(data.Dependencies), "example-stage", &BaseStageOptions{
				ImageName:   "example-image",
				ProjectName: "example-project",
			})

			img := NewLegacyImageStub()
			stageBuilder := stage_builder.NewStageBuilder(containerBackend, "", img)
			stageImage := &StageImage{
				Image:   img,
				Builder: stageBuilder,
			}

			digest, err := stage.GetDependencies(ctx, conveyor, containerBackend, nil, stageImage, nil)
			Expect(err).To(Succeed())

			fmt.Printf("Calculated digest: %q\n", digest)
			fmt.Printf("Expected digest: %q\n", data.ExpectedDigest)
			Expect(digest).To(Equal(data.ExpectedDigest))

			err = stage.PrepareImage(ctx, conveyor, containerBackend, nil, stageImage, nil)
			Expect(err).To(Succeed())
			CheckImageDependenciesAfterPrepare(img, stageBuilder, data.Dependencies)
		},

		Entry("should calculate basic stage digest when no dependencies are set",
			TestDependencies{
				ExpectedDigest: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			}),

		Entry("should change stage digest and set configured environment variables when dependencies are set",
			TestDependencies{
				ExpectedDigest: "04995678dbe5a2b4daf0d78717748bb2c58bb1659b731b957cf5cdecd25660e0",
				Dependencies: []*TestDependency{
					{
						ImageName:          "one",
						TargetEnvImageName: "IMAGE_ONE_NAME",
						TargetEnvImageRepo: "IMAGE_ONE_REPO",
						TargetEnvImageTag:  "IMAGE_ONE_TAG",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513",
						DockerImageDigest: "sha256:6a86a39f70f4dac3df671119ffe66a1d76958e7504e72b1ee9f893a152ef772b",
					},
					{
						ImageName:            "two",
						TargetEnvImageName:   "TWO_NAME",
						TargetEnvImageRepo:   "TWO_REPO",
						TargetEnvImageTag:    "TWO_TAG",
						TargetEnvImageDigest: "TWO_DIGEST",

						DockerImageRepo:   "TWO_REPO",
						DockerImageTag:    "bc6db8dde5c051349b85dbb8f858f4c80a519a17723d2c67dc9f890c-1643039584147",
						DockerImageDigest: "sha256:0476c17a17b746284ea1622b4c97f8a9c986a1f1919ea3a9763cf06d8609b425",
					},
					{
						ImageName:            "one",
						TargetEnvImageName:   "ONE_NAME",
						TargetEnvImageRepo:   "ONE_REPO",
						TargetEnvImageTag:    "ONE_TAG",
						TargetEnvImageDigest: "ONE_DIGEST",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513",
						DockerImageDigest: "sha256:87f5ff85f0ff92c6185e6267a2039eff406337a5726c6b668831cdf1262b76e8",
					},
					{
						ImageName:            "two",
						TargetEnvImageName:   "TWO_NAME",
						TargetEnvImageRepo:   "TWO_REPO",
						TargetEnvImageTag:    "TWO_TAG",
						TargetEnvImageDigest: "TWO_DIGEST",

						DockerImageRepo:   "TWO_REPO",
						DockerImageTag:    "bc6db8dde5c051349b85dbb8f858f4c80a519a17723d2c67dc9f890c-1643039584147",
						DockerImageDigest: "sha256:0476c17a17b746284ea1622b4c97f8a9c986a1f1919ea3a9763cf06d8609b425",
					},
					{
						ImageName:            "one",
						TargetEnvImageName:   "ONE_NAME",
						TargetEnvImageRepo:   "ONE_REPO",
						TargetEnvImageTag:    "ONE_TAG",
						TargetEnvImageDigest: "ONE_DIGEST",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513",
						DockerImageDigest: "sha256:87f5ff85f0ff92c6185e6267a2039eff406337a5726c6b668831cdf1262b76e8",
					},
				},
			}),

		Entry("new image added into dependencies should change stage digest and environment variables",
			TestDependencies{
				ExpectedDigest: "2288363bdc19cd92d626e9e164407b504123adfa4fd3eba0cc5b1d75d4759fc6",
				Dependencies: []*TestDependency{
					{
						ImageName:          "one",
						TargetEnvImageName: "IMAGE_ONE_NAME",
						TargetEnvImageRepo: "IMAGE_ONE_REPO",
						TargetEnvImageTag:  "IMAGE_ONE_TAG",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513",
						DockerImageDigest: "sha256:6a86a39f70f4dac3df671119ffe66a1d76958e7504e72b1ee9f893a152ef772b",
					},
					{
						ImageName:            "two",
						TargetEnvImageName:   "TWO_NAME",
						TargetEnvImageRepo:   "TWO_REPO",
						TargetEnvImageTag:    "TWO_TAG",
						TargetEnvImageDigest: "TWO_DIGEST",

						DockerImageRepo:   "TWO_REPO",
						DockerImageTag:    "bc6db8dde5c051349b85dbb8f858f4c80a519a17723d2c67dc9f890c-1643039584147",
						DockerImageDigest: "sha256:0476c17a17b746284ea1622b4c97f8a9c986a1f1919ea3a9763cf06d8609b425",
					},
					{
						ImageName:            "one",
						TargetEnvImageName:   "ONE_NAME",
						TargetEnvImageRepo:   "ONE_REPO",
						TargetEnvImageTag:    "ONE_TAG",
						TargetEnvImageDigest: "ONE_DIGEST",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513",
						DockerImageDigest: "sha256:6a86a39f70f4dac3df671119ffe66a1d76958e7504e72b1ee9f893a152ef772b",
					},
					{
						ImageName:          "three",
						TargetEnvImageName: "THREE_IMAGE_NAME",

						DockerImageRepo:   "THREE_REPO",
						DockerImageTag:    "custom-tag",
						DockerImageDigest: "sha256:bc18c2bf466481a9773822f3d29f681d866f7291895552609e75f2e7d76b9bcb",
					},
				},
			}),

		Entry("should change stage digest and environment variables when previously added image dependency params has been changed",
			TestDependencies{
				ExpectedDigest: "e32cc1f02aa6777edce08ee5a45a7f57ba70c629c5607df70e2f2b7d70a862e3",
				Dependencies: []*TestDependency{
					{
						ImageName:          "one",
						TargetEnvImageName: "IMAGE_ONE_NAME",
						TargetEnvImageRepo: "IMAGE_ONE_REPO",
						TargetEnvImageTag:  "IMAGE_ONE_TAG",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "b7aebf280be3fbb7d207d3b659bfc1a49338441ea933c1eac5766a5f-1638863693022",
						DockerImageDigest: "sha256:4d0e8f47643342b529b426aebcaac5c67d4744ee2ba54f967433e6b6fc075312",
					},
					{
						ImageName:            "two",
						TargetEnvImageName:   "TWO_NAME",
						TargetEnvImageRepo:   "TWO_REPO",
						TargetEnvImageTag:    "TWO_TAG",
						TargetEnvImageDigest: "TWO_DIGEST",

						DockerImageRepo:   "TWO_REPO",
						DockerImageTag:    "bc6db8dde5c051349b85dbb8f858f4c80a519a17723d2c67dc9f890c-1643039584147",
						DockerImageDigest: "sha256:0476c17a17b746284ea1622b4c97f8a9c986a1f1919ea3a9763cf06d8609b425",
					},
					{
						ImageName:            "one",
						TargetEnvImageName:   "ONE_NAME",
						TargetEnvImageRepo:   "ONE_REPO",
						TargetEnvImageTag:    "ONE_TAG",
						TargetEnvImageDigest: "ONE_DIGEST",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "b7aebf280be3fbb7d207d3b659bfc1a49338441ea933c1eac5766a5f-1638863693022",
						DockerImageDigest: "sha256:4d0e8f47643342b529b426aebcaac5c67d4744ee2ba54f967433e6b6fc075312",
					},
				},
			}),

		Entry("should change stage digest and set configured environment variables when dependant image environment variable has been changed",
			TestDependencies{
				ExpectedDigest: "c4cdc68750c0d53520f12b473e84f851ea09391d6541c9bc8a905722730297ce",
				Dependencies: []*TestDependency{
					{
						ImageName:          "one",
						TargetEnvImageName: "IMAGE_ONE_NAME",
						TargetEnvImageRepo: "IMAGE_ONE_REPO",
						TargetEnvImageTag:  "IMAGE_ONE_TAG_VARIABLE",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513",
						DockerImageDigest: "sha256:6a86a39f70f4dac3df671119ffe66a1d76958e7504e72b1ee9f893a152ef772b",
					},
					{
						ImageName:            "two",
						TargetEnvImageName:   "TWO_NAME",
						TargetEnvImageRepo:   "TWO_REPO",
						TargetEnvImageTag:    "TWO_TAG",
						TargetEnvImageDigest: "TWO_DIGEST",

						DockerImageRepo:   "TWO_REPO",
						DockerImageTag:    "bc6db8dde5c051349b85dbb8f858f4c80a519a17723d2c67dc9f890c-1643039584147",
						DockerImageDigest: "sha256:0476c17a17b746284ea1622b4c97f8a9c986a1f1919ea3a9763cf06d8609b425",
					},
					{
						ImageName:            "one",
						TargetEnvImageName:   "ONE_NAME",
						TargetEnvImageRepo:   "ONE_REPO",
						TargetEnvImageTag:    "ONE_TAG",
						TargetEnvImageDigest: "ONE_DIGEST",

						DockerImageRepo:   "ONE_REPO",
						DockerImageTag:    "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513",
						DockerImageDigest: "sha256:6a86a39f70f4dac3df671119ffe66a1d76958e7504e72b1ee9f893a152ef772b",
					},
				},
			}),
	)

	DescribeTable("setting dependency stage ID label",
		func(ctx SpecContext, legacy bool) {
			const depStageID = "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513"
			dep := &TestDependency{
				ImageName:       "one",
				DockerImageRepo: "registry.example.com/project",
				DockerImageTag:  depStageID,
			}
			conveyor := &dependencyStageIDConveyorStub{
				ConveyorStub:       NewConveyorStubForDependencies(NewGiterminismManagerStub(NewLocalGitRepoStub(""), NewGiterminismInspectorStub()), []*TestDependency{dep}),
				legacy:             legacy,
				stageIDByImageName: map[string]string{dep.ImageName: depStageID},
			}
			containerBackend := NewContainerBackendStub()
			stage := newDependenciesStage(nil, GetConfigDependencies([]*TestDependency{dep}), DependenciesAfterSetup, &BaseStageOptions{
				ImageName:   "example-image",
				ProjectName: "example-project",
			})

			img := NewLegacyImageStub()
			stageBuilder := stage_builder.NewStageBuilder(containerBackend, "", img)
			stageImage := &StageImage{Image: img, Builder: stageBuilder}

			Expect(stage.PrepareImage(ctx, conveyor, containerBackend, nil, stageImage, nil)).To(Succeed())

			if legacy {
				Expect(img._Container._ServiceCommitChangeOptions.Labels).To(HaveKeyWithValue(dependencyLabelKey(depStageID), depStageID))
			} else {
				Expect(stageBuilder.GetStapelStageBuilderImplementation().Labels).To(ContainElement(fmt.Sprintf("%s=%s", dependencyLabelKey(depStageID), depStageID)))
			}
		},
		Entry("legacy stapel builder", true),
		Entry("stapel builder", false),
	)

	Describe("setting project repo commit label", func() {
		const commit = "9d8059842b6fde712c58315ca0ab4713d90761c0"

		newStageImage := func(containerBackend *ContainerBackendStub) (*LegacyImageStub, *stage_builder.StageBuilder, *StageImage) {
			img := NewLegacyImageStub()
			stageBuilder := stage_builder.NewStageBuilder(containerBackend, "", img)

			return img, stageBuilder, &StageImage{
				Image:   img,
				Builder: stageBuilder,
			}
		}

		It("should set current commit label for legacy stapel builder", func(ctx SpecContext) {
			conveyor := NewConveyorStubForDependencies(NewGiterminismManagerStub(NewLocalGitRepoStub(commit), NewGiterminismInspectorStub()), nil)
			containerBackend := NewContainerBackendStub()
			stage := newDependenciesStage(nil, nil, DependenciesAfterSetup, &BaseStageOptions{
				ImageName:   "example-image",
				ProjectName: "example-project",
			})

			img, _, stageImage := newStageImage(containerBackend)

			Expect(stage.PrepareImage(ctx, conveyor, containerBackend, nil, stageImage, nil)).To(Succeed())
			Expect(img._Container._ServiceCommitChangeOptions.Labels[image.WerfProjectRepoCommitLabel]).To(Equal(commit))
		})

		It("should set current commit label for stapel builder", func(ctx SpecContext) {
			conveyor := &nonLegacyDependenciesConveyorStub{ConveyorStub: NewConveyorStubForDependencies(NewGiterminismManagerStub(NewLocalGitRepoStub(commit), NewGiterminismInspectorStub()), nil)}
			containerBackend := NewContainerBackendStub()
			stage := newDependenciesStage(nil, nil, DependenciesAfterSetup, &BaseStageOptions{
				ImageName:   "example-image",
				ProjectName: "example-project",
			})

			_, stageBuilder, stageImage := newStageImage(containerBackend)

			Expect(stage.PrepareImage(ctx, conveyor, containerBackend, nil, stageImage, nil)).To(Succeed())
			Expect(stageBuilder.GetStapelStageBuilderImplementation()).NotTo(BeNil())
			Expect(stageBuilder.GetStapelStageBuilderImplementation().Labels).To(ContainElement(fmt.Sprintf("%s=%s", image.WerfProjectRepoCommitLabel, commit)))
		})

		It("should not set empty commit label for legacy stapel builder", func(ctx SpecContext) {
			conveyor := NewConveyorStubForDependencies(NewGiterminismManagerStub(NewLocalGitRepoStub(""), NewGiterminismInspectorStub()), nil)
			containerBackend := NewContainerBackendStub()
			stage := newDependenciesStage(nil, nil, DependenciesAfterSetup, &BaseStageOptions{
				ImageName:   "example-image",
				ProjectName: "example-project",
			})

			img, _, stageImage := newStageImage(containerBackend)

			Expect(stage.PrepareImage(ctx, conveyor, containerBackend, nil, stageImage, nil)).To(Succeed())
			Expect(img._Container._ServiceCommitChangeOptions.Labels).NotTo(HaveKey(image.WerfProjectRepoCommitLabel))
		})
	})

	Describe("reusing the stage in another repository", func() {
		const (
			devRepo    = "registry.example.com/dev"
			prodRepo   = "registry.example.com/prod"
			stageTag   = "796e905d0cc975e718b3f8b3ea0199ea4d52668ecc12c4dbf85a136d-1638863657513"
			devDigest  = "sha256:6a86a39f70f4dac3df671119ffe66a1d76958e7504e72b1ee9f893a152ef772b"
			prodDigest = "sha256:87f5ff85f0ff92c6185e6267a2039eff406337a5726c6b668831cdf1262b76e8"
		)

		stageDigest := func(ctx context.Context, dependencyImport *config.DependencyImport, repo, manifestDigest string) string {
			conveyor := &stageIDByTagConveyorStub{ConveyorStub: NewConveyorStub(nil, map[string]string{"dep": repo + ":" + stageTag}, map[string]string{"dep": manifestDigest})}
			stg := newDependenciesStage(nil, []*config.Dependency{{From: "dep", Imports: []*config.DependencyImport{dependencyImport}}}, DependenciesBeforeSetup, &BaseStageOptions{
				ImageName:   "app",
				ProjectName: "example-project",
			})

			digest, err := stg.GetDependencies(ctx, conveyor, nil, nil, nil, nil)
			Expect(err).To(Succeed())

			return digest
		}

		DescribeTable("compares the stage digest with the one calculated in the dev repository",
			func(ctx SpecContext, importType config.DependencyImportType, repo, manifestDigest string, expectReuse bool) {
				dependencyImport := &config.DependencyImport{Type: importType, TargetEnv: "DEP_VALUE"}
				devStageDigest := stageDigest(ctx, dependencyImport, devRepo, devDigest)
				otherStageDigest := stageDigest(ctx, dependencyImport, repo, manifestDigest)

				if expectReuse {
					Expect(otherStageDigest).To(Equal(devStageDigest))
				} else {
					Expect(otherStageDigest).NotTo(Equal(devStageDigest))
				}
			},
			Entry("ImageName differs in another repository", config.ImageNameImport, prodRepo, devDigest, false),
			Entry("ImageRepo differs in another repository", config.ImageRepoImport, prodRepo, devDigest, false),
			Entry("ImageDigest differs when copying changed the manifest", config.ImageDigestImport, prodRepo, prodDigest, false),
			Entry("ImageDigest matches when the manifest was copied as is", config.ImageDigestImport, prodRepo, devDigest, true),
			Entry("ImageTag matches in another repository", config.ImageTagImport, prodRepo, prodDigest, true),
		)

		It("keeps the digest of a stage that imports only ImageTag", func(ctx SpecContext) {
			dependencyImport := &config.DependencyImport{Type: config.ImageTagImport, TargetEnv: "DEP_TAG"}

			Expect(stageDigest(ctx, dependencyImport, devRepo, devDigest)).To(Equal(util.Sha256Hash("Dependency", stageTag, "DependencyImport", getDependencyImportID(dependencyImport))))
		})

		It("does not reuse a stage built before the digest was taken into account when the digest is empty", func(ctx SpecContext) {
			dependencyImport := &config.DependencyImport{Type: config.ImageDigestImport, TargetEnv: "DEP_DIGEST"}

			Expect(stageDigest(ctx, dependencyImport, devRepo, "")).NotTo(Equal(util.Sha256Hash("Dependency", stageTag, "DependencyImport", getDependencyImportID(dependencyImport))))
		})

		It("keeps the content digest independent of the imported values", func(ctx SpecContext) {
			dependencyImport := &config.DependencyImport{Type: config.ImageNameImport, TargetEnv: "DEP_NAME"}
			stg := newDependenciesStage(nil, []*config.Dependency{{From: "dep", Imports: []*config.DependencyImport{dependencyImport}}}, DependenciesBeforeSetup, &BaseStageOptions{
				ImageName:   "app",
				ProjectName: "example-project",
			})

			digest, err := stg.GetContentDependencies(ctx, nil, nil)
			Expect(err).To(Succeed())
			Expect(digest).To(Equal(util.Sha256Hash("Dependency", "dep", "DependencyImport", getDependencyImportID(dependencyImport))))
		})
	})
})

var _ = Describe("getDependencies helper", func() {
	When("using stapel image dependencies", func() {
		It("selects dependencies which are suitable for specified stage", func() {
			img := &config.StapelImageBase{
				Dependencies: []*config.Dependency{
					{
						From:   "one",
						Before: "setup",
					},
					{
						From:   "two",
						Before: "setup",
					},
					{
						From:   "three",
						Before: "install",
					},
					{
						From:  "four",
						After: "install",
					},
					{
						From:  "five",
						After: "install",
					},
					{
						From:  "six",
						After: "setup",
					},
				},
			}

			{
				deps := getDependencies(img, &getImportsOptions{Before: "install"})
				Expect(len(deps)).To(Equal(1))
				Expect(deps[0].From).To(Equal("three"))
			}

			{
				deps := getDependencies(img, &getImportsOptions{After: "install"})
				Expect(len(deps)).To(Equal(2))
				Expect(deps[0].From).To(Equal("four"))
				Expect(deps[1].From).To(Equal("five"))
			}

			{
				deps := getDependencies(img, &getImportsOptions{Before: "setup"})
				Expect(len(deps)).To(Equal(2))
				Expect(deps[0].From).To(Equal("one"))
				Expect(deps[1].From).To(Equal("two"))
			}

			{
				deps := getDependencies(img, &getImportsOptions{After: "setup"})
				Expect(len(deps)).To(Equal(1))
				Expect(deps[0].From).To(Equal("six"))
			}
		})
	})
})

func NewConveyorStubForDependencies(giterminismManager *GiterminismManagerStub, dependencies []*TestDependency) *ConveyorStub {
	lastStageImageNameByImageName := make(map[string]string)
	lastStageImageDigestByImageName := make(map[string]string)

	for _, dep := range dependencies {
		lastStageImageNameByImageName[dep.ImageName] = dep.GetDockerImageName()
		lastStageImageDigestByImageName[dep.ImageName] = dep.DockerImageDigest
	}

	return NewConveyorStub(giterminismManager, lastStageImageNameByImageName, lastStageImageDigestByImageName)
}

type nonLegacyDependenciesConveyorStub struct {
	*ConveyorStub
}

func (c *nonLegacyDependenciesConveyorStub) UseLegacyStapelBuilder(container_backend.ContainerBackend) bool {
	return false
}

// stageIDByTagConveyorStub returns the tag of the image name as the stage ID, as werf does:
// a stage keeps its ID in every repository it is copied to.
type stageIDByTagConveyorStub struct {
	*ConveyorStub
}

var _ Conveyor = (*stageIDByTagConveyorStub)(nil)

func (c *stageIDByTagConveyorStub) GetImageContentTagStageID(targetPlatform, imageName string) string {
	_, tag := image.ParseRepositoryAndTag(c.GetImageContentTagName(targetPlatform, imageName))
	return tag
}

type dependencyStageIDConveyorStub struct {
	*ConveyorStub

	legacy             bool
	stageIDByImageName map[string]string
}

var _ Conveyor = (*dependencyStageIDConveyorStub)(nil)

func (c *dependencyStageIDConveyorStub) UseLegacyStapelBuilder(container_backend.ContainerBackend) bool {
	return c.legacy
}

func (c *dependencyStageIDConveyorStub) GetImageContentTagStageID(_, imageName string) string {
	return c.stageIDByImageName[imageName]
}

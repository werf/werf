package e2e_build_test

import (
	"fmt"
	"sort"
	"strings"

	"github.com/containerd/containerd/platforms"
	"github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/container_backend/thirdparty/platformutil"
	"github.com/werf/werf/v3/test/pkg/contback"
	"github.com/werf/werf/v3/test/pkg/report"
	"github.com/werf/werf/v3/test/pkg/suite_init"
	"github.com/werf/werf/v3/test/pkg/werf"
)

type multiarchTestOptions struct {
	setupEnvOptions

	Platforms                   []string
	EnableStapelImage           bool
	EnableStagedDockerfileImage bool
	EnableDockerfileImage       bool

	ExpectedStapelImageInfo           expectedImageInfo
	ExpectedStagedDockerfileImageInfo expectedImageInfo
	ExpectedDockerfileImageInfo       expectedImageInfo
}

func (opts multiarchTestOptions) env() setupEnvOptions {
	return opts.setupEnvOptions
}

type expectedImageInfo struct {
	ImageName        string
	DigestByPlatform map[string]string
}

var _ = Describe("Multiarch build", Label("e2e", "build", "multiarch", "simple"), func() {
	DescribeTable("should build images for multiple architectures and publish multiarch manifests",
		func(ctx SpecContext, testOpts multiarchTestOptions) {
			setupEnv(testOpts.setupEnvOptions)
			if testOpts.setupEnvOptions.WithLocalRepo {
				SuiteData.WerfRepo = suite_init.TestRepo(SuiteData.ProjectName)
			}
			Expect(SuiteData.WerfRepo).NotTo(BeEmpty())

			contBack := contback.NewContainerBackend(testOpts.ContainerBackendMode)

			repoDirname := "repo0"
			fixtureRelPath := "multiarch/state0"
			buildReportName := "report0.json"

			SuiteData.InitTestRepo(ctx, repoDirname, fixtureRelPath)

			var expects []*expectedImageInfo

			if testOpts.EnableStapelImage {
				SuiteData.Stubs.SetEnv("ENABLE_STAPEL_IMAGE", "1")
				expects = append(expects, &testOpts.ExpectedStapelImageInfo)
			} else {
				SuiteData.Stubs.SetEnv("ENABLE_STAPEL_IMAGE", "0")
			}

			if testOpts.EnableStagedDockerfileImage {
				SuiteData.Stubs.SetEnv("ENABLE_STAGED_DOCKERFILE_IMAGE", "1")
				expects = append(expects, &testOpts.ExpectedStagedDockerfileImageInfo)
			} else {
				SuiteData.Stubs.SetEnv("ENABLE_STAGED_DOCKERFILE_IMAGE", "0")
			}

			if testOpts.EnableDockerfileImage {
				SuiteData.Stubs.SetEnv("ENABLE_DOCKERFILE_IMAGE", "1")
				expects = append(expects, &testOpts.ExpectedDockerfileImageInfo)
			} else {
				SuiteData.Stubs.SetEnv("ENABLE_DOCKERFILE_IMAGE", "0")
			}

			if testOpts.Platforms != nil {
				SuiteData.Stubs.SetEnv("WERF_PLATFORM", strings.Join(testOpts.Platforms, ","))
			} else {
				SuiteData.Stubs.SetEnv("WERF_PLATFORM", "")
			}

			SuiteData.Stubs.SetEnv("WERF_ENABLE_REPORT_BY_PLATFORM", "1")

			By("building images")
			werfProject := newWerfProject(repoDirname)
			reportProject := report.NewProjectWithReport(werfProject)
			_, buildReport := reportProject.BuildWithReport(ctx, SuiteData.GetBuildReportPath(buildReportName), nil)

			By("check digests by platform and multiarch digest")
			for _, expect := range expects {
				byPlatform := buildReport.ImagesByPlatform[expect.ImageName]
				Expect(len(byPlatform)).To(Equal(len(testOpts.Platforms)))

				for _, platform := range testOpts.Platforms {
					Expect(byPlatform[platform].DockerTag).NotTo(BeEmpty())

					platformSpec, err := platformutil.ParsePlatform(platform)
					Expect(err).To(Succeed())

					ref := fmt.Sprintf("%s:%s", SuiteData.WerfRepo, byPlatform[platform].DockerTag)
					inspect := contBack.GetImageInspect(ctx, ref)

					fmt.Printf("Check image %q inspect:\n%#v\n---\n", ref, inspect)

					expectedPlatform := platforms.Format(platforms.Normalize(platformSpec))
					actualPlatform := platforms.Format(platforms.Normalize(v1.Platform{
						OS:           inspect.Os,
						Architecture: inspect.Architecture,
						Variant:      inspect.Variant,
					}))
					Expect(actualPlatform).To(Equal(expectedPlatform))
				}

				// Meta digest only used for multiplatform builds
				if len(testOpts.Platforms) > 1 {
					platforms := util.MapKeys(byPlatform)
					sort.Strings(platforms)

					metaDeps := util.MapFuncToSlice(platforms, func(platform string) string {
						return buildReport.ImagesByPlatform[expect.ImageName][platform].DockerTag
					})
					expectedMetaDigest := util.Sha3_224Hash(metaDeps...)

					fmt.Printf("metaDeps %v -> %q\n", metaDeps, expectedMetaDigest)
					Expect(buildReport.Images[expect.ImageName].DockerTag).To(Equal(expectedMetaDigest))
				} else {
					Expect(buildReport.Images[expect.ImageName].DockerTag).To(Equal(byPlatform[testOpts.Platforms[0]].DockerTag))
				}
			}
		},

		backendEntry("Buildah backend, build arbitrary platforms, all builders available", multiarchTestOptions{
			setupEnvOptions: setupEnvOptions{
				WithLocalRepo:        true,
				ContainerBackendMode: "native-chroot",
			},
			Platforms:                   []string{"linux/arm64", "linux/amd64"},
			EnableStapelImage:           true,
			EnableStagedDockerfileImage: true,
			EnableDockerfileImage:       true,

			ExpectedStapelImageInfo: expectedImageInfo{
				ImageName: "orange",
				DigestByPlatform: map[string]string{
					"linux/arm64": "0bfe25871a0014046617e5c47e399183886b23ab394ee8422cc8b10c",
					"linux/amd64": "f401fc847eba504268377fe9a6e192bd90cd9cd4e9333c3564846264",
				},
			},
			ExpectedStagedDockerfileImageInfo: expectedImageInfo{
				ImageName: "apple",
				DigestByPlatform: map[string]string{
					"linux/arm64": "e09a53cbff65cd32668dd9749845923d46be8a70c1e1f12b1ae3318b",
					"linux/amd64": "8f89f4cdc76a994e38f4146ef4e3edd83e070266cc15c135696bddd2",
				},
			},
			ExpectedDockerfileImageInfo: expectedImageInfo{
				ImageName: "potato",
				DigestByPlatform: map[string]string{
					"linux/arm64": "cd8956d94612821a843cfbbb3b44d9ed837f8001f2a2361a4815acce",
					"linux/amd64": "30bd7a840fcb35eb283d9940f58d1dd02a576a6967e416d9c13deaf2",
				},
			},
		}),

		backendEntry("Docker backend, docker can build stapel image only for linux/amd64 platform", multiarchTestOptions{
			setupEnvOptions: setupEnvOptions{
				WithLocalRepo:        true,
				ContainerBackendMode: "docker",
			},
			Platforms:         []string{"linux/amd64"},
			EnableStapelImage: true,

			ExpectedStapelImageInfo: expectedImageInfo{
				ImageName: "orange",
				DigestByPlatform: map[string]string{
					"linux/amd64": "f401fc847eba504268377fe9a6e192bd90cd9cd4e9333c3564846264",
				},
			},
		}),

		backendEntry("Docker backend, build arbitrary platforms, only non-staged dockerfile builder available", multiarchTestOptions{
			setupEnvOptions: setupEnvOptions{
				WithLocalRepo:        true,
				ContainerBackendMode: "docker",
			},
			Platforms:             []string{"linux/arm64", "linux/amd64"},
			EnableDockerfileImage: true,

			ExpectedDockerfileImageInfo: expectedImageInfo{
				ImageName: "potato",
				DigestByPlatform: map[string]string{
					"linux/arm64": "cd8956d94612821a843cfbbb3b44d9ed837f8001f2a2361a4815acce",
					"linux/amd64": "30bd7a840fcb35eb283d9940f58d1dd02a576a6967e416d9c13deaf2",
				},
			},
		}),
	)
})

type manifestAnnotationsTestOptions struct {
	setupEnvOptions

	Fixture         string
	Platforms       []string
	AnnotatedImages []string
	BuiltImages     []string
}

func (opts manifestAnnotationsTestOptions) env() setupEnvOptions {
	return opts.setupEnvOptions
}

var _ = Describe("Multiarch build manifest annotations on local storage", Label("e2e", "build", "multiarch", "annotations"), func() {
	DescribeTable("should fail before building stages when no --repo is set",
		func(ctx SpecContext, testOpts setupEnvOptions) {
			setupEnv(testOpts)
			SuiteData.InitTestRepo(ctx, "repo0", "multiarch/state_manifest_annotations_derived")
			SuiteData.Stubs.SetEnv("WERF_PLATFORM", "linux/amd64")

			output := newWerfProject("repo0").Build(ctx, &werf.BuildOptions{CommonOptions: werf.CommonOptions{
				ShouldFail: true,
			}})
			Expect(output).To(ContainSubstring(`"orange"`))
			Expect(output).To(ContainSubstring("--repo"))
			Expect(output).NotTo(ContainSubstring("Building stage"))
		},
		backendEntry("Docker backend, local stages storage with manifest annotations", setupEnvOptions{
			ContainerBackendMode: "docker",
		}),
	)
})

var _ = Describe("Multiarch build manifest annotations", Label("e2e", "build", "multiarch", "annotations"), func() {
	DescribeTable("should publish imageSpec.manifest.annotations with OCI media types",
		func(ctx SpecContext, testOpts manifestAnnotationsTestOptions) {
			setupEnv(testOpts.setupEnvOptions)
			if testOpts.WithLocalRepo {
				SuiteData.WerfRepo = suite_init.TestRepo(SuiteData.ProjectName)
			}
			Expect(SuiteData.WerfRepo).NotTo(BeEmpty())

			SuiteData.InitTestRepo(ctx, "repo0", "multiarch/"+testOpts.Fixture)

			SuiteData.Stubs.SetEnv("WERF_PLATFORM", strings.Join(testOpts.Platforms, ","))
			SuiteData.Stubs.SetEnv("WERF_ENABLE_REPORT_BY_PLATFORM", "1")

			manifestAnnotations := map[string]string{
				"org.opencontainers.image.title": "Multiarch example",
				"com.example.channel":            "pilot",
			}

			expectManifest := func(img gcrv1.Image, platform string) {
				manifest, err := img.Manifest()
				Expect(err).NotTo(HaveOccurred())
				Expect(manifest.MediaType).To(Equal(types.OCIManifestSchema1))
				Expect(manifest.Config.MediaType).To(Equal(types.OCIConfigJSON))
				Expect(manifest.Annotations).To(Equal(manifestAnnotations))
				for _, layer := range manifest.Layers {
					Expect(layer.MediaType).To(BeElementOf(types.OCILayer, types.OCIUncompressedLayer, types.OCIRestrictedLayer))
				}

				configFile, err := img.ConfigFile()
				Expect(err).NotTo(HaveOccurred())
				osArch := strings.Split(platform, "/")
				Expect(configFile.OS).To(Equal(osArch[0]))
				Expect(configFile.Architecture).To(Equal(osArch[1]))
			}

			By("building images")
			reportProject := report.NewProjectWithReport(newWerfProject("repo0"))
			_, buildReport := reportProject.BuildWithReport(ctx, SuiteData.GetBuildReportPath("report-manifest-annotations.json"), nil)

			for _, imageName := range testOpts.BuiltImages {
				Expect(buildReport.Images[imageName].DockerTag).NotTo(BeEmpty())
			}

			for _, imageName := range testOpts.AnnotatedImages {
				By(fmt.Sprintf("checking published manifests of %s", imageName))

				ref, err := name.NewTag(fmt.Sprintf("%s:%s", SuiteData.WerfRepo, buildReport.Images[imageName].DockerTag), name.Insecure)
				Expect(err).NotTo(HaveOccurred())
				desc, err := remote.Get(ref, remote.WithContext(ctx))
				Expect(err).NotTo(HaveOccurred())

				if len(testOpts.Platforms) == 1 {
					Expect(desc.MediaType).To(Equal(types.OCIManifestSchema1))
					img, err := desc.Image()
					Expect(err).NotTo(HaveOccurred())
					expectManifest(img, testOpts.Platforms[0])
					continue
				}

				Expect(desc.MediaType).To(Equal(types.OCIImageIndex))
				index, err := desc.ImageIndex()
				Expect(err).NotTo(HaveOccurred())
				indexManifest, err := index.IndexManifest()
				Expect(err).NotTo(HaveOccurred())
				Expect(indexManifest.Annotations).To(Equal(manifestAnnotations))

				var actualPlatforms []string
				for _, childDesc := range indexManifest.Manifests {
					Expect(childDesc.Platform).NotTo(BeNil())
					Expect(childDesc.Annotations).To(BeEmpty())
					actualPlatforms = append(actualPlatforms, childDesc.Platform.OS+"/"+childDesc.Platform.Architecture)

					childRef, err := name.NewDigest(fmt.Sprintf("%s@%s", SuiteData.WerfRepo, childDesc.Digest.String()), name.Insecure)
					Expect(err).NotTo(HaveOccurred())
					child, err := remote.Image(childRef, remote.WithContext(ctx))
					Expect(err).NotTo(HaveOccurred())
					expectManifest(child, childDesc.Platform.OS+"/"+childDesc.Platform.Architecture)
				}

				expectedPlatforms := append([]string{}, testOpts.Platforms...)
				sort.Strings(expectedPlatforms)
				sort.Strings(actualPlatforms)
				Expect(actualPlatforms).To(Equal(expectedPlatforms))
			}
		},
		backendEntry("Buildah backend, multiarch manifest annotations on the index and each platform", manifestAnnotationsTestOptions{
			setupEnvOptions: setupEnvOptions{
				ContainerBackendMode: "native-chroot",
				WithLocalRepo:        true,
			},
			Fixture:         "state_manifest_annotations",
			Platforms:       []string{"linux/amd64", "linux/arm64"},
			AnnotatedImages: []string{"orange", "apple", "potato"},
			BuiltImages:     []string{"orange", "apple", "potato", "derived"},
		}),
		backendEntry("Docker backend, single platform stapel image manifest annotations", manifestAnnotationsTestOptions{
			setupEnvOptions: setupEnvOptions{
				ContainerBackendMode: "docker",
				WithLocalRepo:        true,
			},
			Fixture:         "state_manifest_annotations_derived",
			Platforms:       []string{"linux/amd64"},
			AnnotatedImages: []string{"orange"},
			BuiltImages:     []string{"orange", "derived"},
		}),
	)
})

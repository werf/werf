package e2e_build_test

import (
	"context"
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/test/pkg/report"
	"github.com/werf/werf/v3/test/pkg/suite_init"
)

type multiarchPublishedPlatform struct {
	annotations map[string]string
	layers      []gcrv1.Hash
}

type multiarchPublishedIndex struct {
	tag         string
	digest      gcrv1.Hash
	annotations map[string]string
	platforms   map[string]multiarchPublishedPlatform
}

func fetchMultiarchPublishedIndex(ctx context.Context, repo, tag string) multiarchPublishedIndex {
	ref, err := name.NewTag(fmt.Sprintf("%s:%s", repo, tag), name.Insecure)
	Expect(err).NotTo(HaveOccurred())
	desc, err := remote.Get(ref, remote.WithContext(ctx))
	Expect(err).NotTo(HaveOccurred())
	Expect(desc.MediaType).To(Equal(types.OCIImageIndex))

	index, err := desc.ImageIndex()
	Expect(err).NotTo(HaveOccurred())
	indexManifest, err := index.IndexManifest()
	Expect(err).NotTo(HaveOccurred())

	published := multiarchPublishedIndex{
		tag:         tag,
		digest:      desc.Digest,
		annotations: indexManifest.Annotations,
		platforms:   map[string]multiarchPublishedPlatform{},
	}
	for _, childDesc := range indexManifest.Manifests {
		childRef, err := name.NewDigest(fmt.Sprintf("%s@%s", repo, childDesc.Digest.String()), name.Insecure)
		Expect(err).NotTo(HaveOccurred())
		child, err := remote.Image(childRef, remote.WithContext(ctx))
		Expect(err).NotTo(HaveOccurred())
		childManifest, err := child.Manifest()
		Expect(err).NotTo(HaveOccurred())

		layers := make([]gcrv1.Hash, 0, len(childManifest.Layers))
		for _, layer := range childManifest.Layers {
			layers = append(layers, layer.Digest)
		}
		platform := childDesc.Platform.OS + "/" + childDesc.Platform.Architecture
		published.platforms[platform] = multiarchPublishedPlatform{annotations: childManifest.Annotations, layers: layers}
	}

	return published
}

var _ = Describe("Multiarch build with a changed manifest annotation", Label("e2e", "build", "multiarch", "annotations"), func() {
	DescribeTable("should publish a new index and platform manifests and keep the layers",
		func(ctx SpecContext, testOpts setupEnvOptions) {
			setupEnv(testOpts)
			if testOpts.WithLocalRepo {
				SuiteData.WerfRepo = suite_init.TestRepo(SuiteData.ProjectName)
			}
			Expect(SuiteData.WerfRepo).NotTo(BeEmpty())

			annotatedImages := []string{"orange", "apple", "potato"}

			SuiteData.InitTestRepo(ctx, "repo0", "multiarch/state_manifest_annotations")
			SuiteData.Stubs.SetEnv("WERF_PLATFORM", "linux/amd64,linux/arm64")
			SuiteData.Stubs.SetEnv("WERF_ENABLE_REPORT_BY_PLATFORM", "1")
			reportProject := report.NewProjectWithReport(newWerfProject("repo0"))

			By("building the first version")
			_, firstReport := reportProject.BuildWithReport(ctx, SuiteData.GetBuildReportPath("report-annotation-change-first.json"), nil)

			first := map[string]multiarchPublishedIndex{}
			for _, imageName := range annotatedImages {
				first[imageName] = fetchMultiarchPublishedIndex(ctx, SuiteData.WerfRepo, firstReport.Images[imageName].DockerTag)
				Expect(first[imageName].annotations).To(HaveKeyWithValue("com.example.channel", "pilot"))
			}

			By("changing only the annotation value and building again in the same registry")
			SuiteData.UpdateTestRepo(ctx, "repo0", "multiarch/state_manifest_annotations_changed")
			_, secondReport := reportProject.BuildWithReport(ctx, SuiteData.GetBuildReportPath("report-annotation-change-second.json"), nil)

			for _, imageName := range annotatedImages {
				By(fmt.Sprintf("checking published index of %s", imageName))
				second := fetchMultiarchPublishedIndex(ctx, SuiteData.WerfRepo, secondReport.Images[imageName].DockerTag)

				Expect(second.tag).NotTo(Equal(first[imageName].tag))
				Expect(second.digest).NotTo(Equal(first[imageName].digest))
				Expect(second.annotations).To(HaveKeyWithValue("com.example.channel", "stable"))
				Expect(second.platforms).To(HaveLen(2))

				for platform, child := range second.platforms {
					Expect(child.annotations).To(HaveKeyWithValue("com.example.channel", "stable"), "platform %s", platform)
					Expect(child.layers).To(Equal(first[imageName].platforms[platform].layers), "layers of platform %s", platform)
				}
			}

			By("checking that only the imageSpec stage of each annotated image was rebuilt")
			for _, imageName := range annotatedImages {
				for _, platform := range []string{"linux/amd64", "linux/arm64"} {
					record, ok := secondReport.ImagesByPlatform[imageName][platform]
					Expect(ok).To(BeTrue(), "no report record for %s on %s", imageName, platform)
					Expect(record.StagesSkipped).To(BeFalse(), "stages of %s on %s were skipped", imageName, platform)

					imageSpecFound := false
					for _, stage := range record.Stages {
						if stage.Name == "imageSpec" {
							imageSpecFound = true
							Expect(stage.Rebuilt).To(BeTrue(), "imageSpec of %s on %s was not rebuilt", imageName, platform)
							continue
						}
						Expect(stage.Rebuilt).To(BeFalse(), "stage %s of %s on %s was rebuilt", stage.Name, imageName, platform)
					}
					Expect(imageSpecFound).To(BeTrue(), "no imageSpec stage in the report of %s on %s", imageName, platform)
				}
			}
		},
		backendEntry("Buildah backend, changed annotation value rebuilds only the imageSpec stage", setupEnvOptions{
			ContainerBackendMode: "native-chroot",
			WithLocalRepo:        true,
		}),
	)
})

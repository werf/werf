package e2e_build_test

import (
	"io"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/docker"
	"github.com/werf/werf/v3/test/pkg/contback"
	"github.com/werf/werf/v3/test/pkg/report"
	"github.com/werf/werf/v3/test/pkg/suite_init"
	"github.com/werf/werf/v3/test/pkg/werf"
)

var _ = ginkgo.Describe("Layer compression", ginkgo.Label("e2e", "build", "compression", "simple"), func() {
	ginkgo.DescribeTable("should publish images with the layer compression from werf.yaml",
		func(ctx ginkgo.SpecContext, testOpts setupEnvOptions) {
			ginkgo.By("initializing")
			setupEnv(testOpts)
			contback.SkipIfUnavailable(testOpts.ContainerBackendMode)

			ginkgo.By("preparing test repo")
			SuiteData.InitTestRepo(ctx, "repo0", "layer_compression/state0")

			ginkgo.By("building images")
			reportProject := report.NewProjectWithReport(newWerfProject("repo0"))
			_, buildReport := reportProject.BuildWithReport(ctx, SuiteData.GetBuildReportPath("report0.json"), nil)

			for imageName, expectedLayerMediaType := range map[string]types.MediaType{
				"none":         types.OCIUncompressedLayer,
				"zstd":         types.OCILayerZStd,
				"stapel-none":  types.OCIUncompressedLayer,
				"stapel-zstd":  types.OCILayerZStd,
				"scratch-none": types.OCIUncompressedLayer,
				"scratch-zstd": types.OCILayerZStd,
			} {
				ginkgo.By("checking the published manifest of image " + imageName)
				ref, err := name.ParseReference(buildReport.Images[imageName].DockerImageName, name.Insecure)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				img, err := remote.Image(ref, remote.WithContext(ctx))
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				manifest, err := img.Manifest()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(manifest.MediaType).To(gomega.Equal(types.OCIManifestSchema1), "image %s", imageName)
				gomega.Expect(manifest.Layers).NotTo(gomega.BeEmpty(), "image %s", imageName)
				for _, layer := range manifest.Layers {
					gomega.Expect(layer.MediaType).To(gomega.Equal(expectedLayerMediaType), "image %s layer %s", imageName, layer.Digest)
				}
			}
		},
		backendEntry("using Native Buildah with rootless isolation", setupEnvOptions{
			ContainerBackendMode: "native-rootless",
			WithLocalRepo:        true,
		}),
	)
})

var _ = ginkgo.It("exports compressed Docker layers from local storage", ginkgo.Label("e2e", "build", "compression", "simple", "docker", suite_init.LabelNeedsRegistry), func(ctx ginkgo.SpecContext) {
	setupEnv(setupEnvOptions{ContainerBackendMode: "docker"})
	SuiteData.InitTestRepo(ctx, "repo0", "layer_compression/local")
	project := newWerfProject("repo0")
	dockerCtx, err := docker.NewContextWithStreams(ctx, io.Discard, io.Discard)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	info, err := docker.Info(dockerCtx)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	if !slices.Contains(info.DriverStatus, [2]string{"driver-type", "io.containerd.snapshotter.v1"}) {
		out := project.Build(ctx, &werf.BuildOptions{CommonOptions: werf.CommonOptions{ShouldFail: true, ExtraArgs: []string{"scratch-none"}}})
		gomega.Expect(out).To(gomega.ContainSubstring("require the containerd image store"))
		return
	}
	repo := suite_init.TestRepo(SuiteData.ProjectName)
	SuiteData.CleanupRepositories = []string{repo}
	project.Export(ctx, &werf.ExportOptions{CommonOptions: werf.CommonOptions{ExtraArgs: []string{"--insecure-registry", "--tag", repo + ":%image%"}}})
	for imgName, want := range map[string]types.MediaType{
		"history-default": types.DockerLayer,
		"history-none":    types.OCIUncompressedLayer,
		"history-zstd":    types.OCILayerZStd,
		"scratch-none":    types.OCIUncompressedLayer,
		"scratch-zstd":    types.OCILayerZStd,
		"scratch-gzip":    types.DockerLayer,
	} {
		ginkgo.By("checking " + imgName)
		ref, err := name.ParseReference(repo+":"+imgName, name.Insecure)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		img, err := remote.Image(ref, remote.WithContext(ctx))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		manifest, err := img.Manifest()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(manifest.Layers).To(gomega.HaveLen(1))
		gomega.Expect(manifest.Layers[0].MediaType).To(gomega.Equal(want), imgName)
		cfg, err := img.ConfigFile()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		if strings.HasPrefix(imgName, "history-") {
			gomega.Expect(cfg.History).To(gomega.BeEmpty(), imgName)
		}
		gomega.Expect(cfg.RootFS.DiffIDs).To(gomega.HaveLen(1))
		layer, err := img.LayerByDigest(manifest.Layers[0].Digest)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		stream, err := layer.Uncompressed()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		hash, _, err := v1.SHA256(stream)
		gomega.Expect(stream.Close()).To(gomega.Succeed())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(hash).To(gomega.Equal(cfg.RootFS.DiffIDs[0]), imgName)
	}
})

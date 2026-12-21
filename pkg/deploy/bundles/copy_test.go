package bundles

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"sigs.k8s.io/yaml"

	"github.com/werf/nelm/v2/pkg/action"
	nelmcommon "github.com/werf/nelm/v2/pkg/common"
	"github.com/werf/nelm/v2/pkg/helm/pkg/chart/chartyaml"
	chartcommon "github.com/werf/nelm/v2/pkg/helm/pkg/chart/common"
	"github.com/werf/nelm/v2/pkg/helm/pkg/chart/loader"
	chart "github.com/werf/nelm/v2/pkg/helm/pkg/chart/v2"
	chartv2util "github.com/werf/nelm/v2/pkg/helm/pkg/chart/v2/util"
	"github.com/werf/nelm/v2/pkg/helm/pkg/registry"
	"github.com/werf/nelm/v2/pkg/werfdata"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/logging"
)

var _ = Describe("Bundle copy", func() {
	var (
		ctx                context.Context
		fromRepo, toRepo   string
		imageDigest        string
		copyOpts           CopyOptions
		testRegistryClient *registry.Client
	)

	BeforeEach(func() {
		ctx = logging.WithLogger(context.Background())
		registryHost := startTestRegistry()
		fromRepo = registryHost + "/group/testproject"
		toRepo = registryHost + "/org/newproject"
		imageDigest = pushTestImage(fromRepo + ":tag-1")
		testRegistryClient = newTestRegistryClient(ctx)
		copyOpts = CopyOptions{
			ChartRepoConnectionOptions: nelmcommon.ChartRepoConnectionOptions{ChartRepoInsecure: true},
			RegistryCredentialsPath:    testCredentialsPath(),
		}
	})

	DescribeTable("should copy a bundle published by werf 3.12 or older with its images and point its image values at the new repo",
		func(copyBundle func(from, to string)) {
			pushOldBundle(testRegistryClient, fromRepo, "1.2.3", oldBundleValues(fromRepo, imageDigest))

			copyBundle(fromRepo+":1.2.3", toRepo+":4.5.6")

			Expect(testImageDigest(toRepo + ":tag-1")).To(Equal(imageDigest))

			ch := pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6")
			Expect(ch.Metadata.Name).To(Equal("newproject"))
			Expect(ch.WerfDataFiles).To(BeEmpty())
			Expect(ch.Values).To(Equal(oldBundleValues(toRepo, imageDigest)))
		},
		Entry("registry to registry", func(from, to string) {
			Expect(Copy(ctx, from, to, copyOpts)).To(Succeed())
		}),
		Entry("registry to archive to registry", func(from, to string) {
			archivePath := filepath.Join(GinkgoT().TempDir(), "bundle.tar.gz")
			Expect(Copy(ctx, from, "archive:"+archivePath, copyOpts)).To(Succeed())
			Expect(Copy(ctx, "archive:"+archivePath, to, copyOpts)).To(Succeed())
		}),
	)

	DescribeTable("should copy a bundle published by werf 3.12 or older and repacked with its images and point its image values at the new repo",
		func(extraValues func(repo string) map[string]interface{}) {
			chartDir := writeOldBundleChart(fromRepo, "1.2.3", oldBundleValues(fromRepo, imageDigest))
			Expect(os.WriteFile(filepath.Join(chartDir, "extra_annotations.json"), []byte(`{"project.werf.io/env":"production"}`), 0o644)).To(Succeed())
			result, err := action.ChartPack(ctx, chartDir, action.ChartPackOptions{Destination: GinkgoT().TempDir(), ExtraValues: extraValues(fromRepo)})
			Expect(err).To(Succeed())
			archive, err := os.ReadFile(result.ArchivePath)
			Expect(err).To(Succeed())
			_, err = testRegistryClient.Push(archive, fromRepo+":1.2.3")
			Expect(err).To(Succeed())

			Expect(Copy(ctx, fromRepo+":1.2.3", toRepo+":4.5.6", copyOpts)).To(Succeed())

			Expect(testImageDigest(toRepo + ":tag-1")).To(Equal(imageDigest))

			ch := pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6")
			Expect(ch.Values).To(Equal(oldBundleValues(toRepo, imageDigest)))

			data, err := werfdata.Parse(ch.WerfDataFiles)
			Expect(err).To(Succeed())
			Expect(data.Metadata.ExtraRuntimeAnnotations).To(HaveKeyWithValue("project.werf.io/env", "production"))
			Expect(data.ExtraValues).To(Equal(extraValues(toRepo)))
		},
		Entry("without extra values", func(repo string) map[string]interface{} { return nil }),
		Entry("with extra repo values", func(repo string) map[string]interface{} {
			return map[string]interface{}{
				"werf":   map[string]interface{}{"repo": repo},
				"global": map[string]interface{}{"werf": map[string]interface{}{"repo": repo}},
			}
		}),
	)

	It("should point the image values of a bundle imported from a werf 3.12 archive at the imported images", func() {
		img, err := random.Image(64, 1)
		Expect(err).To(Succeed())

		// The archive keeps the image layers but not its manifest, which the import rebuilds.
		staleDigest := "sha256:" + strings.Repeat("a", 64)
		archivePath := filepath.Join(GinkgoT().TempDir(), "bundle.tar.gz")
		writeWerf3Archive(archivePath, oldBundleArchive(fromRepo, "1.2.3", oldBundleValues(fromRepo, staleDigest)), map[string]v1.Image{"tag-1": img})

		Expect(Copy(ctx, "archive:"+archivePath, toRepo, copyOpts)).To(Succeed())

		ch := pullTestChart(ctx, testRegistryClient, toRepo, "1.2.3")
		images := ch.Values["global"].(map[string]interface{})["werf"].(map[string]interface{})["images"].(map[string]interface{})
		Expect(images).NotTo(BeEmpty())
		for name, imageVals := range images {
			imageRef := imageVals.(map[string]interface{})["ref"].(string)
			Expect(imageRef).To(HavePrefix(toRepo+":tag-1@"), name)
			testImageDigest(imageRef)
		}
	})

	It("should copy between plain HTTP registries on loopback hosts and archives without insecure", func() {
		copyOpts.ChartRepoConnectionOptions = nelmcommon.ChartRepoConnectionOptions{}
		pushOldBundle(testRegistryClient, fromRepo, "1.2.3", oldBundleValues(fromRepo, imageDigest))

		archivePath := filepath.Join(GinkgoT().TempDir(), "bundle.tar")
		Expect(Copy(ctx, fromRepo+":1.2.3", "archive:"+archivePath, copyOpts)).To(Succeed())
		Expect(Copy(ctx, "archive:"+archivePath, toRepo, copyOpts)).To(Succeed())

		Expect(testImageDigest(toRepo + ":tag-1")).To(Equal(imageDigest))
	})

	DescribeTable("should gzip an archive only when its name ends in .gz or .tgz",
		func(archiveName string, gzipped bool) {
			pushOldBundle(testRegistryClient, fromRepo, "1.2.3", oldBundleValues(fromRepo, imageDigest))

			archivePath := filepath.Join(GinkgoT().TempDir(), archiveName)
			Expect(Copy(ctx, fromRepo+":1.2.3", "archive:"+archivePath, copyOpts)).To(Succeed())

			archive, err := os.ReadFile(archivePath)
			Expect(err).To(Succeed())
			Expect(bytes.HasPrefix(archive, []byte{0x1f, 0x8b})).To(Equal(gzipped))
		},
		Entry(".tar", "bundle.tar", false),
		Entry(".tar.gz", "bundle.tar.gz", true),
		Entry(".tgz", "bundle.tgz", true),
	)

	DescribeTable("should copy a chart with .werf-data with its images and point its image values at the new repo",
		func(copyBundle func(from, to string)) {
			Expect(Publish(ctx, writeTestChart(), fromRepo, "1.2.3", PublishOptions{
				ChartPackOptions: werfDataChartPackOptions(ctx, fromRepo, imageDigest),
			})).To(Succeed())

			copyBundle(fromRepo+":1.2.3", toRepo+":4.5.6")

			Expect(testImageDigest(toRepo + ":tag-1")).To(Equal(imageDigest))

			ch := pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6")
			Expect(ch.Metadata.Name).To(Equal("newproject"))
			Expect(ch.Values).To(BeEmpty())
			Expect(ch.Metadata.Annotations[chartyaml.ImagesAnnotation]).To(ContainSubstring(toRepo + ":tag-1@" + imageDigest))

			data, err := werfdata.Parse(ch.WerfDataFiles)
			Expect(err).To(Succeed())
			Expect(data.Metadata.Images).To(Equal([]string{"app"}))
			Expect(data.ExtraValues).To(Equal(werfDataExtraValues(toRepo, imageDigest)))
		},
		Entry("registry to registry", func(from, to string) {
			Expect(Copy(ctx, from, to, copyOpts)).To(Succeed())
		}),
		Entry("registry to archive to registry", func(from, to string) {
			archivePath := filepath.Join(GinkgoT().TempDir(), "bundle.tar")
			Expect(Copy(ctx, from, "archive:"+archivePath, copyOpts)).To(Succeed())
			Expect(Copy(ctx, "archive:"+archivePath, to, copyOpts)).To(Succeed())
		}),
	)

	It("should point the image values of werf-published dependencies at the new repo", func() {
		leafDir := writeTestChart()
		midDir := writeTestChart()
		Expect(os.MkdirAll(filepath.Join(midDir, "charts"), 0o755)).To(Succeed())
		packTestChart(ctx, leafDir, "leaf", filepath.Join(midDir, "charts"), werfDataChartPackOptions(ctx, fromRepo, imageDigest))

		rootDir := writeTestChart()
		Expect(os.MkdirAll(filepath.Join(rootDir, "charts"), 0o755)).To(Succeed())
		packTestChart(ctx, midDir, "mid", filepath.Join(rootDir, "charts"), werfDataChartPackOptions(ctx, fromRepo, imageDigest))

		Expect(Publish(ctx, rootDir, fromRepo, "1.2.3", PublishOptions{
			ChartPackOptions: action.ChartPackOptions{Destination: GinkgoT().TempDir()},
		})).To(Succeed())

		Expect(Copy(ctx, fromRepo+":1.2.3", toRepo+":4.5.6", copyOpts)).To(Succeed())

		Expect(testImageDigest(toRepo + ":tag-1")).To(Equal(imageDigest))

		mid := pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6").Dependencies()[0]
		leaf := mid.Dependencies()[0]
		for _, dep := range []*chart.Chart{mid, leaf} {
			Expect(dep.Metadata.Annotations[chartyaml.ImagesAnnotation]).To(ContainSubstring(toRepo + ":tag-1@" + imageDigest))

			data, err := werfdata.Parse(dep.WerfDataFiles)
			Expect(err).To(Succeed())
			Expect(data.ExtraValues).To(Equal(werfDataExtraValues(toRepo, imageDigest)))
		}
	})

	It("should point the werf values baked into values.yaml of a chart and of its werf-published dependencies at the new repo", func() {
		authorValues := map[string]interface{}{
			"replicas": float64(1),
			"werf":     map[string]interface{}{"image": map[string]interface{}{"external": "example.org/external:1"}},
		}
		bakedPackOptions := func() action.ChartPackOptions {
			opts := werfDataChartPackOptions(ctx, fromRepo, imageDigest)
			opts.ExtraValues = bakedExtraValues(fromRepo, imageDigest)
			opts.BakeExtraValues = true

			return opts
		}

		leafDir := writeOldBundleChart(fromRepo, "0.1.0", authorValues)
		rootDir := writeOldBundleChart(fromRepo, "0.1.0", authorValues)
		Expect(os.MkdirAll(filepath.Join(rootDir, "charts"), 0o755)).To(Succeed())
		packTestChart(ctx, leafDir, "leaf", filepath.Join(rootDir, "charts"), bakedPackOptions())

		Expect(Publish(ctx, rootDir, fromRepo, "1.2.3", PublishOptions{ChartPackOptions: bakedPackOptions()})).To(Succeed())

		Expect(Copy(ctx, fromRepo+":1.2.3", toRepo+":4.5.6", copyOpts)).To(Succeed())

		expectedValues, err := json.Marshal(chartcommon.MergeMaps(authorValues, bakedExtraValues(toRepo, imageDigest)))
		Expect(err).To(Succeed())

		root := pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6")
		for _, ch := range []*chart.Chart{root, root.Dependencies()[0]} {
			values, err := json.Marshal(ch.Values)
			Expect(err).To(Succeed())
			Expect(values).To(MatchJSON(expectedValues))

			data, err := werfdata.Parse(ch.WerfDataFiles)
			Expect(err).To(Succeed())
			Expect(data.ExtraValues).To(Equal(bakedExtraValues(toRepo, imageDigest)))
		}
	})

	It("should keep the rest of a baked values.yaml as it is when copying", func() {
		chartDir := writeOldBundleChart(fromRepo, "0.1.0", nil)
		Expect(os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte("# the account\naccountID: 9007199254740993\n"), 0o644)).To(Succeed())

		packOpts := werfDataChartPackOptions(ctx, fromRepo, imageDigest)
		packOpts.ExtraValues = bakedExtraValues(fromRepo, imageDigest)
		packOpts.ExtraValues["werf"].(map[string]interface{})["build"] = int64(9007199254740993)
		packOpts.BakeExtraValues = true
		Expect(Publish(ctx, chartDir, fromRepo, "1.2.3", PublishOptions{ChartPackOptions: packOpts})).To(Succeed())

		Expect(Copy(ctx, fromRepo+":1.2.3", toRepo+":4.5.6", copyOpts)).To(Succeed())

		rawValues, found := lo.Find(pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6").Raw, func(f *chartcommon.File) bool {
			return f.Name == "values.yaml"
		})
		Expect(found).To(BeTrue())
		Expect(string(rawValues.Data)).To(HavePrefix("# the account\naccountID: 9007199254740993\n"))
		Expect(string(rawValues.Data)).To(ContainSubstring(toRepo + ":tag-1"))
		Expect(string(rawValues.Data)).To(ContainSubstring("build: 9007199254740993"))
		Expect(string(rawValues.Data)).NotTo(ContainSubstring(fromRepo))
	})

	It("should point the baked werf values at the new repo when values.yaml has several documents", func() {
		bakedValues, err := yaml.Marshal(bakedExtraValues(fromRepo, imageDigest))
		Expect(err).To(Succeed())

		chartDir := writeOldBundleChart(fromRepo, "0.1.0", nil)
		Expect(os.WriteFile(filepath.Join(chartDir, "values.yaml"), append(bakedValues, []byte("---\nreplicas: 2\n")...), 0o644)).To(Succeed())

		packOpts := werfDataChartPackOptions(ctx, fromRepo, imageDigest)
		packOpts.ExtraValues = bakedExtraValues(fromRepo, imageDigest)
		Expect(Publish(ctx, chartDir, fromRepo, "1.2.3", PublishOptions{ChartPackOptions: packOpts})).To(Succeed())

		Expect(Copy(ctx, fromRepo+":1.2.3", toRepo+":4.5.6", copyOpts)).To(Succeed())

		expectedValues, err := json.Marshal(chartcommon.MergeMaps(bakedExtraValues(toRepo, imageDigest), map[string]interface{}{"replicas": 2}))
		Expect(err).To(Succeed())

		values, err := json.Marshal(pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6").Values)
		Expect(err).To(Succeed())
		Expect(values).To(MatchJSON(expectedValues))
	})

	It("should keep werf values in values.yaml when a later document of it overrides one of them", func() {
		bakedValues, err := yaml.Marshal(bakedExtraValues(fromRepo, imageDigest))
		Expect(err).To(Succeed())

		chartDir := writeOldBundleChart(fromRepo, "0.1.0", nil)
		Expect(os.WriteFile(filepath.Join(chartDir, "values.yaml"), append(bakedValues, []byte("---\nwerf:\n  env: edited\n")...), 0o644)).To(Succeed())

		packOpts := werfDataChartPackOptions(ctx, fromRepo, imageDigest)
		packOpts.ExtraValues = bakedExtraValues(fromRepo, imageDigest)
		Expect(Publish(ctx, chartDir, fromRepo, "1.2.3", PublishOptions{ChartPackOptions: packOpts})).To(Succeed())

		Expect(Copy(ctx, fromRepo+":1.2.3", toRepo+":4.5.6", copyOpts)).To(Succeed())

		expectedValues, err := json.Marshal(chartcommon.MergeMaps(bakedExtraValues(fromRepo, imageDigest), map[string]interface{}{
			"werf": map[string]interface{}{"env": "edited"},
		}))
		Expect(err).To(Succeed())

		ch := pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6")
		values, err := json.Marshal(ch.Values)
		Expect(err).To(Succeed())
		Expect(values).To(MatchJSON(expectedValues))

		data, err := werfdata.Parse(ch.WerfDataFiles)
		Expect(err).To(Succeed())
		Expect(data.ExtraValues).To(Equal(bakedExtraValues(toRepo, imageDigest)))
	})

	It("should keep werf values in values.yaml that differ from the .werf-data ones when copying", func() {
		authorValues := oldBundleValues("example.org/other", imageDigest)

		Expect(Publish(ctx, writeOldBundleChart(fromRepo, "0.1.0", authorValues), fromRepo, "1.2.3", PublishOptions{
			ChartPackOptions: werfDataChartPackOptions(ctx, fromRepo, imageDigest),
		})).To(Succeed())

		Expect(Copy(ctx, fromRepo+":1.2.3", toRepo+":4.5.6", copyOpts)).To(Succeed())

		ch := pullTestChart(ctx, testRegistryClient, toRepo, "4.5.6")
		Expect(ch.Values).To(Equal(authorValues))

		data, err := werfdata.Parse(ch.WerfDataFiles)
		Expect(err).To(Succeed())
		Expect(data.ExtraValues).To(Equal(werfDataExtraValues(toRepo, imageDigest)))
	})

	DescribeTable("should keep the signature of a copy into a repo of the same name only when no werf values change",
		func(chartPackOpts func() action.ChartPackOptions, expectedErr string) {
			packOpts := chartPackOpts()
			packOpts.Sign = true
			packOpts.SignKey = "helm-test"
			packOpts.SignKeyring = testKeyringPath("helm-test-key.secret")
			Expect(Publish(ctx, writeTestChart(), fromRepo, "1.2.3", PublishOptions{ChartPackOptions: packOpts})).To(Succeed())

			sameNameRepo := path.Dir(toRepo) + "/" + path.Base(fromRepo)
			Expect(Copy(ctx, fromRepo+":1.2.3", sameNameRepo, copyOpts)).To(Succeed())

			_, err := Download(ctx, sameNameRepo, "1.2.3", GinkgoT().TempDir(), testRegistryClient, DownloadOptions{
				ProvenanceKeyring:  testKeyringPath("helm-test-key.pub"),
				ProvenanceStrategy: ProvenanceStrategyVerify,
			})
			if expectedErr == "" {
				Expect(err).To(Succeed())
			} else {
				Expect(err).To(MatchError(ContainSubstring(expectedErr)))
			}
		},
		Entry("no werf values", func() action.ChartPackOptions {
			return action.ChartPackOptions{Destination: GinkgoT().TempDir()}
		}, ""),
		Entry("werf values", func() action.ChartPackOptions {
			return werfDataChartPackOptions(ctx, fromRepo, imageDigest)
		}, "manifest does not contain a layer with mediatype application/vnd.cncf.helm.chart.provenance.v1.prov"),
	)

	DescribeTable("should keep a signed bundle with werf values unchanged when copied into the same repo under the same version",
		func(to func() string, tag string) {
			packOpts := werfDataChartPackOptions(ctx, fromRepo, imageDigest)
			packOpts.Sign = true
			packOpts.SignKey = "helm-test"
			packOpts.SignKeyring = testKeyringPath("helm-test-key.secret")
			Expect(Publish(ctx, writeTestChart(), fromRepo, "1.0.0", PublishOptions{ChartPackOptions: packOpts})).To(Succeed())
			source, err := testRegistryClient.Pull(fromRepo + ":1.0.0")
			Expect(err).To(Succeed())

			Expect(Copy(ctx, fromRepo+":1.0.0", to(), copyOpts)).To(Succeed())

			copied, err := testRegistryClient.Pull(fromRepo + ":" + tag)
			Expect(err).To(Succeed())
			Expect(copied.Manifest.Digest).To(Equal(source.Manifest.Digest))
			_, err = Download(ctx, fromRepo, tag, GinkgoT().TempDir(), testRegistryClient, DownloadOptions{
				ProvenanceKeyring:  testKeyringPath("helm-test-key.pub"),
				ProvenanceStrategy: ProvenanceStrategyVerify,
			})
			Expect(err).To(Succeed())
		},
		Entry("no tag", func() string { return fromRepo }, "1.0.0"),
		Entry("the tag of the same version", func() string { return fromRepo + ":v1.0.0" }, "v1.0.0"),
	)

	DescribeTable("should copy under the chart version and the tag",
		func(fromTag, toTag, expectedVersion string, expectedTags []string) {
			Expect(Publish(ctx, writeTestChart(), fromRepo, fromTag, PublishOptions{
				ChartPackOptions: action.ChartPackOptions{Destination: GinkgoT().TempDir()},
			})).To(Succeed())

			to := toRepo
			if toTag != "" {
				to += ":" + toTag
			}

			Expect(Copy(ctx, fromRepo+":"+fromTag, to, copyOpts)).To(Succeed())

			repository, err := name.NewRepository(toRepo, name.Insecure)
			Expect(err).To(Succeed())
			tags, err := remote.List(repository)
			Expect(err).To(Succeed())
			Expect(tags).To(HaveLen(len(expectedTags)))
			for _, expectedTag := range expectedTags {
				Expect(tags).To(ContainElement(MatchRegexp(expectedTag)))
			}

			versionTag, _ := lo.Find(tags, func(tag string) bool { return regexp.MustCompile(expectedTags[0]).MatchString(tag) })
			Expect(pullTestChartVersion(ctx, testRegistryClient, toRepo, versionTag)).To(MatchRegexp(expectedVersion))
		},
		Entry("semver tag with the v prefix", "1.2.3", "v4.5.6", `^4\.5\.6$`, []string{`^4\.5\.6$`, `^v4\.5\.6$`}),
		Entry("non-semver tag", "1.2.3", "latest", `^0\.0\.0-\d+-latest$`, []string{`^0\.0\.0-\d+-latest$`, `^latest$`}),
		Entry("no tag keeps the source version and tag", "v1.2.3", "", `^1\.2\.3$`, []string{`^1\.2\.3$`, `^v1\.2\.3$`}),
		Entry("source tag with build metadata", "1.2.3+build.5", "", `^1\.2\.3\+build\.5$`, []string{`^1\.2\.3_build\.5$`}),
		Entry("destination tag with build metadata", "1.2.3", "4.5.6+build.5", `^4\.5\.6\+build\.5$`, []string{`^4\.5\.6_build\.5$`}),
	)

	It("should refuse a digest destination", func() {
		Expect(Copy(ctx, fromRepo+":tag-1", toRepo+"@"+imageDigest, copyOpts)).To(MatchError(ContainSubstring("digest")))
	})
})

func pushTestImage(ref string) string {
	img, err := random.Image(64, 1)
	Expect(err).To(Succeed())

	imageRef, err := name.ParseReference(ref, name.Insecure)
	Expect(err).To(Succeed())
	Expect(remote.Write(imageRef, img)).To(Succeed())

	digest, err := img.Digest()
	Expect(err).To(Succeed())

	return digest.String()
}

func testImageDigest(ref string) string {
	imageRef, err := name.ParseReference(ref, name.Insecure)
	Expect(err).To(Succeed())

	desc, err := remote.Head(imageRef)
	Expect(err).To(Succeed())

	return desc.Digest.String()
}

// oldBundleValues returns the values werf 3.12 and older publish the image and the repo in.
func oldBundleValues(repo, digest string) map[string]interface{} {
	imageVals, err := image.RebuildImageValuesMap(repo+":tag-1", digest)
	Expect(err).To(Succeed())

	return map[string]interface{}{
		"replicas": float64(1),
		"werf": map[string]interface{}{
			"env":   "production",
			"image": map[string]interface{}{"app": repo + ":tag-1"},
			"repo":  repo,
		},
		"global": map[string]interface{}{
			"werf": map[string]interface{}{
				"env":    "production",
				"repo":   repo,
				"images": map[string]interface{}{"app": imageVals},
			},
		},
	}
}

func werfDataExtraValues(repo, digest string) map[string]interface{} {
	return lo.OmitByKeys(oldBundleValues(repo, digest), []string{"replicas"})
}

// bakedExtraValues are the extra values with the commit date that werf bundle publish adds, an
// integer, which the chart values and the .werf-data extra values decode into different types.
func bakedExtraValues(repo, digest string) map[string]interface{} {
	commit := map[string]interface{}{"date": map[string]interface{}{"unix": int64(1700000000)}}
	values := werfDataExtraValues(repo, digest)
	values["werf"].(map[string]interface{})["commit"] = commit
	values["global"].(map[string]interface{})["werf"].(map[string]interface{})["commit"] = commit

	return values
}

func werfDataChartPackOptions(ctx context.Context, repo, digest string) action.ChartPackOptions {
	extraValues := werfDataExtraValues(repo, digest)

	return action.ChartPackOptions{
		Destination: GinkgoT().TempDir(),
		ExtraValues: extraValues,
		Images:      ChartImagesFromServiceValues(ctx, extraValues),
	}
}

// pushOldBundle pushes a bundle the way werf 3.12 and older publish it: its values hold the image and
// repo values and it has no .werf-data.
func pushOldBundle(client *registry.Client, repo, version string, values map[string]interface{}) {
	_, err := client.Push(oldBundleArchive(repo, version, values), repo+":"+version)
	Expect(err).To(Succeed())
}

func oldBundleArchive(repo, version string, values map[string]interface{}) []byte {
	ch, err := loader.LoadDir(context.Background(), writeOldBundleChart(repo, version, values))
	Expect(err).To(Succeed())

	archivePath, err := chartv2util.Save(ch.(*chart.Chart), GinkgoT().TempDir())
	Expect(err).To(Succeed())

	archive, err := os.ReadFile(archivePath)
	Expect(err).To(Succeed())

	return archive
}

func writeOldBundleChart(repo, version string, values map[string]interface{}) string {
	chartDir := GinkgoT().TempDir()
	Expect(os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: "+path.Base(repo)+"\nversion: "+version+"\n"), 0o644)).To(Succeed())

	valuesYAML, err := yaml.Marshal(values)
	Expect(err).To(Succeed())
	Expect(os.WriteFile(filepath.Join(chartDir, "values.yaml"), valuesYAML, 0o644)).To(Succeed())

	return chartDir
}

// writeWerf3Archive writes a bundle archive the way werf 3.12 and older write it: the chart archive
// and an image tarball per image tag, gzipped.
func writeWerf3Archive(path string, chartArchive []byte, images map[string]v1.Image) {
	f, err := os.Create(path)
	Expect(err).To(Succeed())
	defer f.Close()

	gzipWriter := gzip.NewWriter(f)
	tarWriter := tar.NewWriter(gzipWriter)

	writeMember := func(name string, data []byte) {
		Expect(tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg})).To(Succeed())
		_, err := tarWriter.Write(data)
		Expect(err).To(Succeed())
	}

	writeMember("chart.tar.gz", chartArchive)

	for tag, img := range images {
		var imageTarball bytes.Buffer
		imageGzipWriter := gzip.NewWriter(&imageTarball)
		imageRef, err := name.NewTag("image:" + tag)
		Expect(err).To(Succeed())
		Expect(tarball.Write(imageRef, img, imageGzipWriter)).To(Succeed())
		Expect(imageGzipWriter.Close()).To(Succeed())

		writeMember("images/"+tag+".tar.gz", imageTarball.Bytes())
	}

	Expect(tarWriter.Close()).To(Succeed())
	Expect(gzipWriter.Close()).To(Succeed())
}

func packTestChart(ctx context.Context, chartDir, name, destination string, opts action.ChartPackOptions) {
	opts.Destination = destination
	opts.Name = name
	opts.Version = "1.0.0"
	_, err := action.ChartPack(ctx, chartDir, opts)
	Expect(err).To(Succeed())
}

func pullTestChart(ctx context.Context, client *registry.Client, repo, tag string) *chart.Chart {
	bundlePath, err := Download(ctx, repo, tag, GinkgoT().TempDir(), client, DownloadOptions{})
	Expect(err).To(Succeed())

	ch, err := loader.Load(nelmcommon.ContextWithHelmOptions(ctx, nelmcommon.HelmOptions{
		ChartLoadOpts: nelmcommon.ChartLoadOptions{NoSecrets: true},
	}), bundlePath)
	Expect(err).To(Succeed())

	return ch.(*chart.Chart)
}

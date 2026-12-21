package bundles

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/samber/lo"

	"github.com/werf/nelm/v2/pkg/action"
	nelmchart "github.com/werf/nelm/v2/pkg/chart"
	nelmcommon "github.com/werf/nelm/v2/pkg/common"
	v3chart "github.com/werf/nelm/v2/pkg/helm/intern/chart/v3"
	helmchart "github.com/werf/nelm/v2/pkg/helm/pkg/chart"
	"github.com/werf/nelm/v2/pkg/helm/pkg/chart/chartyaml"
	chartcommon "github.com/werf/nelm/v2/pkg/helm/pkg/chart/common"
	chart "github.com/werf/nelm/v2/pkg/helm/pkg/chart/v2"
	chartutil "github.com/werf/nelm/v2/pkg/helm/pkg/chart/v2/util"
	"github.com/werf/nelm/v2/pkg/werfdata"
	"github.com/werf/werf/v3/pkg/ref"
)

type CopyOptions struct {
	ChartRepoConnectionOptions nelmcommon.ChartRepoConnectionOptions
	RegistryCredentialsPath    string
	TempDirPath                string
}

// Copy copies the bundle at from, with its images, to to, both either a registry address
// "[docker://]REPO[:TAG]" or an archive "archive:PATH". The image values of a copy to a registry
// are pointed at the new repository.
func Copy(ctx context.Context, from, to string, opts CopyOptions) error {
	from, err := normalizeAddr(from)
	if err != nil {
		return fmt.Errorf("parse source address: %w", err)
	}

	to, err = normalizeAddr(to)
	if err != nil {
		return fmt.Errorf("parse destination address: %w", err)
	}

	if err := action.ChartCopy(ctx, from, to, action.ChartCopyOptions{
		ChartRepoConnectionOptions: opts.ChartRepoConnectionOptions,
		ImagesFunc:                 bundleImages,
		RegistryCredentialsPath:    opts.RegistryCredentialsPath,
		RewriteChart:               rewriteImageValues,
		TempDirPath:                opts.TempDirPath,
	}); err != nil {
		return fmt.Errorf("copy chart: %w", err)
	}

	return nil
}

// bundleImages returns the werf images of a bundle published by werf <= 3.12, which lists them
// only in its werf.image values. A chart published with .werf-data lists them in helm.sh/images.
func bundleImages(ctx context.Context, ch helmchart.Charter) ([]chartyaml.Image, error) {
	accessor, err := helmchart.NewAccessor(ch)
	if err != nil {
		return nil, fmt.Errorf("create chart accessor: %w", err)
	}

	legacy, err := hasLegacyImageValues(accessor)
	if err != nil {
		return nil, err
	}

	if !legacy {
		return nil, nil
	}

	imageVals := werfImageValues(accessor.Values())

	names := lo.Keys(imageVals)
	sort.Strings(names)

	images := make([]chartyaml.Image, 0, len(names))
	for _, name := range names {
		imageRef, ok := imageVals[name].(string)
		if !ok {
			return nil, fmt.Errorf("unexpected value .Values.werf.image.%s=%v", name, imageVals[name])
		}

		images = append(images, chartyaml.Image{Name: name, Image: imageRef})
	}

	return images, nil
}

// rewriteImageValues points the werf image and repo values at repo, where the images are copied
// keeping their tags, and the image digests at the digests of the copies, which differ from the
// source ones for images imported from a werf 3.12 archive: .werf-data/extra-values.yaml of the
// chart and of its werf-published dependencies together with the extra values merged into their
// values.yaml at publish, the chart values of a bundle published by werf <= 3.12, and both for such
// a bundle repacked with .werf-data.
func rewriteImageValues(ctx context.Context, ch helmchart.Charter, repo string, imageMapping map[string]string) error {
	accessor, err := helmchart.NewAccessor(ch)
	if err != nil {
		return fmt.Errorf("create chart accessor: %w", err)
	}

	legacy, err := hasLegacyImageValues(accessor)
	if err != nil {
		return err
	}

	if legacy {
		if err := retargetImageValues(accessor.Values(), repo, imageMapping); err != nil {
			return err
		}
	}

	if len(accessor.WerfDataFiles()) > 0 {
		// The image values in values.yaml of a bundle published by werf <= 3.12 are already retargeted.
		if err := rewriteWerfDataImageValues(ctx, ch, accessor, repo, imageMapping, !legacy); err != nil {
			return err
		}
	}

	return rewriteDependencyImageValues(ctx, accessor, repo, imageMapping)
}

// hasLegacyImageValues reports whether the werf values of the chart are in its values.yaml, as
// werf <= 3.12 published them, rather than in .werf-data/extra-values.yaml. Such a bundle repacked
// with nelm chart pack has .werf-data but keeps the werf image values in values.yaml.
func hasLegacyImageValues(accessor helmchart.Accessor) (bool, error) {
	if len(accessor.WerfDataFiles()) == 0 {
		return true, nil
	}

	if len(werfImageValues(accessor.Values())) == 0 {
		return false, nil
	}

	data, err := werfdata.Parse(accessor.WerfDataFiles())
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", werfdata.DirName, err)
	}

	return len(werfImageValues(data.ExtraValues)) == 0, nil
}

func werfImageValues(vals map[string]interface{}) map[string]interface{} {
	werfVals, _ := vals["werf"].(map[string]interface{})
	imageVals, _ := werfVals["image"].(map[string]interface{})

	return imageVals
}

func rewriteDependencyImageValues(ctx context.Context, accessor helmchart.Accessor, repo string, imageMapping map[string]string) error {
	for _, dep := range accessor.Dependencies() {
		depAccessor, err := helmchart.NewAccessor(dep)
		if err != nil {
			return fmt.Errorf("create dependency accessor: %w", err)
		}

		if len(depAccessor.WerfDataFiles()) > 0 {
			if err := rewriteWerfDataImageValues(ctx, dep, depAccessor, repo, imageMapping, true); err != nil {
				return fmt.Errorf("dependency %q: %w", depAccessor.Name(), err)
			}
		}

		if err := rewriteDependencyImageValues(ctx, depAccessor, repo, imageMapping); err != nil {
			return err
		}
	}

	return nil
}

// rewriteWerfDataImageValues rewrites the image values in .werf-data/extra-values.yaml of the chart
// and, with rewriteBakedValues, the ones merged into its values.yaml at publish.
func rewriteWerfDataImageValues(ctx context.Context, ch helmchart.Charter, accessor helmchart.Accessor, repo string, imageMapping map[string]string, rewriteBakedValues bool) error {
	data, err := werfdata.Parse(accessor.WerfDataFiles())
	if err != nil {
		return fmt.Errorf("parse %s: %w", werfdata.DirName, err)
	}

	sourceExtraValues, err := json.Marshal(data.ExtraValues)
	if err != nil {
		return fmt.Errorf("marshal image values: %w", err)
	}

	rawValues, hasRawValues := lo.Find(accessor.RawFiles(), func(f *chartcommon.File) bool {
		return f.Name == chartutil.ValuesfileName
	})

	// A chart published for Helm has the extra values merged into its values.yaml too.
	var baked bool
	if rewriteBakedValues && hasRawValues && len(data.ExtraValues) > 0 {
		values, err := nelmchart.LoadValuesYAML(ctx, rawValues.Data)
		if err != nil {
			return fmt.Errorf("load %s: %w", chartutil.ValuesfileName, err)
		}

		if baked, err = containsValues(values, data.ExtraValues); err != nil {
			return fmt.Errorf("compare %s with %s extra values: %w", chartutil.ValuesfileName, werfdata.DirName, err)
		}
	}

	if err := retargetImageValues(data.ExtraValues, repo, imageMapping); err != nil {
		return err
	}

	extraValues, err := json.Marshal(data.ExtraValues)
	if err != nil {
		return fmt.Errorf("marshal image values: %w", err)
	}

	// The regenerated files are re-marshaled YAML, which may differ from the source files byte for
	// byte with the same values, which would change the chart and drop its signature.
	if bytes.Equal(extraValues, sourceExtraValues) {
		return nil
	}

	if baked {
		overwriteValues(accessor.Values(), data.ExtraValues)

		// Chart copy saves the changed raw values.yaml as is instead of marshaling the values, which
		// would drop its comments and round its big integers.
		if rawValues.Data, err = nelmchart.MergeValuesYAML(ctx, rawValues.Data, data.ExtraValues); err != nil {
			return fmt.Errorf("merge extra values into %s: %w", chartutil.ValuesfileName, err)
		}
	}

	files, err := data.ChartFiles()
	if err != nil {
		return fmt.Errorf("build %s files: %w", werfdata.DirName, err)
	}

	return setWerfDataFiles(ch, files)
}

// containsValues reports whether vals has every value of sub at the same path. Values are compared
// as JSON, since values.yaml decodes numbers as json.Number and .werf-data extra values as int64.
func containsValues(vals, sub map[string]interface{}) (bool, error) {
	for key, subVal := range sub {
		val, found := vals[key]
		if !found {
			return false, nil
		}

		if subMap, ok := subVal.(map[string]interface{}); ok {
			valMap, ok := val.(map[string]interface{})
			if !ok {
				return false, nil
			}

			contains, err := containsValues(valMap, subMap)
			if err != nil || !contains {
				return contains, err
			}

			continue
		}

		subJSON, err := json.Marshal(subVal)
		if err != nil {
			return false, fmt.Errorf("marshal value %q: %w", key, err)
		}

		valJSON, err := json.Marshal(val)
		if err != nil {
			return false, fmt.Errorf("marshal value %q: %w", key, err)
		}

		if !bytes.Equal(subJSON, valJSON) {
			return false, nil
		}
	}

	return true, nil
}

// overwriteValues sets every value of src at its path in dst, in place, keeping the other values of
// dst, such as image values the chart author added next to the baked ones.
func overwriteValues(dst, src map[string]interface{}) {
	for key, srcVal := range src {
		srcMap, srcIsMap := srcVal.(map[string]interface{})
		dstMap, dstIsMap := dst[key].(map[string]interface{})
		if srcIsMap && dstIsMap {
			overwriteValues(dstMap, srcMap)
			continue
		}

		dst[key] = srcVal
	}
}

func retargetImageValues(vals map[string]interface{}, repo string, imageMapping map[string]string) error {
	newImageRefs := make(map[string]string)
	newImageDigests := make(map[string]string)

	if werfVals, ok := vals["werf"].(map[string]interface{}); ok {
		if imageVals, ok := werfVals["image"].(map[string]interface{}); ok {
			for imageName, v := range imageVals {
				imageRef, ok := v.(string)
				if !ok {
					return fmt.Errorf("unexpected value .Values.werf.image.%s=%v", imageName, v)
				}

				imageReference, err := ref.ParseReference(imageRef)
				if err != nil {
					return fmt.Errorf("parse image reference %q: %w", imageRef, err)
				}

				imageReference.Repo = repo

				imageVals[imageName] = imageReference.FullName()
				newImageRefs[imageName] = imageReference.FullName()

				if digest := copiedImageDigest(imageMapping, imageRef); digest != "" {
					newImageDigests[imageName] = digest
				}
			}
		}

		werfVals["repo"] = repo
	}

	return updateGlobalWerfValues(vals, repo, newImageRefs, newImageDigests)
}

// copiedImageDigest returns the digest of the copy of the image imageRef, which the mapping of the
// copied images may list with its digest.
func copiedImageDigest(imageMapping map[string]string, imageRef string) string {
	for sourceRef, copyRef := range imageMapping {
		if sourceRef != imageRef && strings.Split(sourceRef, "@")[0] != imageRef {
			continue
		}

		if _, digest, found := strings.Cut(copyRef, "@"); found {
			return digest
		}
	}

	return ""
}

func setWerfDataFiles(ch helmchart.Charter, files []*chartcommon.File) error {
	switch c := ch.(type) {
	case *chart.Chart:
		c.WerfDataFiles = files
	case *v3chart.Chart:
		c.WerfDataFiles = files
	default:
		return fmt.Errorf("unsupported chart type %T", ch)
	}

	return nil
}

package deploy

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"time"

	"github.com/samber/lo"
	"sigs.k8s.io/yaml"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/werf"
)

type ServiceValuesOptions struct {
	Namespace         string
	Env               string
	IsStub            bool
	StubImageNameList []string
	// disable env stub used in the werf-render command
	DisableEnvStub bool
	CommitHash     string
	CommitDate     *time.Time

	SetDockerConfigJsonValue bool
	DockerConfigPath         string
}

func GetServiceValues(ctx context.Context, projectName, repo string, imageInfoGetters []*image.InfoGetter, opts ServiceValuesOptions) (map[string]interface{}, error) {
	imagesInfo := map[string]interface{}{}

	werfInfo := map[string]interface{}{
		"name":    projectName,
		"version": werf.Version,
		"repo":    repo,
		"commit": map[string]interface{}{
			"hash": opts.CommitHash,
			"date": map[string]interface{}{
				"human": opts.CommitDate.String(),
				"unix":  opts.CommitDate.Unix(),
			},
		},
	}

	legacyImageInfo := map[string]interface{}{
		"image": map[string]interface{}{},
		"tag":   map[string]interface{}{},
	}

	if opts.Namespace != "" {
		werfInfo["namespace"] = opts.Namespace
	}

	if opts.IsStub {
		stubTag := "TAG"
		stubImage := fmt.Sprintf("%s:%s", repo, stubTag)

		werfInfo["is_stub"] = true
		werfInfo["stub_image"] = stubImage
		for _, name := range opts.StubImageNameList {
			legacyImageInfo["image"].(map[string]interface{})[name] = stubImage
			legacyImageInfo["tag"].(map[string]interface{})[name] = stubTag
			imagesInfo[name] = image.BuildStubImageValuesMap(repo, stubTag)
		}
	}

	for _, imageInfoGetter := range imageInfoGetters {
		tag := imageInfoGetter.GetTag()
		imageName := imageInfoGetter.GetName()

		legacyImageInfo["image"].(map[string]interface{})[imageInfoGetter.GetWerfImageName()] = imageName
		legacyImageInfo["tag"].(map[string]interface{})[imageInfoGetter.GetWerfImageName()] = tag

		imageDetails, err := image.BuildImageValuesMap(imageInfoGetter)
		if err != nil {
			return nil, fmt.Errorf("get image details for %q: %w", imageName, err)
		}

		imagesInfo[imageInfoGetter.GetWerfImageName()] = imageDetails
	}

	globalRes := map[string]interface{}{}

	if opts.Env != "" {
		if exposeLegacyValuesGlobalEnv() {
			globalRes["env"] = opts.Env
		}
		werfInfo["env"] = opts.Env
	} else if opts.IsStub && !opts.DisableEnvStub {
		if exposeLegacyValuesGlobalEnv() {
			globalRes["env"] = ""
		}
		werfInfo["env"] = ""
	}

	globalRes["werf"] = lo.Assign(werfInfo, map[string]interface{}{
		"images": imagesInfo,
	})

	res := map[string]interface{}{
		"werf":   lo.Assign(werfInfo, legacyImageInfo),
		"global": globalRes,
	}

	// Log before the docker config is added: it holds registry credentials.
	data, err := yaml.Marshal(res)
	logboek.Context(ctx).Debug().LogF("GetServiceValues result (err=%s):\n%s\n", err, data)

	if opts.SetDockerConfigJsonValue {
		if err := writeDockerConfigJsonValue(ctx, res, opts.DockerConfigPath); err != nil {
			return nil, fmt.Errorf("error writing docker config value: %w", err)
		}
	}

	return res, nil
}

func GetBundleServiceValues(ctx context.Context, opts ServiceValuesOptions) (map[string]interface{}, error) {
	werfInfo := map[string]interface{}{
		"version": werf.Version,
	}

	globalInfo := map[string]interface{}{
		"werf": werfInfo,
	}

	if opts.Env != "" {
		if exposeLegacyValuesGlobalEnv() {
			globalInfo["env"] = opts.Env
		}
		werfInfo["env"] = opts.Env
	}

	if opts.Namespace != "" {
		werfInfo["namespace"] = opts.Namespace
	}

	res := map[string]interface{}{
		"werf":   werfInfo,
		"global": globalInfo,
	}

	// Log before the docker config is added: it holds registry credentials.
	data, err := yaml.Marshal(res)
	logboek.Context(ctx).Debug().LogF("GetBundleServiceValues result (err=%s):\n%s\n", err, data)

	if opts.SetDockerConfigJsonValue {
		if err := writeDockerConfigJsonValue(ctx, res, opts.DockerConfigPath); err != nil {
			return nil, fmt.Errorf("error writing docker config value: %w", err)
		}
	}

	return res, nil
}

func writeDockerConfigJsonValue(ctx context.Context, values map[string]interface{}, dockerConfigPath string) error {
	if dockerConfigPath == "" {
		dockerConfigPath = filepath.Join(os.Getenv("HOME"), ".docker")
	}
	configJsonPath := filepath.Join(dockerConfigPath, "config.json")

	if _, err := os.Stat(configJsonPath); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("error accessing %q: %w", configJsonPath, err)
	}

	if data, err := ioutil.ReadFile(configJsonPath); err != nil {
		return fmt.Errorf("error reading %q: %w", configJsonPath, err)
	} else {
		dockerConfigBase64 := base64.StdEncoding.EncodeToString(data)
		values["dockerconfigjson"] = dockerConfigBase64

		if globalValues, ok := values["global"].(map[string]interface{}); !ok {
			return fmt.Errorf("set .Values.global.werf.dockerconfigjson: expected map at .Values.global, got %T", values["global"])
		} else if werfValues, ok := globalValues["werf"].(map[string]interface{}); !ok {
			return fmt.Errorf("set .Values.global.werf.dockerconfigjson: expected map at .Values.global.werf, got %T", globalValues["werf"])
		} else {
			werfValues["dockerconfigjson"] = dockerConfigBase64
		}
	}

	logboek.Context(ctx).Default().LogF("NOTE: ### --set-docker-config-json-value option has been specified ###\n")
	logboek.Context(ctx).Default().LogF("NOTE:\n")
	logboek.Context(ctx).Default().LogF("NOTE: Werf sets .Values.dockerconfigjson with the current docker config content %q with --set-docker-config-json-value option.\n", configJsonPath)
	logboek.Context(ctx).Default().LogF("NOTE: This docker config may contain temporal login credentials created using temporal short-lived token (CI_JOB_TOKEN for example),\n")
	logboek.Context(ctx).Default().LogF("NOTE: and in such case should not be used as imagePullSecrets.\n")

	return nil
}

func exposeLegacyValuesGlobalEnv() bool {
	return util.GetBoolEnvironmentDefaultFalse("WERF_LEGACY_VALUES_GLOBAL_ENV")
}

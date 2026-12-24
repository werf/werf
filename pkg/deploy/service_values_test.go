package deploy

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/logboek"
	"github.com/werf/logboek/pkg/level"
)

var _ = ginkgo.Describe("service values with the docker config", func() {
	ginkgo.DescribeTable("passes the docker config to the chart without logging it",
		func(ctx ginkgo.SpecContext, resultHeader string, get func(context.Context, ServiceValuesOptions) (map[string]interface{}, error)) {
			dockerConfigDir := ginkgo.GinkgoT().TempDir()
			dockerConfig := []byte(`{"auths":{"registry.example":{"auth":"dXNlcjpwYXNzd29yZA=="}}}`)
			gomega.Expect(os.WriteFile(filepath.Join(dockerConfigDir, "config.json"), dockerConfig, 0o600)).To(gomega.Succeed())

			var output bytes.Buffer
			logger := logboek.NewLogger(&output, &output)
			logger.SetAcceptedLevel(level.Debug)

			commitDate := time.Unix(0, 0)
			values, err := get(logboek.NewContext(ctx, logger), ServiceValuesOptions{
				Namespace:                "test-namespace",
				CommitDate:               &commitDate,
				SetDockerConfigJsonValue: true,
				DockerConfigPath:         dockerConfigDir,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			encoded := base64.StdEncoding.EncodeToString(dockerConfig)
			gomega.Expect(values).To(gomega.HaveKeyWithValue("dockerconfigjson", encoded))
			gomega.Expect(values).To(gomega.HaveKeyWithValue("global", gomega.HaveKeyWithValue("werf", gomega.HaveKeyWithValue("dockerconfigjson", encoded))))

			gomega.Expect(output.String()).To(gomega.ContainSubstring(resultHeader))
			gomega.Expect(output.String()).To(gomega.ContainSubstring("namespace: test-namespace"))
			gomega.Expect(output.String()).NotTo(gomega.ContainSubstring("dockerconfigjson: "))
		},
		ginkgo.Entry("chart", "GetServiceValues result", func(ctx context.Context, opts ServiceValuesOptions) (map[string]interface{}, error) {
			return GetServiceValues(ctx, "project", "registry.example/project", nil, opts)
		}),
		ginkgo.Entry("bundle", "GetBundleServiceValues result", GetBundleServiceValues),
	)
})

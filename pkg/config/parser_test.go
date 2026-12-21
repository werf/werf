package config

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const validConfigContent = `project: test-project
configVersion: 1
---
image: app
from: alpine:3.20
`

var _ = Describe("werf config source file path", func() {
	DescribeTable("is kept in the loaded config",
		func(ctx SpecContext, files map[string]string, customWerfConfigRelPath, expectedConfigPath string) {
			configPath, werfConfig, err := getWerfConfigFromProjectRepo(ctx, files, customWerfConfigRelPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(configPath).To(Equal(expectedConfigPath))
			Expect(werfConfig.SourceFilePath).To(Equal(expectedConfigPath))
		},
		Entry("default config", map[string]string{"werf.yaml": validConfigContent}, "", "werf.yaml"),
		Entry("custom config",
			map[string]string{"werf.yaml": validConfigContent, "another.werf.yaml": validConfigContent},
			"another.werf.yaml", "another.werf.yaml"),
	)

	DescribeTable("is reported in load errors",
		func(ctx SpecContext, files map[string]string, customWerfConfigRelPath, expectedConfigPath string) {
			_, _, err := getWerfConfigFromProjectRepo(ctx, files, customWerfConfigRelPath)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(HavePrefix(expectedConfigPath + ":"))
		},
		Entry("unknown field in the default config",
			map[string]string{"werf.yaml": validConfigContent + "unknownField: true\n"},
			"", "werf.yaml"),
		Entry("unknown field in the custom config",
			map[string]string{
				"werf.yaml":         validConfigContent,
				"another.werf.yaml": validConfigContent + "unknownField: true\n",
			},
			"another.werf.yaml", "another.werf.yaml"),
		Entry("invalid yaml in the custom config",
			map[string]string{
				"werf.yaml":         validConfigContent,
				"another.werf.yaml": validConfigContent + "  invalidIndent: true\n",
			},
			"another.werf.yaml", "another.werf.yaml"),
		Entry("template parse error in the custom config",
			map[string]string{
				"werf.yaml":         validConfigContent,
				"another.werf.yaml": validConfigContent + "{{ noSuchTemplateFunction }}\n",
			},
			"another.werf.yaml", "another.werf.yaml"),
		Entry("template execute error in the custom config",
			map[string]string{
				"werf.yaml":         validConfigContent,
				"another.werf.yaml": validConfigContent + "{{ .Env.NoSuchField }}\n",
			},
			"another.werf.yaml", "another.werf.yaml"),
	)

	It("keeps the rendered config file path and the failing lines in config errors", func(ctx SpecContext) {
		_, _, err := getWerfConfigFromProjectRepo(ctx, map[string]string{
			"werf.yaml":         validConfigContent,
			"another.werf.yaml": validConfigContent + "unknownField: true\n",
		}, "another.werf.yaml")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("config-render-"))
		Expect(err.Error()).To(ContainSubstring("unknownField"))
	})

	DescribeTable("rejects null list items with config errors instead of panicking",
		func(yamlInput, expectedErrSubstring string) {
			_, err := parseRenderedWerfConfigForFuzz(yamlInput)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(expectedErrSubstring))
		},
		Entry("dockerfile image with null dependency item",
			"image: app\ndockerfile: Dockerfile\ndependencies:\n-\n",
			"dependency item cannot be empty!"),
		Entry("dockerfile image with null dependency import item",
			"image: base\nfrom: alpine:3.20\n---\nimage: app\ndockerfile: Dockerfile\ndependencies:\n- from: base\n  imports:\n  -\n",
			"dependency import item cannot be empty!"),
		Entry("stapel image with null import item",
			"image: app\nfrom: alpine:3.20\nimport:\n-\n",
			"import item cannot be empty!"),
		Entry("stapel image with null dependency item",
			"image: app\nfrom: alpine:3.20\ndependencies:\n-\n",
			"dependency item cannot be empty!"),
		Entry("stapel image with null git item",
			"image: app\nfrom: alpine:3.20\ngit:\n-\n",
			"git item cannot be empty!"),
		Entry("stapel image with null mount item",
			"image: app\nfrom: alpine:3.20\nmount:\n-\n",
			"mount item cannot be empty!"),
		Entry("stapel image with null secret item",
			"image: app\nfrom: alpine:3.20\nsecrets:\n-\n",
			"secret item cannot be empty!"),
		Entry("meta cleanup with null keepPolicy item",
			"configVersion: 1\nproject: demo\ncleanup:\n  keepPolicies:\n  -\n",
			"cleanup keep policy cannot be empty!"),
	)

	DescribeTable("does not panic on nameless dockerfile document with dependencies",
		func(yamlInput string) {
			Expect(func() {
				_, _ = parseRenderedWerfConfigForFuzz(yamlInput)
			}).NotTo(Panic())
		},
		Entry("null dependency item", "dockerfile:\ndependencies:\n-\n"),
		Entry("missing dependency target", "dockerfile: Dockerfile\ndependencies:\n- from: missing\n"),
	)

	DescribeTable("rejects nondeterministic template functions in fuzz renderer",
		func(ctx SpecContext, tmpl string) {
			_, err := renderWerfConfigTemplateForFuzz(ctx, tmpl, false)
			Expect(err).To(HaveOccurred())
		},
		Entry("randInt", `{{ randInt 1 100 }}`),
		Entry("now", `{{ now }}`),
		Entry("keys", `{{ keys (dict "a" 1 "b" 2) }}`),
		Entry("values", `{{ values (dict "a" 1 "b" 2) }}`),
	)
})

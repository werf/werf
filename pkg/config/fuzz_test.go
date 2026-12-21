package config

import (
	"context"
	"testing"
)

func FuzzParseWerfConfigYAML(f *testing.F) {
	pinWerfConfigFuzzEnv(f)
	addWerfConfigFixtureSeeds(f,
		"testdata/seeds/complex.yaml",
		"testdata/seeds/manifest_annotations.yaml",
		"testdata/seeds/secrets.yaml",
	)
	f.Add("configVersion: 1\nproject: demo\n---\nimage: app\nfrom: alpine:3.20\n")

	f.Fuzz(func(t *testing.T, rendered string) {
		if len(rendered) > 64*1024 {
			return
		}
		_, _ = parseRenderedWerfConfigForFuzz(rendered)
	})
}

func FuzzRenderAndParseWerfConfig(f *testing.F) {
	pinWerfConfigFuzzEnv(f)
	addWerfConfigFixtureSeeds(f,
		"testdata/seeds/render.yaml",
		"testdata/seeds/cleanup.yaml",
		"testdata/seeds/complex.yaml",
	)
	f.Add("configVersion: 1\nproject: {{ .Env }}\n---\nimage: app\nfrom: alpine:3.20\n")

	f.Fuzz(func(t *testing.T, rawTemplate string) {
		if len(rawTemplate) > 16*1024 {
			return
		}
		rendered, err := renderWerfConfigTemplateForFuzz(context.Background(), rawTemplate, false)
		if err != nil {
			return
		}
		if len(rendered) > 64*1024 {
			return
		}
		_, _ = parseRenderedWerfConfigForFuzz(rendered)
	})
}

package config

import (
	"context"
	"os"
	"testing"
)

func addGiterminismFixtureSeeds(f *testing.F, paths ...string) {
	f.Helper()
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			f.Fatalf("read seed fixture %s: %v", p, err)
		}
		f.Add(data)
	}
}

func FuzzNewGiterminismConfig(f *testing.F) {
	addGiterminismFixtureSeeds(f,
		"testdata/seeds/basic.yaml",
		"testdata/seeds/secrets.yaml",
		"testdata/seeds/dockerfile_context.yaml",
	)
	f.Add([]byte("giterminismConfigVersion: 1\ncli:\n  allowCustomTags: true\nconfig:\n  goTemplateRendering:\n    allowEnvVariables:\n      - /WERF_.*/\n      - /\n"))

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64*1024 {
			return
		}
		cfg, err := NewConfig(context.Background(), fakeFileReader{
			exist: true,
			data:  raw,
		}, "werf-giterminism.yaml")
		if err != nil {
			return
		}
		_, _ = cfg.IsConfigGoTemplateRenderingEnvNameAccepted("WERF_ENV")
		_, _ = cfg.IsConfigGoTemplateRenderingEnvNameAccepted("/")
		_ = cfg.IsCustomTagsAccepted()
		_ = cfg.IsUncommittedConfigAccepted()
		_ = cfg.IsConfigStapelFromLatestAccepted()
		_ = cfg.IsConfigStapelGitBranchAccepted()
		_ = cfg.IsConfigStapelMountBuildDirAccepted()
		_ = cfg.IsConfigSecretEnvAccepted("SECRET_ENV")
		_ = cfg.IsConfigSecretValueAccepted("secret-id")
		_ = cfg.IsUpdateIncludesAccepted()
	})
}

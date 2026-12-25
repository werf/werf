package frontend_test

import (
	"os"
	"testing"

	"github.com/werf/werf/v3/pkg/dockerfile"
	"github.com/werf/werf/v3/pkg/dockerfile/frontend"
)

func addDockerfileFixtureSeeds(f *testing.F, paths ...string) {
	f.Helper()
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			f.Fatalf("read seed fixture %s: %v", p, err)
		}
		f.Add(data, "")
	}
}

func FuzzParseDockerfileWithBuildkit(f *testing.F) {
	addDockerfileFixtureSeeds(f,
		"testdata/seeds/complex.Dockerfile",
		"testdata/seeds/heredoc.Dockerfile",
		"testdata/seeds/run_mount.Dockerfile",
		"testdata/seeds/dependencies.Dockerfile",
	)
	f.Add([]byte("FROM alpine:3.20 AS app\nARG FOO=bar\nRUN echo $FOO\n"), "linux/amd64")

	f.Fuzz(func(t *testing.T, raw []byte, targetPlatform string) {
		if len(raw) > 64*1024 || len(targetPlatform) > 128 {
			return
		}
		df, err := frontend.ParseDockerfileWithBuildkit("Dockerfile", raw, "app", dockerfile.DockerfileOptions{
			TargetPlatform: targetPlatform,
			BuildArgs: map[string]string{
				"CHANGED_ARG": "fuzz-val",
			},
			DependenciesArgsKeys: []string{
				"STAPEL_SHELL_IMAGE_NAME",
				"BASE_STAPEL_IMAGE_NAME",
			},
		})
		if err != nil {
			return
		}
		if _, err := df.GetTargetStage(); err != nil {
			t.Fatalf("parsed dockerfile with default target must have a target stage: %v", err)
		}
	})
}

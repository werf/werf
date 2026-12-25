package stage

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/config"
)

var _ = Describe("ImageSpecStage dependencies with manifest annotations", func() {
	dependencies := func(annotations map[string]string) string {
		stage := &ImageSpecStage{imageSpec: &config.ImageSpec{ManifestAnnotations: annotations}}
		hash, err := stage.GetDependencies(context.Background(), nil, nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		return hash
	}

	It("keeps the dependency key of an image without annotations", func() {
		stage := &ImageSpecStage{imageSpec: &config.ImageSpec{
			Author:                  "golden-author",
			ClearHistory:            true,
			KeepEssentialWerfLabels: true,
			RemoveLabels:            []string{"drop-me", "/^tmp-.*$/"},
			RemoveVolumes:           []string{"/cache"},
			RemoveEnv:               []string{"DEBUG"},
			ClearCmd:                true,
			ClearUser:               true,
			Volumes:                 []string{"/data", "/logs"},
			Labels:                  map[string]string{"app": "golden", "tier": "backend"},
			Env:                     map[string]string{"PATH": "/usr/bin", "MODE": "prod"},
			User:                    "app",
			Cmd:                     []string{"serve", "--port", "8080"},
			Entrypoint:              []string{"/entrypoint.sh"},
			WorkingDir:              "/srv",
			StopSignal:              "SIGTERM",
			Expose:                  []string{"8080", "9090"},
		}}
		hash, err := stage.GetDependencies(context.Background(), nil, nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(hash).To(Equal("f52490db7374f492f490d6b47fb86c014dd4b490c32f3ee1e7dfc1093e66f153"))
	})

	It("keeps the dependency key when annotations are empty", func() {
		Expect(dependencies(map[string]string{})).To(Equal(dependencies(nil)))
	})

	It("ignores the order of annotation pairs", func() {
		Expect(dependencies(map[string]string{"a": "1", "b": "2"})).
			To(Equal(dependencies(map[string]string{"b": "2", "a": "1"})))
	})

	It("changes the key when a value changes", func() {
		Expect(dependencies(map[string]string{"a": "1"})).NotTo(Equal(dependencies(map[string]string{"a": "2"})))
	})

	It("changes the key when a pair is added", func() {
		Expect(dependencies(map[string]string{"a": "1"})).NotTo(Equal(dependencies(map[string]string{"a": "1", "b": ""})))
	})

	It("does not confuse a key boundary with a value boundary", func() {
		Expect(dependencies(map[string]string{"a=b": "c"})).NotTo(Equal(dependencies(map[string]string{"a": "b=c"})))
	})
})

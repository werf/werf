package config

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"gopkg.in/yaml.v2"
)

var _ = ginkgo.Describe("imageSpec.manifest.annotations directive conversion", func() {
	ginkgo.It("reads scalar annotations as strings", func() {
		data := []byte(`
imageSpec:
  manifest:
    annotations:
      com.example.channel: pilot
      com.example.empty: ""
      com.example.count: 3
      com.example.enabled: true
`)
		raw := rawImageFromDockerfile{doc: &doc{Content: data}}
		gomega.Expect(yaml.UnmarshalStrict(data, &raw)).To(gomega.Succeed())

		gomega.Expect(raw.RawImageSpec.toDirective().ManifestAnnotations).To(gomega.Equal(map[string]string{
			"com.example.channel": "pilot",
			"com.example.empty":   "",
			"com.example.count":   "3",
			"com.example.enabled": "true",
		}))
	})

	ginkgo.It("leaves annotations unset without the manifest directive", func() {
		gomega.Expect((&rawImageSpec{}).toDirective().ManifestAnnotations).To(gomega.BeNil())
	})
})

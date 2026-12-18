package config

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("imageSpec.manifest.annotations directive conversion", func() {
	It("passes annotations, including empty values, into the image spec", func() {
		raw := &rawImageSpec{Manifest: &rawImageSpecManifest{Annotations: map[string]interface{}{
			"com.example.channel": "pilot",
			"com.example.empty":   "",
		}}}

		Expect(raw.toDirective().ManifestAnnotations).To(Equal(map[string]string{
			"com.example.channel": "pilot",
			"com.example.empty":   "",
		}))
	})

	It("leaves annotations unset without the manifest directive", func() {
		Expect((&rawImageSpec{}).toDirective().ManifestAnnotations).To(BeNil())
	})
})

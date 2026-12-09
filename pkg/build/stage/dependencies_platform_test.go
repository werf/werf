package stage

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/config"
)

var _ = Describe("import target platform variables", func() {
	newImport := func(add, to string) *config.Import {
		return &config.Import{From: "tool", Platform: "linux/amd64", Export: &config.Export{ExportBase: &config.ExportBase{Add: add, To: to}}}
	}

	DescribeTable("resolveImportsTargetPlatformVars substitutes the importing image platform",
		func(targetPlatform, add, to, expectedAdd, expectedTo string) {
			imp := newImport(add, to)

			resolved := resolveImportsTargetPlatformVars([]*config.Import{imp}, targetPlatform)

			Expect(resolved).To(HaveLen(1))
			Expect(resolved[0].Add).To(Equal(expectedAdd))
			Expect(resolved[0].To).To(Equal(expectedTo))
			Expect(resolved[0].Platform).To(Equal("linux/amd64"))
			Expect(imp.Add).To(Equal(add))
			Expect(imp.To).To(Equal(to))
		},
		Entry("os and arch in add", "darwin/arm64", "/out/tool-${TARGETOS}-${TARGETARCH}", "/tool", "/out/tool-darwin-arm64", "/tool"),
		Entry("variant and platform in add and to", "linux/arm/v7", "/out/${TARGETPLATFORM}/tool", "/bin/tool-${TARGETVARIANT}", "/out/linux/arm/v7/tool", "/bin/tool-v7"),
		Entry("paths without variables are kept", "linux/amd64", "/out/tool", "/tool", "/out/tool", "/tool"),
	)

	It("gives each platform's import its own id and digest", func() {
		imp := newImport("/out/tool-${TARGETOS}-${TARGETARCH}", "/tool")

		amd64 := resolveImportsTargetPlatformVars([]*config.Import{imp}, "linux/amd64")[0]
		darwin := resolveImportsTargetPlatformVars([]*config.Import{imp}, "darwin/arm64")[0]

		Expect(getImportID(amd64)).NotTo(Equal(getImportID(darwin)))
	})

	It("keeps the import id of an import without platform unchanged", func() {
		imp := newImport("/out/tool", "/tool")
		withoutPlatform := *imp
		withoutPlatform.Platform = ""

		Expect(getImportID(&withoutPlatform)).NotTo(Equal(getImportID(imp)))
		Expect(getImportID(&withoutPlatform)).To(Equal(legacyImportID(&withoutPlatform)))
	})

	DescribeTable("importSourcePlatform",
		func(importPlatform, targetPlatform, expected string) {
			Expect(importSourcePlatform(&config.Import{Platform: importPlatform}, targetPlatform)).To(Equal(expected))
		},
		Entry("explicit import platform wins", "linux/amd64", "darwin/arm64", "linux/amd64"),
		Entry("defaults to the importing image platform", "", "linux/arm64", "linux/arm64"),
	)
})

func legacyImportID(importElm *config.Import) string {
	return util.Sha256Hash(
		"ImageName", importElm.From,
		"After", importElm.After,
		"Before", importElm.Before,
		"Add", importElm.Add,
		"To", importElm.To,
		"Group", importElm.Group,
		"Owner", importElm.Owner,
		"IncludePaths", strings.Join(importElm.IncludePaths, "///"),
		"ExcludePaths", strings.Join(importElm.ExcludePaths, "///"),
	)
}

package includes

import (
	"context"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ GiterminismManagerFileReader = includesConfigReader{}

type includesConfigReader struct {
	GiterminismManagerFileReader
	data string
}

func (r includesConfigReader) ReadIncludesConfig(context.Context, string) ([]byte, error) {
	return []byte(r.data), nil
}

var _ = ginkgo.DescribeTable("invalid includes config error names the include and hides the password",
	func(ctx ginkgo.SpecContext, data, expected string) {
		_, err := parseConfig(ctx, includesConfigReader{data: data}, "werf-includes.yaml")
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(expected)))
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("https://example.com/repo"))
		gomega.Expect(err.Error()).NotTo(gomega.ContainSubstring("topsecret"))
	},
	ginkgo.Entry("two password sources", `
includes:
- git: https://example.com/repo
  basicAuth: {username: user, password: {env: PASSWORD, value: topsecret}}
`, "specify only env or src or plain"),
	ginkgo.Entry("no username", `
includes:
- git: https://example.com/repo
  basicAuth: {password: {value: topsecret}}
`, "username should be specified"),
	ginkgo.Entry("an error unrelated to the password", `
includes:
- git: https://example.com/repo
  basicAuth: {username: user, password: {value: topsecret}}
`, "`add` field is required"),
)

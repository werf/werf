package ci_env

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var _ = ginkgo.DescribeTable("exports a variable in the syntax of the selected shell",
	func(shell, expected string) {
		oldShell := cmdData.Shell
		ginkgo.DeferCleanup(func() { cmdData.Shell = oldShell })
		cmdData.Shell = shell

		gomega.Expect(envLine("WERF_ENV", "a&b")).To(gomega.Equal(expected))
	},
	ginkgo.Entry("cmdexe", "cmdexe", `set "WERF_ENV=a&b"`),
	ginkgo.Entry("powershell", "powershell", `$Env:WERF_ENV = "a&b"`),
	ginkgo.Entry("unix shell by default", "", `export WERF_ENV="a&b"`),
)

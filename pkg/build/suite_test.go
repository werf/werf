package build

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/werf"
)

func TestBuild(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Build Suite")
}

// Specs reach werf.HostLocker through the manifest cache. Ginkgo runs plain Go tests,
// which also initialize werf, only on the first parallel process, so the other processes
// must not depend on them.
//
// Specs must not call werf.Init themselves: Ginkgo removes a spec's temp dir after the spec,
// and werf would keep using it as the tmp dir in every later spec of the process.
var _ = BeforeSuite(func() {
	Expect(werf.Init(GinkgoT().TempDir(), "")).To(Succeed())
})

package login

import (
	"net/http"
	"sync/atomic"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

func basicRegistry(expected ...[2]string) http.HandlerFunc {
	var accepted atomic.Int32
	ginkgo.DeferCleanup(func() {
		gomega.Expect(int(accepted.Load())).To(gomega.Equal(len(expected)))
	})
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/" {
			http.NotFound(w, r)
			return
		}
		user, password, ok := r.BasicAuth()
		i := int(accepted.Load())
		if !ok || i >= len(expected) || expected[i] != [2]string{user, password} {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		accepted.Add(1)
	}
}

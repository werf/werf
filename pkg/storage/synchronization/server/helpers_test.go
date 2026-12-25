package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/distributed_locker"
)

func post(url, body string, response any) int {
	ginkgo.GinkgoHelper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	defer resp.Body.Close()
	if response != nil {
		gomega.Expect(json.NewDecoder(resp.Body).Decode(response)).To(gomega.Succeed())
	}
	return resp.StatusCode
}

type lockerBackendStub struct {
	calls []string
}

var _ distributed_locker.DistributedLockerBackend = (*lockerBackendStub)(nil)

func (b *lockerBackendStub) Acquire(lockName string, _ distributed_locker.AcquireOptions) (lockgate.LockHandle, error) {
	b.calls = append(b.calls, "acquire "+lockName)
	return lockgate.LockHandle{UUID: "uuid", LockName: lockName}, nil
}

func (b *lockerBackendStub) RenewLease(handle lockgate.LockHandle) error {
	b.calls = append(b.calls, "renew "+handle.LockName)
	return nil
}

func (b *lockerBackendStub) Release(handle lockgate.LockHandle) error {
	b.calls = append(b.calls, "release "+handle.LockName)
	return nil
}

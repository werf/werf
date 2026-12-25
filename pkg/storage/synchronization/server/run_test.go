package server

import (
	"context"
	"net"
	"net/http"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/lockgate/pkg/distributed_locker"
	"github.com/werf/lockgate/pkg/distributed_locker/optimistic_locking_store"
)

var _ = ginkgo.Describe("Run", func() {
	ginkgo.It("finishes the request in flight and returns once the context is done", func(specCtx ginkgo.SpecContext) {
		ctx, cancel := context.WithCancel(specCtx)
		defer cancel()

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		host, port, err := net.SplitHostPort(listener.Addr().String())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(listener.Close()).To(gomega.Succeed())
		url := "http://" + net.JoinHostPort(host, port)

		requestStarted, finishRequest := make(chan struct{}), make(chan struct{})
		runErr := make(chan error, 1)
		go func() {
			runErr <- Run(ctx, host, port, func(string) (distributed_locker.DistributedLockerBackend, error) {
				close(requestStarted)
				<-finishRequest
				return distributed_locker.NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore()), nil
			})
		}()

		health := func() error {
			resp, err := http.Get(url + "/health")
			if err != nil {
				return err
			}
			return resp.Body.Close()
		}
		gomega.Eventually(health, "10s").Should(gomega.Succeed())

		acquireErr := make(chan error, 1)
		go func() {
			_, err := distributed_locker.NewHttpBackend(url+"/client/locker").Acquire("lock", distributed_locker.AcquireOptions{})
			acquireErr <- err
		}()
		gomega.Eventually(requestStarted, "10s").Should(gomega.BeClosed())

		cancel()
		gomega.Eventually(health, "5s").ShouldNot(gomega.Succeed())
		gomega.Expect(runErr).NotTo(gomega.Receive())

		close(finishRequest)
		gomega.Eventually(acquireErr, "5s").Should(gomega.Receive(gomega.Succeed()))
		gomega.Eventually(runErr, "5s").Should(gomega.Receive(gomega.Succeed()))
	})

	ginkgo.It("fails when the address is already in use", func(ctx ginkgo.SpecContext) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(listener.Close)
		host, port, err := net.SplitHostPort(listener.Addr().String())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Expect(Run(ctx, host, port, nil)).To(gomega.MatchError(gomega.ContainSubstring("address already in use")))
	})
})

//go:build linux
// +build linux

package buildah

import (
	"errors"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"go.podman.io/storage"
)

var _ = ginkgo.DescribeTable("a pull is repeated only when a reused layer has disappeared",
	func(ctx ginkgo.SpecContext, pullErr error, failures, expectedPulls int, expectedErr error) {
		var pulls int
		err := retryOnLayerUnknown(ctx, time.Millisecond, func() error {
			pulls++
			if pulls <= failures {
				return pullErr
			}
			return nil
		})

		if expectedErr != nil {
			gomega.Expect(err).To(gomega.MatchError(expectedErr))
		} else {
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		}
		gomega.Expect(pulls).To(gomega.Equal(expectedPulls))
	},
	ginkgo.Entry("successful pull", nil, 0, 1, nil),
	ginkgo.Entry("layer removed during the pull", fmt.Errorf("creating image: %w", storage.ErrLayerUnknown), 1, 2, nil),
	ginkgo.Entry("layer keeps disappearing", storage.ErrLayerUnknown, MaxPullPushRetries+1, MaxPullPushRetries+1, storage.ErrLayerUnknown),
	ginkgo.Entry("any other error", errUnrelatedPull, 1, 1, errUnrelatedPull),
)

var errUnrelatedPull = errors.New("manifest unknown")

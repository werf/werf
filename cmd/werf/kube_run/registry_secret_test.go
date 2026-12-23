package kube_run

import (
	"errors"
	"fmt"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.podman.io/image/v5/docker/reference"
	imgtypes "go.podman.io/image/v5/types"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/werf/nelm/v2/pkg/kube"
)

type staticClientFactory struct {
	kube.ClientFactorier
	client kubernetes.Interface
}

func (f staticClientFactory) Static() kubernetes.Interface { return f.client }

var _ = ginkgo.Describe("Registry pull secret", func() {
	ginkgo.It("does not expose registry credentials when the secret cannot be created", func(ctx ginkgo.SpecContext) {
		oldCmdData, oldDryRun := cmdData, commonCmdData.DryRun
		ginkgo.DeferCleanup(func() { cmdData, commonCmdData.DryRun = oldCmdData, oldDryRun })
		cmdData.registryCredsFound = true
		commonCmdData.DryRun = lo.ToPtr(false)

		errDenied := errors.New("denied by quota")
		client := fake.NewClientset()
		var sent runtime.Object
		client.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
			sent = action.(k8stesting.CreateAction).GetObject()
			return true, nil, errDenied
		})

		ref, err := reference.ParseNormalizedNamed("registry.example/app")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		err = createDockerRegistrySecret(ctx, "pull-secret", "test-namespace", ref, imgtypes.DockerAuthConfig{Username: "user", Password: "password"}, staticClientFactory{client: client})
		gomega.Expect(err).To(gomega.MatchError(errDenied))
		gomega.Expect(fmt.Sprint(sent)).To(gomega.ContainSubstring(".dockerconfigjson"))
		gomega.Expect(err).To(gomega.MatchError("error creating secret test-namespace/pull-secret: denied by quota"))
	})
})

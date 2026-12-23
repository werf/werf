package kube_run

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	"github.com/samber/lo"
	"go.podman.io/image/v5/docker/reference"
	imgtypes "go.podman.io/image/v5/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	testNamespace = "test-namespace"
	testPod       = "test-pod"
)

func resetCmdData() {
	oldCmdData, oldDryRun, oldDockerConfig := cmdData, commonCmdData.DryRun, commonCmdData.DockerConfig
	ginkgo.DeferCleanup(func() {
		cmdData, commonCmdData.DryRun, commonCmdData.DockerConfig = oldCmdData, oldDryRun, oldDockerConfig
	})
	cmdData = cmdDataType{}
	commonCmdData.DryRun = lo.ToPtr(false)
	commonCmdData.DockerConfig = lo.ToPtr("")
}

var _ = ginkgo.Describe("Pod setup", func() {
	ginkgo.BeforeEach(func() {
		clearListEnv()
		resetCmdData()
	})

	ginkgo.DescribeTable("resolves --copy-from paths", func(raw, expectedSrc, expectedDst string) {
		dir := lo.Must(filepath.EvalSymlinks(ginkgo.GinkgoT().TempDir()))
		ginkgo.GinkgoT().Chdir(dir)
		cmdData.CopyFrom = []string{raw}

		gomega.Expect(validateCopyFrom()).To(gomega.Succeed())
		gomega.Expect(getCopyFrom()).To(gomega.Equal([]copyFromTo{{Src: expectedSrc, Dst: filepath.Join(dir, expectedDst)}}))
	},
		ginkgo.Entry("into a named file", "/app/report.xml:out/result.xml", "/app/report.xml", "out/result.xml"),
		ginkgo.Entry("into the current directory, keeping the name", "/app/report.xml:.", "/app/report.xml", "report.xml"),
		ginkgo.Entry("with an unclean pod path", "/app/../app//reports/:reports", "/app/reports", "reports"),
	)

	ginkgo.It("resolves --copy-to paths", func() {
		dir := lo.Must(filepath.EvalSymlinks(ginkgo.GinkgoT().TempDir()))
		ginkgo.GinkgoT().Chdir(dir)
		cmdData.CopyTo = []string{"config.yaml:/etc//app/config.yaml", "data:/data/"}

		gomega.Expect(validateCopyTo()).To(gomega.Succeed())
		gomega.Expect(getCopyTo()).To(gomega.Equal([]copyFromTo{
			{Src: filepath.Join(dir, "config.yaml"), Dst: "/etc/app/config.yaml"},
			{Src: filepath.Join(dir, "data"), Dst: "/data"},
		}))
	})

	ginkgo.It("merges werf settings into user overrides", func() {
		cmdData.AutoPullSecret = true
		cmdData.registryCredsFound = true
		overrides := templateOverrides(`{
			"metadata": {"annotations": {"shared": "user"}, "labels": {"user": "label"}},
			"spec": {
				"imagePullSecrets": [{"name": "user-secret"}],
				"containers": [
					{"name": "sidecar", "image": "sidecar:1"},
					{"name": "%container_name%", "image": "%container_image%", "env": [{"name": "POD", "value": "%pod_name%"}]}
				]
			}
		}`, map[string]string{
			"%pod_name%":        testPod,
			"%container_name%":  testPod,
			"%container_image%": "app:1",
		})

		data, err := generateOverrides(testPod, "pull-secret", overrides, map[string]string{"shared": "werf", "werf": "annotation"}, map[string]string{"werf": "label"})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		var pod corev1.Pod
		gomega.Expect(json.Unmarshal(data, &pod)).To(gomega.Succeed())
		gomega.Expect(pod.Annotations).To(gomega.Equal(map[string]string{"shared": "user", "werf": "annotation"}))
		gomega.Expect(pod.Labels).To(gomega.Equal(map[string]string{"user": "label", "werf": "label"}))
		gomega.Expect(pod.Spec.ImagePullSecrets).To(gomega.Equal([]corev1.LocalObjectReference{{Name: "user-secret"}, {Name: "pull-secret"}}))
		gomega.Expect(pod.Spec.Containers).To(gomega.HaveLen(2))
		gomega.Expect(pod.Spec.Containers[0]).To(gomega.Equal(corev1.Container{Name: "sidecar", Image: "sidecar:1"}))
		gomega.Expect(pod.Spec.Containers[1].Name).To(gomega.Equal(testPod))
		gomega.Expect(pod.Spec.Containers[1].Image).To(gomega.Equal("app:1"))
		gomega.Expect(pod.Spec.Containers[1].Env).To(gomega.Equal([]corev1.EnvVar{{Name: "POD", Value: testPod}}))
		gomega.Expect(pod.Spec.Containers[1].Command).To(gomega.Equal([]string{"sh", "-euc"}))
	})

	ginkgo.DescribeTable("creates a pull secret from the docker config", func(ctx ginkgo.SpecContext, dockerConfig, expectedSecret string) {
		dir := ginkgo.GinkgoT().TempDir()
		gomega.Expect(os.WriteFile(filepath.Join(dir, "config.json"), []byte(dockerConfig), 0o600)).To(gomega.Succeed())
		commonCmdData.DockerConfig = &dir

		ref, authConfig, err := getDockerConfigCredentials("registry.example/group/app:tag")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		cmdData.registryCredsFound = authConfig != imgtypes.DockerAuthConfig{}

		client := fake.NewClientset()
		gomega.Expect(createDockerRegistrySecret(ctx, testPod, testNamespace, ref, authConfig, staticClientFactory{client: client})).To(gomega.Succeed())

		secrets, err := client.CoreV1().Secrets(testNamespace).List(ctx, metav1.ListOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		if expectedSecret == "" {
			gomega.Expect(secrets.Items).To(gomega.BeEmpty())
			return
		}
		gomega.Expect(secrets.Items).To(gomega.HaveLen(1))
		gomega.Expect(secrets.Items[0].Name).To(gomega.Equal(testPod))
		gomega.Expect(secrets.Items[0].Type).To(gomega.Equal(corev1.SecretTypeDockerConfigJson))
		gomega.Expect(secrets.Items[0].Data[corev1.DockerConfigJsonKey]).To(gomega.MatchJSON(expectedSecret))
	},
		ginkgo.Entry("with a password",
			`{"auths": {"registry.example": {"auth": "dXNlcjpwYXNzd29yZA=="}, "other.example": {"auth": "b3RoZXI6b3RoZXI="}}}`,
			`{"auths": {"registry.example/group/app": {"auth": "dXNlcjpwYXNzd29yZA=="}}}`,
		),
		ginkgo.Entry("with an identity token",
			`{"auths": {"registry.example": {"auth": "dXNlcjo=", "identitytoken": "token"}}}`,
			`{"auths": {"registry.example/group/app": {"identitytoken": "token"}}}`,
		),
		ginkgo.Entry("without credentials for the registry",
			`{"auths": {"other.example": {"auth": "b3RoZXI6b3RoZXI="}}}`,
			"",
		),
	)

	ginkgo.DescribeTable("cleans up only what it is asked to", func(ctx ginkgo.SpecContext, data cmdDataType, expectPod, expectSecret, expectNamespace bool) {
		cmdData = data
		cmdData.AutoPullSecret = true

		client := fake.NewClientset(
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: testNamespace}},
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace}},
		)
		factory := staticClientFactory{client: client}
		gomega.Expect(createNamespace(ctx, testNamespace, factory)).To(gomega.Succeed())
		gomega.Expect(createNamespace(ctx, testNamespace, factory)).To(gomega.Succeed())
		ref := lo.Must(reference.ParseNormalizedNamed("registry.example/app"))
		gomega.Expect(createDockerRegistrySecret(ctx, testPod, testNamespace, ref, imgtypes.DockerAuthConfig{Username: "user", Password: "password"}, factory)).To(gomega.Succeed())

		cleanupResources(ctx, testPod, testPod, testNamespace, factory)

		pods := lo.Must(client.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{}))
		podNames := lo.Map(pods.Items, func(pod corev1.Pod, _ int) string { return pod.Name })
		gomega.Expect(podNames).To(gomega.ConsistOf(lo.Ternary(expectPod, []string{"other", testPod}, []string{"other"})))
		gomega.Expect(lo.Must(client.CoreV1().Secrets(testNamespace).List(ctx, metav1.ListOptions{})).Items).To(gomega.HaveLen(lo.Ternary(expectSecret, 1, 0)))
		gomega.Expect(lo.Must(client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})).Items).To(gomega.HaveLen(lo.Ternary(expectNamespace, 1, 0)))
	},
		ginkgo.Entry("pod and secret with --rm", cmdDataType{Rm: true, registryCredsFound: true}, false, false, true),
		ginkgo.Entry("the namespace too with --rm-with-namespace", cmdDataType{Rm: true, RmWithNamespace: true, registryCredsFound: true}, false, false, false),
		ginkgo.Entry("nothing without --rm", cmdDataType{registryCredsFound: true}, true, true, true),
	)

	ginkgo.DescribeTable("waits until resources that are being deleted are gone", func(ctx ginkgo.SpecContext, rmWithNamespace bool, object runtime.Object, expectedGets int) {
		cmdData.Rm = true
		cmdData.RmWithNamespace = rmWithNamespace

		gets := 0
		client := fake.NewClientset()
		client.PrependReactor("get", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
			resource := lo.Ternary(rmWithNamespace, "namespaces", "pods")
			if action.GetResource().Resource != resource {
				return false, nil, nil
			}
			gets++
			return gets < 3, object, nil
		})

		gomega.Expect(waitResourcesDeletion(ctx, testPod, testNamespace, staticClientFactory{client: client})).To(gomega.Succeed())
		gomega.Expect(gets).To(gomega.Equal(expectedGets))
	},
		ginkgo.Entry("a pod", false, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{}}}, 3),
		ginkgo.Entry("a namespace with --rm-with-namespace", true, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{}}}, 3),
		ginkgo.Entry("but not a pod that could not be deleted", false, &corev1.Pod{}, 1),
	)

	ginkgo.DescribeTable("handles a failed check of the previous resources", func(ctx ginkgo.SpecContext, resource string, getErr error, matcher types.GomegaMatcher) {
		cmdData.Rm = true
		cmdData.RmWithNamespace = true

		client := fake.NewClientset()
		client.PrependReactor("get", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, getErr
		})

		gomega.Expect(waitResourcesDeletion(ctx, testPod, testNamespace, staticClientFactory{client: client})).To(matcher)
	},
		ginkgo.Entry("goes on without access to namespaces", "namespaces", apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, testNamespace, nil), gomega.Succeed()),
		ginkgo.Entry("goes on without access to pods", "pods", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, testPod, nil), gomega.Succeed()),
		ginkgo.Entry("stops on any other error", "namespaces", apierrors.NewInternalError(errors.New("broken")), gomega.MatchError(gomega.ContainSubstring("broken"))),
	)
})

package allow_list

import (
	"errors"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	batchv1beta1 "k8s.io/api/batch/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

var _ = ginkgo.Describe("DeployedDockerImages", func() {
	ginkgo.DescribeTable("protects images of regular and init containers",
		func(ctx ginkgo.SpecContext, object runtime.Object, resource string) {
			images, err := DeployedDockerImages(ctx, fake.NewClientset(object), "ns")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(images).To(gomega.ConsistOf(
				&DeployedImage{Name: "app:main", ResourcesNames: []string{"ns/ns " + resource + " container/main"}},
				&DeployedImage{Name: "app:init", ResourcesNames: []string{"ns/ns " + resource + " container/init"}},
			))
		},
		ginkgo.Entry("pod", &corev1.Pod{ObjectMeta: newObjectMeta("a"), Spec: newPodTemplate("app").Spec}, "pod/a"),
		ginkgo.Entry("replication controller", &corev1.ReplicationController{
			ObjectMeta: newObjectMeta("a"), Spec: corev1.ReplicationControllerSpec{Template: ptr.To(newPodTemplate("app"))},
		}, "rc/a"),
		ginkgo.Entry("deployment scaled to zero", &appsv1.Deployment{
			ObjectMeta: newObjectMeta("a"), Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(0)), Template: newPodTemplate("app")},
		}, "deploy/a"),
		ginkgo.Entry("stateful set", &appsv1.StatefulSet{
			ObjectMeta: newObjectMeta("a"), Spec: appsv1.StatefulSetSpec{Template: newPodTemplate("app")},
		}, "sts/a"),
		ginkgo.Entry("daemon set", &appsv1.DaemonSet{
			ObjectMeta: newObjectMeta("a"), Spec: appsv1.DaemonSetSpec{Template: newPodTemplate("app")},
		}, "ds/a"),
		ginkgo.Entry("replica set", &appsv1.ReplicaSet{
			ObjectMeta: newObjectMeta("a"), Spec: appsv1.ReplicaSetSpec{Template: newPodTemplate("app")},
		}, "rs/a"),
		ginkgo.Entry("cron job", &batchv1.CronJob{
			ObjectMeta: newObjectMeta("a"), Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: newPodTemplate("app")}}},
		}, "cronjob/a"),
		ginkgo.Entry("job without conditions", &batchv1.Job{
			ObjectMeta: newObjectMeta("a"), Spec: batchv1.JobSpec{Template: newPodTemplate("app")},
		}, "job/a"),
	)

	ginkgo.DescribeTable("releases images of a job only once it is over",
		func(ctx ginkgo.SpecContext, condition batchv1.JobCondition, expected int) {
			images, err := DeployedDockerImages(ctx, fake.NewClientset(&batchv1.Job{
				ObjectMeta: newObjectMeta("a"),
				Spec:       batchv1.JobSpec{Template: newPodTemplate("app")},
				Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{condition}},
			}), "ns")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(images).To(gomega.HaveLen(expected))
		},
		ginkgo.Entry("complete", batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}, 0),
		ginkgo.Entry("failed", batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}, 0),
		ginkgo.Entry("not complete", batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionFalse}, 2),
		ginkgo.Entry("not failed", batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionFalse}, 2),
		ginkgo.Entry("suspended", batchv1.JobCondition{Type: batchv1.JobSuspended, Status: corev1.ConditionTrue}, 2),
	)

	ginkgo.It("merges the resources that use the same image", func(ctx ginkgo.SpecContext) {
		images, err := DeployedDockerImages(ctx, fake.NewClientset(
			&corev1.Pod{ObjectMeta: newObjectMeta("a"), Spec: newPodTemplate("app").Spec},
			&appsv1.Deployment{ObjectMeta: newObjectMeta("a"), Spec: appsv1.DeploymentSpec{Template: newPodTemplate("app")}},
		), "ns")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(images).To(gomega.ConsistOf(
			&DeployedImage{Name: "app:main", ResourcesNames: []string{"ns/ns pod/a container/main", "ns/ns deploy/a container/main"}},
			&DeployedImage{Name: "app:init", ResourcesNames: []string{"ns/ns pod/a container/init", "ns/ns deploy/a container/init"}},
		))
	})

	ginkgo.DescribeTable("fails when a resource kind cannot be listed",
		func(ctx ginkgo.SpecContext, resource, expected string) {
			client := fake.NewClientset(&corev1.Pod{ObjectMeta: newObjectMeta("a"), Spec: newPodTemplate("app").Spec})
			client.PrependReactor("list", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("forbidden")
			})

			images, err := DeployedDockerImages(ctx, client, "ns")
			gomega.Expect(err).To(gomega.MatchError("cannot get " + expected + " images: forbidden"))
			gomega.Expect(images).To(gomega.BeNil())
		},
		ginkgo.Entry("pods", "pods", "Pods"),
		ginkgo.Entry("replication controllers", "replicationcontrollers", "ReplicationControllers"),
		ginkgo.Entry("deployments", "deployments", "Deployments"),
		ginkgo.Entry("stateful sets", "statefulsets", "StatefulSets"),
		ginkgo.Entry("daemon sets", "daemonsets", "DaemonSets"),
		ginkgo.Entry("replica sets", "replicasets", "ReplicaSets"),
		ginkgo.Entry("cron jobs", "cronjobs", "CronJobs"),
		ginkgo.Entry("jobs", "jobs", "Jobs"),
	)

	ginkgo.Context("when the cluster does not serve cron jobs in batch/v1", func() {
		notFound := apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: "cronjobs"}, "")

		ginkgo.It("reads them from batch/v1beta1", func(ctx ginkgo.SpecContext) {
			client := fake.NewClientset(&batchv1beta1.CronJob{
				ObjectMeta: newObjectMeta("a"),
				Spec:       batchv1beta1.CronJobSpec{JobTemplate: batchv1beta1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: newPodTemplate("app")}}},
			})
			client.PrependReactor("list", "cronjobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return action.GetResource().Version == "v1", nil, notFound
			})

			images, err := DeployedDockerImages(ctx, client, "ns")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(images).To(gomega.ConsistOf(
				&DeployedImage{Name: "app:main", ResourcesNames: []string{"ns/ns cronjob/a container/main"}},
				&DeployedImage{Name: "app:init", ResourcesNames: []string{"ns/ns cronjob/a container/init"}},
			))
		})

		ginkgo.It("fails if batch/v1beta1 is not served either", func(ctx ginkgo.SpecContext) {
			client := fake.NewClientset()
			client.PrependReactor("list", "cronjobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, notFound
			})

			_, err := DeployedDockerImages(ctx, client, "ns")
			gomega.Expect(apierrors.IsNotFound(err)).To(gomega.BeTrue())
		})
	})
})

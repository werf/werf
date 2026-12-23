package allow_list

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newObjectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: "ns"}
}

func newPodTemplate(imagePrefix string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "main", Image: imagePrefix + ":main"}},
		InitContainers: []corev1.Container{{Name: "init", Image: imagePrefix + ":init"}},
	}}
}

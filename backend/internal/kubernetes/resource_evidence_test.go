package kubernetes

import (
	"errors"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestAdmittedPodResourceEvidence(t *testing.T) {
	expected := &domain.ExecutionResources{Profile: "compute-large", CPUMillis: 4000, MemoryMiB: 8192}
	if verifyPodResources(nil, nil) != nil || !errors.Is(verifyPodResources(nil, expected), errPodEvidenceUnavailable) {
		t.Fatal("missing evidence must block only profiled work")
	}
	resources := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "helper"}, {Name: "build", Resources: corev1.ResourceRequirements{Requests: resources, Limits: resources.DeepCopy()}}}}}
	if err := verifyPodResources(pod, expected); err != nil {
		t.Fatal(err)
	}
	pod.Spec.Containers[1].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("2")
	if err := verifyPodResources(pod, expected); err == nil || errors.Is(err, errPodEvidenceUnavailable) {
		t.Fatal("admitted limit mutation is a confirmed mismatch")
	}
	pod.Spec.Containers = pod.Spec.Containers[:1]
	if verifyPodResources(pod, expected) == nil {
		t.Fatal("missing build container accepted")
	}
	expected.CPUMillis = 0
	if verifyPodResources(nil, expected) == nil {
		t.Fatal("invalid snapshot accepted")
	}
}

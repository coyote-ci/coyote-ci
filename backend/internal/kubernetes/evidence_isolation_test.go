package kubernetes

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestAdmittedEvidenceBuildIsolation(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		mutate func(*corev1.Pod, *corev1.Container)
	}{
		{"host PID", func(pod *corev1.Pod, _ *corev1.Container) { pod.Spec.HostPID = true }},
		{"host IPC", func(pod *corev1.Pod, _ *corev1.Container) { pod.Spec.HostIPC = true }},
		{"host network", func(pod *corev1.Pod, _ *corev1.Container) { pod.Spec.HostNetwork = true }},
		{"shared PID", func(pod *corev1.Pod, _ *corev1.Container) { pod.Spec.ShareProcessNamespace = boolPtr(true) }},
		{"debug", func(pod *corev1.Pod, _ *corev1.Container) {
			pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{}}
		}},
		{"host mount", func(pod *corev1.Pod, _ *corev1.Container) {
			pod.Spec.Volumes = []corev1.Volume{{VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{}}}}
		}},
		{"no build", func(pod *corev1.Pod, _ *corev1.Container) { pod.Spec.Containers = nil }},
		{"wrong launcher", func(_ *corev1.Pod, container *corev1.Container) { container.Command = []string{"sh"} }},
		{"lifecycle", func(_ *corev1.Pod, container *corev1.Container) { container.Lifecycle = &corev1.Lifecycle{} }},
		{"no security context", func(_ *corev1.Pod, container *corev1.Container) { container.SecurityContext = nil }},
		{"escalation", func(_ *corev1.Pod, container *corev1.Container) {
			container.SecurityContext.AllowPrivilegeEscalation = boolPtr(true)
		}},
		{"privileged", func(_ *corev1.Pod, container *corev1.Container) { container.SecurityContext.Privileged = boolPtr(true) }},
		{"unmasked proc", func(_ *corev1.Pod, container *corev1.Container) {
			mount := corev1.UnmaskedProcMount
			container.SecurityContext.ProcMount = &mount
		}},
		{"ptrace", func(_ *corev1.Pod, container *corev1.Container) {
			container.SecurityContext.Capabilities = &corev1.Capabilities{Add: []corev1.Capability{"SYS_PTRACE"}}
		}},
		{"mount propagation", func(_ *corev1.Pod, container *corev1.Container) {
			mode := corev1.MountPropagationBidirectional
			container.VolumeMounts = []corev1.VolumeMount{{MountPropagation: &mode}}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			pod := evidenceIsolationPod(0)
			scenario.mutate(pod, &pod.Spec.Containers[0])
			if err := validateEvidenceBuildIsolation(pod); !errors.Is(err, errIncompatibleEvidencePod) {
				t.Fatalf("expected actionable isolation error, got %v", err)
			}
		})
	}
	for _, uid := range []int64{0, 65532} {
		if err := validateEvidenceBuildIsolation(evidenceIsolationPod(uid)); err != nil {
			t.Fatalf("ordinary Linux uid %d failed isolation: %v", uid, err)
		}
	}
	if err := validateEvidenceBuildIsolation(nil); !errors.Is(err, ErrWorkloadIdentityUnauthorized) {
		t.Fatalf("missing Pod should be unauthorized: %v", err)
	}
}

func evidenceIsolationPod(uid int64) *corev1.Pod {
	return &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "build", Command: []string{evidenceLauncherPath}, SecurityContext: &corev1.SecurityContext{
			RunAsUser: &uid, AllowPrivilegeEscalation: boolPtr(false),
		},
	}}}}
}

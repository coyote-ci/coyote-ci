package kubernetes

import (
	"errors"
	"fmt"
	"slices"

	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	corev1 "k8s.io/api/core/v1"
)

const evidenceLauncherPath = executionprotocol.LauncherPath

var errIncompatibleEvidencePod = errors.New("admitted Pod is incompatible with trusted execution evidence")

func validateEvidenceBuildIsolation(pod *corev1.Pod) error {
	if pod == nil {
		return ErrWorkloadIdentityUnauthorized
	}
	spec := &pod.Spec
	if spec.HostPID || spec.HostIPC || spec.HostNetwork || (spec.ShareProcessNamespace != nil && *spec.ShareProcessNamespace) {
		return fmt.Errorf("%w: use private PID, IPC and network namespaces", errIncompatibleEvidencePod)
	}
	if len(spec.EphemeralContainers) != 0 {
		return fmt.Errorf("%w: remove ephemeral debug containers", errIncompatibleEvidencePod)
	}
	for _, volume := range spec.Volumes {
		if volume.HostPath != nil {
			return fmt.Errorf("%w: remove hostPath volume %q", errIncompatibleEvidencePod, volume.Name)
		}
	}
	for _, container := range spec.Containers {
		if container.Name != "build" {
			continue
		}
		return validateEvidenceBuildContainer(container)
	}
	return fmt.Errorf("%w: expected a build container", errIncompatibleEvidencePod)
}

func validateEvidenceBuildContainer(container corev1.Container) error {
	if !slices.Equal(container.Command, []string{evidenceLauncherPath}) || container.Lifecycle != nil || container.StartupProbe != nil || container.ReadinessProbe != nil || container.LivenessProbe != nil {
		return fmt.Errorf("%w: the build must use the trusted launcher without lifecycle hooks or probes", errIncompatibleEvidencePod)
	}
	security := container.SecurityContext
	if security == nil || security.AllowPrivilegeEscalation == nil || *security.AllowPrivilegeEscalation {
		return fmt.Errorf("%w: set build allowPrivilegeEscalation=false", errIncompatibleEvidencePod)
	}
	if (security.Privileged != nil && *security.Privileged) || security.WindowsOptions != nil {
		return fmt.Errorf("%w: use an unprivileged Linux build container", errIncompatibleEvidencePod)
	}
	if security.ProcMount != nil && *security.ProcMount != corev1.DefaultProcMount {
		return fmt.Errorf("%w: use the default /proc mount", errIncompatibleEvidencePod)
	}
	if security.Capabilities != nil {
		for _, capability := range security.Capabilities.Add {
			if !slices.Contains([]corev1.Capability{"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD", "NET_BIND_SERVICE", "NET_RAW", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT"}, capability) {
				return fmt.Errorf("%w: build capability %s is not compatible with supervisor isolation", errIncompatibleEvidencePod, capability)
			}
		}
	}
	for _, mount := range container.VolumeMounts {
		if mount.MountPropagation != nil && *mount.MountPropagation != corev1.MountPropagationNone {
			return fmt.Errorf("%w: disable mount propagation for build mount %q", errIncompatibleEvidencePod, mount.Name)
		}
	}
	return nil
}

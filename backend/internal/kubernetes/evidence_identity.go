package kubernetes

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"slices"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const evidenceObserverName = "execution-observer"
const evidenceInstallerName = "execution-launcher-install"

var evidenceContainerID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,31}://[a-zA-Z0-9_.-]{1,128}$`)

type EvidenceIdentityVerifier struct {
	Workloads *WorkloadIdentityVerifier
	Config    EvidenceJobConfig
}

func (v EvidenceIdentityVerifier) VerifyEvidence(ctx context.Context, token, executionJobID, podUID string, role domain.WorkspaceHelperRole, renewObservation bool) (service.VerifiedWorkloadIdentity, service.VerifiedEvidenceRuntime, error) {
	var runtime service.VerifiedEvidenceRuntime
	if role != domain.WorkspaceHelperRoleEvidenceLaunch && role != domain.WorkspaceHelperRoleEvidenceObserve {
		return service.VerifiedWorkloadIdentity{}, runtime, ErrWorkloadIdentityUnauthorized
	}
	if v.Workloads == nil || v.Config.WorkerImage == "" || v.Config.HTTPSOrigin == "" {
		return service.VerifiedWorkloadIdentity{}, runtime, service.ErrResourceEvidenceUnavailable
	}
	identity, err := v.Workloads.VerifyWorkspaceHelper(ctx, token, executionJobID, podUID, role)
	if err != nil {
		return service.VerifiedWorkloadIdentity{}, runtime, err
	}
	runtime, err = v.CheckEvidence(ctx, identity, !renewObservation || role == domain.WorkspaceHelperRoleEvidenceLaunch, nil)
	return identity, runtime, err
}

func (v EvidenceIdentityVerifier) CheckEvidence(ctx context.Context, identity service.VerifiedWorkloadIdentity, launching bool, resources *domain.ExecutionResources) (service.VerifiedEvidenceRuntime, error) {
	var runtime service.VerifiedEvidenceRuntime
	if v.Workloads == nil || v.Config.WorkerImage == "" || v.Config.HTTPSOrigin == "" || identity.Namespace != v.Workloads.expectedNamespace {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	client, ok := v.Workloads.client.(interface {
		GetJob(context.Context, string, string) (*batchv1.Job, error)
	})
	if !ok {
		return runtime, service.ErrResourceEvidenceUnavailable
	}
	name := jobName(identity.ExecutionJobID)
	job, err := client.GetJob(ctx, identity.Namespace, name)
	if err != nil {
		return runtime, classifyHelperEvidenceError(err)
	}
	if job == nil || string(job.UID) != identity.JobUID || job.Name != name || job.Namespace != identity.Namespace || (launching && job.DeletionTimestamp != nil) ||
		job.Labels["coyote-ci.io/execution-job-id"] != identity.ExecutionJobID || job.Spec.Template.Annotations[executionClaimDigestAnnotation] != identity.ClaimDigest {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	pod, err := v.Workloads.client.GetPod(ctx, identity.Namespace, identity.PodName)
	if err != nil {
		return runtime, classifyHelperEvidenceError(err)
	}
	if pod == nil || pod.Namespace != identity.Namespace || pod.Name != identity.PodName || string(pod.UID) != identity.PodUID || (launching && pod.DeletionTimestamp != nil) ||
		pod.Spec.ServiceAccountName != v.Workloads.expectedServiceAccount || pod.Labels["coyote-ci.io/execution-job-id"] != identity.ExecutionJobID ||
		pod.Annotations[executionClaimDigestAnnotation] != identity.ClaimDigest {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "Job" || owner.APIVersion != "batch/v1" || owner.Name != job.Name || owner.UID != job.UID {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	if err = validateEvidenceBuildIsolation(pod); err != nil {
		return runtime, fmt.Errorf("%w: %w", service.ErrEvidenceIsolation, err)
	}
	if err = validateEvidencePodLayout(pod, identity.ExecutionJobID, v.Config); err != nil {
		return runtime, fmt.Errorf("%w: %w", service.ErrEvidenceIsolation, err)
	}
	if err = verifyPodResources(pod, resources); err != nil {
		return runtime, fmt.Errorf("%w: %w", service.ErrResourceMismatch, err)
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != "build" {
			continue
		}
		if status.RestartCount != 0 {
			return runtime, ErrWorkloadIdentityUnauthorized
		}
		if !evidenceContainerID.MatchString(status.ContainerID) || (launching && status.State.Running == nil) {
			return runtime, service.ErrResourceEvidenceUnavailable
		}
		if launching && slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
			return condition.Type == corev1.DisruptionTarget && condition.Status == corev1.ConditionTrue
		}) {
			return runtime, service.ErrResourceEvidenceUnavailable
		}
		buildIndex := slices.IndexFunc(pod.Spec.Containers, func(container corev1.Container) bool { return container.Name == "build" })
		return service.VerifiedEvidenceRuntime{
			InstanceID:         fmt.Sprintf("%s/%s/%s", identity.JobUID, identity.PodUID, status.ContainerID),
			LauncherArgsDigest: domain.ExecutionLauncherArgsDigest(pod.Spec.Containers[buildIndex].Args),
		}, nil
	}
	return runtime, service.ErrResourceEvidenceUnavailable
}

func validateEvidencePodLayout(pod *corev1.Pod, jobID string, config EvidenceJobConfig) error {
	spec := &pod.Spec
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken || spec.RestartPolicy != corev1.RestartPolicyNever || len(spec.Containers) != 2 || len(spec.InitContainers) != 1 {
		return fmt.Errorf("%w: expected a build, one observer and one installer without automounted tokens or restarts", errIncompatibleEvidencePod)
	}
	installer := spec.InitContainers[0]
	if installer.Name != evidenceInstallerName || installer.Image != config.WorkerImage || !slices.Equal(installer.Command, []string{"/app/worker", "execution-evidence", "install"}) || !validEvidenceHelper(installer) || len(installer.Env) != 0 ||
		len(installer.VolumeMounts) != 1 || !evidenceMount(installer, "execution-tools", "/coyote-execution", false) {
		return fmt.Errorf("%w: unexpected launcher installer", errIncompatibleEvidencePod)
	}
	expectedObserver, credentialVolumes := evidenceObserverSpec(jobID, config)
	for _, container := range spec.Containers {
		switch container.Name {
		case "build":
			if len(container.VolumeDevices) != 0 || len(container.VolumeMounts) != 3 || !evidenceMount(container, "workspace", "/workspace", false) ||
				!evidenceMount(container, "execution-tools", "/coyote-execution", true) || !evidenceMount(container, "execution-control", "/coyote-execution-control", true) {
				return fmt.Errorf("%w: unexpected build mounts", errIncompatibleEvidencePod)
			}
		case evidenceObserverName:
			if container.Image != expectedObserver.Image || !slices.Equal(container.Command, expectedObserver.Command) || !validEvidenceHelper(container) ||
				!reflect.DeepEqual(container.Env, expectedObserver.Env) || len(container.VolumeMounts) != len(expectedObserver.VolumeMounts) {
				return fmt.Errorf("%w: unexpected execution observer", errIncompatibleEvidencePod)
			}
			for _, mount := range expectedObserver.VolumeMounts {
				if !evidenceMount(container, mount.Name, mount.MountPath, mount.ReadOnly) {
					return fmt.Errorf("%w: unexpected observer mount %q", errIncompatibleEvidencePod, mount.Name)
				}
			}
		default:
			return fmt.Errorf("%w: unexpected container %q", errIncompatibleEvidencePod, container.Name)
		}
	}
	if len(spec.Volumes) != len(credentialVolumes)+3 {
		return fmt.Errorf("%w: unexpected evidence volumes", errIncompatibleEvidencePod)
	}
	for _, name := range []string{"execution-tools", "execution-control", "workspace"} {
		if !slices.ContainsFunc(spec.Volumes, func(volume corev1.Volume) bool { return volume.Name == name && volume.EmptyDir != nil }) {
			return fmt.Errorf("%w: %s must be a Pod-local emptyDir", errIncompatibleEvidencePod, name)
		}
	}
	for _, expected := range credentialVolumes {
		if !slices.ContainsFunc(spec.Volumes, func(volume corev1.Volume) bool { return matchesEvidenceCredentialVolume(volume, expected) }) {
			return fmt.Errorf("%w: unexpected credential volume %q", errIncompatibleEvidencePod, expected.Name)
		}
	}
	return nil
}

func validEvidenceHelper(container corev1.Container) bool {
	return len(container.Args) == 0 && len(container.EnvFrom) == 0 && len(container.VolumeDevices) == 0 && container.RestartPolicy == nil &&
		container.Lifecycle == nil && container.StartupProbe == nil && container.ReadinessProbe == nil && container.LivenessProbe == nil &&
		(container.SecurityContext == nil || container.SecurityContext.Privileged == nil || !*container.SecurityContext.Privileged)
}

func matchesEvidenceCredentialVolume(volume, expected corev1.Volume) bool {
	if volume.Name != expected.Name {
		return false
	}
	actual := volume.DeepCopy()
	if actual.Projected != nil && expected.Projected != nil && len(actual.Projected.Sources) == 1 {
		actual.Projected.DefaultMode = nil
		if token := actual.Projected.Sources[0].ServiceAccountToken; token != nil {
			token.ExpirationSeconds = nil
		}
	}
	if actual.ConfigMap != nil && expected.ConfigMap != nil {
		actual.ConfigMap.DefaultMode = nil
	}
	return reflect.DeepEqual(*actual, expected)
}

func evidenceMount(container corev1.Container, name, path string, readOnly bool) bool {
	for _, mount := range container.VolumeMounts {
		if mount.Name == name && mount.MountPath == path && mount.ReadOnly == readOnly && mount.SubPath == "" && mount.SubPathExpr == "" &&
			(mount.MountPropagation == nil || *mount.MountPropagation == corev1.MountPropagationNone) {
			return true
		}
	}
	return false
}

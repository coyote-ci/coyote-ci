package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"

	cachepkg "github.com/coyote-ci/coyote-ci/backend/internal/cache"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const evidenceObserverName = "execution-observer"
const evidenceInstallerName = "execution-launcher-install"

var evidenceContainerID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,31}://[a-zA-Z0-9_.-]{1,128}$`)

type EvidenceIdentityVerifier struct {
	Workloads *WorkloadIdentityVerifier
	Evidence  interface {
		ReadEvidence(context.Context, string) (domain.ExecutionAttemptEvidence, error)
	}
}

func (v EvidenceIdentityVerifier) VerifyEvidence(ctx context.Context, token, executionJobID, podUID string, role domain.WorkspaceHelperRole, renewObservation bool) (service.VerifiedWorkloadIdentity, service.VerifiedEvidenceRuntime, error) {
	var runtime service.VerifiedEvidenceRuntime
	if role != domain.WorkspaceHelperRoleEvidenceLaunch && role != domain.WorkspaceHelperRoleEvidenceObserve && role.EvidenceOperation() == "" {
		return service.VerifiedWorkloadIdentity{}, runtime, ErrWorkloadIdentityUnauthorized
	}
	if v.Workloads == nil || v.Evidence == nil {
		return service.VerifiedWorkloadIdentity{}, runtime, service.ErrResourceEvidenceUnavailable
	}
	identity, err := v.Workloads.VerifyWorkspaceHelper(ctx, token, executionJobID, podUID, role)
	if err != nil {
		return service.VerifiedWorkloadIdentity{}, runtime, err
	}
	if role.EvidenceOperation().BeforeLaunch() {
		runtime, err = v.CheckEvidencePreparation(ctx, identity, !renewObservation, nil)
	} else if role.EvidenceOperation() != "" {
		runtime, err = v.CheckEvidencePostCommand(ctx, identity, !renewObservation, nil)
	} else {
		runtime, err = v.CheckEvidence(ctx, identity, !renewObservation || role == domain.WorkspaceHelperRoleEvidenceLaunch, nil)
	}
	return identity, runtime, err
}

func (v EvidenceIdentityVerifier) CheckEvidence(ctx context.Context, identity service.VerifiedWorkloadIdentity, launching bool, resources *domain.ExecutionResources) (service.VerifiedEvidenceRuntime, error) {
	return v.checkEvidence(ctx, identity, launching, launching, false, resources)
}

func (v EvidenceIdentityVerifier) CheckEvidencePreparation(ctx context.Context, identity service.VerifiedWorkloadIdentity, starting bool, resources *domain.ExecutionResources) (service.VerifiedEvidenceRuntime, error) {
	return v.checkEvidence(ctx, identity, starting, false, true, resources)
}

func (v EvidenceIdentityVerifier) CheckEvidencePostCommand(ctx context.Context, identity service.VerifiedWorkloadIdentity, starting bool, resources *domain.ExecutionResources) (service.VerifiedEvidenceRuntime, error) {
	return v.checkEvidence(ctx, identity, starting, false, false, resources)
}

func (v EvidenceIdentityVerifier) checkEvidence(ctx context.Context, identity service.VerifiedWorkloadIdentity, starting, running, preparing bool, resources *domain.ExecutionResources) (service.VerifiedEvidenceRuntime, error) {
	var runtime service.VerifiedEvidenceRuntime
	if v.Workloads == nil || v.Evidence == nil || identity.Namespace != v.Workloads.expectedNamespace {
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
	if job == nil || string(job.UID) != identity.JobUID || job.Name != name || job.Namespace != identity.Namespace || (starting && job.DeletionTimestamp != nil) ||
		job.Labels["coyote-ci.io/execution-job-id"] != identity.ExecutionJobID || job.Spec.Template.Annotations[executionClaimDigestAnnotation] != identity.ClaimDigest {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	pod, err := v.Workloads.client.GetPod(ctx, identity.Namespace, identity.PodName)
	if err != nil {
		return runtime, classifyHelperEvidenceError(err)
	}
	if pod == nil || pod.Namespace != identity.Namespace || pod.Name != identity.PodName || string(pod.UID) != identity.PodUID || (starting && pod.DeletionTimestamp != nil) ||
		pod.Spec.ServiceAccountName != v.Workloads.expectedServiceAccount || pod.Labels["coyote-ci.io/execution-job-id"] != identity.ExecutionJobID ||
		pod.Annotations[executionClaimDigestAnnotation] != identity.ClaimDigest || pod.Annotations[evidenceCachePlanAnnotation] != job.Spec.Template.Annotations[evidenceCachePlanAnnotation] {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "Job" || owner.APIVersion != "batch/v1" || owner.Name != job.Name || owner.UID != job.UID {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	if err = validateEvidenceBuildIsolation(pod); err != nil {
		return runtime, fmt.Errorf("%w: %w", service.ErrEvidenceIsolation, err)
	}
	attempt, err := v.Evidence.ReadEvidence(ctx, identity.ExecutionJobID)
	if errors.Is(err, repository.ErrExecutionEvidenceNotFound) {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	if err != nil {
		return runtime, fmt.Errorf("%w: read workload trust: %w", service.ErrResourceEvidenceUnavailable, err)
	}
	descriptor := attempt.Descriptor
	trust := descriptor.KubernetesTrust
	if attempt.ExecutionJobID != identity.ExecutionJobID || !supportedEvidenceDescriptor(descriptor) || trust.WorkerImage == "" || trust.HTTPSOrigin == "" {
		return runtime, ErrWorkloadIdentityUnauthorized
	}
	config := EvidenceJobConfig{
		WorkerImage: trust.WorkerImage, HTTPSOrigin: trust.HTTPSOrigin, CAConfigMap: trust.CAConfigMap,
		CommandTimeoutEnabled: descriptor.HasOperation(domain.EvidenceTimeoutPrepare),
		WorkspaceEnabled:      descriptor.HasOperation(domain.EvidenceWorkspacePrepare),
		ArtifactEnabled:       descriptor.HasOperation(domain.EvidenceArtifactCollect),
	}
	for operation := range descriptor.Operations {
		base, _ := operation.CacheComponent()
		if base == domain.EvidenceCacheRestore {
			config.CacheEnabled = true
			break
		}
	}
	if err = validateEvidencePodLayout(pod, identity.ExecutionJobID, config); err != nil {
		return runtime, fmt.Errorf("%w: %w", service.ErrEvidenceIsolation, err)
	}
	if err = verifyPodResources(pod, resources); err != nil {
		return runtime, fmt.Errorf("%w: %w", service.ErrResourceMismatch, err)
	}
	buildIndex := slices.IndexFunc(pod.Spec.Containers, func(container corev1.Container) bool { return container.Name == "build" })
	runtime.LauncherArgsDigest = evidenceWorkloadDigest(pod.Spec.Containers[buildIndex].Args, pod.Annotations[evidenceCachePlanAnnotation])
	if starting && slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
		return condition.Type == corev1.DisruptionTarget && condition.Status == corev1.ConditionTrue
	}) {
		return runtime, service.ErrResourceEvidenceUnavailable
	}
	if preparing {
		return runtime, nil
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != "build" {
			continue
		}
		if status.RestartCount != 0 {
			return runtime, ErrWorkloadIdentityUnauthorized
		}
		if !evidenceContainerID.MatchString(status.ContainerID) || (running && status.State.Running == nil) {
			return runtime, service.ErrResourceEvidenceUnavailable
		}
		runtime.InstanceID = fmt.Sprintf("%s/%s/%s", identity.JobUID, identity.PodUID, status.ContainerID)
		return runtime, nil
	}
	return runtime, service.ErrResourceEvidenceUnavailable
}

func validateEvidencePodLayout(pod *corev1.Pod, jobID string, config EvidenceJobConfig) error {
	spec := &pod.Spec
	initCount := 1
	if config.WorkspaceEnabled {
		initCount++
	}
	cachePlan := pod.Annotations[evidenceCachePlanAnnotation]
	if cachePlan != "" {
		if !config.CacheEnabled {
			return fmt.Errorf("%w: cache evidence is disabled", errIncompatibleEvidencePod)
		}
		initCount++
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken || spec.RestartPolicy != corev1.RestartPolicyNever || len(spec.Containers) != 2 || len(spec.InitContainers) != initCount {
		return fmt.Errorf("%w: expected a build, one observer and one installer without automounted tokens or restarts", errIncompatibleEvidencePod)
	}
	installer := spec.InitContainers[0]
	buildIndex := slices.IndexFunc(spec.Containers, func(container corev1.Container) bool { return container.Name == "build" })
	if buildIndex < 0 || len(spec.Containers[buildIndex].Args) < 2 {
		return fmt.Errorf("%w: missing launcher arguments", errIncompatibleEvidencePod)
	}
	timeout, timeoutErr := strconv.Atoi(spec.Containers[buildIndex].Args[0])
	if timeoutErr != nil || timeout < 0 || (timeout > 0 && !config.CommandTimeoutEnabled) {
		return fmt.Errorf("%w: invalid launcher timeout", errIncompatibleEvidencePod)
	}
	expectedInstaller, installerVolumes := evidenceInstallerSpec(jobID, config, timeout > 0)
	if !matchesEvidenceHelper(installer, expectedInstaller) {
		return fmt.Errorf("%w: unexpected launcher installer", errIncompatibleEvidencePod)
	}
	expectedObserver, credentialVolumes := evidenceObserverSpec(jobID, config)
	credentialVolumes = append(credentialVolumes, installerVolumes...)
	localVolumes := []string{"execution-tools", "execution-control", "workspace"}
	if config.WorkspaceEnabled {
		prepare, token := evidenceWorkspacePrepareSpec(jobID, config)
		if !matchesEvidenceHelper(spec.InitContainers[1], prepare) {
			return fmt.Errorf("%w: unexpected workspace preparation helper", errIncompatibleEvidencePod)
		}
		credentialVolumes = append(credentialVolumes, token)
		localVolumes = append(localVolumes, "execution-preparation")
	}
	var cacheMounts []corev1.VolumeMount
	if cachePlan != "" {
		var plan executionprotocol.CachePlan
		if json.Unmarshal([]byte(cachePlan), &plan) != nil || plan.Image != spec.Containers[buildIndex].Image ||
			workspace.ResolveVisibleWorkingDir(workspace.DefaultContainerRoot, plan.WorkingDir) != spec.Containers[buildIndex].WorkingDir {
			return fmt.Errorf("%w: unexpected cache plan", errIncompatibleEvidencePod)
		}
		preset, err := cachepkg.ResolvePreset(plan.Config.Preset, plan.WorkingDir)
		if err != nil {
			return fmt.Errorf("%w: invalid cache preset", errIncompatibleEvidencePod)
		}
		cacheMounts = cacheBuildMounts(preset)
		prepare, token := evidenceCachePrepareSpec(jobID, config, cachePlan)
		if !matchesEvidenceHelper(spec.InitContainers[initCount-1], prepare) {
			return fmt.Errorf("%w: unexpected cache preparation helper", errIncompatibleEvidencePod)
		}
		credentialVolumes = append(credentialVolumes, token, addEvidenceCacheSave(&expectedObserver, cachePlan))
		localVolumes = append(localVolumes, "cache", "cache-helper-state")
	}
	for _, container := range spec.Containers {
		switch container.Name {
		case "build":
			if len(container.VolumeDevices) != 0 || len(container.VolumeMounts) != 3+len(cacheMounts) || !evidenceMount(container, "workspace", "/workspace", false) ||
				!evidenceMount(container, "execution-tools", "/coyote-execution", true) || !evidenceMount(container, "execution-control", "/coyote-execution-control", true) {
				return fmt.Errorf("%w: unexpected build mounts", errIncompatibleEvidencePod)
			}
			for _, mount := range cacheMounts {
				if !matchesEvidenceMount(container, mount) {
					return fmt.Errorf("%w: unexpected cache mount", errIncompatibleEvidencePod)
				}
			}
		case evidenceObserverName:
			if !matchesEvidenceHelper(container, expectedObserver) {
				return fmt.Errorf("%w: unexpected execution observer", errIncompatibleEvidencePod)
			}
		default:
			return fmt.Errorf("%w: unexpected container %q", errIncompatibleEvidencePod, container.Name)
		}
	}
	if len(spec.Volumes) != len(credentialVolumes)+len(localVolumes) {
		return fmt.Errorf("%w: unexpected evidence volumes", errIncompatibleEvidencePod)
	}
	for _, name := range localVolumes {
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

func matchesEvidenceHelper(actual, expected corev1.Container) bool {
	if actual.Name != expected.Name || actual.Image != expected.Image || !slices.Equal(actual.Command, expected.Command) || !validEvidenceHelper(actual) ||
		!reflect.DeepEqual(actual.Env, expected.Env) || len(actual.VolumeMounts) != len(expected.VolumeMounts) {
		return false
	}
	for _, mount := range expected.VolumeMounts {
		if !evidenceMount(actual, mount.Name, mount.MountPath, mount.ReadOnly) {
			return false
		}
	}
	return true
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
	return matchesEvidenceMount(container, corev1.VolumeMount{Name: name, MountPath: path, ReadOnly: readOnly})
}

func matchesEvidenceMount(container corev1.Container, expected corev1.VolumeMount) bool {
	for _, mount := range container.VolumeMounts {
		if mount.Name == expected.Name && mount.MountPath == expected.MountPath && mount.ReadOnly == expected.ReadOnly && mount.SubPath == expected.SubPath && mount.SubPathExpr == "" &&
			(mount.MountPropagation == nil || *mount.MountPropagation == corev1.MountPropagationNone) {
			return true
		}
	}
	return false
}

package kubernetes

import (
	"context"
	"fmt"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type evidenceRecorder interface {
	RecordEvidence(context.Context, repository.ExecutionEvidenceReport) error
}

func RecordEvidenceInterruption(ctx context.Context, evidence evidenceRecorder, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, job *batchv1.Job, pod *corev1.Pod, observedAt time.Time) (bool, error) {
	if job == nil || pod == nil || evidence == nil || job.Name != jobName(claim.JobID) || job.Namespace != workload.Binding.Namespace || pod.Namespace != job.Namespace ||
		string(job.UID) != workload.Binding.JobUID || string(pod.UID) != workload.Binding.PodUID || pod.Annotations[executionClaimDigestAnnotation] != workload.LaunchDigest {
		return false, repository.ErrWorkloadDenied
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != job.Name || owner.UID != job.UID {
		return false, repository.ErrWorkloadDenied
	}
	if !matchesEvidenceRuntime(job, pod, workload.RuntimeInstanceID) {
		return false, repository.ErrWorkloadDenied
	}
	reason := runtimeInterruption(job, pod)
	if reason == "" {
		return false, nil
	}
	err := evidence.RecordEvidence(ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceController,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceRuntimeInterrupted, ObservedAt: observedAt, Interruption: reason}})
	return err == nil, err
}

func matchesEvidenceRuntime(job *batchv1.Job, pod *corev1.Pod, instanceID string) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "build" && status.RestartCount == 0 && evidenceContainerID.MatchString(status.ContainerID) {
			return fmt.Sprintf("%s/%s/%s", job.UID, pod.UID, status.ContainerID) == instanceID
		}
	}
	return false
}

func runtimeInterruption(job *batchv1.Job, pod *corev1.Pod) domain.ExecutionInterruptionReason {
	if pod.Status.Phase == corev1.PodFailed {
		switch pod.Status.Reason {
		case "Evicted":
			return domain.EvidencePodEviction
		case "Preempted":
			return domain.EvidencePreempted
		case "NodeLost", "Shutdown":
			return domain.EvidenceNodeLoss
		}
	}
	if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed {
		for _, condition := range pod.Status.Conditions {
			if condition.Type != corev1.DisruptionTarget || condition.Status != corev1.ConditionTrue {
				continue
			}
			switch condition.Reason {
			case "PreemptionByScheduler":
				return domain.EvidencePreempted
			case "EvictionByEvictionAPI":
				return domain.EvidencePodEviction
			}
		}
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue && condition.Reason == "DeadlineExceeded" {
			return domain.EvidenceJobDeadline
		}
	}
	return ""
}

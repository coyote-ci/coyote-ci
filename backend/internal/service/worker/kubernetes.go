package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	cachepkg "github.com/coyote-ci/coyote-ci/backend/internal/cache"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/pipeline"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
)

var errKubernetesExecutionCapabilityUnavailable = errors.New("kubernetes execution capability is unavailable")

type kubernetesExecutionBoundary interface {
	GetJobByID(context.Context, string) (domain.ExecutionJob, error)
	HandleStepResult(context.Context, runner.RunStepRequest, runner.RunStepResult) (buildsvc.StepCompletionReport, error)
}

type kubernetesEvidenceBoundary interface {
	ReadEvidenceReconciliation(context.Context, string) (repository.ExecutionEvidenceReconciliation, error)
	PrepareEvidence(context.Context, repository.ExecutionEvidenceClaim, domain.ExecutionEvidenceDescriptor) error
	RecordEvidence(context.Context, repository.ExecutionEvidenceReport) error
	FinalizeExecutionEvidence(context.Context, repository.FinalizeExecutionEvidenceRequest) (repository.ExecutionEvidenceFinalization, error)
}

func (w *ExecutionWorkerService) ReadEvidenceReconciliation(ctx context.Context, jobID string) (repository.ExecutionEvidenceReconciliation, error) {
	boundary, ok := w.builds.(kubernetesEvidenceBoundary)
	if !ok {
		return repository.ExecutionEvidenceReconciliation{}, errKubernetesExecutionCapabilityUnavailable
	}
	return boundary.ReadEvidenceReconciliation(ctx, jobID)
}

func (w *ExecutionWorkerService) PrepareEvidence(ctx context.Context, claim repository.ExecutionEvidenceClaim, descriptor domain.ExecutionEvidenceDescriptor) error {
	boundary, ok := w.builds.(kubernetesEvidenceBoundary)
	if !ok {
		return errKubernetesExecutionCapabilityUnavailable
	}
	return boundary.PrepareEvidence(ctx, claim, descriptor)
}

func (w *ExecutionWorkerService) RecordEvidence(ctx context.Context, report repository.ExecutionEvidenceReport) error {
	boundary, ok := w.builds.(kubernetesEvidenceBoundary)
	if !ok {
		return errKubernetesExecutionCapabilityUnavailable
	}
	return boundary.RecordEvidence(ctx, report)
}

func (w *ExecutionWorkerService) FinalizeExecutionEvidence(ctx context.Context, request repository.FinalizeExecutionEvidenceRequest) (repository.ExecutionEvidenceFinalization, error) {
	boundary, ok := w.builds.(kubernetesEvidenceBoundary)
	if !ok {
		return repository.ExecutionEvidenceFinalization{}, errKubernetesExecutionCapabilityUnavailable
	}
	return boundary.FinalizeExecutionEvidence(ctx, request)
}

// KubernetesExecutionCapabilityError identifies execution semantics that the
// initial Kubernetes backend cannot yet preserve.
type KubernetesExecutionCapabilityError struct {
	Feature string
}

func (e *KubernetesExecutionCapabilityError) Error() string {
	return "kubernetes execution backend does not yet support " + e.Feature
}

func IsKubernetesExecutionCapabilityError(err error) bool {
	var capabilityErr *KubernetesExecutionCapabilityError
	return errors.Is(err, errKubernetesExecutionCapabilityUnavailable) || errors.As(err, &capabilityErr)
}

func (w *ExecutionWorkerService) ValidateKubernetesRunnableStep(ctx context.Context, step WorkerRunnableStep) error {
	if strings.TrimSpace(step.JobID) == "" {
		return &KubernetesExecutionCapabilityError{Feature: "legacy execution jobs"}
	}

	boundary, ok := w.builds.(kubernetesExecutionBoundary)
	if !ok {
		return errKubernetesExecutionCapabilityUnavailable
	}
	job, err := boundary.GetJobByID(ctx, step.JobID)
	if err != nil {
		return err
	}
	var spec domain.ExecutionJobSpec
	if decodeErr := json.Unmarshal([]byte(job.ResolvedSpecJSON), &spec); decodeErr != nil || spec.WorkspaceInput.Mode == "" {
		return &KubernetesExecutionCapabilityError{Feature: "an execution job without a valid workspace input plan"}
	}
	if !w.kubernetesWorkspaceLifecycleEnabled {
		if spec.WorkspaceInput.Mode != domain.WorkspaceInputModeSource {
			return &KubernetesExecutionCapabilityError{Feature: "predecessor, fan-out, or fan-in workspaces without trusted workspace helpers"}
		}
		if strings.TrimSpace(job.Source.RepositoryURL) != "" {
			return &KubernetesExecutionCapabilityError{Feature: "repository checkout without trusted workspace helpers"}
		}
	}

	steps, err := w.builds.GetBuildSteps(ctx, step.BuildID)
	if err != nil {
		return err
	}
	for _, buildStep := range steps {
		if buildStep.Cache != nil {
			if !w.kubernetesCacheLifecycleEnabled {
				return &KubernetesExecutionCapabilityError{Feature: "cache restore or save without trusted cache helpers"}
			}
			if _, presetErr := cachepkg.ResolvePreset(buildStep.Cache.Preset, buildStep.WorkingDir); presetErr != nil {
				return &KubernetesExecutionCapabilityError{Feature: "an unsupported cache preset"}
			}
		}
		if len(buildStep.ArtifactPaths) > 0 && !w.kubernetesArtifactLifecycleEnabled {
			return &KubernetesExecutionCapabilityError{Feature: "artifact collection"}
		}
	}
	if !w.kubernetesWorkspaceLifecycleEnabled && len(steps) != 1 {
		return &KubernetesExecutionCapabilityError{Feature: "multi-step pipelines without trusted workspace helpers"}
	}

	build, err := w.builds.GetBuild(ctx, step.BuildID)
	if err != nil {
		return err
	}
	if build.PipelineConfigYAML != nil && strings.TrimSpace(*build.PipelineConfigYAML) != "" {
		resolved, loadErr := pipeline.LoadAndResolve([]byte(*build.PipelineConfigYAML))
		if loadErr != nil {
			return fmt.Errorf("loading pipeline for kubernetes capability validation: %w: %w", repository.ErrExecutionEvidenceInvalid, loadErr)
		}
		if len(resolved.Artifacts.Paths) > 0 && !w.kubernetesArtifactLifecycleEnabled {
			return &KubernetesExecutionCapabilityError{Feature: "artifact collection"}
		}
	}
	return nil
}

func (w *ExecutionWorkerService) SetKubernetesWorkspaceLifecycleEnabled(enabled bool) {
	w.kubernetesWorkspaceLifecycleEnabled = enabled
}

func (w *ExecutionWorkerService) SetKubernetesCacheLifecycleEnabled(enabled bool) {
	w.kubernetesCacheLifecycleEnabled = enabled
}

func (w *ExecutionWorkerService) SetKubernetesArtifactLifecycleEnabled(enabled bool) {
	w.kubernetesArtifactLifecycleEnabled = enabled
}

func (w *ExecutionWorkerService) RenewRunnableStepLease(ctx context.Context, step WorkerRunnableStep) (bool, error) {
	w.recordHeartbeat(ctx, true)
	return w.renewStepLease(ctx, step)
}

func (w *ExecutionWorkerService) VerifyKubernetesWorkload(ctx context.Context, step WorkerRunnableStep, identity repository.WorkloadBinding, launchDigest string) error {
	binder, ok := w.builds.(interface {
		VerifyWorkload(context.Context, string, repository.WorkloadBinding, string) (string, error)
	})
	if !ok {
		return errKubernetesExecutionCapabilityUnavailable
	}
	digest, err := binder.VerifyWorkload(ctx, step.JobID, identity, launchDigest)
	if err != nil {
		return err
	}
	if digest != domain.ExecutionJobClaimDigest(step.ClaimToken) {
		return repository.ErrWorkloadLeaseTransition
	}
	return nil
}

func (w *ExecutionWorkerService) GetExecutionJob(ctx context.Context, jobID string) (domain.ExecutionJob, error) {
	boundary, ok := w.builds.(kubernetesExecutionBoundary)
	if !ok {
		return domain.ExecutionJob{}, errKubernetesExecutionCapabilityUnavailable
	}
	return boundary.GetJobByID(ctx, jobID)
}

func (w *ExecutionWorkerService) GetBuild(ctx context.Context, buildID string) (domain.Build, error) {
	return w.builds.GetBuild(ctx, buildID)
}

func (w *ExecutionWorkerService) AuthorizeFreshLaunch(ctx context.Context, step WorkerRunnableStep) error {
	if authorizer, ok := w.builds.(interface {
		AuthorizeExecutionLaunch(context.Context, string, string, string, string, time.Time) error
	}); ok {
		return authorizer.AuthorizeExecutionLaunch(ctx, step.BuildID, step.JobID, step.ClaimToken, step.SCMGrantIncarnation, w.clock().UTC())
	}
	build, err := w.builds.GetBuild(ctx, step.BuildID)
	if err != nil {
		return err
	}
	if repository.HasSCMBuildIdentity(build) {
		return repository.ErrSCMProjectAccessDenied
	}
	return nil
}

func (w *ExecutionWorkerService) GetBuildSteps(ctx context.Context, buildID string) ([]domain.BuildStep, error) {
	return w.builds.GetBuildSteps(ctx, buildID)
}

func (w *ExecutionWorkerService) CompleteKubernetesRunnableStep(ctx context.Context, step WorkerRunnableStep, result runner.RunStepResult) (repository.StepCompletionOutcome, error) {
	if step.EvidenceBacked {
		return repository.StepCompletionInvalidTransition, repository.ErrExecutionEvidenceRequired
	}
	boundary, ok := w.builds.(kubernetesExecutionBoundary)
	if !ok {
		step.logLifecycle("ERROR", "execution_failed", observability.LifecycleValue("reason", "completion_unavailable"))
		return repository.StepCompletionInvalidTransition, errKubernetesExecutionCapabilityUnavailable
	}
	report, err := boundary.HandleStepResult(ctx, runner.RunStepRequest{
		BuildID: step.BuildID, JobID: step.JobID, StepID: step.StepID, StepIndex: step.StepIndex,
		StepName: step.StepName, WorkerID: step.WorkerID, ClaimToken: step.ClaimToken, RequireAtomicExecutionCompletion: true,
	}, result)
	step.logCompletion(result, report, err)
	if err == nil && report.SideEffectErr != nil {
		err = report.SideEffectErr
	}
	return report.CompletionOutcome, err
}

func (w *ExecutionWorkerService) KubernetesLeaseDuration() time.Duration {
	return w.leaseDuration
}

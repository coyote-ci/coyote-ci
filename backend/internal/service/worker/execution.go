package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/pipeline"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
)

func (w *ExecutionWorkerService) ExecuteRunnableStep(ctx context.Context, step WorkerRunnableStep) (WorkerStepExecutionReport, error) {
	if step.EvidenceBacked {
		return WorkerStepExecutionReport{}, repository.ErrExecutionEvidenceRequired
	}
	w.recordHeartbeat(ctx, true)

	report := WorkerStepExecutionReport{
		BuildID: step.BuildID,
		Step: domain.BuildStep{
			Name:   step.StepName,
			Status: domain.BuildStepStatusPending,
		},
	}

	build, buildErr := w.builds.GetBuild(ctx, step.BuildID)
	if buildErr == nil && domain.IsTerminalBuildStatus(build.Status) {
		finishedAt := time.Now().UTC()
		report.Step.Status = domain.BuildStepStatusCanceled
		report.Step.FinishedAt = &finishedAt
		step.logLifecycle("DEBUG", "execution_skipped", observability.LifecycleValue("reason", "build_terminal"))
		return report, nil
	}
	if buildErr != nil && !errors.Is(buildErr, buildsvc.ErrBuildNotFound) {
		step.logLifecycle("ERROR", "execution_start_failed", observability.LifecycleValue("reason", "build_lookup_failed"))
		return report, buildErr
	}
	requested, profileErr := pipeline.ResourceProfileForNode(build.PipelineConfigYAML, step.NodeID)
	if profileErr != nil || requested != "" || step.Resources != nil {
		now := w.clock().UTC()
		message := "explicit resource profiles require Kubernetes command execution"
		if profileErr != nil {
			message = profileErr.Error()
		}
		report.Result = runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: message, StartedAt: now, FinishedAt: now}
		report.Step.Status = domain.BuildStepStatusFailed
		if step.JobID == "" {
			return report, errors.New(message)
		}
		_, completeErr := w.CompleteKubernetesRunnableStep(ctx, step, report.Result)
		return report, completeErr
	}

	step.logLifecycle("INFO", "execution_started")

	startedAt := time.Now().UTC()
	report.Step.Status = domain.BuildStepStatusRunning
	report.Step.StartedAt = &startedAt

	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatDone := make(chan struct{})
	heartbeatInterval := w.heartbeatIntervalForStep(step)
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()

		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				w.recordHeartbeat(heartbeatCtx, true)
				cont, renewErr := w.renewStepLease(heartbeatCtx, step)
				if renewErr != nil {
					step.logLifecycle("DEBUG", "execution_lease_renewal_failed", observability.LifecycleValue("reason", "lease_persist_failed"))
					continue
				}
				if !cont {
					return
				}
			}
		}
	}()

	result, completionReport, err := w.builds.RunStep(ctx, runner.RunStepRequest{
		SCMGrantIncarnation: step.SCMGrantIncarnation,
		BuildID:             step.BuildID,
		JobID:               step.JobID,
		StepID:              step.StepID,
		StepIndex:           step.StepIndex,
		StepName:            step.StepName,
		WorkerID:            step.WorkerID,
		ClaimToken:          step.ClaimToken,
		Image:               step.Image,
		Command:             step.Command,
		Args:                step.Args,
		Env:                 step.Env,
		WorkingDir:          step.WorkingDir,
		TimeoutSeconds:      step.TimeoutSeconds,
	})
	stopHeartbeat()
	<-heartbeatDone
	report.Result = result

	completedAt := time.Now().UTC()
	report.Step.FinishedAt = &completedAt
	completionOutcome := completionReport.CompletionOutcome
	step.logCompletion(result, completionReport, err)
	if completionReport.SideEffectErr != nil {
		sideEffectMessage := completionReport.SideEffectErr.Error()
		report.SideEffectError = &sideEffectMessage
	}

	if err != nil {
		report.Step.Status = domain.BuildStepStatusFailed
		return report, err
	}

	if completionOutcome == repository.StepCompletionStaleClaim {
		atomic.AddInt64(&w.staleComplete, 1)
		return report, nil
	}
	if completionOutcome == repository.StepCompletionDuplicateTerminal {
		return report, nil
	}
	if completionOutcome == repository.StepCompletionInvalidTransition {
		return report, nil
	}

	if result.Status == runner.RunStepStatusSuccess {
		report.Step.Status = domain.BuildStepStatusSuccess
		return report, nil
	}

	report.Step.Status = domain.BuildStepStatusFailed
	return report, nil
}

func (step WorkerRunnableStep) logLifecycle(level, event string, fields ...observability.LifecycleField) {
	observability.LogExecutionLifecycle(level, event, "worker", append(step.LifecycleFields(), fields...)...)
}

func (step WorkerRunnableStep) logCompletion(result runner.RunStepResult, report buildsvc.StepCompletionReport, runErr error) {
	switch {
	case report.CompletionUnconfirmed:
	case report.CompletionOutcome == repository.StepCompletionCompleted:
		fields := []observability.LifecycleField{
			observability.LifecycleValue("outcome", string(result.Status)),
			observability.LifecycleNumber("exit_code", int64(result.ExitCode)),
		}
		if !result.StartedAt.IsZero() && !result.FinishedAt.IsZero() && !result.FinishedAt.Before(result.StartedAt) {
			fields = append(fields, observability.LifecycleNumber("duration_ms", result.FinishedAt.Sub(result.StartedAt).Milliseconds()))
		}
		step.logLifecycle("INFO", "execution_completed", fields...)
	case report.CompletionOutcome == repository.StepCompletionStaleClaim, report.CompletionOutcome == repository.StepCompletionInvalidTransition:
		step.logLifecycle("WARN", "execution_completion_rejected", observability.LifecycleValue("reason", string(report.CompletionOutcome)))
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		step.logLifecycle("ERROR", "execution_failed", observability.LifecycleValue("reason", "execution_or_persistence_failed"))
	}
	if report.SideEffectErr != nil {
		step.logLifecycle("WARN", "execution_side_effect_failed", observability.LifecycleValue("reason", "post_persist_side_effect_failed"))
	}
}

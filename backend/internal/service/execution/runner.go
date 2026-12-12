package execution

import (
	"context"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
)

type StepRunOutcome struct {
	Result       runner.RunStepResult
	ExecutionErr error
}

type StepRunner struct {
	runner runner.Runner
}

func NewStepRunner(stepRunner runner.Runner) *StepRunner {
	return &StepRunner{runner: stepRunner}
}

func (r *StepRunner) Run(ctx context.Context, executionContext StepExecutionContext, logManager *ExecutionLogManager) StepRunOutcome {
	request := executionContext.ExecutionRequest
	result, runErr := r.execute(ctx, request, logManager)
	identity := observability.ExecutionIdentity{BuildID: executionContext.Build.ID, WorkerID: request.WorkerID, StepIndex: -1}
	if executionContext.Step != nil {
		identity.StepID, identity.StepIndex = executionContext.Step.ID, executionContext.Step.StepIndex
		identity.ExecutionKind = string(executionContext.Step.ExecutionKind)
	}
	if job := executionContext.PersistedJob; job != nil {
		identity.JobID, identity.AttemptNumber = job.ID, job.AttemptNumber
	}
	if runErr != nil {
		observability.LogExecutionLifecycle("WARN", "execution_runner_failed", "worker", append(identity.Fields(), observability.LifecycleValue("reason", "runner_error"))...)
		now := time.Now().UTC()
		return StepRunOutcome{
			Result: runner.RunStepResult{
				Status:     runner.RunStepStatusFailed,
				ExitCode:   -1,
				Stderr:     runErr.Error(),
				StartedAt:  now,
				FinishedAt: now,
			},
			ExecutionErr: runErr,
		}
	}
	fields := append(identity.Fields(), observability.LifecycleValue("outcome", string(result.Status)), observability.LifecycleNumber("exit_code", int64(result.ExitCode)))
	if !result.StartedAt.IsZero() && !result.FinishedAt.IsZero() && !result.FinishedAt.Before(result.StartedAt) {
		fields = append(fields, observability.LifecycleNumber("duration_ms", result.FinishedAt.Sub(result.StartedAt).Milliseconds()))
	}
	observability.LogExecutionLifecycle("INFO", "execution_result_observed", "worker", fields...)
	return StepRunOutcome{Result: result}
}

func (r *StepRunner) execute(ctx context.Context, request runner.RunStepRequest, logManager *ExecutionLogManager) (runner.RunStepResult, error) {
	if streamingRunner, ok := r.runner.(runner.StreamingRunner); ok {
		return streamingRunner.RunStepStream(ctx, request, func(chunk runner.StepOutputChunk) error {
			return logManager.PersistRunnerChunk(ctx, chunk)
		})
	}

	result, err := r.runner.RunStep(ctx, request)
	if err != nil {
		return runner.RunStepResult{}, err
	}
	logManager.BackfillNonStreamingOutput(ctx, result)
	return result, nil
}

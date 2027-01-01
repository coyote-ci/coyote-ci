package build

import (
	"context"
	"errors"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
)

func (s *BuildService) HandleStepResult(ctx context.Context, request runner.RunStepRequest, result runner.RunStepResult) (StepCompletionReport, error) {
	return s.handleStepResult(ctx, request, result, false, false)
}

func (s *BuildService) ReadEvidenceReconciliation(ctx context.Context, jobID string) (repository.ExecutionEvidenceReconciliation, error) {
	reader, ok := s.executionJobRepo.(repository.ExecutionEvidenceReconciliationRepository)
	if !ok {
		return repository.ExecutionEvidenceReconciliation{}, repository.ErrExecutionEvidenceRequired
	}
	return reader.ReadEvidenceReconciliation(ctx, jobID)
}

func (s *BuildService) PrepareEvidence(ctx context.Context, claim repository.ExecutionEvidenceClaim, descriptor domain.ExecutionEvidenceDescriptor) error {
	store, ok := s.executionJobRepo.(repository.ExecutionEvidenceRepository)
	if !ok {
		return repository.ErrExecutionEvidenceRequired
	}
	return store.PrepareEvidence(ctx, claim, descriptor)
}

func (s *BuildService) RecordEvidence(ctx context.Context, report repository.ExecutionEvidenceReport) error {
	store, ok := s.executionJobRepo.(repository.ExecutionEvidenceRepository)
	if !ok {
		return repository.ErrExecutionEvidenceRequired
	}
	return store.RecordEvidence(ctx, report)
}

func (s *BuildService) FinalizeExecutionEvidence(ctx context.Context, request repository.FinalizeExecutionEvidenceRequest) (repository.ExecutionEvidenceFinalization, error) {
	finalizer, ok := s.executionJobRepo.(repository.ExecutionEvidenceFinalizationRepository)
	if !ok {
		return repository.ExecutionEvidenceFinalization{}, repository.ErrExecutionEvidenceRequired
	}
	result, err := finalizer.FinalizeExecutionEvidence(ctx, request)
	if err != nil {
		return repository.ExecutionEvidenceFinalization{}, mapRepoErr(err)
	}
	if result.Step.Outcome == repository.StepCompletionCompleted {
		return result, s.postTerminalBuildByID(ctx, request.BuildID, result.Step.BuildBecameSuccessful, false)
	}
	return result, nil
}

func (s *BuildService) handleStepResult(ctx context.Context, request runner.RunStepRequest, result runner.RunStepResult, skipLegacyLogWrite bool, deferArtifactTagging bool) (StepCompletionReport, error) {
	stepStatus := domain.BuildStepStatusSuccess
	if result.Status == runner.RunStepStatusFailed {
		stepStatus = domain.BuildStepStatusFailed
	}

	var stepError *string
	if stepStatus == domain.BuildStepStatusFailed {
		message := strings.TrimSpace(result.Stderr)
		if message != "" {
			stepError = &message
		}
	}

	var stdout *string
	if result.Stdout != "" {
		stdoutValue := result.Stdout
		stdout = &stdoutValue
	}

	var stderr *string
	if result.Stderr != "" {
		stderrValue := result.Stderr
		stderr = &stderrValue
	}

	exitCode := result.ExitCode
	commandExitCode := &exitCode
	if result.WorkspacePrepareFailed {
		commandExitCode = nil
	}
	completionUpdate := repository.StepUpdate{
		Status:       stepStatus,
		ExitCode:     commandExitCode,
		Stdout:       stdout,
		Stderr:       stderr,
		ErrorMessage: stepError,
		StartedAt:    &result.StartedAt,
		FinishedAt:   &result.FinishedAt,
	}

	claimToken := strings.TrimSpace(request.ClaimToken)
	if claimToken == "" {
		return StepCompletionReport{CompletionOutcome: repository.StepCompletionInvalidTransition}, nil
	}
	if stepStatus == domain.BuildStepStatusSuccess && strings.TrimSpace(request.JobID) != "" {
		atomicRepo, ok := s.executionJobRepo.(repository.ExecutionJobCompletionRepository)
		if !ok {
			return unconfirmedStepCompletion(errors.New("execution job repository does not support atomic successful completion"))
		}
		completed, _, outcome, completeErr := atomicRepo.CompleteSuccessfulStepAndJob(ctx, repository.CompleteSuccessfulStepAndJobRequest{
			JobID: request.JobID, ClaimToken: claimToken, FinishedAt: result.FinishedAt, ExitCode: result.ExitCode,
			Diagnostic:  result.Diagnostic,
			StepRequest: repository.CompleteStepRequest{BuildID: request.BuildID, StepIndex: request.StepIndex, ClaimToken: claimToken, RequireClaim: true, Update: completionUpdate},
		})
		if completeErr != nil {
			return unconfirmedStepCompletion(mapRepoErr(completeErr))
		}
		report := StepCompletionReport{Step: completed.Step, CompletionOutcome: outcome, BuildBecameSuccessful: outcome == repository.StepCompletionCompleted && completed.BuildBecameSuccessful}
		report.SideEffectErr = s.postTerminalBuildByID(ctx, request.BuildID, report.BuildBecameSuccessful, deferArtifactTagging)
		if skipLegacyLogWrite {
			return report, nil
		}
		if writeErr := writeExecutionOutputLogs(ctx, s.logSink, request.BuildID, request.StepName, result.Stdout); writeErr != nil {
			report.SideEffectErr = errors.Join(report.SideEffectErr, writeErr)
			return report, nil
		}
		if writeErr := writeExecutionOutputLogs(ctx, s.logSink, request.BuildID, request.StepName, result.Stderr); writeErr != nil {
			report.SideEffectErr = errors.Join(report.SideEffectErr, writeErr)
		}
		return report, nil
	}

	if stepStatus == domain.BuildStepStatusFailed && strings.TrimSpace(request.JobID) != "" {
		atomicRepo, ok := s.executionJobRepo.(repository.ExecutionJobCompletionRepository)
		if !ok {
			return unconfirmedStepCompletion(errors.New("execution job repository does not support atomic failed completion"))
		}
		message := "step execution failed"
		if stepError != nil {
			message = *stepError
		}
		completed, _, outcome, completeErr := atomicRepo.CompleteFailedStepAndJob(ctx, repository.CompleteFailedStepAndJobRequest{
			CleanupTarget: result.CleanupTarget,
			JobID:         request.JobID, ClaimToken: claimToken, FinishedAt: result.FinishedAt, ErrorMessage: message, FailureKind: executionFailureKind(result), ExitCode: &exitCode,
			Diagnostic:  result.Diagnostic,
			StepRequest: repository.CompleteStepRequest{BuildID: request.BuildID, StepIndex: request.StepIndex, ClaimToken: claimToken, RequireClaim: true, Update: completionUpdate},
		})
		if completeErr != nil {
			return unconfirmedStepCompletion(mapRepoErr(completeErr))
		}
		report := StepCompletionReport{Step: completed.Step, CompletionOutcome: outcome}
		report.SideEffectErr = s.postTerminalBuildByID(ctx, request.BuildID, false, deferArtifactTagging)
		if skipLegacyLogWrite {
			return report, nil
		}
		if writeErr := writeExecutionOutputLogs(ctx, s.logSink, request.BuildID, request.StepName, result.Stdout); writeErr != nil {
			report.SideEffectErr = errors.Join(report.SideEffectErr, writeErr)
			return report, nil
		}
		if writeErr := writeExecutionOutputLogs(ctx, s.logSink, request.BuildID, request.StepName, result.Stderr); writeErr != nil {
			report.SideEffectErr = errors.Join(report.SideEffectErr, writeErr)
		}
		return report, nil
	}

	completionResult, err := s.buildRepo.CompleteStep(ctx, repository.CompleteStepRequest{
		BuildID:      request.BuildID,
		StepIndex:    request.StepIndex,
		ClaimToken:   claimToken,
		RequireClaim: true,
		Update:       completionUpdate,
	})
	if err != nil {
		return unconfirmedStepCompletion(mapRepoErr(err))
	}

	if completionResult.Outcome != repository.StepCompletionCompleted {
		return StepCompletionReport{Step: completionResult.Step, CompletionOutcome: completionResult.Outcome}, nil
	}

	report := StepCompletionReport{Step: completionResult.Step, CompletionOutcome: repository.StepCompletionCompleted, BuildBecameSuccessful: completionResult.BuildBecameSuccessful}
	report.SideEffectErr = errors.Join(report.SideEffectErr, s.postTerminalBuildByID(ctx, request.BuildID, report.BuildBecameSuccessful, deferArtifactTagging))

	if skipLegacyLogWrite {
		return report, nil
	}
	if err := writeExecutionOutputLogs(ctx, s.logSink, request.BuildID, request.StepName, result.Stdout); err != nil {
		report.SideEffectErr = errors.Join(report.SideEffectErr, err)
		return report, nil
	}
	if err := writeExecutionOutputLogs(ctx, s.logSink, request.BuildID, request.StepName, result.Stderr); err != nil {
		report.SideEffectErr = errors.Join(report.SideEffectErr, err)
		return report, nil
	}

	return report, nil
}

func unconfirmedStepCompletion(err error) (StepCompletionReport, error) {
	return StepCompletionReport{CompletionOutcome: repository.StepCompletionInvalidTransition, CompletionUnconfirmed: true}, err
}

func executionFailureKind(result runner.RunStepResult) domain.ExecutionFailureKind {
	if result.WorkspacePrepareFailed && !result.TimedOut {
		return domain.ExecutionFailureKindWorkspace
	}
	if strings.HasPrefix(result.Stderr, "workspace revision: ") {
		return domain.ExecutionFailureKindWorkspace
	}
	if result.TimedOut {
		return domain.ExecutionFailureKindTimeout
	}
	return domain.ExecutionFailureKindExecution
}

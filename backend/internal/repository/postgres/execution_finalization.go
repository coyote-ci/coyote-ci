package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var _ repository.ExecutionEvidenceFinalizationRepository = (*ExecutionJobRepository)(nil)

type executionReconciliationDeadline struct {
	phase          *domain.ExecutionReconciliationPhase
	phaseAt        *time.Time
	interruptionAt *time.Time
}

func (r *ExecutionJobRepository) FinalizeExecutionEvidence(ctx context.Context, request repository.FinalizeExecutionEvidenceRequest) (repository.ExecutionEvidenceFinalization, error) {
	var result repository.ExecutionEvidenceFinalization
	if request.PrelaunchLimit <= 0 || request.PostCommandLimit <= 0 || request.InterruptionDrain < 0 || request.AdvisoryDrain < 0 {
		return result, repository.ErrExecutionEvidenceInvalid
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	buildStatus, err := lockBuildStatusTx(ctx, tx, request.BuildID)
	if err != nil {
		return result, err
	}
	job, err := scanExecutionJob(tx.QueryRowContext(ctx, `SELECT `+executionJobColumns+` FROM build_jobs WHERE id=$1 AND build_id=$2 FOR UPDATE`, request.JobID, request.BuildID))
	if errors.Is(err, sql.ErrNoRows) {
		return result, repository.ErrExecutionJobNotFound
	}
	if err != nil {
		return result, err
	}
	result.Job = job
	if domain.IsTerminalExecutionJobStatus(job.Status) {
		result.Step.Outcome = repository.StepCompletionDuplicateTerminal
		return result, nil
	}
	if buildStatus != domain.BuildStatusRunning || job.Status != domain.ExecutionJobStatusRunning || job.StepID == "" {
		result.Step.Outcome = repository.StepCompletionInvalidTransition
		return result, nil
	}
	if request.ClaimToken == "" || job.ClaimToken == nil || *job.ClaimToken != request.ClaimToken || job.ClaimExpiresAt == nil {
		result.Step.Outcome = repository.StepCompletionStaleClaim
		return result, nil
	}

	var prior executionReconciliationDeadline
	const selectReconciliationEvidence = `SELECT execution_job_id, protocol_version, backend, operation_policy, launcher_args_digest,
		runtime_instance_id, launch_request_id, launch_authorized_at, facts,
		reconciliation_phase, reconciliation_deadline, reconciliation_interruption_deadline
		FROM execution_attempt_evidence WHERE execution_job_id=$1 FOR UPDATE`
	evidence, err := scanExecutionEvidenceWithDeadline(tx.QueryRowContext(ctx, selectReconciliationEvidence, job.ID), &prior)
	if err != nil {
		return result, err
	}
	artifactFailed, err := readArtifactFailureForFinalization(ctx, tx, evidence)
	if err != nil {
		return result, err
	}
	now, err := evidenceLeaseTime(ctx, tx, *job.ClaimExpiresAt)
	if errors.Is(err, repository.ErrExecutionLaunchStaleClaim) {
		result.Step.Outcome = repository.StepCompletionStaleClaim
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.Phase = evidence.ReconciliationPhase()
	deadlines := executionDeadline(now, result.Phase, prior, evidence.Interrupted(), request)
	result.Deadline = deadlines.effective()
	result.Decision = domain.EvaluateExecutionEvidence(evidence, artifactFailed, result.Deadline != nil && !now.Before(*result.Deadline))
	if result.Decision.AdvisoryOnly {
		deadlines.phaseAt = earlierExecutionDeadline(deadlines.phaseAt, now.Add(request.AdvisoryDrain))
		result.Deadline = deadlines.effective()
		if !now.Before(*result.Deadline) {
			result.Decision = domain.EvaluateExecutionEvidence(evidence, artifactFailed, true)
		}
	}
	if result.Decision.Status != "" {
		if lockErr := lockUnresolvedJobsTx(ctx, tx, job.BuildID); lockErr != nil {
			return repository.ExecutionEvidenceFinalization{}, lockErr
		}
	}
	var stepClaim *string
	var stepLease *time.Time
	var stepStatus domain.BuildStepStatus
	err = tx.QueryRowContext(ctx, `SELECT status, claim_token, lease_expires_at FROM build_steps
		WHERE id=$1 AND build_id=$2 AND step_index=$3 FOR UPDATE`, job.StepID, job.BuildID, job.StepIndex).Scan(&stepStatus, &stepClaim, &stepLease)
	if err != nil {
		return result, err
	}
	now, err = evidenceLeaseTime(ctx, tx, *job.ClaimExpiresAt)
	if errors.Is(err, repository.ErrExecutionLaunchStaleClaim) || (err == nil && (stepStatus != domain.BuildStepStatusRunning || stepClaim == nil || *stepClaim != request.ClaimToken || stepLease == nil || !stepLease.After(now))) {
		return repository.ExecutionEvidenceFinalization{Job: job, Step: repository.CompleteStepResult{Outcome: repository.StepCompletionStaleClaim}}, nil
	}
	if err != nil {
		return result, err
	}
	if prior.phase == nil || *prior.phase != result.Phase || !sameExecutionDeadline(prior.phaseAt, deadlines.phaseAt) || !sameExecutionDeadline(prior.interruptionAt, deadlines.interruptionAt) {
		if _, deadlineErr := tx.ExecContext(ctx, `UPDATE execution_attempt_evidence
			SET reconciliation_phase=$2, reconciliation_deadline=$3, reconciliation_interruption_deadline=$4 WHERE execution_job_id=$1`,
			job.ID, result.Phase, deadlines.phaseAt, deadlines.interruptionAt); deadlineErr != nil {
			return repository.ExecutionEvidenceFinalization{}, deadlineErr
		}
	}
	if result.Decision.Status == "" {
		return result, tx.Commit()
	}
	if err = applyExecutionEvidenceDecision(ctx, tx, &result, now); err != nil {
		return repository.ExecutionEvidenceFinalization{}, err
	}
	if _, err = evidenceLeaseTime(ctx, tx, *earlierExecutionDeadline(job.ClaimExpiresAt, *stepLease)); err != nil {
		if errors.Is(err, repository.ErrExecutionLaunchStaleClaim) {
			return repository.ExecutionEvidenceFinalization{Job: job, Step: repository.CompleteStepResult{Outcome: repository.StepCompletionStaleClaim}}, nil
		}
		return repository.ExecutionEvidenceFinalization{}, err
	}
	if err = tx.Commit(); err != nil {
		return repository.ExecutionEvidenceFinalization{}, err
	}
	return result, nil
}

func readArtifactFailureForFinalization(ctx context.Context, tx *sql.Tx, evidence domain.ExecutionAttemptEvidence) (bool, error) {
	key := (domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceArtifactCollect}).Key()
	if !evidence.CommandTerminal().IsCommandTerminal() || !evidence.Descriptor.HasOperation(domain.EvidenceArtifactCollect) || evidence.Facts[key].Kind != "" {
		return false, nil
	}
	var failed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM execution_artifact_scopes WHERE execution_job_id=$1 AND failed)`, evidence.ExecutionJobID).Scan(&failed)
	return failed, err
}

func executionDeadline(now time.Time, phase domain.ExecutionReconciliationPhase, prior executionReconciliationDeadline, interrupted bool, request repository.FinalizeExecutionEvidenceRequest) executionReconciliationDeadline {
	deadlines := executionReconciliationDeadline{interruptionAt: prior.interruptionAt}
	if prior.phase != nil && *prior.phase == phase {
		deadlines.phaseAt = prior.phaseAt
	}
	if deadlines.phaseAt == nil {
		switch phase {
		case domain.ExecutionPrelaunch:
			deadlines.phaseAt = earlierExecutionDeadline(nil, now.Add(request.PrelaunchLimit))
		case domain.ExecutionPostCommand:
			deadlines.phaseAt = earlierExecutionDeadline(nil, now.Add(request.PostCommandLimit))
		}
	}
	if interrupted && deadlines.interruptionAt == nil {
		deadlines.interruptionAt = earlierExecutionDeadline(nil, now.Add(request.InterruptionDrain))
	}
	return deadlines
}

func (deadlines executionReconciliationDeadline) effective() *time.Time {
	if deadlines.interruptionAt == nil || (deadlines.phaseAt != nil && deadlines.phaseAt.Before(*deadlines.interruptionAt)) {
		return deadlines.phaseAt
	}
	return deadlines.interruptionAt
}

func earlierExecutionDeadline(prior *time.Time, candidate time.Time) *time.Time {
	if prior != nil && !candidate.Before(*prior) {
		return prior
	}
	return &candidate
}

func sameExecutionDeadline(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Equal(*right)
}

func applyExecutionEvidenceDecision(ctx context.Context, tx *sql.Tx, result *repository.ExecutionEvidenceFinalization, finished time.Time) error {
	job, decision := result.Job, result.Decision
	update := repository.StepUpdate{Status: domain.BuildStepStatus(decision.Status), ExitCode: decision.Command.ExitCode, FinishedAt: &finished}
	var diagnostic *domain.ExecutionDiagnostic
	if decision.Code != "" || len(decision.Notices) != 0 {
		diagnostic = &domain.ExecutionDiagnostic{Authoritative: true, Code: decision.Code, ExitCode: decision.Command.ExitCode,
			CommandStarted: decision.StartedAt != nil || decision.Command.IsCommandTerminal(), Notices: decision.Notices}
	}
	if decision.Status == domain.ExecutionJobStatusFailed {
		message := string(decision.Code)
		if decision.Operation != "" {
			message = fmt.Sprintf("%s: %s", message, decision.Operation)
		}
		update.ErrorMessage = &message
	}
	step, updated, err := applyEvidenceStepCompletionUpdateTx(ctx, tx, job.BuildID, job.StepIndex, job.ClaimToken, update)
	if err != nil {
		return err
	}
	if !updated {
		return repository.ErrExecutionLaunchStaleClaim
	}
	if decision.Status == domain.ExecutionJobStatusSuccess {
		result.Job, err = completeSuccessfulJobTx(ctx, tx, job.ID, finished, *decision.Command.ExitCode, diagnostic)
	} else {
		result.Job, err = completeFailedJobTx(ctx, tx, job.ID, finished, *update.ErrorMessage, decision.FailureKind, decision.Command.ExitCode, diagnostic)
	}
	if err != nil {
		return err
	}
	if err = persistCommandTiming(ctx, tx, job.ID, decision); err != nil {
		return err
	}
	becameSuccessful, err := advanceBuildAfterStepCompletionTx(ctx, tx, job.BuildID, job.StepIndex, update.Status, nil)
	if err != nil {
		return err
	}
	result.Step = repository.CompleteStepResult{Step: step, Outcome: repository.StepCompletionCompleted, BuildBecameSuccessful: becameSuccessful}
	return nil
}

func persistCommandTiming(ctx context.Context, tx *sql.Tx, jobID string, decision domain.ExecutionEvidenceDecision) error {
	var ended *time.Time
	if decision.Command.IsCommandTerminal() {
		ended = &decision.Command.ObservedAt
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO execution_job_timings (execution_job_id, timing_json, updated_at)
		SELECT $1, jsonb_build_object('phases', CASE WHEN $2::timestamptz IS NULL AND $3::timestamptz IS NULL THEN '[]'::jsonb
			ELSE jsonb_build_array(jsonb_strip_nulls(jsonb_build_object('name', 'command', 'started_at', $2, 'finished_at', $3))) END), clock_timestamp()
		WHERE $2 IS NOT NULL OR $3 IS NOT NULL OR EXISTS (
			SELECT 1 FROM execution_job_timings WHERE execution_job_id = $1 AND timing_json->'phases' @> '[{"name":"command"}]'::jsonb)
		ON CONFLICT (execution_job_id) DO UPDATE SET
			timing_json = jsonb_set(execution_job_timings.timing_json, '{phases}',
				COALESCE((SELECT jsonb_agg(phase ORDER BY position)
					FROM jsonb_array_elements(COALESCE(NULLIF(execution_job_timings.timing_json->'phases', 'null'::jsonb), '[]'::jsonb))
					WITH ORDINALITY AS existing(phase, position) WHERE phase->>'name' IS DISTINCT FROM 'command'), '[]'::jsonb)
				|| (EXCLUDED.timing_json->'phases')),
			updated_at = EXCLUDED.updated_at`, jobID, decision.StartedAt, ended)
	return err
}

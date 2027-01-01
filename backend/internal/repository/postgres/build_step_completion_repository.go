package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var errGuardedBuildUpdateNoop = errors.New("guarded build update no-op")

const blockedExecutionReason = "execution did not run because the build could not make further progress"

func (r *BuildRepository) CompleteStep(ctx context.Context, request repository.CompleteStepRequest) (repository.CompleteStepResult, error) {
	completionReq := repository.DecideStepCompletion(domain.BuildStepStatusRunning, request.Update.Status, request.RequireClaim, true)
	if !completionReq.AllowUpdate {
		return repository.CompleteStepResult{Outcome: completionReq.Outcome}, nil
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return repository.CompleteStepResult{}, err
	}

	rollback := true
	defer func() {
		if rollback {
			_ = tx.Rollback()
		}
	}()

	if lockErr := lockBuildForCompletionTx(ctx, tx, request.BuildID); lockErr != nil {
		return repository.CompleteStepResult{}, lockErr
	}

	claimToken := (*string)(nil)
	if request.RequireClaim {
		claimToken = &request.ClaimToken
	}

	step, updated, err := applyStepCompletionUpdateTx(ctx, tx, request.BuildID, request.StepIndex, claimToken, request.Update)
	if err != nil {
		return repository.CompleteStepResult{}, err
	}

	if !updated {
		existingStep, outcome, committed, resolveErr := resolveAndCommitConflictTx(ctx, tx, request.BuildID, request.StepIndex, request.RequireClaim, request.RequireClaim)
		if resolveErr != nil {
			return repository.CompleteStepResult{}, resolveErr
		}
		if committed {
			rollback = false
		}
		return repository.CompleteStepResult{Step: existingStep, Outcome: outcome}, nil
	}

	outcome, buildBecameSuccessful, finalizeErr := advanceBuildAndCommitTx(ctx, tx, request.BuildID, request.StepIndex, request.Update.Status, step.ErrorMessage)
	if finalizeErr != nil {
		return repository.CompleteStepResult{}, finalizeErr
	}
	if outcome != repository.StepCompletionCompleted {
		return repository.CompleteStepResult{Outcome: outcome}, nil
	}
	rollback = false
	return repository.CompleteStepResult{Step: step, Outcome: outcome, BuildBecameSuccessful: buildBecameSuccessful}, nil
}

// Lock the build before jobs or steps, and retain it through advancement and commit.
// READ COMMITTED gives subsequent progress queries a fresh snapshot after waiting.
// NO KEY UPDATE also permits foreign-key key-share checks on the parent build.
func lockBuildForCompletionTx(ctx context.Context, tx *sql.Tx, buildID string) error {
	if _, err := lockBuildStatusTx(ctx, tx, buildID); err != nil {
		return err
	}
	return lockUnresolvedJobsTx(ctx, tx, buildID)
}

func lockBuildStatusTx(ctx context.Context, tx *sql.Tx, buildID string) (domain.BuildStatus, error) {
	var status domain.BuildStatus
	err := tx.QueryRowContext(ctx, `SELECT status FROM builds WHERE id = $1 FOR NO KEY UPDATE`, buildID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", repository.ErrBuildNotFound
	}
	return status, err
}

func lockUnresolvedJobsTx(ctx context.Context, tx *sql.Tx, buildID string) error {
	_, err := tx.ExecContext(ctx, `SELECT id FROM build_jobs WHERE build_id = $1 AND status NOT IN ('success', 'failed', 'canceled') ORDER BY id FOR UPDATE`, buildID)
	return err
}

func resolveAndCommitConflictTx(ctx context.Context, tx *sql.Tx, buildID string, stepIndex int, claimRequired bool, allowStale bool) (domain.BuildStep, repository.StepCompletionOutcome, bool, error) {
	existingStep, outcome, err := resolveCompletionConflictTx(ctx, tx, buildID, stepIndex, claimRequired)
	if err != nil {
		return domain.BuildStep{}, repository.StepCompletionInvalidTransition, false, err
	}

	if outcome == repository.StepCompletionDuplicateTerminal || (allowStale && outcome == repository.StepCompletionStaleClaim) {
		if commitErr := tx.Commit(); commitErr != nil {
			return domain.BuildStep{}, repository.StepCompletionInvalidTransition, false, commitErr
		}
		return existingStep, outcome, true, nil
	}

	return domain.BuildStep{}, repository.StepCompletionInvalidTransition, false, nil
}

func advanceBuildAndCommitTx(ctx context.Context, tx *sql.Tx, buildID string, stepIndex int, stepStatus domain.BuildStepStatus, errorMessage *string) (repository.StepCompletionOutcome, bool, error) {
	buildBecameSuccessful, err := advanceBuildAfterStepCompletionTx(ctx, tx, buildID, stepIndex, stepStatus, errorMessage)
	if err != nil {
		if errors.Is(err, errGuardedBuildUpdateNoop) {
			return repository.StepCompletionInvalidTransition, false, nil
		}
		return repository.StepCompletionInvalidTransition, false, err
	}

	if commitErr := tx.Commit(); commitErr != nil {
		return repository.StepCompletionInvalidTransition, false, commitErr
	}

	return repository.StepCompletionCompleted, buildBecameSuccessful, nil
}

func applyStepCompletionUpdateTx(ctx context.Context, tx *sql.Tx, buildID string, stepIndex int, claimToken *string, update repository.StepUpdate) (domain.BuildStep, bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM build_jobs j JOIN execution_attempt_evidence e ON e.execution_job_id=j.id
		WHERE j.build_id=$1 AND j.step_index=$2 AND j.status IN ('queued','running'))`, buildID, stepIndex).Scan(&exists)
	if err != nil {
		return domain.BuildStep{}, false, err
	}
	if exists {
		return domain.BuildStep{}, false, repository.ErrExecutionEvidenceRequired
	}
	return applyStepCompletionTx(ctx, tx, buildID, stepIndex, claimToken, update, false)
}

func applyEvidenceStepCompletionUpdateTx(ctx context.Context, tx *sql.Tx, buildID string, stepIndex int, claimToken *string, update repository.StepUpdate) (domain.BuildStep, bool, error) {
	return applyStepCompletionTx(ctx, tx, buildID, stepIndex, claimToken, update, true)
}

func applyStepCompletionTx(ctx context.Context, tx *sql.Tx, buildID string, stepIndex int, claimToken *string, update repository.StepUpdate, authoritativeExitCode bool) (domain.BuildStep, bool, error) {
	claimTokenExpr := "CASE WHEN $3 IN ('success', 'failed') THEN NULL ELSE claim_token END"
	claimedAtExpr := "CASE WHEN $3 IN ('success', 'failed') THEN NULL ELSE claimed_at END"
	leaseExpr := "CASE WHEN $3 IN ('success', 'failed') THEN NULL ELSE lease_expires_at END"
	claimGuard := ""
	exitCodeExpr := "COALESCE($7, exit_code)"
	if authoritativeExitCode {
		exitCodeExpr = "$7"
	}

	args := []any{buildID, stepIndex, string(update.Status), update.WorkerID, update.StartedAt, update.FinishedAt, update.ExitCode, update.Stdout, update.Stderr, update.ErrorMessage}
	if claimToken != nil {
		claimTokenExpr = "NULL"
		claimedAtExpr = "NULL"
		leaseExpr = "NULL"
		claimGuard = "\n\t\t  AND claim_token = $11"
		args = append(args, *claimToken)
	}

	query := fmt.Sprintf(`
		UPDATE build_steps
		SET status = $3,
			worker_id = COALESCE($4, worker_id),
			claim_token = %s,
			claimed_at = %s,
			lease_expires_at = %s,
			started_at = COALESCE($5, started_at),
			finished_at = COALESCE($6, finished_at),
			exit_code = %s,
			stdout = COALESCE($8, stdout),
			stderr = COALESCE($9, stderr),
			error_message = CASE
				WHEN $3 = 'failed' THEN COALESCE($10, error_message)
				WHEN $10 IS NOT NULL THEN $10
				ELSE NULL
			END
		WHERE build_id = $1
		  AND step_index = $2
		  AND status = 'running'%s
		RETURNING `+stepColumns+`
	`, claimTokenExpr, claimedAtExpr, leaseExpr, exitCodeExpr, claimGuard)

	step, err := scanStep(tx.QueryRowContext(ctx, query, args...))
	if err == nil {
		return step, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BuildStep{}, false, nil
	}
	return domain.BuildStep{}, false, err
}

func resolveCompletionConflictTx(ctx context.Context, tx *sql.Tx, buildID string, stepIndex int, claimRequired bool) (domain.BuildStep, repository.StepCompletionOutcome, error) {
	query := `
		SELECT ` + stepColumns + `
		FROM build_steps
		WHERE build_id = $1 AND step_index = $2
	`

	existingStep, err := scanStep(tx.QueryRowContext(ctx, query, buildID, stepIndex))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.BuildStep{}, repository.StepCompletionInvalidTransition, repository.ErrBuildNotFound
		}
		return domain.BuildStep{}, repository.StepCompletionInvalidTransition, err
	}

	outcome := repository.ClassifyCompletionConflict(existingStep.Status, claimRequired)
	if outcome == repository.StepCompletionDuplicateTerminal || outcome == repository.StepCompletionStaleClaim {
		return existingStep, outcome, nil
	}
	return domain.BuildStep{}, outcome, nil
}

func advanceBuildAfterStepCompletionTx(ctx context.Context, tx *sql.Tx, buildID string, stepIndex int, stepStatus domain.BuildStepStatus, errorMessage *string) (bool, error) {
	if stepStatus == domain.BuildStepStatusSuccess {
		nextIndex := stepIndex + 1
		if err := advanceBuildCurrentStepTx(ctx, tx, buildID, nextIndex); err != nil && !errors.Is(err, errGuardedBuildUpdateNoop) {
			return false, err
		}
	}

	stats, err := loadBuildStepProgressTx(ctx, tx, buildID)
	if err != nil {
		return false, err
	}

	if stats.totalCount > 0 && stats.successCount == stats.totalCount {
		blocked, checkErr := hasExecutionSuccessBlockersTx(ctx, tx, buildID)
		if checkErr != nil || blocked {
			return false, checkErr
		}
		updateErr := updateBuildSuccessTx(ctx, tx, buildID, stepIndex+1)
		return updateErr == nil, updateErr
	}

	if stats.runningCount > 0 {
		return false, nil
	}

	runnableExists, err := hasRunnablePendingStepTx(ctx, tx, buildID)
	if err != nil {
		return false, err
	}
	if runnableExists {
		return false, nil
	}

	if stats.failedCount > 0 || stats.pendingCount > 0 {
		retired, retireErr := retireUnrunExecutionJobsTx(ctx, tx, buildID, blockedExecutionReason)
		if retireErr != nil || !retired {
			return false, retireErr
		}
		return false, updateBuildFailedTx(ctx, tx, buildID, errorMessage)
	}

	return false, nil
}

func hasExecutionSuccessBlockersTx(ctx context.Context, tx *sql.Tx, buildID string) (bool, error) {
	var blocked bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM build_jobs job WHERE job.build_id = $1 AND (
			job.status NOT IN ('success', 'failed', 'canceled')
			OR (job.status <> 'success' AND NOT EXISTS (
				SELECT 1 FROM build_jobs newer
				WHERE newer.build_id = job.build_id AND newer.step_id = job.step_id
				  AND newer.attempt_number > job.attempt_number
			))
		)
	)`, buildID).Scan(&blocked)
	return blocked, err
}

func retireUnrunExecutionJobsTx(ctx context.Context, tx *sql.Tx, buildID, reason string) (bool, error) {
	const query = `
		WITH unresolved AS (
			SELECT * FROM build_jobs WHERE build_id = $1 AND status NOT IN ('success', 'failed', 'canceled')
		), eligible AS (
			SELECT job.id FROM unresolved job
			JOIN build_steps step ON step.id = job.step_id AND step.build_id = job.build_id
			WHERE job.status = 'queued' AND step.status = 'pending'
			  AND job.step_index = step.step_index
			  AND (COALESCE(job.node_id, '') = COALESCE(step.node_id, '')
			       OR (COALESCE(step.node_id, '') = '' AND job.node_id =
			           'node-' || LPAD(step.step_index::text, GREATEST(3, LENGTH(step.step_index::text)), '0')))
			  AND COALESCE(job.depends_on_node_ids, '[]'::jsonb) = COALESCE(step.depends_on_node_ids, '[]'::jsonb)
			  AND job.claim_token IS NULL AND job.claimed_by IS NULL AND job.claim_expires_at IS NULL
			  AND job.started_at IS NULL AND job.finished_at IS NULL AND job.exit_code IS NULL
			  AND job.failure_kind IS NULL AND job.error_message IS NULL AND job.diagnostic_json IS NULL
			  AND job.output_refs_json = '[]'::jsonb
			  AND step.worker_id IS NULL AND step.claim_token IS NULL AND step.claimed_at IS NULL AND step.lease_expires_at IS NULL
			  AND step.started_at IS NULL AND step.finished_at IS NULL AND step.exit_code IS NULL AND step.error_message IS NULL
			  AND step.stdout IS NULL AND step.stderr IS NULL
			  AND NOT EXISTS (SELECT 1 FROM execution_workload_bindings WHERE execution_job_id = job.id)
			  AND NOT EXISTS (SELECT 1 FROM execution_job_timings WHERE execution_job_id = job.id)
			  AND NOT EXISTS (SELECT 1 FROM external_image_builds WHERE execution_job_id = job.id)
			ORDER BY step.id
			FOR UPDATE OF step
		), ready AS (
			SELECT (SELECT count(*) FROM unresolved) = (SELECT count(*) FROM eligible) AS all_unrun
		), retired AS (
			UPDATE build_jobs SET status = 'canceled', finished_at = NOW(), error_message = $2
			WHERE id IN (SELECT id FROM eligible) AND (SELECT all_unrun FROM ready)
			RETURNING step_id
		), retired_steps AS (
			UPDATE build_steps SET status = 'canceled', finished_at = NOW(), error_message = $2
			WHERE id IN (SELECT step_id FROM retired) AND status = 'pending'
		)
		SELECT all_unrun FROM ready`
	var retired bool
	err := tx.QueryRowContext(ctx, query, buildID, reason).Scan(&retired)
	return retired, err
}

type buildStepProgressStats struct {
	totalCount   int
	successCount int
	failedCount  int
	pendingCount int
	runningCount int
}

func loadBuildStepProgressTx(ctx context.Context, tx *sql.Tx, buildID string) (buildStepProgressStats, error) {
	const query = `
		SELECT
			COUNT(*)::int AS total_count,
			COUNT(*) FILTER (WHERE status = 'success')::int AS success_count,
			COUNT(*) FILTER (WHERE status = 'failed')::int AS failed_count,
			COUNT(*) FILTER (WHERE status = 'pending')::int AS pending_count,
			COUNT(*) FILTER (WHERE status = 'running')::int AS running_count
		FROM build_steps
		WHERE build_id = $1
	`

	var stats buildStepProgressStats
	err := tx.QueryRowContext(ctx, query, buildID).Scan(&stats.totalCount, &stats.successCount, &stats.failedCount, &stats.pendingCount, &stats.runningCount)
	if err != nil {
		return buildStepProgressStats{}, err
	}
	return stats, nil
}

func hasRunnablePendingStepTx(ctx context.Context, tx *sql.Tx, buildID string) (bool, error) {
	const query = `
		SELECT EXISTS (
			SELECT 1
			FROM build_steps AS bs
			WHERE bs.build_id = $1
			  AND bs.status = 'pending'
			  AND (
					(
						NULLIF(BTRIM(COALESCE(bs.node_id, '')), '') IS NOT NULL
						AND NOT EXISTS (
							SELECT 1
							FROM jsonb_array_elements_text(COALESCE(bs.depends_on_node_ids, '[]'::jsonb)) AS dep(node_id)
							LEFT JOIN build_steps upstream
								ON upstream.build_id = bs.build_id
							   AND upstream.node_id = dep.node_id
							WHERE upstream.id IS NULL OR upstream.status <> 'success'
						)
					)
					OR (
						NULLIF(BTRIM(COALESCE(bs.node_id, '')), '') IS NULL
						AND NOT EXISTS (
							SELECT 1
							FROM build_steps previous
							WHERE previous.build_id = bs.build_id
							  AND previous.step_index < bs.step_index
							  AND previous.status <> 'success'
						)
					)
			  )
		)
	`

	var exists bool
	if err := tx.QueryRowContext(ctx, query, buildID).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func updateBuildFailedTx(ctx context.Context, tx *sql.Tx, buildID string, errorMessage *string) error {
	const query = `
		UPDATE builds
		SET status = 'failed',
			finished_at = COALESCE(finished_at, NOW()),
			error_message = COALESCE($2::text, error_message, (
				SELECT error_message FROM build_steps WHERE build_id = $1 AND status = 'failed' AND error_message IS NOT NULL
				ORDER BY step_index LIMIT 1
			), 'build cannot make further progress toward success')
		WHERE id = $1
		  AND status = 'running'
	`

	result, err := tx.ExecContext(ctx, query, buildID, errorMessage)
	if err != nil {
		return err
	}
	return expectRowsAffected(result)
}

func updateBuildSuccessTx(ctx context.Context, tx *sql.Tx, buildID string, nextIndex int) error {
	const query = `
		UPDATE builds
		SET status = 'success',
			finished_at = COALESCE(finished_at, NOW()),
			error_message = NULL,
			current_step_index = GREATEST(current_step_index, $2)
		WHERE id = $1
		  AND status = 'running'
	`

	result, err := tx.ExecContext(ctx, query, buildID, nextIndex)
	if err != nil {
		return err
	}
	return expectRowsAffected(result)
}

func advanceBuildCurrentStepTx(ctx context.Context, tx *sql.Tx, buildID string, nextIndex int) error {
	const query = `
		UPDATE builds
		SET current_step_index = GREATEST(current_step_index, $2)
		WHERE id = $1
		  AND status = 'running'
	`

	result, err := tx.ExecContext(ctx, query, buildID, nextIndex)
	if err != nil {
		return err
	}
	return expectRowsAffected(result)
}

func expectRowsAffected(result sql.Result) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return errGuardedBuildUpdateNoop
	}
	return nil
}

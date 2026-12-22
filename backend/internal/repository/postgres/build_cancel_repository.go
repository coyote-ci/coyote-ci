package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

// CancelBuild terminalizes a cancelable build and any cancellable steps/jobs in one transaction.
func (r *BuildRepository) CancelBuild(ctx context.Context, id string, reason string, canceledAt time.Time) (domain.Build, int, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return domain.Build{}, 0, err
	}

	rollback := true
	defer func() {
		if rollback {
			_ = tx.Rollback()
		}
	}()

	lockedBuild, err := scanBuild(tx.QueryRowContext(ctx, `
		SELECT `+buildColumns+`
		FROM builds
		WHERE id = $1
		FOR NO KEY UPDATE
	`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Build{}, 0, repository.ErrBuildNotFound
		}
		return domain.Build{}, 0, err
	}

	if !domain.CanCancelBuild(lockedBuild.Status) {
		return domain.Build{}, 0, repository.ErrInvalidBuildStatusTransition
	}

	canceled, updatedSteps, err := cancelLockedBuild(ctx, tx, id, reason, canceledAt)
	if err != nil {
		return domain.Build{}, 0, err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.Build{}, 0, commitErr
	}
	rollback = false
	return canceled, updatedSteps, nil
}

func cancelLockedBuild(ctx context.Context, tx *sql.Tx, id, reason string, canceledAt time.Time) (domain.Build, int, error) {
	trimmedReason := strings.TrimSpace(reason)
	var reasonPtr *string
	if trimmedReason != "" {
		reasonPtr = &trimmedReason
	}

	if _, updateJobsErr := tx.ExecContext(ctx, `
		UPDATE build_jobs
		SET status = 'canceled',
			claim_token = NULL,
			claimed_by = NULL,
			claim_expires_at = NULL,
			started_at = COALESCE(started_at, $2),
			finished_at = COALESCE(finished_at, $2),
			error_message = COALESCE($3::text, error_message)
		WHERE build_id = $1
		  AND status IN ('queued', 'running')
	`, id, canceledAt, reasonPtr); updateJobsErr != nil {
		return domain.Build{}, 0, updateJobsErr
	}

	stepResult, err := tx.ExecContext(ctx, `
		UPDATE build_steps
		SET status = 'canceled',
			claim_token = NULL,
			claimed_at = NULL,
			lease_expires_at = NULL,
			started_at = COALESCE(started_at, $2),
			finished_at = COALESCE(finished_at, $2),
			error_message = COALESCE($3::text, error_message)
		WHERE build_id = $1
		  AND status IN ('pending', 'running')
	`, id, canceledAt, reasonPtr)
	if err != nil {
		return domain.Build{}, 0, err
	}

	updatedSteps := 0
	affected, err := stepResult.RowsAffected()
	if err != nil {
		return domain.Build{}, 0, err
	}
	updatedSteps = int(affected)

	canceledBuild, err := scanBuild(tx.QueryRowContext(ctx, `
		UPDATE builds
		SET status = 'canceled',
			finished_at = COALESCE(finished_at, $2),
			error_message = COALESCE($3::text, error_message)
		WHERE id = $1
		  AND status IN ('queued', 'preparing', 'running')
		RETURNING `+buildColumns+`
	`, id, canceledAt, reasonPtr))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Build{}, 0, repository.ErrInvalidBuildStatusTransition
		}
		return domain.Build{}, 0, err
	}

	if _, explicit := domain.AuditActorFromContext(ctx); explicit {
		if auditErr := appendResourceAudit(ctx, tx, domain.AuditTargetBuild, canceledBuild.ID, canceledBuild.ProjectID,
			domain.AuditBuildCancel, canceledAt, domain.AuditAudienceProject); auditErr != nil {
			return domain.Build{}, 0, auditErr
		}
	}
	return canceledBuild, updatedSteps, nil
}

func (r *BuildRepository) PrepareQueuedBuild(ctx context.Context, build domain.Build, now time.Time) (domain.Build, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return domain.Build{}, err
	}
	defer func() { _ = tx.Rollback() }()
	identity, incarnation, policyErr := lockExecutionGrant(ctx, tx, build)
	if policyErr != nil && !errors.Is(policyErr, repository.ErrSCMProjectAccessDenied) {
		return domain.Build{}, policyErr
	}
	locked, err := scanBuild(tx.QueryRowContext(ctx, `SELECT `+buildColumns+` FROM builds WHERE id=$1 FOR NO KEY UPDATE`, build.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Build{}, repository.ErrBuildNotFound
	}
	if err != nil {
		return domain.Build{}, err
	}
	if locked.Status != domain.BuildStatusQueued {
		return domain.Build{}, repository.ErrInvalidBuildStatusTransition
	}
	if !repository.SameExecutionSCMIdentity(build, locked) {
		return domain.Build{}, repository.ErrSCMBindingChanged
	}
	if policyErr == nil && incarnation != "" {
		_, policyErr = lockAuthorizedSCMRepository(ctx, tx, identity)
	}
	switch {
	case errors.Is(policyErr, repository.ErrSCMProjectAccessDenied):
		locked, _, err = cancelLockedBuild(ctx, tx, build.ID, repository.ErrSCMProjectAccessDenied.Error(), now)
	case policyErr != nil:
		return domain.Build{}, policyErr
	default:
		locked, err = scanBuild(tx.QueryRowContext(ctx, `UPDATE builds SET status='preparing', error_message=NULL WHERE id=$1 RETURNING `+buildColumns, build.ID))
	}
	if err != nil {
		return domain.Build{}, err
	}
	return locked, tx.Commit()
}

// CancelBuildIncludesExecutionJobs reports that CancelBuild also cancels build_jobs
// atomically, so callers do not need a second execution-job cancellation pass.
func (r *BuildRepository) CancelBuildIncludesExecutionJobs() bool {
	return true
}

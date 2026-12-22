package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func (r *BuildRepository) CheckBuildReplayAccess(ctx context.Context, admission repository.BuildReplayAdmission) error {
	if admission.Mode != domain.BuildSourceRegisteredSCM {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if grantErr := lockSCMProjectAccess(ctx, tx, admission.ProjectID, admission.Identity); grantErr != nil {
		return grantErr
	}
	_, err = lockAuthorizedSCMRepository(ctx, tx, admission.Identity)
	return err
}

func (r *BuildRepository) CreateBuildReplay(ctx context.Context, admission repository.BuildReplayAdmission, plan repository.InitialJobBuildPlan) (domain.Build, error) {
	return r.createBuildReplay(ctx, admission, plan, (*sql.Tx).Commit)
}

func (r *BuildRepository) createBuildReplay(ctx context.Context, admission repository.BuildReplayAdmission, plan repository.InitialJobBuildPlan, commit func(*sql.Tx) error) (domain.Build, error) {
	if validationErr := admission.ValidateBuild(plan.Build); validationErr != nil {
		return domain.Build{}, validationErr
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return domain.Build{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if admission.Mode == domain.BuildSourceRegisteredSCM {
		if grantErr := lockSCMProjectAccess(ctx, tx, admission.ProjectID, admission.Identity); grantErr != nil {
			return domain.Build{}, grantErr
		}
	}
	if counterErr := lockReplayBuildCounter(ctx, tx, plan.Build.JobID); counterErr != nil {
		return domain.Build{}, counterErr
	}
	source, err := lockReplaySource(ctx, tx, admission.SourceID)
	if err != nil {
		return domain.Build{}, err
	}
	if sourceErr := admission.ValidateSource(source); sourceErr != nil {
		return domain.Build{}, sourceErr
	}
	if admission.Mode == domain.BuildSourceRegisteredSCM {
		if _, identityErr := lockAuthorizedSCMRepository(ctx, tx, admission.Identity); identityErr != nil {
			return domain.Build{}, identityErr
		}
	}
	created, err := insertQueuedPlan(ctx, tx, plan.Build, plan.Steps, plan.Jobs, plan.Outputs)
	if err != nil {
		return domain.Build{}, err
	}
	if _, explicit := domain.AuditActorFromContext(ctx); explicit {
		if auditErr := appendReplayAudit(ctx, tx, created, plan.Jobs); auditErr != nil {
			return domain.Build{}, auditErr
		}
	}
	if commitErr := commit(tx); commitErr != nil {
		return domain.Build{}, errors.Join(repository.ErrBuildReplayCommitUnknown, commitErr)
	}
	return created, nil
}

func lockReplayBuildCounter(ctx context.Context, tx *sql.Tx, jobID *string) error {
	if jobID == nil {
		return nil
	}
	var present int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE id=$1 FOR NO KEY UPDATE`, *jobID).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return repository.ErrSCMBindingChanged
	}
	return err
}

func lockReplaySource(ctx context.Context, tx *sql.Tx, sourceID string) (domain.Build, error) {
	var source domain.Build
	var sourceMode sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id, project_id, job_id, repo_url, source_mode, registered_repository_id, scm_connection_id, provider_repository_id
		FROM builds WHERE id=$1 FOR SHARE`, sourceID).Scan(&source.ID, &source.ProjectID, &source.JobID, &source.RepoURL, &sourceMode,
		&source.RegisteredRepositoryID, &source.SCMConnectionID, &source.ProviderRepositoryID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Build{}, repository.ErrSCMBindingChanged
	}
	source.SourceMode = domain.BuildSourceMode(sourceMode.String)
	return source, err
}

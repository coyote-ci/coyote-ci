package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type JobRepository struct {
	db *sql.DB
}

func NewJobRepository(db *sql.DB) *JobRepository {
	return &JobRepository{db: db}
}

func (r *JobRepository) Create(ctx context.Context, job domain.Job) (domain.Job, error) {
	return insertJob(ctx, r.db, job)
}

func insertJob(ctx context.Context, db projectQuerier, job domain.Job) (domain.Job, error) {
	const query = `
		INSERT INTO jobs (id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::jsonb, $14::jsonb, $15::jsonb, $16, $17, $18, $19, $20)
		RETURNING id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
	`

	branchAllowlistJSON, err := json.Marshal(job.BranchAllowlist)
	if err != nil {
		return domain.Job{}, err
	}
	tagAllowlistJSON, err := json.Marshal(job.TagAllowlist)
	if err != nil {
		return domain.Job{}, err
	}
	artifactTriggersJSON, err := json.Marshal(domain.NormalizeJobArtifactTriggers(job.ArtifactTriggers))
	if err != nil {
		return domain.Job{}, err
	}

	return scanJob(db.QueryRowContext(ctx, query,
		job.ID,
		job.ProjectID,
		job.Name,
		domain.NormalizePriority(job.Priority),
		job.RepositoryID,
		job.RepositoryURL,
		nilIfBlank(job.DefaultRef),
		job.DefaultCommitSHA,
		job.PushEnabled,
		job.PullRequestEnabled,
		job.PushBranch,
		nilIfBlank(string(job.TriggerMode)),
		string(branchAllowlistJSON),
		string(tagAllowlistJSON),
		string(artifactTriggersJSON),
		nilIfBlank(job.PipelineYAML),
		job.PipelinePath,
		job.Enabled,
		job.CreatedAt,
		job.UpdatedAt,
	))
}

func (r *JobRepository) CreateAudited(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan) (domain.Job, domain.Build, error) {
	return r.createAudited(ctx, job, plan, nil, "")
}

func (r *JobRepository) CreateAuthorizedSCMJob(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan, identity domain.RepositoryIdentitySnapshot) (domain.Job, domain.Build, error) {
	return r.createAudited(ctx, job, plan, &identity, "")
}

func (r *JobRepository) CreateFencedSCMJob(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan, identity domain.RepositoryIdentitySnapshot, incarnation string) (domain.Job, domain.Build, error) {
	if incarnation == "" {
		return domain.Job{}, domain.Build{}, repository.ErrSCMProjectAccessDenied
	}
	return r.createAudited(ctx, job, plan, &identity, incarnation)
}

func (r *JobRepository) CreateAuthorizedSCMJobBuild(ctx context.Context, admission repository.SCMJobBuildAdmission, plan repository.InitialJobBuildPlan) (domain.Build, error) {
	if validationErr := admission.ValidateBuild(plan.Build); validationErr != nil {
		return domain.Build{}, validationErr
	}
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (domain.Build, error) {
		if grantErr := lockSCMProjectAccess(ctx, tx, admission.ProjectID, admission.Identity); grantErr != nil {
			return domain.Build{}, grantErr
		}
		if bindingErr := lockSCMJobBuildBinding(ctx, tx, admission); bindingErr != nil {
			return domain.Build{}, bindingErr
		}
		return insertQueuedPlan(ctx, tx, plan.Build, plan.Steps, plan.Jobs, plan.Outputs)
	})
}

func lockSCMJobBuildBinding(ctx context.Context, tx *sql.Tx, admission repository.SCMJobBuildAdmission) error {
	var job domain.Job
	err := tx.QueryRowContext(ctx, `SELECT id, project_id, repository_id, repository_url, updated_at, enabled FROM jobs WHERE id=$1 FOR NO KEY UPDATE`, admission.JobID).
		Scan(&job.ID, &job.ProjectID, &job.RepositoryID, &job.RepositoryURL, &job.UpdatedAt, &job.Enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return repository.ErrSCMBindingChanged
	}
	if err != nil {
		return err
	}
	if bindingErr := admission.ValidateJob(job); bindingErr != nil {
		return bindingErr
	}
	cloneURL, err := lockAuthorizedSCMRepository(ctx, tx, admission.Identity)
	if err != nil {
		return err
	}
	if cloneURL != admission.RepositoryURL {
		return repository.ErrSCMBindingChanged
	}
	return nil
}

func (r *JobRepository) createAudited(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan, identity *domain.RepositoryIdentitySnapshot, incarnation string) (domain.Job, domain.Build, error) {
	type result struct {
		job   domain.Job
		build domain.Build
	}
	created, err := auditTransaction(ctx, r.db, func(tx *sql.Tx) (result, error) {
		if identityErr := repository.ValidateInitialSCMJobBinding(job, plan, identity); identityErr != nil {
			return result{}, identityErr
		}
		if identity != nil {
			var grantErr error
			if incarnation == "" {
				grantErr = lockSCMProjectAccess(ctx, tx, job.ProjectID, *identity)
			} else {
				_, grantErr = lockProjectConnectionIncarnation(ctx, tx, job.ProjectID, identity.SCMConnectionID, incarnation)
			}
			if grantErr != nil {
				return result{}, grantErr
			}
			cloneURL, authzErr := lockAuthorizedSCMRepository(ctx, tx, *identity)
			if authzErr != nil {
				return result{}, authzErr
			}
			if job.RepositoryURL != cloneURL {
				return result{}, repository.ErrSCMBindingChanged
			}
		}
		stored, err := insertJob(ctx, tx, job)
		if err != nil {
			return result{}, err
		}
		if job.ManagedImageConfig != nil {
			config := *job.ManagedImageConfig
			config.JobID = stored.ID
			updated, configErr := upsertJobManagedImageConfig(ctx, tx, config)
			if configErr != nil {
				return result{}, configErr
			}
			stored.ManagedImageConfig = &updated
		}
		var build domain.Build
		if plan != nil {
			var planErr error
			build, planErr = insertQueuedPlan(ctx, tx, plan.Build, plan.Steps, plan.Jobs, plan.Outputs)
			if planErr != nil {
				return result{}, planErr
			}
		}
		return result{job: stored, build: build}, appendResourceAudit(ctx, tx, domain.AuditTargetJob, stored.ID, stored.ProjectID,
			domain.AuditJobCreate, stored.CreatedAt, domain.AuditAudienceProject)
	})
	return created.job, created.build, err
}

func (r *JobRepository) Delete(ctx context.Context, id string) error {
	const query = `
		DELETE FROM jobs
		WHERE id = $1
	`

	result, err := r.db.ExecContext(ctx, query, id)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return repository.ErrJobNotFound
	}
	return nil
}

func (r *JobRepository) DeleteAudited(ctx context.Context, id string, now time.Time) error {
	_, err := auditTransaction(ctx, r.db, func(tx *sql.Tx) (struct{}, error) {
		var projectID string
		deleteErr := tx.QueryRowContext(ctx, `DELETE FROM jobs WHERE id=$1 RETURNING project_id`, id).Scan(&projectID)
		if errors.Is(deleteErr, sql.ErrNoRows) {
			return struct{}{}, repository.ErrJobNotFound
		}
		if deleteErr != nil {
			return struct{}{}, deleteErr
		}
		return struct{}{}, appendResourceAudit(ctx, tx, domain.AuditTargetJob, id, projectID, domain.AuditJobDelete, now, domain.AuditAudienceProject)
	})
	return err
}

func (r *JobRepository) List(ctx context.Context) (jobs []domain.Job, err error) {
	const query = `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		ORDER BY created_at DESC
	`

	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return jobs, nil
}

func (r *JobRepository) GetByIDs(ctx context.Context, ids []string) (jobs []domain.Job, err error) {
	ids = uniqueJobIDs(ids)
	if len(ids) == 0 {
		return []domain.Job{}, nil
	}

	args := make([]any, 0, len(ids))
	placeholders := make([]string, 0, len(ids))
	for idx, id := range ids {
		args = append(args, id)
		placeholders = append(placeholders, fmt.Sprintf("$%d", idx+1))
	}

	query := `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		WHERE id IN (` + strings.Join(placeholders, ", ") + `)
		ORDER BY created_at DESC, id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.Job, 0, len(ids))
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return jobs, nil
}

func (r *JobRepository) ListPaged(ctx context.Context, params repository.ListParams) (jobs []domain.Job, err error) {
	limit, offset := clampPageParams(params)
	const query = `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		ORDER BY created_at DESC
		LIMIT $1 OFFSET $2
	`

	rows, err := r.db.QueryContext(ctx, query, limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return jobs, nil
}

func (r *JobRepository) ListByProjectID(ctx context.Context, projectID string) (jobs []domain.Job, err error) {
	const query = `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		WHERE project_id = $1
		ORDER BY created_at DESC
	`

	rows, err := r.db.QueryContext(ctx, query, projectID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return jobs, nil
}

func (r *JobRepository) FindByProjectIDAndName(ctx context.Context, projectID string, name string, limit int) (jobs []domain.Job, err error) {
	if limit <= 0 {
		limit = 1
	}

	const query = `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		WHERE project_id = $1 AND name = $2
		ORDER BY created_at DESC, id ASC
		LIMIT $3
	`

	rows, err := r.db.QueryContext(ctx, query, projectID, name, limit)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return jobs, nil
}

func (r *JobRepository) ListPushEnabledByRepository(ctx context.Context, repositoryURL string) (jobs []domain.Job, err error) {
	normalizedRepo := normalizeRepositoryURLForMatch(repositoryURL)
	if normalizedRepo == "" {
		return []domain.Job{}, nil
	}

	// Normalize the stored repository_url in SQL the same way normalizeRepositoryURLForMatch does
	// in Go: lowercase, trim whitespace, strip trailing '/', strip trailing '.git'.
	const query = `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		WHERE enabled = TRUE
		  AND push_enabled = TRUE
		  AND repository_id IS NULL
		  AND REGEXP_REPLACE(REGEXP_REPLACE(LOWER(TRIM(repository_url)), '/$', ''), '\.git$', '') = $1
		ORDER BY created_at DESC
	`

	rows, err := r.db.QueryContext(ctx, query, normalizedRepo)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return jobs, nil
}

func (r *JobRepository) ListPushEnabledByRepositoryID(ctx context.Context, repositoryID string) (jobs []domain.Job, err error) {
	repositoryID = strings.TrimSpace(repositoryID)
	if repositoryID == "" {
		return []domain.Job{}, nil
	}

	const query = `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		WHERE repository_id = $1
		  AND enabled = TRUE
		  AND push_enabled = TRUE
		ORDER BY created_at DESC
	`
	rows, err := r.db.QueryContext(ctx, query, repositoryID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (r *JobRepository) ListPullRequestEnabledByRepositoryID(ctx context.Context, repositoryID string) (jobs []domain.Job, err error) {
	repositoryID = strings.TrimSpace(repositoryID)
	if repositoryID == "" {
		return []domain.Job{}, nil
	}

	const query = `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		WHERE repository_id = $1
		  AND enabled = TRUE
		  AND pull_request_enabled = TRUE
		ORDER BY created_at DESC
	`
	rows, err := r.db.QueryContext(ctx, query, repositoryID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jobs, nil
}

func normalizeRepositoryURLForMatch(value string) string {
	trimmed := strings.TrimSpace(strings.ToLower(value))
	if trimmed == "" {
		return ""
	}
	trimmed = strings.TrimSuffix(trimmed, "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	return trimmed
}

func (r *JobRepository) GetByID(ctx context.Context, id string) (domain.Job, error) {
	return getJobByID(ctx, r.db, id, false)
}

func getJobByID(ctx context.Context, db projectQuerier, id string, lock bool) (domain.Job, error) {
	query := `
		SELECT id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
		FROM jobs
		WHERE id = $1
	`

	if lock {
		query += ` FOR UPDATE`
	}
	job, err := scanJob(db.QueryRowContext(ctx, query, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Job{}, repository.ErrJobNotFound
		}
		return domain.Job{}, err
	}

	return job, nil
}

func (r *JobRepository) Update(ctx context.Context, job domain.Job) (domain.Job, error) {
	return updateJob(ctx, r.db, job)
}

func (r *JobRepository) UpdateAudited(ctx context.Context, id string, change *repository.SCMJobBindingChange, patch func(domain.Job) (domain.Job, error)) (domain.Job, error) {
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (domain.Job, error) {
		if change != nil && change.Target != nil {
			if grantErr := lockSCMProjectAccess(ctx, tx, change.ProjectID, *change.Target); grantErr != nil {
				return domain.Job{}, grantErr
			}
		}
		current, err := getJobByID(ctx, tx, id, true)
		if err != nil {
			return domain.Job{}, err
		}
		config, configErr := getJobManagedImageConfig(ctx, tx, id)
		if configErr == nil {
			current.ManagedImageConfig = &config
		} else if !errors.Is(configErr, repository.ErrJobManagedImageConfigNotFound) {
			return domain.Job{}, configErr
		}
		next, patchErr := patch(current)
		if patchErr != nil {
			return domain.Job{}, patchErr
		}
		if bindingErr := change.Validate(current, next); bindingErr != nil {
			return domain.Job{}, bindingErr
		}
		if change != nil && change.Target != nil {
			cloneURL, authzErr := lockAuthorizedSCMRepository(ctx, tx, *change.Target)
			if authzErr != nil {
				return domain.Job{}, authzErr
			}
			if next.RepositoryURL != cloneURL {
				return domain.Job{}, repository.ErrSCMBindingChanged
			}
		}
		configChanged := !sameJobManagedImageConfig(current.ManagedImageConfig, next.ManagedImageConfig)
		if !configChanged && sameJobDefinition(current, next) {
			return current, nil
		}
		updated, updateErr := updateJob(ctx, tx, next)
		if updateErr != nil {
			return domain.Job{}, updateErr
		}
		updated.ManagedImageConfig = current.ManagedImageConfig
		if configChanged {
			if next.ManagedImageConfig == nil {
				if _, deleteErr := tx.ExecContext(ctx, `DELETE FROM job_managed_image_configs WHERE job_id=$1`, id); deleteErr != nil {
					return domain.Job{}, deleteErr
				}
				updated.ManagedImageConfig = nil
			} else {
				candidate := *next.ManagedImageConfig
				candidate.JobID = current.ID
				stored, storeErr := upsertJobManagedImageConfig(ctx, tx, candidate)
				if storeErr != nil {
					return domain.Job{}, storeErr
				}
				updated.ManagedImageConfig = &stored
			}
		}
		return updated, appendResourceAudit(ctx, tx, domain.AuditTargetJob, updated.ID, current.ProjectID,
			domain.AuditJobUpdate, updated.UpdatedAt, domain.AuditAudienceProject)
	})
}

func sameJobDefinition(current, next domain.Job) bool {
	if !slices.Equal(current.BranchAllowlist, next.BranchAllowlist) || !slices.Equal(current.TagAllowlist, next.TagAllowlist) {
		return false
	}
	current.BranchAllowlist, next.BranchAllowlist = nil, nil
	current.TagAllowlist, next.TagAllowlist = nil, nil
	current.ManagedImageConfig, next.ManagedImageConfig = nil, nil
	current.LatestBuild, next.LatestBuild = nil, nil
	current.UpdatedAt, next.UpdatedAt = time.Time{}, time.Time{}
	return reflect.DeepEqual(current, next)
}

func sameJobManagedImageConfig(current, next *domain.JobManagedImageConfig) bool {
	if current == nil || next == nil {
		return current == next
	}
	before, after := *current, *next
	before.UpdatedAt, after.UpdatedAt = time.Time{}, time.Time{}
	return before == after
}

func updateJob(ctx context.Context, db projectQuerier, job domain.Job) (domain.Job, error) {
	const query = `
		UPDATE jobs
		SET project_id = $2,
			name = $3,
			priority = $4,
			repository_id = $5,
			repository_url = $6,
			default_ref = $7,
			default_commit_sha = $8,
			push_enabled = $9,
			pull_request_enabled = $10,
			push_branch = $11,
			trigger_mode = $12,
			branch_allowlist = $13::jsonb,
			tag_allowlist = $14::jsonb,
			artifact_triggers = $15::jsonb,
			pipeline_yaml = $16,
			pipeline_path = $17,
			enabled = $18,
			updated_at = $19
		WHERE id = $1
		RETURNING id, project_id, name, priority, repository_id, repository_url, default_ref, default_commit_sha, push_enabled, pull_request_enabled, push_branch, trigger_mode, branch_allowlist, tag_allowlist, artifact_triggers, pipeline_yaml, pipeline_path, enabled, created_at, updated_at
	`

	branchAllowlistJSON, err := json.Marshal(job.BranchAllowlist)
	if err != nil {
		return domain.Job{}, err
	}
	tagAllowlistJSON, err := json.Marshal(job.TagAllowlist)
	if err != nil {
		return domain.Job{}, err
	}
	artifactTriggersJSON, err := json.Marshal(domain.NormalizeJobArtifactTriggers(job.ArtifactTriggers))
	if err != nil {
		return domain.Job{}, err
	}

	updated, err := scanJob(db.QueryRowContext(ctx, query,
		job.ID,
		job.ProjectID,
		job.Name,
		domain.NormalizePriority(job.Priority),
		job.RepositoryID,
		job.RepositoryURL,
		nilIfBlank(job.DefaultRef),
		job.DefaultCommitSHA,
		job.PushEnabled,
		job.PullRequestEnabled,
		job.PushBranch,
		nilIfBlank(string(job.TriggerMode)),
		string(branchAllowlistJSON),
		string(tagAllowlistJSON),
		string(artifactTriggersJSON),
		nilIfBlank(job.PipelineYAML),
		job.PipelinePath,
		job.Enabled,
		job.UpdatedAt,
	))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Job{}, repository.ErrJobNotFound
		}
		return domain.Job{}, err
	}

	return updated, nil
}

func uniqueJobIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		trimmedID := strings.TrimSpace(id)
		if trimmedID == "" {
			continue
		}
		if _, ok := seen[trimmedID]; ok {
			continue
		}
		seen[trimmedID] = struct{}{}
		result = append(result, trimmedID)
	}
	return result
}

func scanJob(scanner rowScanner) (domain.Job, error) {
	var job domain.Job
	var repositoryID sql.NullString
	var defaultRef sql.NullString
	var defaultCommitSHA sql.NullString
	var triggerMode sql.NullString
	var branchAllowlistRaw []byte
	var tagAllowlistRaw []byte
	var artifactTriggersRaw []byte
	var pipelineYAML sql.NullString
	var pipelinePath sql.NullString
	err := scanner.Scan(
		&job.ID,
		&job.ProjectID,
		&job.Name,
		&job.Priority,
		&repositoryID,
		&job.RepositoryURL,
		&defaultRef,
		&defaultCommitSHA,
		&job.PushEnabled,
		&job.PullRequestEnabled,
		&job.PushBranch,
		&triggerMode,
		&branchAllowlistRaw,
		&tagAllowlistRaw,
		&artifactTriggersRaw,
		&pipelineYAML,
		&pipelinePath,
		&job.Enabled,
		&job.CreatedAt,
		&job.UpdatedAt,
	)
	if err != nil {
		return domain.Job{}, err
	}
	if repositoryID.Valid {
		v := repositoryID.String
		job.RepositoryID = &v
	}
	if defaultRef.Valid {
		job.DefaultRef = defaultRef.String
	}
	job.Priority = domain.NormalizePriority(job.Priority)
	if defaultCommitSHA.Valid {
		v := defaultCommitSHA.String
		job.DefaultCommitSHA = &v
	}
	if triggerMode.Valid {
		job.TriggerMode = domain.JobTriggerMode(strings.TrimSpace(triggerMode.String))
	}
	if len(branchAllowlistRaw) > 0 {
		if err := json.Unmarshal(branchAllowlistRaw, &job.BranchAllowlist); err != nil {
			return domain.Job{}, err
		}
	}
	if len(tagAllowlistRaw) > 0 {
		if err := json.Unmarshal(tagAllowlistRaw, &job.TagAllowlist); err != nil {
			return domain.Job{}, err
		}
	}
	if len(artifactTriggersRaw) > 0 {
		if err := json.Unmarshal(artifactTriggersRaw, &job.ArtifactTriggers); err != nil {
			return domain.Job{}, err
		}
		job.ArtifactTriggers = domain.NormalizeJobArtifactTriggers(job.ArtifactTriggers)
	}
	if pipelineYAML.Valid {
		job.PipelineYAML = pipelineYAML.String
	}
	if pipelinePath.Valid {
		v := pipelinePath.String
		job.PipelinePath = &v
	}
	return job, nil
}

func nilIfBlank(value string) *string {
	v := strings.TrimSpace(value)
	if v == "" {
		return nil
	}
	return &v
}

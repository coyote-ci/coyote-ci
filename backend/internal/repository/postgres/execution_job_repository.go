package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type ExecutionJobRepository struct {
	db *sql.DB
}

func NewExecutionJobRepository(db *sql.DB) *ExecutionJobRepository {
	return &ExecutionJobRepository{db: db}
}

func (r *ExecutionJobRepository) BindWorkload(ctx context.Context, jobID string, identity repository.WorkloadBinding, launchDigest string) (string, error) {
	return r.checkWorkload(ctx, jobID, identity, launchDigest, true)
}

func (r *ExecutionJobRepository) VerifyWorkload(ctx context.Context, jobID string, identity repository.WorkloadBinding, launchDigest string) (string, error) {
	return r.checkWorkload(ctx, jobID, identity, launchDigest, false)
}

func (r *ExecutionJobRepository) checkWorkload(ctx context.Context, jobID string, identity repository.WorkloadBinding, launchDigest string, register bool) (string, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var job domain.ExecutionJob
	err = tx.QueryRowContext(ctx, `SELECT status, claim_token, claim_expires_at FROM build_jobs WHERE id=$1 FOR UPDATE`, jobID).Scan(&job.Status, &job.ClaimToken, &job.ClaimExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", repository.ErrWorkloadDenied
	}
	if err != nil {
		return "", err
	}
	existing, readErr := readWorkloadBinding(ctx, tx, jobID)
	if readErr != nil {
		return "", readErr
	}
	digest, claimErr := repository.WorkloadClaim(job, existing, identity, launchDigest, time.Now())
	if claimErr != nil {
		return "", claimErr
	}
	if register && existing == (repository.WorkloadBinding{}) {
		if insertErr := insertWorkloadBinding(ctx, tx, jobID, identity); insertErr != nil {
			return "", insertErr
		}
	}
	return digest, tx.Commit()
}

func readWorkloadBinding(ctx context.Context, tx *sql.Tx, jobID string) (repository.WorkloadBinding, error) {
	var binding repository.WorkloadBinding
	err := tx.QueryRowContext(ctx, `SELECT namespace, job_uid, pod_uid FROM execution_workload_bindings WHERE execution_job_id=$1`, jobID).Scan(&binding.Namespace, &binding.JobUID, &binding.PodUID)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return binding, err
}

func insertWorkloadBinding(ctx context.Context, tx *sql.Tx, jobID string, identity repository.WorkloadBinding) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO execution_workload_bindings (execution_job_id, namespace, job_uid, pod_uid) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, jobID, identity.Namespace, identity.JobUID, identity.PodUID)
	if err != nil {
		return err
	}
	count, countErr := result.RowsAffected()
	if countErr != nil {
		return countErr
	}
	if count != 1 {
		return repository.ErrWorkloadDenied
	}
	return nil
}

func (r *ExecutionJobRepository) CreateJobsForBuild(ctx context.Context, jobs []domain.ExecutionJob) ([]domain.ExecutionJob, error) {
	if len(jobs) == 0 {
		return []domain.ExecutionJob{}, nil
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	parents := make([]string, 0, len(jobs))
	seen := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		if !seen[job.BuildID] {
			parents = append(parents, job.BuildID)
			seen[job.BuildID] = true
		}
	}
	sort.Strings(parents)
	for _, buildID := range parents {
		status, lockErr := lockBuildStatusTx(ctx, tx, buildID)
		if lockErr != nil {
			return nil, lockErr
		}
		if domain.IsTerminalBuildStatus(status) {
			return nil, repository.ErrInvalidBuildStatusTransition
		}
	}
	created, err := insertExecutionJobs(ctx, tx, jobs)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return created, nil
}

func insertExecutionJobs(ctx context.Context, tx *sql.Tx, jobs []domain.ExecutionJob) ([]domain.ExecutionJob, error) {
	const query = `
		INSERT INTO build_jobs (
			id, build_id, step_id, node_id, group_name, depends_on_node_ids, name, step_index, attempt_number, retry_of_job_id, lineage_root_job_id, status, queue_name, image, working_dir,
			command_json, env_json, timeout_seconds, pipeline_file_path, context_dir,
			source_repo_url, source_commit_sha, source_ref_name, source_archive_uri, source_archive_digest,
			spec_version, spec_digest, resolved_spec_json, claim_token, claimed_by, claim_expires_at,
			created_at, started_at, finished_at, error_message, failure_kind, exit_code, output_refs_json
		)
		VALUES (
			$1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10, $11, $12, $13, $14, $15,
			$16::jsonb, $17::jsonb, $18, $19, $20,
			$21, $22, $23, $24, $25,
			$26, $27, $28::jsonb, $29, $30, $31,
			$32, $33, $34, $35, $36, $37, $38::jsonb
		)
		RETURNING ` + executionJobColumns + `
	`

	out := make([]domain.ExecutionJob, 0, len(jobs))
	for _, job := range jobs {
		commandJSON, marshalErr := json.Marshal(job.Command)
		if marshalErr != nil {
			return nil, marshalErr
		}
		envJSON, marshalErr := json.Marshal(job.Environment)
		if marshalErr != nil {
			return nil, marshalErr
		}
		specJSON := strings.TrimSpace(job.ResolvedSpecJSON)
		if specJSON == "" {
			specJSON = "{}"
		}
		outputRefsJSON, marshalErr := json.Marshal(normalizeOutputRefs(job.OutputRefs))
		if marshalErr != nil {
			return nil, marshalErr
		}
		nodeDepsJSON, marshalErr := json.Marshal(normalizeNodeIDSlice(job.DependsOnNodeIDs))
		if marshalErr != nil {
			return nil, marshalErr
		}
		nodeID := normalizeNodeID(job.NodeID, job.StepIndex)

		created, scanErr := scanExecutionJob(tx.QueryRowContext(ctx, query,
			job.ID,
			job.BuildID,
			job.StepID,
			nodeID,
			job.GroupName,
			string(nodeDepsJSON),
			job.Name,
			job.StepIndex,
			normalizeAttemptNumber(job.AttemptNumber),
			job.RetryOfJobID,
			job.LineageRootJobID,
			string(job.Status),
			job.QueueName,
			job.Image,
			job.WorkingDir,
			string(commandJSON),
			string(envJSON),
			job.TimeoutSeconds,
			job.PipelineFilePath,
			job.ContextDir,
			nullableString(job.Source.RepositoryURL),
			job.Source.CommitSHA,
			job.Source.RefName,
			job.Source.ArchiveURI,
			job.Source.ArchiveDigest,
			job.SpecVersion,
			job.SpecDigest,
			specJSON,
			job.ClaimToken,
			job.ClaimedBy,
			job.ClaimExpiresAt,
			job.CreatedAt,
			job.StartedAt,
			job.FinishedAt,
			job.ErrorMessage,
			job.FailureKind,
			job.ExitCode,
			string(outputRefsJSON),
		))
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, created)
	}

	return out, nil
}

func (r *ExecutionJobRepository) GetJobsByBuildID(ctx context.Context, buildID string) (jobs []domain.ExecutionJob, err error) {
	const query = `
		SELECT ` + executionJobColumns + `
		FROM build_jobs
		WHERE build_id = $1
		ORDER BY step_index ASC, attempt_number ASC, created_at ASC
	`

	rows, err := r.db.QueryContext(ctx, query, buildID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	jobs = make([]domain.ExecutionJob, 0)
	for rows.Next() {
		job, scanErr := scanExecutionJob(rows)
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

func (r *ExecutionJobRepository) GetJobByID(ctx context.Context, id string) (domain.ExecutionJob, error) {
	const query = `SELECT ` + executionJobColumns + ` FROM build_jobs WHERE id = $1`
	job, err := scanExecutionJob(r.db.QueryRowContext(ctx, query, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ExecutionJob{}, repository.ErrExecutionJobNotFound
		}
		return domain.ExecutionJob{}, err
	}
	return job, nil
}

func (r *ExecutionJobRepository) GetJobByStepID(ctx context.Context, stepID string) (domain.ExecutionJob, error) {
	const query = `SELECT ` + executionJobColumns + ` FROM build_jobs WHERE step_id = $1 ORDER BY attempt_number DESC, created_at DESC LIMIT 1`
	job, err := scanExecutionJob(r.db.QueryRowContext(ctx, query, stepID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ExecutionJob{}, repository.ErrExecutionJobNotFound
		}
		return domain.ExecutionJob{}, err
	}
	return job, nil
}

func (r *ExecutionJobRepository) ClaimNextRunnableJob(ctx context.Context, claim repository.StepClaim) (domain.ExecutionJob, bool, error) {
	return r.claimRunnableJob(ctx, claim, "", `
			FROM build_jobs AS bj
			INNER JOIN builds AS b ON b.id = bj.build_id
			WHERE b.status = 'running'
			  AND (bj.status = 'queued' OR (bj.status = 'running' AND bj.claim_expires_at IS NOT NULL AND bj.claim_expires_at <= $1))
			  AND (
					(
						NULLIF(BTRIM(COALESCE(bj.node_id, '')), '') IS NOT NULL
						AND NOT EXISTS (
							SELECT 1
							FROM jsonb_array_elements_text(COALESCE(bj.depends_on_node_ids, '[]'::jsonb)) AS dep(node_id)
							LEFT JOIN build_steps upstream
								ON upstream.build_id = bj.build_id
							   AND upstream.node_id = dep.node_id
							WHERE upstream.id IS NULL OR upstream.status <> 'success'
						)
					)
					OR (
						NULLIF(BTRIM(COALESCE(bj.node_id, '')), '') IS NULL
						AND NOT EXISTS (
							SELECT 1
							FROM build_steps previous
							WHERE previous.build_id = bj.build_id
							  AND previous.step_index < bj.step_index
							  AND previous.status <> 'success'
						)
					)
			  )
		  AND $2::text = ''`, `ORDER BY b.priority DESC, COALESCE(b.queued_at, b.created_at) ASC, bj.created_at ASC, bj.step_index ASC, bj.attempt_number ASC, bj.id ASC`)
}

func (r *ExecutionJobRepository) ClaimJobByStepID(ctx context.Context, stepID string, claim repository.StepClaim) (domain.ExecutionJob, bool, error) {
	return r.claimRunnableJob(ctx, claim, stepID, `
			FROM build_jobs AS bj
			INNER JOIN builds AS b ON b.id = bj.build_id
			WHERE bj.step_id = NULLIF($2, '')::uuid
			  AND b.status = 'running'
			  AND (bj.status = 'queued' OR (bj.status = 'running' AND (bj.claim_expires_at <= $1 OR
			       (b.source_mode IS DISTINCT FROM 'registered_scm' AND b.registered_repository_id IS NULL AND b.scm_connection_id IS NULL AND b.provider_repository_id IS NULL
			        AND NOT EXISTS (SELECT 1 FROM execution_attempt_evidence e WHERE e.execution_job_id=bj.id)))))`,
		`ORDER BY bj.attempt_number DESC, bj.created_at DESC`)
}

const executionEvidenceClaimEligibility = ` AND NOT EXISTS (
	SELECT 1 FROM execution_attempt_evidence e WHERE e.execution_job_id=bj.id
	AND NOT ($4::boolean AND e.backend='kubernetes' AND e.protocol_version=1)
)`

func (r *ExecutionJobRepository) claimRunnableJob(ctx context.Context, claim repository.StepClaim, stepID, candidates, order string) (domain.ExecutionJob, bool, error) {
	candidates += executionEvidenceClaimEligibility
	var skipped []string
	for {
		var jobID, buildID string
		lookupErr := r.db.QueryRowContext(ctx, `SELECT bj.id, bj.build_id `+candidates+
			` AND bj.id <> ALL(string_to_array($3, ',')::uuid[]) `+order+` LIMIT 1`,
			claim.ClaimedAt, stepID, strings.Join(skipped, ","), claim.KubernetesEvidenceV1).Scan(&jobID, &buildID)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return domain.ExecutionJob{}, false, nil
		}
		if lookupErr != nil {
			return domain.ExecutionJob{}, false, lookupErr
		}
		job, claimed, err := r.claimExecutionCandidate(ctx, claim, stepID, candidates, jobID, buildID)
		if err != nil || claimed {
			return job, claimed, err
		}
		skipped = append(skipped, jobID)
	}
}

func (r *ExecutionJobRepository) claimExecutionCandidate(ctx context.Context, claim repository.StepClaim, stepID, candidates, jobID, buildID string) (domain.ExecutionJob, bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return domain.ExecutionJob{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	build, err := scanBuild(tx.QueryRowContext(ctx, `SELECT `+buildColumns+` FROM builds WHERE id=$1`, buildID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExecutionJob{}, false, nil
	}
	if err != nil {
		return domain.ExecutionJob{}, false, err
	}
	identity, incarnation, policyErr := lockExecutionGrant(ctx, tx, build)
	if policyErr != nil && !errors.Is(policyErr, repository.ErrSCMProjectAccessDenied) {
		return domain.ExecutionJob{}, false, policyErr
	}
	locked, err := scanBuild(tx.QueryRowContext(ctx, `SELECT `+buildColumns+` FROM builds WHERE id=$1 FOR NO KEY UPDATE SKIP LOCKED`, buildID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExecutionJob{}, false, nil
	}
	if err != nil {
		return domain.ExecutionJob{}, false, err
	}
	if !repository.SameExecutionSCMIdentity(build, locked) {
		return domain.ExecutionJob{}, false, repository.ErrSCMBindingChanged
	}
	if policyErr == nil && incarnation != "" {
		_, policyErr = lockAuthorizedSCMRepository(ctx, tx, identity)
		if policyErr != nil && !errors.Is(policyErr, repository.ErrSCMProjectAccessDenied) {
			return domain.ExecutionJob{}, false, policyErr
		}
	}
	var prior domain.ExecutionJobStatus
	var evidenceBacked bool
	readErr := tx.QueryRowContext(ctx, `SELECT bj.status, EXISTS (
		SELECT 1 FROM execution_attempt_evidence e WHERE e.execution_job_id=bj.id
	) `+candidates+` AND bj.id=$3 FOR UPDATE OF bj SKIP LOCKED`,
		claim.ClaimedAt, stepID, jobID, claim.KubernetesEvidenceV1).Scan(&prior, &evidenceBacked)
	if errors.Is(readErr, sql.ErrNoRows) {
		return domain.ExecutionJob{}, false, nil
	}
	if readErr != nil {
		return domain.ExecutionJob{}, false, readErr
	}
	if evidenceBacked {
		descriptor := domain.ExecutionEvidenceDescriptor{Backend: domain.EvidenceBackendKubernetes, ProtocolVersion: 1}
		var policy []byte
		if descriptorErr := tx.QueryRowContext(ctx, `SELECT operation_policy, launcher_args_digest FROM execution_attempt_evidence WHERE execution_job_id=$1`, jobID).
			Scan(&policy, &descriptor.LauncherArgsDigest); descriptorErr != nil {
			return domain.ExecutionJob{}, false, descriptorErr
		}
		if decodeErr := json.Unmarshal(policy, &descriptor.Operations); decodeErr != nil || !descriptor.Valid() {
			return domain.ExecutionJob{}, false, nil
		}
	}
	job, err := scanExecutionJob(tx.QueryRowContext(ctx, `UPDATE build_jobs AS j SET status='running', claimed_by=$2,
		claim_token=$3, claim_expires_at=$4, started_at=COALESCE(j.started_at, $5) WHERE j.id=$1 RETURNING `+executionJobColumnsQualifiedWithJ,
		jobID, claim.WorkerID, claim.ClaimToken, claim.LeaseExpiresAt, claim.ClaimedAt))
	if err != nil {
		return domain.ExecutionJob{}, false, err
	}
	if policyErr == nil {
		job.SCMGrantIncarnation = incarnation
	} else {
		job.SCMStartDenied = prior == domain.ExecutionJobStatusQueued
	}
	job.FreshClaim = prior == domain.ExecutionJobStatusQueued
	job.EvidenceBacked = evidenceBacked
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.ExecutionJob{}, false, commitErr
	}
	return job, true, nil
}

func (r *ExecutionJobRepository) AuthorizeExecutionLaunch(ctx context.Context, buildID, jobID, claimToken, expectedIncarnation string, now time.Time) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	build, err := scanBuild(tx.QueryRowContext(ctx, `SELECT `+buildColumns+` FROM builds WHERE id=$1`, buildID))
	if err != nil {
		return err
	}
	identity, incarnation, policyErr := lockExecutionGrant(ctx, tx, build)
	if !repository.HasSCMBuildIdentity(build) {
		return nil
	}
	if policyErr != nil && !errors.Is(policyErr, repository.ErrSCMProjectAccessDenied) {
		return policyErr
	}
	locked, err := scanBuild(tx.QueryRowContext(ctx, `SELECT `+buildColumns+` FROM builds WHERE id=$1 FOR NO KEY UPDATE`, buildID))
	if err != nil {
		return err
	}
	if !repository.SameExecutionSCMIdentity(build, locked) {
		return repository.ErrSCMBindingChanged
	}
	if locked.Status != domain.BuildStatusRunning || jobID == "" || claimToken == "" {
		return repository.ErrExecutionLaunchStaleClaim
	}
	if policyErr == nil && incarnation != "" && incarnation == expectedIncarnation {
		_, policyErr = lockAuthorizedSCMRepository(ctx, tx, identity)
		if policyErr != nil && !errors.Is(policyErr, repository.ErrSCMProjectAccessDenied) {
			return policyErr
		}
	}
	var present int
	if claimErr := tx.QueryRowContext(ctx, `WITH locked_claim AS MATERIALIZED (
		SELECT claim_expires_at FROM build_jobs WHERE id=$1 AND build_id=$2 AND status='running' AND claim_token=$3 FOR UPDATE
	) SELECT 1 FROM locked_claim WHERE claim_expires_at > GREATEST($4::timestamptz, clock_timestamp())`, jobID, buildID, claimToken, now).Scan(&present); claimErr != nil {
		if errors.Is(claimErr, sql.ErrNoRows) {
			return repository.ErrExecutionLaunchStaleClaim
		}
		return claimErr
	}
	if policyErr != nil || incarnation == "" || incarnation != expectedIncarnation {
		return repository.ErrSCMProjectAccessDenied
	}
	return tx.Commit()
}

func (r *ExecutionJobRepository) RenewJobLease(ctx context.Context, jobID string, claimToken string, leaseExpiresAt time.Time) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	const renewQuery = `
		UPDATE build_jobs
		SET claim_expires_at = $3
		WHERE id = $1
		  AND status = 'running'
		  AND claim_token = $2
		RETURNING ` + executionJobColumns + `
	`

	job, err := scanExecutionJob(r.db.QueryRowContext(ctx, renewQuery, jobID, claimToken, leaseExpiresAt))
	if err == nil {
		return job, repository.StepCompletionCompleted, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}

	existing, currentErr := r.GetJobByID(ctx, jobID)
	if currentErr != nil {
		if errors.Is(currentErr, repository.ErrExecutionJobNotFound) {
			return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
		}
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, currentErr
	}
	if domain.IsTerminalExecutionJobStatus(existing.Status) {
		return existing, repository.StepCompletionDuplicateTerminal, nil
	}
	if existing.Status == domain.ExecutionJobStatusRunning {
		return existing, repository.StepCompletionStaleClaim, nil
	}
	return existing, repository.StepCompletionInvalidTransition, nil
}

func (r *ExecutionJobRepository) UpdateJobTiming(ctx context.Context, jobID string, claimToken string, timing domain.ExecutionTiming) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	timing.CleanupTarget = nil
	timingJSON, err := json.Marshal(timing)
	if err != nil {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}
	const query = `
		INSERT INTO execution_job_timings (execution_job_id, timing_json, updated_at)
		SELECT id, $3::jsonb, NOW()
		FROM build_jobs
		WHERE id = $1 AND status = 'running' AND claim_token = $2
			FOR UPDATE
		ON CONFLICT (execution_job_id) DO UPDATE
		SET timing_json = EXCLUDED.timing_json, updated_at = EXCLUDED.updated_at
		RETURNING execution_job_id
	`
	var updatedID string
	scanErr := r.db.QueryRowContext(ctx, query, jobID, claimToken, string(timingJSON)).Scan(&updatedID)
	if scanErr == nil {
		job, getErr := r.GetJobByID(ctx, jobID)
		if getErr != nil {
			return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, getErr
		}
		job.Timing = &timing
		return job, repository.StepCompletionCompleted, nil
	}
	if !errors.Is(scanErr, sql.ErrNoRows) {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, scanErr
	}
	existing, currentErr := r.GetJobByID(ctx, jobID)
	if currentErr != nil {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, currentErr
	}
	if domain.IsTerminalExecutionJobStatus(existing.Status) {
		return existing, repository.StepCompletionDuplicateTerminal, nil
	}
	if existing.Status == domain.ExecutionJobStatusRunning {
		return existing, repository.StepCompletionStaleClaim, nil
	}
	return existing, repository.StepCompletionInvalidTransition, nil
}

func (r *ExecutionJobRepository) GetJobTiming(ctx context.Context, jobID string) (*domain.ExecutionTiming, error) {
	var raw []byte
	err := r.db.QueryRowContext(ctx, `SELECT timing_json FROM execution_job_timings WHERE execution_job_id = $1`, jobID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var timing domain.ExecutionTiming
	if unmarshalErr := json.Unmarshal(raw, &timing); unmarshalErr != nil {
		return nil, unmarshalErr
	}
	return &timing, nil
}

func (r *ExecutionJobRepository) GetJobTimings(ctx context.Context, jobIDs []string) (timings map[string]*domain.ExecutionTiming, err error) {
	timings = make(map[string]*domain.ExecutionTiming, len(jobIDs))
	if len(jobIDs) == 0 {
		return timings, nil
	}

	placeholders := make([]string, len(jobIDs))
	args := make([]any, len(jobIDs))
	for index, jobID := range jobIDs {
		placeholders[index] = fmt.Sprintf("$%d", index+1)
		args[index] = jobID
	}
	query := `SELECT execution_job_id, timing_json FROM execution_job_timings WHERE execution_job_id IN (` + strings.Join(placeholders, ", ") + `)`
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	for rows.Next() {
		var jobID string
		var raw []byte
		if scanErr := rows.Scan(&jobID, &raw); scanErr != nil {
			return nil, scanErr
		}
		var timing domain.ExecutionTiming
		if unmarshalErr := json.Unmarshal(raw, &timing); unmarshalErr != nil {
			return nil, unmarshalErr
		}
		timings[jobID] = &timing
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return timings, nil
}

func (r *ExecutionJobRepository) CompleteJobSuccess(ctx context.Context, jobID string, claimToken string, finishedAt time.Time, exitCode int, outputRefs []domain.ArtifactRef) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	return r.completeJob(ctx, jobID, claimToken, domain.ExecutionJobStatusSuccess, nil, nil, &exitCode, finishedAt, outputRefs)
}

func (r *ExecutionJobRepository) CompleteSuccessfulStepAndJob(ctx context.Context, request repository.CompleteSuccessfulStepAndJobRequest) (repository.CompleteStepResult, domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}
	rollback := true
	defer func() {
		if rollback {
			_ = tx.Rollback()
		}
	}()

	if lockErr := lockBuildForCompletionTx(ctx, tx, request.StepRequest.BuildID); lockErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, lockErr
	}

	job, jobErr := scanExecutionJob(tx.QueryRowContext(ctx, `SELECT `+executionJobColumns+` FROM build_jobs WHERE id = $1 FOR UPDATE`, request.JobID))
	if jobErr != nil {
		if errors.Is(jobErr, sql.ErrNoRows) {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
		}
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, jobErr
	}
	if domain.IsTerminalExecutionJobStatus(job.Status) {
		if commitErr := tx.Commit(); commitErr != nil {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, commitErr
		}
		rollback = false
		return repository.CompleteStepResult{}, job, repository.StepCompletionDuplicateTerminal, nil
	}
	if job.Status != domain.ExecutionJobStatusRunning || job.ClaimToken == nil || *job.ClaimToken != request.ClaimToken || job.ClaimExpiresAt == nil || !job.ClaimExpiresAt.After(time.Now().UTC()) {
		if commitErr := tx.Commit(); commitErr != nil {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, commitErr
		}
		rollback = false
		return repository.CompleteStepResult{}, job, repository.StepCompletionStaleClaim, nil
	}

	if guardErr := rejectLegacyJobEvidenceTx(ctx, tx, job.ID); guardErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, guardErr
	}
	if job.BuildID != request.StepRequest.BuildID || job.StepIndex != request.StepRequest.StepIndex {
		return repository.CompleteStepResult{}, job, repository.StepCompletionInvalidTransition, nil
	}
	step, updated, stepErr := applyStepCompletionTx(ctx, tx, job.BuildID, job.StepIndex, &request.ClaimToken, request.StepRequest.Update, false)
	if stepErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, stepErr
	}
	if !updated {
		existing, outcome, committed, resolveErr := resolveAndCommitConflictTx(ctx, tx, request.StepRequest.BuildID, request.StepRequest.StepIndex, true, true)
		if resolveErr != nil {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, resolveErr
		}
		if committed {
			rollback = false
		}
		return repository.CompleteStepResult{Step: existing, Outcome: outcome}, job, outcome, nil
	}

	updatedJob, updateErr := completeSuccessfulJobTx(ctx, tx, request.JobID, request.FinishedAt, request.ExitCode, request.Diagnostic)
	if updateErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, updateErr
	}
	buildBecameSuccessful, advanceErr := advanceBuildAfterStepCompletionTx(ctx, tx, request.StepRequest.BuildID, request.StepRequest.StepIndex, domain.BuildStepStatusSuccess, nil)
	if advanceErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, advanceErr
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, commitErr
	}
	rollback = false
	return repository.CompleteStepResult{Step: step, Outcome: repository.StepCompletionCompleted, BuildBecameSuccessful: buildBecameSuccessful}, updatedJob, repository.StepCompletionCompleted, nil
}

func completeSuccessfulJobTx(ctx context.Context, tx *sql.Tx, jobID string, finishedAt time.Time, exitCode int, diagnostic *domain.ExecutionDiagnostic) (domain.ExecutionJob, error) {
	encoded, err := json.Marshal(diagnostic)
	if err != nil {
		return domain.ExecutionJob{}, err
	}
	return scanExecutionJob(tx.QueryRowContext(ctx, `
		UPDATE build_jobs
		SET status = 'success', finished_at = $2, error_message = NULL, failure_kind = NULL, diagnostic_json = NULLIF($4::jsonb, 'null'),
			exit_code = $3, output_refs_json = '[]'::jsonb, claim_token = NULL, claimed_by = NULL, claim_expires_at = NULL
		WHERE id = $1
		RETURNING `+executionJobColumns, jobID, finishedAt, exitCode, string(encoded)))
}

func (r *ExecutionJobRepository) CompleteFailedStepAndJob(ctx context.Context, request repository.CompleteFailedStepAndJobRequest) (repository.CompleteStepResult, domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}
	rollback := true
	defer func() {
		if rollback {
			_ = tx.Rollback()
		}
	}()

	if lockErr := lockBuildForCompletionTx(ctx, tx, request.StepRequest.BuildID); lockErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, lockErr
	}

	job, jobErr := scanExecutionJob(tx.QueryRowContext(ctx, `SELECT `+executionJobColumns+` FROM build_jobs WHERE id = $1 FOR UPDATE`, request.JobID))
	if jobErr != nil {
		if errors.Is(jobErr, sql.ErrNoRows) {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
		}
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, jobErr
	}
	if domain.IsTerminalExecutionJobStatus(job.Status) {
		if commitErr := tx.Commit(); commitErr != nil {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, commitErr
		}
		rollback = false
		return repository.CompleteStepResult{}, job, repository.StepCompletionDuplicateTerminal, nil
	}
	if job.Status != domain.ExecutionJobStatusRunning || job.ClaimToken == nil || *job.ClaimToken != request.ClaimToken || job.ClaimExpiresAt == nil || !job.ClaimExpiresAt.After(time.Now().UTC()) {
		if commitErr := tx.Commit(); commitErr != nil {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, commitErr
		}
		rollback = false
		return repository.CompleteStepResult{}, job, repository.StepCompletionStaleClaim, nil
	}

	if guardErr := rejectLegacyJobEvidenceTx(ctx, tx, job.ID); guardErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, guardErr
	}
	if job.BuildID != request.StepRequest.BuildID || job.StepIndex != request.StepRequest.StepIndex {
		return repository.CompleteStepResult{}, job, repository.StepCompletionInvalidTransition, nil
	}
	step, updated, stepErr := applyStepCompletionTx(ctx, tx, job.BuildID, job.StepIndex, &request.ClaimToken, request.StepRequest.Update, false)
	if stepErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, stepErr
	}
	if !updated {
		existing, outcome, committed, resolveErr := resolveAndCommitConflictTx(ctx, tx, request.StepRequest.BuildID, request.StepRequest.StepIndex, true, true)
		if resolveErr != nil {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, resolveErr
		}
		if committed {
			rollback = false
		}
		return repository.CompleteStepResult{Step: existing, Outcome: outcome}, job, outcome, nil
	}

	updatedJob, updateErr := completeFailedJobTx(ctx, tx, job.ID, request.FinishedAt, request.ErrorMessage, request.FailureKind, request.ExitCode, request.Diagnostic)
	if updateErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, updateErr
	}
	if _, advanceErr := advanceBuildAfterStepCompletionTx(ctx, tx, request.StepRequest.BuildID, request.StepRequest.StepIndex, domain.BuildStepStatusFailed, nil); advanceErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, advanceErr
	}
	if target := request.CleanupTarget; target != nil {
		_, markErr := tx.ExecContext(ctx, `INSERT INTO execution_job_timings (execution_job_id, timing_json, updated_at)
			VALUES ($1, jsonb_build_object('cleanup_target', jsonb_build_object('job_uid', $2::text, 'launch_digest', $3::text)), NOW())
			ON CONFLICT (execution_job_id) DO UPDATE SET timing_json = execution_job_timings.timing_json || EXCLUDED.timing_json, updated_at = NOW()`, request.JobID, target.JobUID, target.LaunchDigest)
		if markErr != nil {
			return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, markErr
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, commitErr
	}
	rollback = false
	return repository.CompleteStepResult{Step: step, Outcome: repository.StepCompletionCompleted}, updatedJob, repository.StepCompletionCompleted, nil
}

func completeFailedJobTx(ctx context.Context, tx *sql.Tx, jobID string, finishedAt time.Time, message string, kind domain.ExecutionFailureKind, exitCode *int, diagnostic *domain.ExecutionDiagnostic) (domain.ExecutionJob, error) {
	encoded, err := json.Marshal(diagnostic)
	if err != nil {
		return domain.ExecutionJob{}, err
	}
	return scanExecutionJob(tx.QueryRowContext(ctx, `
		UPDATE build_jobs
		SET status = 'failed', finished_at = $2, error_message = $3, failure_kind = $4, diagnostic_json = NULLIF($6::jsonb, 'null'),
			exit_code = $5, output_refs_json = '[]'::jsonb, claim_token = NULL, claimed_by = NULL, claim_expires_at = NULL
		WHERE id = $1
		RETURNING `+executionJobColumns, jobID, finishedAt, message, kind, exitCode, string(encoded)))
}

func rejectLegacyJobEvidenceTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM execution_attempt_evidence WHERE execution_job_id=$1)`, jobID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return repository.ErrExecutionEvidenceRequired
	}
	return nil
}

func (r *ExecutionJobRepository) CompleteJobFailure(ctx context.Context, jobID string, claimToken string, finishedAt time.Time, errorMessage string, failureKind domain.ExecutionFailureKind, exitCode *int, outputRefs []domain.ArtifactRef) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	msg := strings.TrimSpace(errorMessage)
	if msg == "" {
		msg = "step execution failed"
	}
	return r.completeJob(ctx, jobID, claimToken, domain.ExecutionJobStatusFailed, &msg, &failureKind, exitCode, finishedAt, outputRefs)
}

func (r *ExecutionJobRepository) completeJob(ctx context.Context, jobID string, claimToken string, status domain.ExecutionJobStatus, errorMessage *string, failureKind *domain.ExecutionFailureKind, exitCode *int, finishedAt time.Time, outputRefs []domain.ArtifactRef) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	outputRefsJSON, err := json.Marshal(normalizeOutputRefs(outputRefs))
	if err != nil {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := scanExecutionJob(tx.QueryRowContext(ctx, `SELECT `+executionJobColumns+` FROM build_jobs WHERE id = $1 FOR UPDATE`, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
	}
	if err != nil {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}
	if domain.IsTerminalExecutionJobStatus(existing.Status) {
		return existing, repository.StepCompletionDuplicateTerminal, nil
	}
	if existing.Status != domain.ExecutionJobStatusRunning {
		return existing, repository.StepCompletionInvalidTransition, nil
	}
	if existing.ClaimToken == nil || *existing.ClaimToken != claimToken {
		return existing, repository.StepCompletionStaleClaim, nil
	}
	if err = rejectLegacyJobEvidenceTx(ctx, tx, jobID); err != nil {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}
	const query = `
		UPDATE build_jobs
		SET status = $3,
			finished_at = $4,
			error_message = $5,
			failure_kind = $6,
			exit_code = $7,
			output_refs_json = $8::jsonb,
			claim_token = NULL,
			claimed_by = NULL,
			claim_expires_at = NULL
		WHERE id = $1
		  AND status = 'running'
		  AND claim_token = $2
		RETURNING ` + executionJobColumns + `
	`

	job, scanErr := scanExecutionJob(tx.QueryRowContext(ctx, query, jobID, claimToken, string(status), finishedAt, errorMessage, failureKind, exitCode, string(outputRefsJSON)))
	if scanErr != nil {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, scanErr
	}
	if err = tx.Commit(); err != nil {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, err
	}
	return job, repository.StepCompletionCompleted, nil
}

func (r *ExecutionJobRepository) CancelJobsForBuild(ctx context.Context, buildID string, reason string, canceledAt time.Time) (int, error) {
	trimmedReason := strings.TrimSpace(reason)
	var reasonPtr *string
	if trimmedReason != "" {
		reasonPtr = &trimmedReason
	}

	result, err := r.db.ExecContext(ctx, `
		UPDATE build_jobs
		SET status = 'canceled',
			failure_kind = NULL,
			claim_token = NULL,
			claimed_by = NULL,
			claim_expires_at = NULL,
			started_at = COALESCE(started_at, $2),
			finished_at = COALESCE(finished_at, $2),
			error_message = COALESCE($3::text, error_message)
		WHERE build_id = $1
		  AND status IN ('queued', 'running')
	`, buildID, canceledAt, reasonPtr)
	if err != nil {
		return 0, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(affected), nil
}

func nullableString(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func normalizeOutputRefs(refs []domain.ArtifactRef) []domain.ArtifactRef {
	if refs == nil {
		return []domain.ArtifactRef{}
	}
	return refs
}

func normalizeAttemptNumber(value int) int {
	if value < 1 {
		return 1
	}
	return value
}

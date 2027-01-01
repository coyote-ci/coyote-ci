package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

var _ repository.ExecutionArtifactCollectionRepository = (*ExecutionJobRepository)(nil)

func (r *ExecutionJobRepository) withArtifactCollection(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, work func(*sql.Tx, domain.ExecutionJob, *domain.ExecutionAttemptEvidence, time.Time) error) error {
	return r.withExecutionEvidenceTx(ctx, claim, func(tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, now time.Time) error {
		if err := verifyReadyExecutionOperation(ctx, tx, job, evidence, workload, domain.EvidenceArtifactCollect, now); err != nil {
			return err
		}
		return work(tx, job, evidence, now)
	})
}

func artifactCollectionInterrupted(evidence *domain.ExecutionAttemptEvidence) bool {
	return evidence.Facts[string(domain.EvidenceRuntimeInterrupted)].Kind != "" || evidence.Facts[string(domain.EvidenceObservationLost)].Kind != ""
}

func (r *ExecutionJobRepository) FreezeExecutionArtifactPlan(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, planner repository.ExecutionArtifactPlanner) (domain.ExecutionArtifactPlan, error) {
	var plan domain.ExecutionArtifactPlan
	err := r.withArtifactCollection(ctx, claim, workload, func(tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, now time.Time) error {
		readErr := tx.QueryRowContext(ctx, `SELECT digest, scope_count FROM execution_artifact_plans WHERE execution_job_id=$1`, claim.JobID).Scan(&plan.Digest, &plan.ScopeCount)
		if !errors.Is(readErr, sql.ErrNoRows) {
			return readErr
		}
		if artifactCollectionInterrupted(evidence) {
			return repository.ErrExecutionEvidenceInactive
		}
		if planner == nil {
			return repository.ErrExecutionEvidenceInvalid
		}
		var build domain.Build
		build.ID = job.BuildID
		if queryErr := tx.QueryRowContext(ctx, `SELECT pipeline_config_yaml FROM builds WHERE id=$1`, build.ID).Scan(&build.PipelineConfigYAML); queryErr != nil {
			return queryErr
		}
		steps, stepsErr := executionArtifactSteps(ctx, tx, build.ID)
		if stepsErr != nil {
			return stepsErr
		}
		index := slices.IndexFunc(steps, func(step domain.BuildStep) bool { return step.ID == job.StepID })
		if index < 0 {
			return repository.ErrExecutionEvidencePrerequisite
		}
		job.ID, job.StepIndex = claim.JobID, steps[index].StepIndex
		definitions, planErr := planner(build, job, steps, evidence.CommandTerminal().CommandSucceeded())
		if planErr != nil {
			return planErr
		}
		digest := domain.NewExecutionArtifactDigest("plan")
		fixedWidthDigest := domain.ExecutionArtifactDigestHex(digest)
		encoder := json.NewEncoder(digest)
		for position, definition := range definitions {
			if len(definition.Patterns) == 0 || (definition.StepID != "" && !slices.ContainsFunc(steps, func(step domain.BuildStep) bool { return step.ID == definition.StepID })) {
				return repository.ErrExecutionEvidenceInvalid
			}
			wireScope := domain.ExecutionArtifactScope{
				ExecutionArtifactScopeRequest: domain.ExecutionArtifactScopeRequest{PlanDigest: fixedWidthDigest, Position: position},
				ExecutionArtifactDefinition:   domain.ExecutionArtifactDefinition{StepID: definition.StepID, Patterns: definition.Patterns},
				Seal:                          &domain.ExecutionArtifactSummary{Count: math.MaxInt64, Digest: fixedWidthDigest},
			}
			encoded, encodeErr := json.Marshal(wireScope)
			if encodeErr != nil {
				return encodeErr
			}
			if len(encoded)+1 > domain.MaxExecutionArtifactScopeBytes {
				return repository.ErrExecutionArtifactScopeTooLarge
			}
			if encodeErr := encoder.Encode(definition); encodeErr != nil {
				return encodeErr
			}
		}
		plan = domain.ExecutionArtifactPlan{Digest: domain.ExecutionArtifactDigestHex(digest), ScopeCount: len(definitions)}
		if _, insertErr := tx.ExecContext(ctx, `INSERT INTO execution_artifact_plans VALUES ($1,$2,$3)`, claim.JobID, plan.Digest, plan.ScopeCount); insertErr != nil {
			return insertErr
		}
		for position, definition := range definitions {
			encoded, encodeErr := json.Marshal(definition)
			if encodeErr != nil {
				return encodeErr
			}
			if _, insertErr := tx.ExecContext(ctx, `INSERT INTO execution_artifact_scopes (execution_job_id,position,scope_key,definition) VALUES ($1,$2,$3,$4)`, claim.JobID, position, definition.Key(), string(encoded)); insertErr != nil {
				return insertErr
			}
		}
		if plan.ScopeCount == 0 {
			return writeArtifactAggregate(ctx, tx, claim.JobID, plan.Digest, now)
		}
		return nil
	})
	if err != nil {
		return domain.ExecutionArtifactPlan{}, err
	}
	return plan, nil
}

func executionArtifactSteps(ctx context.Context, tx *sql.Tx, buildID string) ([]domain.BuildStep, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,step_index,status,working_dir,artifact_paths FROM build_steps WHERE build_id=$1 ORDER BY step_index,id`, buildID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var steps []domain.BuildStep
	for rows.Next() {
		var step domain.BuildStep
		var paths []byte
		if scanErr := rows.Scan(&step.ID, &step.StepIndex, &step.Status, &step.WorkingDir, &paths); scanErr != nil {
			return nil, scanErr
		}
		if len(paths) != 0 {
			if decodeErr := json.Unmarshal(paths, &step.ArtifactPaths); decodeErr != nil {
				return nil, decodeErr
			}
		}
		steps = append(steps, step)
	}
	return steps, rows.Err()
}

type storedArtifactScope struct {
	domain.ExecutionArtifactScope
	owner  sql.NullString
	failed bool
}

const selectArtifactScope = `SELECT s.position,s.definition,s.claim_digest,s.failed,s.sealed_count,s.sealed_digest,p.digest
	FROM execution_artifact_scopes s JOIN execution_artifact_plans p USING (execution_job_id) WHERE s.execution_job_id=$1 AND `

func readArtifactScope(row rowScanner, digest string) (storedArtifactScope, error) {
	var scope storedArtifactScope
	var definition []byte
	var count sql.NullInt64
	var seal sql.NullString
	err := row.Scan(&scope.Position, &definition, &scope.owner, &scope.failed, &count, &seal, &scope.PlanDigest)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && scope.PlanDigest != digest) {
		return storedArtifactScope{}, repository.ErrExecutionEvidenceConflict
	}
	if err != nil {
		return storedArtifactScope{}, err
	}
	if count.Valid {
		scope.Seal = &domain.ExecutionArtifactSummary{Count: count.Int64, Digest: seal.String}
	}
	if decodeErr := json.Unmarshal(definition, &scope.ExecutionArtifactDefinition); decodeErr != nil {
		return storedArtifactScope{}, decodeErr
	}
	return scope, nil
}

func (r *ExecutionJobRepository) BeginExecutionArtifactScope(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, request domain.ExecutionArtifactScopeRequest) (domain.ExecutionArtifactScope, error) {
	if request.Position < 0 || !domain.ValidArtifactEvidenceDigest(request.PlanDigest) {
		return domain.ExecutionArtifactScope{}, repository.ErrExecutionEvidenceInvalid
	}
	var result domain.ExecutionArtifactScope
	err := r.withArtifactCollection(ctx, claim, workload, func(tx *sql.Tx, _ domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, _ time.Time) error {
		scope, err := readArtifactScope(tx.QueryRowContext(ctx, selectArtifactScope+`s.position=$2`, claim.JobID, request.Position), request.PlanDigest)
		if err != nil {
			return err
		}
		result = scope.ExecutionArtifactScope
		if scope.Seal != nil {
			return nil
		}
		if artifactCollectionInterrupted(evidence) {
			return repository.ErrExecutionEvidenceInactive
		}
		if scope.failed || (scope.owner.Valid && scope.owner.String != claim.ClaimDigest) {
			return repository.ErrExecutionEvidenceConflict
		}
		if scope.owner.Valid {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE execution_artifact_scopes SET claim_digest=$3 WHERE execution_job_id=$1 AND position=$2`, claim.JobID, request.Position, claim.ClaimDigest)
		return err
	})
	if err != nil {
		return domain.ExecutionArtifactScope{}, err
	}
	return result, nil
}

func (r *ExecutionJobRepository) artifactUpload(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, upload domain.ExecutionArtifactUpload, work func(*sql.Tx, domain.ExecutionJob, *domain.ExecutionAttemptEvidence, storedArtifactScope, sql.NullString) (string, error)) (domain.ExecutionArtifactAck, error) {
	if !upload.ExecutionArtifactScopeRef.Valid() || !upload.ExecutionArtifactEntry.Valid() {
		return domain.ExecutionArtifactAck{}, repository.ErrExecutionEvidenceInvalid
	}
	var artifactID string
	err := r.withArtifactCollection(ctx, claim, workload, func(tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, _ time.Time) error {
		scope, err := readArtifactScope(tx.QueryRowContext(ctx, selectArtifactScope+`s.scope_key=$2`, claim.JobID, upload.ScopeKey), upload.PlanDigest)
		if err != nil {
			return err
		}
		var entry domain.ExecutionArtifactEntry
		var owner, acknowledged sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT ordinal,logical_path,checksum,size_bytes,claim_digest,artifact_id FROM execution_artifact_uploads
			WHERE execution_job_id=$1 AND scope_key=$2 AND (ordinal=$3 OR logical_path=$4) ORDER BY ordinal=$3 DESC LIMIT 1`,
			claim.JobID, upload.ScopeKey, upload.Ordinal, upload.LogicalPath).Scan(&entry.Ordinal, &entry.LogicalPath, &entry.Checksum, &entry.Size, &owner, &acknowledged)
		if err == nil {
			if entry != upload.ExecutionArtifactEntry {
				return repository.ErrExecutionEvidenceConflict
			}
			if acknowledged.Valid {
				artifactID = acknowledged.String
				return nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		artifactID, err = work(tx, job, evidence, scope, owner)
		return err
	})
	if err != nil || artifactID == "" {
		return domain.ExecutionArtifactAck{}, err
	}
	return domain.ExecutionArtifactAck{ExecutionArtifactUpload: upload, ArtifactID: artifactID}, nil
}

func (r *ExecutionJobRepository) AdmitExecutionArtifactUpload(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	return r.artifactUpload(ctx, claim, workload, upload, func(tx *sql.Tx, _ domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, scope storedArtifactScope, owner sql.NullString) (string, error) {
		if err := checkArtifactScopeOwner(scope, claim); err != nil {
			return "", err
		}
		if owner.Valid {
			return "", checkArtifactAdmissionOwner(owner, claim)
		}
		if artifactCollectionInterrupted(evidence) {
			return "", repository.ErrExecutionEvidenceInactive
		}
		if !slices.ContainsFunc(scope.Patterns, func(pattern string) bool { return artifact.MatchPathPattern(pattern, upload.LogicalPath) }) {
			return "", repository.ErrExecutionEvidenceInvalid
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO execution_artifact_uploads (execution_job_id,scope_key,ordinal,logical_path,checksum,size_bytes,claim_digest)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`, claim.JobID, upload.ScopeKey, upload.Ordinal, upload.LogicalPath, upload.Checksum, upload.Size, claim.ClaimDigest)
		return "", err
	})
}

func (r *ExecutionJobRepository) ReadExecutionArtifactAck(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	return r.artifactUpload(ctx, claim, workload, upload, func(*sql.Tx, domain.ExecutionJob, *domain.ExecutionAttemptEvidence, storedArtifactScope, sql.NullString) (string, error) {
		return "", repository.ErrArtifactNotFound
	})
}

func (r *ExecutionJobRepository) ReadExecutionArtifactAdmission(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, repository.ExecutionArtifactUploadTarget, error) {
	var target repository.ExecutionArtifactUploadTarget
	ack, err := r.artifactUpload(ctx, claim, workload, upload, func(_ *sql.Tx, job domain.ExecutionJob, _ *domain.ExecutionAttemptEvidence, scope storedArtifactScope, owner sql.NullString) (string, error) {
		if ownerErr := checkArtifactScopeOwner(scope, claim); ownerErr != nil {
			return "", ownerErr
		}
		if ownerErr := checkArtifactAdmissionOwner(owner, claim); ownerErr != nil {
			return "", ownerErr
		}
		target = repository.ExecutionArtifactUploadTarget{BuildID: job.BuildID, Definition: scope.ExecutionArtifactDefinition}
		return "", nil
	})
	return ack, target, err
}

func checkArtifactScopeOwner(scope storedArtifactScope, claim repository.ExecutionEvidenceClaim) error {
	if scope.Seal != nil || scope.failed {
		return repository.ErrExecutionEvidenceConflict
	}
	return checkArtifactAdmissionOwner(scope.owner, claim)
}

func checkArtifactAdmissionOwner(owner sql.NullString, claim repository.ExecutionEvidenceClaim) error {
	if !owner.Valid {
		return repository.ErrExecutionEvidencePrerequisite
	}
	if owner.String != claim.ClaimDigest {
		return repository.ErrExecutionEvidenceConflict
	}
	return nil
}

func (r *ExecutionJobRepository) CommitExecutionArtifactUpload(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, upload domain.ExecutionArtifactUpload, candidate domain.BuildArtifact) (domain.ExecutionArtifactAck, error) {
	return r.artifactUpload(ctx, claim, workload, upload, func(tx *sql.Tx, job domain.ExecutionJob, _ *domain.ExecutionAttemptEvidence, scope storedArtifactScope, owner sql.NullString) (string, error) {
		if err := checkArtifactScopeOwner(scope, claim); err != nil {
			return "", err
		}
		if err := checkArtifactAdmissionOwner(owner, claim); err != nil {
			return "", err
		}
		if uuid.Validate(candidate.ID) != nil || candidate.StorageKey == "" || candidate.LogicalPath != upload.LogicalPath ||
			candidate.SizeBytes != upload.Size || candidate.ChecksumSHA256 == nil || *candidate.ChecksumSHA256 != upload.Checksum {
			return "", repository.ErrExecutionEvidenceInvalid
		}
		candidate.BuildID, candidate.StepID = job.BuildID, nil
		if scope.StepID != "" {
			candidate.StepID = &scope.StepID
		}
		id, err := resolveArtifactCollectionPublication(ctx, tx, candidate)
		if err != nil {
			return "", err
		}
		_, err = tx.ExecContext(ctx, `UPDATE execution_artifact_uploads SET artifact_id=$4 WHERE execution_job_id=$1 AND scope_key=$2 AND ordinal=$3`,
			claim.JobID, upload.ScopeKey, upload.Ordinal, id)
		return id, err
	})
}

func resolveArtifactCollectionPublication(ctx context.Context, tx *sql.Tx, candidate domain.BuildArtifact) (string, error) {
	id, err := equivalentCollectionArtifact(ctx, tx, candidate)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if _, saveErr := tx.ExecContext(ctx, `SAVEPOINT execution_artifact_insert`); saveErr != nil {
		return "", saveErr
	}
	created, err := insertArtifactWithDeliveries(ctx, tx, candidate)
	if !errors.Is(err, repository.ErrArtifactConflict) {
		return created.ID, err
	}
	if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT execution_artifact_insert`); rollbackErr != nil {
		return "", rollbackErr
	}
	id, err = equivalentCollectionArtifact(ctx, tx, candidate)
	if errors.Is(err, sql.ErrNoRows) {
		return "", repository.ErrExecutionEvidenceConflict
	}
	return id, err
}

func equivalentCollectionArtifact(ctx context.Context, tx *sql.Tx, candidate domain.BuildArtifact) (string, error) {
	var id string
	var equivalent bool
	err := tx.QueryRowContext(ctx, `SELECT id, COALESCE(checksum_sha256=$4 AND size_bytes=$5,FALSE) AS equivalent FROM build_artifacts
		WHERE build_id=$1 AND logical_path=$2 AND ($3::uuid IS NULL OR step_id=$3)
		ORDER BY equivalent DESC, created_at, id LIMIT 1 FOR SHARE`, candidate.BuildID, candidate.LogicalPath, candidate.StepID,
		candidate.ChecksumSHA256, candidate.SizeBytes).Scan(&id, &equivalent)
	if err == nil && !equivalent {
		return "", repository.ErrExecutionEvidenceConflict
	}
	return id, err
}

func (r *ExecutionJobRepository) SealExecutionArtifactScope(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, seal domain.ExecutionArtifactSeal) error {
	if !seal.Valid() || seal.Count < 0 || !domain.ValidArtifactEvidenceDigest(seal.Digest) {
		return repository.ErrExecutionEvidenceInvalid
	}
	return r.withArtifactCollection(ctx, claim, workload, func(tx *sql.Tx, _ domain.ExecutionJob, _ *domain.ExecutionAttemptEvidence, now time.Time) error {
		scope, err := readArtifactScope(tx.QueryRowContext(ctx, selectArtifactScope+`s.scope_key=$2`, claim.JobID, seal.ScopeKey), seal.PlanDigest)
		if err != nil {
			return err
		}
		if scope.Seal != nil && *scope.Seal == seal.ExecutionArtifactSummary {
			return nil
		}
		if err = checkArtifactScopeOwner(scope, claim); err != nil {
			return err
		}
		if err = verifyArtifactSeal(ctx, tx, claim.JobID, seal); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE execution_artifact_scopes SET sealed_count=$3,sealed_digest=$4 WHERE execution_job_id=$1 AND scope_key=$2`,
			claim.JobID, seal.ScopeKey, seal.Count, seal.Digest); err != nil {
			return err
		}
		return writeArtifactAggregate(ctx, tx, claim.JobID, seal.PlanDigest, now)
	})
}

func verifyArtifactSeal(ctx context.Context, tx *sql.Tx, jobID string, seal domain.ExecutionArtifactSeal) error {
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,logical_path,checksum,size_bytes,artifact_id IS NOT NULL FROM execution_artifact_uploads
		WHERE execution_job_id=$1 AND scope_key=$2 ORDER BY ordinal`, jobID, seal.ScopeKey)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	digest := domain.NewExecutionArtifactDigest("entries")
	var count int64
	for rows.Next() {
		var entry domain.ExecutionArtifactEntry
		var committed bool
		if scanErr := rows.Scan(&entry.Ordinal, &entry.LogicalPath, &entry.Checksum, &entry.Size, &committed); scanErr != nil {
			return scanErr
		}
		if !committed || entry.Ordinal != count {
			return repository.ErrExecutionEvidencePrerequisite
		}
		domain.AppendExecutionArtifactEntry(digest, entry)
		count++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if count != seal.Count || domain.ExecutionArtifactDigestHex(digest) != seal.Digest {
		return repository.ErrExecutionEvidenceConflict
	}
	return nil
}

func writeArtifactAggregate(ctx context.Context, tx *sql.Tx, jobID, planDigest string, now time.Time) error {
	var pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM execution_artifact_scopes WHERE execution_job_id=$1 AND sealed_count IS NULL)`, jobID).Scan(&pending); err != nil || pending {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT scope_key,sealed_count,sealed_digest FROM execution_artifact_scopes WHERE execution_job_id=$1 ORDER BY position`, jobID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	digest := domain.NewExecutionArtifactDigest("aggregate")
	outcome, reason := domain.EvidenceSkipped, domain.EvidenceNotDue
	for rows.Next() {
		seal := domain.ExecutionArtifactSeal{ExecutionArtifactScopeRef: domain.ExecutionArtifactScopeRef{PlanDigest: planDigest}}
		if scanErr := rows.Scan(&seal.ScopeKey, &seal.Count, &seal.Digest); scanErr != nil {
			return scanErr
		}
		domain.AppendExecutionArtifactSeal(digest, seal)
		if seal.Count > 0 {
			outcome = domain.EvidenceSucceeded
		} else if outcome == domain.EvidenceSkipped {
			outcome = domain.EvidenceNoOutputs
		}
		reason = ""
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return insertExecutionEvidenceFact(ctx, tx, jobID, domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceArtifactCollect,
		Outcome: outcome, SkipReason: reason, InputDigest: planDigest, OutputDigest: domain.ExecutionArtifactDigestHex(digest), ObservedAt: now})
}

func (r *ExecutionJobRepository) FailExecutionArtifactScope(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, ref domain.ExecutionArtifactScopeRef) error {
	if !ref.Valid() {
		return repository.ErrExecutionEvidenceInvalid
	}
	return r.withArtifactCollection(ctx, claim, workload, func(tx *sql.Tx, _ domain.ExecutionJob, _ *domain.ExecutionAttemptEvidence, _ time.Time) error {
		scope, err := readArtifactScope(tx.QueryRowContext(ctx, selectArtifactScope+`s.scope_key=$2`, claim.JobID, ref.ScopeKey), ref.PlanDigest)
		if err != nil {
			return err
		}
		if scope.Seal != nil {
			return repository.ErrExecutionEvidenceConflict
		}
		if err = checkArtifactAdmissionOwner(scope.owner, claim); err != nil || scope.failed {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE execution_artifact_scopes SET failed=TRUE WHERE execution_job_id=$1 AND scope_key=$2`, claim.JobID, ref.ScopeKey)
		return err
	})
}

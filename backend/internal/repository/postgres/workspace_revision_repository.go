package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

const workspaceRevisionColumns = `id, producing_execution_job_id, build_id, node_id, attempt_number, parent_revision_id, status, content_digest, storage_key, storage_provider, size_bytes, created_at, published_at, deleted_at`

type WorkspaceRevisionRepository struct {
	db *sql.DB
}

func NewWorkspaceRevisionRepository(db *sql.DB) *WorkspaceRevisionRepository {
	return &WorkspaceRevisionRepository{db: db}
}

func (r *WorkspaceRevisionRepository) BeginExecutionWorkspacePublication(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, digest string) (domain.WorkspaceRevision, error) {
	return r.executionWorkspacePublication(ctx, claim, workload, digest, true, nil)
}

func (r *WorkspaceRevisionRepository) ReadExecutionWorkspacePublication(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, digest string) (domain.WorkspaceRevision, error) {
	return r.executionWorkspacePublication(ctx, claim, workload, digest, false, nil)
}

func (r *WorkspaceRevisionRepository) PublishExecutionWorkspace(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, digest string, publication domain.WorkspaceRevisionPublication) (domain.WorkspaceRevision, error) {
	if err := publication.Validate(); err != nil {
		return domain.WorkspaceRevision{}, err
	}
	return r.executionWorkspacePublication(ctx, claim, workload, digest, false, &publication)
}

func (r *WorkspaceRevisionRepository) executionWorkspacePublication(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, digest string, begin bool, publication *domain.WorkspaceRevisionPublication) (domain.WorkspaceRevision, error) {
	var published domain.WorkspaceRevision
	jobs := NewExecutionJobRepository(r.db)
	err := jobs.withExecutionEvidenceTx(ctx, claim, func(tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, now time.Time) error {
		if verifyErr := verifyReadyExecutionOperation(ctx, tx, job, evidence, workload, domain.EvidenceWorkspacePublish, now); verifyErr != nil {
			return verifyErr
		}
		fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceWorkspacePublish, Outcome: domain.EvidenceSucceeded, InputDigest: digest, ObservedAt: now}
		if publication != nil {
			fact.OutputDigest = strings.TrimPrefix(publication.ContentDigest, "sha256:")
			if publication.SizeBytes == nil || *publication.SizeBytes <= 0 || publication.ContentDigest != "sha256:"+fact.OutputDigest {
				return repository.ErrExecutionEvidenceInvalid
			}
		}
		if digest == "" || !fact.Valid() {
			return repository.ErrExecutionEvidenceInvalid
		}
		receipt, recorded := evidence.Facts[fact.Key()]
		id := domain.WorkspaceRevisionIDForExecutionJob(claim.JobID)
		existing, readErr := scanWorkspaceRevision(tx.QueryRowContext(ctx, `SELECT `+workspaceRevisionColumns+` FROM workspace_revisions WHERE producing_execution_job_id=$1 FOR UPDATE`, claim.JobID))
		if readErr == nil {
			if existing.ID != id || existing.BuildID != job.BuildID || existing.NodeID != job.NodeID || existing.AttemptNumber != job.AttemptNumber || existing.Status == domain.WorkspaceRevisionStatusDeleted {
				return repository.ErrWorkspaceRevisionConflict
			}
			if existing.Status == domain.WorkspaceRevisionStatusPublished {
				if receipt.Outcome != domain.EvidenceSucceeded || receipt.InputDigest != digest || receipt.OutputDigest == "" || existing.ContentDigest == nil ||
					*existing.ContentDigest != "sha256:"+receipt.OutputDigest || (publication != nil && fact.OutputDigest != receipt.OutputDigest) {
					return repository.ErrWorkspaceRevisionConflict
				}
				published = existing
				return nil
			}
		} else if !errors.Is(readErr, sql.ErrNoRows) {
			return readErr
		}
		if recorded {
			return repository.ErrWorkspaceRevisionConflict
		}
		admission := evidence.Facts[string(domain.EvidenceWorkspaceUploadAdmitted)]
		if begin {
			if evidence.Facts[string(domain.EvidenceRuntimeInterrupted)].Kind != "" || evidence.Facts[string(domain.EvidenceObservationLost)].Kind != "" {
				return repository.ErrExecutionEvidenceInactive
			}
			if admission.Kind != "" {
				return repository.ErrWorkspaceRevisionConflict
			}
			admission = domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceUploadAdmitted, InputDigest: digest, ClaimDigest: claim.ClaimDigest, ObservedAt: now}
			if !admission.Valid() {
				return repository.ErrExecutionEvidenceInvalid
			}
			return insertExecutionEvidenceFact(ctx, tx, claim.JobID, admission)
		}
		if publication == nil {
			return repository.ErrWorkspaceRevisionNotFound
		}
		if admission.Kind != domain.EvidenceWorkspaceUploadAdmitted || admission.InputDigest != digest || admission.ClaimDigest != claim.ClaimDigest {
			return repository.ErrExecutionEvidencePrerequisite
		}
		const upsert = `INSERT INTO workspace_revisions (id, producing_execution_job_id, build_id, node_id, attempt_number,
			status, content_digest, storage_key, storage_provider, size_bytes, created_at, published_at)
			VALUES ($1,$2,$3,$4,$5,'published',$6,$7,$8,$9,$10,$10)
			ON CONFLICT (producing_execution_job_id) DO UPDATE SET status='published', content_digest=EXCLUDED.content_digest,
			storage_key=EXCLUDED.storage_key, storage_provider=EXCLUDED.storage_provider, size_bytes=EXCLUDED.size_bytes,
			published_at=EXCLUDED.published_at WHERE workspace_revisions.status='publishing' AND workspace_revisions.id=EXCLUDED.id
			RETURNING ` + workspaceRevisionColumns
		var writeErr error
		published, writeErr = scanWorkspaceRevision(tx.QueryRowContext(ctx, upsert, id, claim.JobID, job.BuildID, job.NodeID, job.AttemptNumber,
			publication.ContentDigest, publication.StorageKey, publication.StorageProvider, publication.SizeBytes, now))
		if errors.Is(writeErr, sql.ErrNoRows) || isWorkspaceRevisionUniqueViolation(writeErr) {
			return repository.ErrWorkspaceRevisionConflict
		}
		if writeErr != nil {
			return writeErr
		}
		return insertExecutionEvidenceFact(ctx, tx, claim.JobID, fact)
	})
	if err != nil {
		return domain.WorkspaceRevision{}, err
	}
	return published, nil
}

func (r *WorkspaceRevisionRepository) CreatePublishing(ctx context.Context, revision domain.WorkspaceRevision) (domain.WorkspaceRevision, error) {
	if err := revision.ValidateForCreate(); err != nil {
		return domain.WorkspaceRevision{}, err
	}
	var jobBuildID string
	var jobNodeID string
	var jobAttemptNumber int
	jobErr := r.db.QueryRowContext(ctx, `SELECT build_id, node_id, attempt_number FROM build_jobs WHERE id = $1`, revision.ProducingExecutionJobID).Scan(&jobBuildID, &jobNodeID, &jobAttemptNumber)
	if jobErr != nil {
		if errors.Is(jobErr, sql.ErrNoRows) {
			return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionConflict
		}
		return domain.WorkspaceRevision{}, jobErr
	}
	if jobBuildID != revision.BuildID || jobNodeID != revision.NodeID || jobAttemptNumber != revision.AttemptNumber {
		return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionConflict
	}

	query := fmt.Sprintf(`
		INSERT INTO workspace_revisions (
			id, producing_execution_job_id, build_id, node_id, attempt_number, parent_revision_id, status, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (producing_execution_job_id) DO NOTHING
		RETURNING %s`, workspaceRevisionColumns)
	created, err := scanWorkspaceRevision(r.db.QueryRowContext(ctx, query, revision.ID, revision.ProducingExecutionJobID, revision.BuildID, revision.NodeID, revision.AttemptNumber, revision.ParentRevisionID, revision.Status, revision.CreatedAt.UTC()))
	if err == nil {
		return created, nil
	}
	if isWorkspaceRevisionUniqueViolation(err) {
		return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.WorkspaceRevision{}, err
	}

	existing, getErr := r.GetByProducingExecutionJob(ctx, revision.ProducingExecutionJobID)
	if getErr != nil {
		return domain.WorkspaceRevision{}, getErr
	}
	if existing.ID == revision.ID && sameWorkspaceRevisionCreate(existing, revision) {
		return existing, nil
	}
	return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionConflict
}

func (r *WorkspaceRevisionRepository) MarkPublishedIfClaimed(ctx context.Context, revisionID string, claimToken string, publication domain.WorkspaceRevisionPublication, publishedAt time.Time) (domain.WorkspaceRevision, error) {
	if err := publication.Validate(); err != nil || strings.TrimSpace(revisionID) == "" || strings.TrimSpace(claimToken) == "" || publishedAt.IsZero() {
		return domain.WorkspaceRevision{}, domain.ErrInvalidWorkspaceRevision
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.WorkspaceRevision{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var jobID string
	lockErr := tx.QueryRowContext(ctx, `SELECT j.id FROM build_jobs j JOIN workspace_revisions w ON w.producing_execution_job_id=j.id WHERE w.id=$1 FOR UPDATE OF j`, revisionID).Scan(&jobID)
	if errors.Is(lockErr, sql.ErrNoRows) {
		return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionNotFound
	}
	if lockErr != nil {
		return domain.WorkspaceRevision{}, lockErr
	}
	var trusted bool
	if guardErr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM execution_attempt_evidence WHERE execution_job_id=$1)`, jobID).Scan(&trusted); guardErr != nil {
		return domain.WorkspaceRevision{}, guardErr
	}
	if trusted {
		return domain.WorkspaceRevision{}, repository.ErrWorkloadDenied
	}

	revisionQuery := fmt.Sprintf("SELECT %s FROM workspace_revisions WHERE id = $1 FOR UPDATE", workspaceRevisionColumns)
	revision, scanErr := scanWorkspaceRevision(tx.QueryRowContext(ctx, revisionQuery, revisionID))
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionNotFound
		}
		return domain.WorkspaceRevision{}, scanErr
	}
	if revision.Status == domain.WorkspaceRevisionStatusDeleted {
		return revision, repository.ErrWorkspaceRevisionConflict
	}
	if revision.Status == domain.WorkspaceRevisionStatusPublished {
		if sameWorkspaceRevisionPublication(revision, publication) {
			if err = tx.Commit(); err != nil {
				return domain.WorkspaceRevision{}, err
			}
			committed = true
			return revision, nil
		}
		return revision, repository.ErrWorkspaceRevisionConflict
	}

	var owned bool
	ownershipErr := tx.QueryRowContext(ctx, `
		SELECT status = 'running' AND claim_token = $2 AND claim_expires_at > NOW()
		FROM build_jobs
		WHERE id = $1
		FOR UPDATE
	`, revision.ProducingExecutionJobID, claimToken).Scan(&owned)
	if ownershipErr != nil {
		if errors.Is(ownershipErr, sql.ErrNoRows) {
			return revision, repository.ErrWorkspaceRevisionStaleClaim
		}
		return domain.WorkspaceRevision{}, ownershipErr
	}
	if !owned {
		return revision, repository.ErrWorkspaceRevisionStaleClaim
	}

	publishQuery := fmt.Sprintf(`
		UPDATE workspace_revisions
		SET status = 'published', content_digest = $2, storage_key = $3, storage_provider = $4, size_bytes = $5, published_at = $6
		WHERE id = $1 AND status = 'publishing'
		RETURNING %s`, workspaceRevisionColumns)
	updated, updateErr := scanWorkspaceRevision(tx.QueryRowContext(ctx, publishQuery,
		revisionID, publication.ContentDigest, publication.StorageKey, publication.StorageProvider, publication.SizeBytes, publishedAt.UTC()))
	if updateErr != nil {
		return domain.WorkspaceRevision{}, updateErr
	}
	if err = tx.Commit(); err != nil {
		return domain.WorkspaceRevision{}, err
	}
	committed = true
	return updated, nil
}

func (r *WorkspaceRevisionRepository) GetByProducingExecutionJob(ctx context.Context, executionJobID string) (domain.WorkspaceRevision, error) {
	revision, err := scanWorkspaceRevision(r.db.QueryRowContext(ctx, `SELECT `+workspaceRevisionColumns+` FROM workspace_revisions WHERE producing_execution_job_id = $1`, executionJobID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionNotFound
	}
	return revision, err
}

func (r *WorkspaceRevisionRepository) getByID(ctx context.Context, revisionID string) (domain.WorkspaceRevision, error) {
	revision, err := scanWorkspaceRevision(r.db.QueryRowContext(ctx, `SELECT `+workspaceRevisionColumns+` FROM workspace_revisions WHERE id = $1`, revisionID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionNotFound
	}
	return revision, err
}

func (r *WorkspaceRevisionRepository) GetPublishedByBuildNode(ctx context.Context, buildID string, nodeID string) (domain.WorkspaceRevision, error) {
	publishedLookupQuery := fmt.Sprintf(`
		SELECT wr.%s
		FROM workspace_revisions AS wr
		INNER JOIN build_jobs AS bj ON bj.id = wr.producing_execution_job_id
		WHERE wr.build_id = $1 AND wr.node_id = $2 AND wr.status = 'published' AND bj.status = 'success'
		ORDER BY bj.attempt_number DESC, bj.created_at DESC, wr.created_at DESC
		LIMIT 1`, strings.ReplaceAll(workspaceRevisionColumns, ", ", ", wr."))
	revision, err := scanWorkspaceRevision(r.db.QueryRowContext(ctx, publishedLookupQuery, buildID, nodeID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionNotFound
	}
	return revision, err
}

func (r *WorkspaceRevisionRepository) MarkDeleted(ctx context.Context, revisionID string, deletedAt time.Time) (domain.WorkspaceRevision, error) {
	if strings.TrimSpace(revisionID) == "" || deletedAt.IsZero() {
		return domain.WorkspaceRevision{}, domain.ErrInvalidWorkspaceRevision
	}
	deleteQuery := fmt.Sprintf(`
		UPDATE workspace_revisions
		SET status = 'deleted', deleted_at = $2
		WHERE id = $1 AND status = 'published'
		RETURNING %s`, workspaceRevisionColumns)
	updated, err := scanWorkspaceRevision(r.db.QueryRowContext(ctx, deleteQuery, revisionID, deletedAt.UTC()))
	if err == nil {
		return updated, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.WorkspaceRevision{}, err
	}
	existing, getErr := r.getByID(ctx, revisionID)
	if getErr == nil && existing.Status == domain.WorkspaceRevisionStatusDeleted {
		return existing, nil
	}
	if errors.Is(getErr, repository.ErrWorkspaceRevisionNotFound) {
		return domain.WorkspaceRevision{}, getErr
	}
	if getErr != nil {
		return domain.WorkspaceRevision{}, getErr
	}
	return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionConflict
}

func scanWorkspaceRevision(scanner rowScanner) (domain.WorkspaceRevision, error) {
	var revision domain.WorkspaceRevision
	var parentRevisionID sql.NullString
	var contentDigest sql.NullString
	var storageKey sql.NullString
	var storageProvider sql.NullString
	var sizeBytes sql.NullInt64
	var publishedAt sql.NullTime
	var deletedAt sql.NullTime
	var status string
	err := scanner.Scan(&revision.ID, &revision.ProducingExecutionJobID, &revision.BuildID, &revision.NodeID, &revision.AttemptNumber, &parentRevisionID, &status, &contentDigest, &storageKey, &storageProvider, &sizeBytes, &revision.CreatedAt, &publishedAt, &deletedAt)
	if err != nil {
		return domain.WorkspaceRevision{}, err
	}
	revision.Status = domain.WorkspaceRevisionStatus(status)
	if parentRevisionID.Valid {
		revision.ParentRevisionID = &parentRevisionID.String
	}
	if contentDigest.Valid {
		revision.ContentDigest = &contentDigest.String
	}
	if storageKey.Valid {
		revision.StorageKey = &storageKey.String
	}
	if storageProvider.Valid {
		value := domain.StorageProvider(storageProvider.String)
		revision.StorageProvider = &value
	}
	if sizeBytes.Valid {
		value := sizeBytes.Int64
		revision.SizeBytes = &value
	}
	if publishedAt.Valid {
		value := publishedAt.Time
		revision.PublishedAt = &value
	}
	if deletedAt.Valid {
		value := deletedAt.Time
		revision.DeletedAt = &value
	}
	return revision, nil
}

func sameWorkspaceRevisionCreate(left domain.WorkspaceRevision, right domain.WorkspaceRevision) bool {
	return left.ID == right.ID && left.ProducingExecutionJobID == right.ProducingExecutionJobID && left.BuildID == right.BuildID && left.NodeID == right.NodeID && left.AttemptNumber == right.AttemptNumber && nullableStringEqual(left.ParentRevisionID, right.ParentRevisionID) && left.Status == right.Status
}

func isWorkspaceRevisionUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func sameWorkspaceRevisionPublication(revision domain.WorkspaceRevision, publication domain.WorkspaceRevisionPublication) bool {
	return nullableStringEqual(revision.ContentDigest, &publication.ContentDigest) && nullableStringEqual(revision.StorageKey, &publication.StorageKey) && nullableStorageProviderEqual(revision.StorageProvider, &publication.StorageProvider) && nullableInt64Equal(revision.SizeBytes, publication.SizeBytes)
}

func nullableStorageProviderEqual(left *domain.StorageProvider, right *domain.StorageProvider) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func nullableStringEqual(left *string, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func nullableInt64Equal(left *int64, right *int64) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

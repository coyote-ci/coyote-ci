package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

func (r *CacheEntryRepository) BeginExecutionCachePublication(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, publication repository.ExecutionCachePublication, lease time.Duration) (*domain.ExecutionEvidenceFact, error) {
	if lease <= 0 {
		return nil, repository.ErrExecutionEvidenceInvalid
	}
	return r.executionCachePublication(ctx, claim, workload, publication, func(tx *sql.Tx, _ domain.ExecutionJob, evidence domain.ExecutionAttemptEvidence, now time.Time, receipt *domain.ExecutionEvidenceFact) error {
		if evidence.Facts[string(domain.EvidenceRuntimeInterrupted)].Kind != "" || evidence.Facts[string(domain.EvidenceObservationLost)].Kind != "" {
			return repository.ErrExecutionEvidenceInactive
		}
		cacheClaim := publication.CacheClaim
		owner := executionCacheClaimant(claim)
		cacheClaim.ClaimedBy = owner + publication.UploadDigest
		cacheClaim.ClaimedAt, cacheClaim.ExpiresAt = now, now.Add(lease)
		admission := cacheUploadAdmission(claim, *receipt)
		if evidence.Facts[admission.Key()].Kind != "" {
			return repository.ErrExecutionEvidenceConflict
		}
		_, acquired, err := acquireCachePublishClaim(ctx, tx, cacheClaim)
		if err != nil {
			return err
		}
		if acquired {
			*receipt = domain.ExecutionEvidenceFact{}
			return insertExecutionEvidenceFact(ctx, tx, claim.JobID, admission)
		}
		receipt.Outcome, receipt.SkipReason = domain.EvidenceSkipped, domain.EvidenceCacheContended
		return insertExecutionEvidenceFact(ctx, tx, claim.JobID, *receipt)
	})
}

func (r *CacheEntryRepository) ReadExecutionCachePublication(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, publication repository.ExecutionCachePublication) (domain.ExecutionEvidenceFact, error) {
	receipt, err := r.executionCachePublication(ctx, claim, workload, publication, func(*sql.Tx, domain.ExecutionJob, domain.ExecutionAttemptEvidence, time.Time, *domain.ExecutionEvidenceFact) error {
		return repository.ErrCacheEntryNotFound
	})
	if err != nil {
		return domain.ExecutionEvidenceFact{}, err
	}
	return *receipt, nil
}

func (r *CacheEntryRepository) CompleteExecutionCachePublication(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, publication repository.ExecutionCachePublication, input repository.CacheEntryUpsertInput, unchanged bool) (domain.ExecutionEvidenceFact, error) {
	receipt, err := r.executionCachePublication(ctx, claim, workload, publication, func(tx *sql.Tx, job domain.ExecutionJob, evidence domain.ExecutionAttemptEvidence, _ time.Time, receipt *domain.ExecutionEvidenceFact) error {
		admission := cacheUploadAdmission(claim, *receipt)
		prior := evidence.Facts[admission.Key()]
		if prior.Kind == "" {
			return repository.ErrExecutionEvidencePrerequisite
		}
		admission.ObservedAt = prior.ObservedAt
		if admission != prior {
			return repository.ErrExecutionEvidenceConflict
		}
		cacheClaim := publication.CacheClaim
		var token, claimant string
		var expires time.Time
		lookupErr := tx.QueryRowContext(ctx, `SELECT claim_token, claimed_by, claim_expires_at FROM cache_publish_claims WHERE job_id=$1 AND preset=$2 AND cache_key=$3 FOR UPDATE`, cacheClaim.JobID, cacheClaim.Preset, cacheClaim.CacheKey).Scan(&token, &claimant, &expires)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return repository.ErrCachePublishClaimStale
		}
		if lookupErr != nil {
			return lookupErr
		}
		owner := executionCacheClaimant(claim)
		if !strings.HasPrefix(claimant, owner) {
			receipt.Outcome, receipt.SkipReason = domain.EvidenceSkipped, domain.EvidenceCacheContended
			return insertExecutionEvidenceFact(ctx, tx, claim.JobID, *receipt)
		}
		if token != cacheClaim.ClaimToken || claimant != owner+publication.UploadDigest {
			return repository.ErrExecutionEvidenceConflict
		}
		if _, leaseErr := evidenceLeaseTime(ctx, tx, expires); errors.Is(leaseErr, repository.ErrExecutionLaunchStaleClaim) {
			return repository.ErrCachePublishClaimStale
		} else if leaseErr != nil {
			return leaseErr
		}
		if unchanged {
			var exists bool
			if checkErr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM cache_entries WHERE job_id=$1 AND preset=$2 AND cache_key=$3 AND status='ready' AND content_digest=$4)`, cacheClaim.JobID, cacheClaim.Preset, cacheClaim.CacheKey, "sha256:"+publication.UploadDigest).Scan(&exists); checkErr != nil {
				return checkErr
			}
			if !exists {
				return repository.ErrExecutionEvidenceConflict
			}
			receipt.Outcome, receipt.SkipReason = domain.EvidenceSkipped, domain.EvidenceCacheUnchanged
		} else {
			if input.ContentDigest != "sha256:"+publication.UploadDigest || input.ObjectKey == "" || input.Status != domain.CacheEntryStatusReady {
				return repository.ErrExecutionEvidenceInvalid
			}
			input.JobID, input.Preset, input.CacheKey = cacheClaim.JobID, cacheClaim.Preset, cacheClaim.CacheKey
			input.CreatedByBuildID, input.CreatedByStepID = job.BuildID, job.StepID
			if _, upsertErr := upsertCacheEntry(ctx, tx, input); upsertErr != nil {
				return upsertErr
			}
		}
		if _, deleteErr := tx.ExecContext(ctx, `DELETE FROM cache_publish_claims WHERE job_id=$1 AND preset=$2 AND cache_key=$3 AND claim_token=$4`, cacheClaim.JobID, cacheClaim.Preset, cacheClaim.CacheKey, cacheClaim.ClaimToken); deleteErr != nil {
			return deleteErr
		}
		return insertExecutionEvidenceFact(ctx, tx, claim.JobID, *receipt)
	})
	if err != nil {
		return domain.ExecutionEvidenceFact{}, err
	}
	return *receipt, nil
}

func (r *CacheEntryRepository) executionCachePublication(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, publication repository.ExecutionCachePublication, operation func(*sql.Tx, domain.ExecutionJob, domain.ExecutionAttemptEvidence, time.Time, *domain.ExecutionEvidenceFact) error) (*domain.ExecutionEvidenceFact, error) {
	cacheClaim := publication.CacheClaim
	if cacheClaim.JobID == "" || cacheClaim.Preset == "" || cacheClaim.CacheKey == "" || uuid.Validate(cacheClaim.ClaimToken) != nil || publication.UploadDigest == "" {
		return nil, repository.ErrExecutionEvidenceInvalid
	}
	receipt := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheSave, Component: cacheClaim.Preset,
		CacheKey: cacheClaim.CacheKey, CacheClaimDigest: domain.ExecutionJobClaimDigest(cacheClaim.ClaimToken), InputDigest: publication.UploadDigest, Outcome: domain.EvidenceSucceeded}
	jobs := NewExecutionJobRepository(r.db)
	err := jobs.withExecutionEvidenceTx(ctx, claim, func(tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, now time.Time) error {
		receipt.ObservedAt = now
		if !receipt.Valid() {
			return repository.ErrExecutionEvidenceInvalid
		}
		if verifyErr := verifyReadyExecutionOperation(ctx, tx, job, evidence, workload, receipt.Operation.ForCacheComponent(receipt.Component), now); verifyErr != nil {
			return verifyErr
		}
		prepared := evidence.Facts[(domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheRestore, Component: receipt.Component}).Key()]
		if prepared.CacheKey != receipt.CacheKey {
			return repository.ErrExecutionEvidencePrerequisite
		}
		if prior, recorded := evidence.Facts[receipt.Key()]; recorded {
			if prior.CacheKey != receipt.CacheKey || prior.CacheClaimDigest != receipt.CacheClaimDigest || prior.InputDigest != receipt.InputDigest {
				return repository.ErrExecutionEvidenceConflict
			}
			receipt = prior
			return nil
		}
		return operation(tx, job, *evidence, now, &receipt)
	})
	if err != nil || receipt.Kind == "" {
		return nil, err
	}
	return &receipt, nil
}

func executionCacheClaimant(claim repository.ExecutionEvidenceClaim) string {
	return "execution-evidence:" + claim.JobID + ":" + claim.ClaimDigest + ":"
}

func cacheUploadAdmission(claim repository.ExecutionEvidenceClaim, receipt domain.ExecutionEvidenceFact) domain.ExecutionEvidenceFact {
	return domain.ExecutionEvidenceFact{Kind: domain.EvidenceCacheUploadAdmitted, ObservedAt: receipt.ObservedAt, ClaimDigest: claim.ClaimDigest,
		Component: receipt.Component, CacheKey: receipt.CacheKey, CacheClaimDigest: receipt.CacheClaimDigest, InputDigest: receipt.InputDigest}
}

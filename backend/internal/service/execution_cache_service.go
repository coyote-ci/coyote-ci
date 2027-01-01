package service

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"

	cachepkg "github.com/coyote-ci/coyote-ci/backend/internal/cache"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
)

type ExecutionCacheService struct {
	authority   *ExecutionEvidenceService
	cache       *WorkspaceHelperCacheService
	preparation executionPreparationRepository
	publication repository.ExecutionCachePublicationRepository
}

func NewExecutionCacheService(authority *ExecutionEvidenceService, cache *WorkspaceHelperCacheService) (*ExecutionCacheService, error) {
	if authority == nil || cache == nil {
		return nil, errors.New("execution cache requires evidence authority and cache service")
	}
	preparation, canPrepare := authority.repository.(executionPreparationRepository)
	publication, canPublish := cache.entries.(repository.ExecutionCachePublicationRepository)
	if !canPrepare || !canPublish {
		return nil, errors.New("execution cache requires fenced preparation and publication repositories")
	}
	return &ExecutionCacheService{authority: authority, cache: cache, preparation: preparation, publication: publication}, nil
}

func (s *ExecutionCacheService) Restore(ctx context.Context, token, component, key string) (WorkspaceHelperCachePayload, bool, error) {
	claim, workload, err := s.authority.authorizeEvidence(ctx, token, domain.WorkspaceHelperRoleEvidenceCacheRestore, true)
	if err != nil {
		return WorkspaceHelperCachePayload{}, false, err
	}
	build, policy, err := s.componentPolicy(ctx, claim.JobID, component)
	if err != nil {
		return WorkspaceHelperCachePayload{}, false, err
	}
	if !validCacheKey(component, key) || policy == domain.CachePolicyPush || policy == domain.CachePolicyOff {
		return WorkspaceHelperCachePayload{}, false, repository.ErrExecutionEvidenceInvalid
	}
	if beginErr := s.preparation.BeginExecutionPreparation(ctx, claim, workload, domain.EvidenceCacheRestore.ForCacheComponent(component)); beginErr != nil {
		return WorkspaceHelperCachePayload{}, false, beginErr
	}
	return s.cache.openCacheArchive(ctx, build, component, key)
}

func (s *ExecutionCacheService) ReportOperation(ctx context.Context, token string, fact domain.ExecutionEvidenceFact) error {
	if !fact.Valid() || fact.Kind != domain.EvidenceOperationReceipt || fact.Component == "" || fact.CacheClaimDigest != "" {
		return repository.ErrExecutionEvidenceInvalid
	}
	role := domain.WorkspaceHelperRoleEvidenceCacheRestore
	if fact.Operation == domain.EvidenceCacheSave {
		role = domain.WorkspaceHelperRoleEvidenceCacheSave
	}
	claim, workload, err := s.authority.authorize(ctx, token, role)
	if err != nil {
		return err
	}
	_, policy, err := s.componentPolicy(ctx, claim.JobID, fact.Component)
	if err != nil {
		return err
	}
	if !validCacheDisposition(fact, policy) {
		return repository.ErrExecutionEvidenceInvalid
	}
	return s.authority.repository.RecordEvidence(ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.ExecutionEvidenceProducer(fact.Operation), Fact: fact})
}

func validCacheDisposition(fact domain.ExecutionEvidenceFact, policy domain.CachePolicy) bool {
	if fact.Operation == domain.EvidenceCacheRestore {
		if fact.Outcome == domain.EvidenceFailed {
			return true
		}
		if fact.SkipReason == domain.EvidenceCacheFingerprintMissing {
			return policy != domain.CachePolicyOff
		}
		if fact.InputDigest == "" || (policy != domain.CachePolicyOff && fact.CacheKey == "") {
			return false
		}
		if policy == domain.CachePolicyPush || policy == domain.CachePolicyOff {
			return fact.SkipReason == domain.EvidencePolicySkip
		}
		return fact.Outcome == domain.EvidenceSucceeded || fact.Outcome == domain.EvidenceWarning || fact.SkipReason == domain.EvidenceCacheMiss
	}
	if fact.SkipReason == domain.EvidenceCommandFailed {
		return true
	}
	if policy == domain.CachePolicyPull || policy == domain.CachePolicyOff {
		return fact.SkipReason == domain.EvidencePolicySkip
	}
	return fact.Outcome == domain.EvidenceWarning || fact.SkipReason == domain.EvidenceCacheFingerprintMissing
}

func (s *ExecutionCacheService) ReadPublication(ctx context.Context, token string, requested repository.ExecutionCachePublication) (domain.ExecutionEvidenceFact, error) {
	claim, workload, publication, err := s.authorizePublication(ctx, token, requested, false)
	if err != nil {
		return domain.ExecutionEvidenceFact{}, err
	}
	return s.publication.ReadExecutionCachePublication(ctx, claim, workload, publication)
}

func (s *ExecutionCacheService) Publish(ctx context.Context, token string, requested repository.ExecutionCachePublication, size int64, archive io.Reader) (domain.ExecutionEvidenceFact, error) {
	var empty domain.ExecutionEvidenceFact
	if archive == nil || size <= 0 || size > defaultWorkspacePublishMaxUploadBytes {
		return empty, ErrWorkspaceHelperCacheInvalidInput
	}
	claim, workload, publication, err := s.authorizePublication(ctx, token, requested, true)
	if err != nil {
		return empty, err
	}
	receipt, err := s.publication.BeginExecutionCachePublication(ctx, claim, workload, publication, defaultWorkspaceHelperCachePublishLease)
	if err != nil {
		return empty, err
	}
	if receipt != nil {
		return *receipt, nil
	}
	cacheClaim := publication.CacheClaim
	verify := func() (string, error) {
		current, verified, checkErr := s.authority.authorize(ctx, token, domain.WorkspaceHelperRoleEvidenceCacheSave)
		if checkErr == nil && (claim != current || workload != verified) {
			return "", repository.ErrWorkloadDenied
		}
		return current.ClaimDigest, checkErr
	}
	digest := "sha256:" + publication.UploadDigest
	metadata := domain.WorkspaceRevisionPublication{ContentDigest: digest, StorageKey: "cache/transport.tar.gz", StorageProvider: domain.StorageProviderFilesystem, SizeBytes: &size}
	previous, existed, err := s.cache.entries.FindReadyByKey(ctx, cacheClaim.JobID, cacheClaim.Preset, cacheClaim.CacheKey)
	if err != nil {
		return empty, err
	}
	unchanged := existed && previous.ContentDigest == digest && previous.SizeBytes == size && previous.StorageProvider == s.cache.store.Provider() &&
		previous.Checksum == publication.UploadDigest && previous.Compression == "tar.gz"
	var input repository.CacheEntryUpsertInput
	limits := workspace.WorkspaceRevisionRestoreLimits{MaxUncompressedBytes: s.cache.maxUncompressedBytes, MaxEntries: s.cache.maxArchiveEntries}
	bounded := io.LimitReader(archive, size+1)
	if unchanged {
		if _, validateErr := workspace.ValidateArchiveWithMetrics(ctx, bounded, metadata, limits); validateErr != nil {
			return empty, errors.Join(ErrWorkspaceHelperCacheInvalidInput, validateErr)
		}
	} else {
		objectKey := cacheObjectKey(cacheClaim.JobID, cacheClaim.Preset, cacheClaim.CacheKey, digest) + "." + domain.ExecutionJobClaimDigest(cacheClaim.ClaimToken)
		saved, _, saveErr := s.cache.saveArchive(ctx, objectKey, cacheClaim.ClaimToken, bounded, metadata, limits, verify)
		if saveErr != nil {
			return empty, saveErr
		}
		input = repository.CacheEntryUpsertInput{StorageProvider: s.cache.store.Provider(), ObjectKey: objectKey, SizeBytes: saved.SizeBytes,
			Checksum: saved.Checksum, ContentDigest: digest, Compression: saved.Compression, Status: domain.CacheEntryStatusReady}
	}
	if _, verifyErr := verify(); verifyErr != nil {
		return empty, verifyErr
	}
	completed, err := s.publication.CompleteExecutionCachePublication(ctx, claim, workload, publication, input, unchanged)
	if err != nil || completed.Outcome != domain.EvidenceSucceeded || unchanged || !existed || previous.StorageProvider != input.StorageProvider || previous.ObjectKey == input.ObjectKey {
		return completed, err
	}
	previousBase := cacheObjectKey(cacheClaim.JobID, cacheClaim.Preset, cacheClaim.CacheKey, previous.ContentDigest)
	if suffix, scoped := strings.CutPrefix(previous.ObjectKey, previousBase+"."); scoped && len(suffix) == 64 {
		if archiveStore, ok := s.cache.store.(cachepkg.ArchiveStore); ok {
			if deleteErr := archiveStore.DeleteArchive(ctx, previous.ObjectKey); deleteErr != nil {
				log.Printf("WARN cache archive replacement cleanup failed execution_job_id=%s", claim.JobID)
			}
		}
	}
	return completed, nil
}

func (s *ExecutionCacheService) authorizePublication(ctx context.Context, token string, requested repository.ExecutionCachePublication, starting bool) (repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, repository.ExecutionCachePublication, error) {
	claim, workload, err := s.authority.authorizeEvidence(ctx, token, domain.WorkspaceHelperRoleEvidenceCacheSave, starting)
	if err != nil {
		return claim, workload, requested, err
	}
	build, policy, err := s.componentPolicy(ctx, claim.JobID, requested.CacheClaim.Preset)
	if err == nil && (policy == domain.CachePolicyPull || policy == domain.CachePolicyOff || !validCacheKey(requested.CacheClaim.Preset, requested.CacheClaim.CacheKey)) {
		err = repository.ErrExecutionEvidenceInvalid
	}
	requested.CacheClaim.JobID = cacheJobID(build)
	return claim, workload, requested, err
}

func (s *ExecutionCacheService) componentPolicy(ctx context.Context, executionJobID, name string) (domain.Build, domain.CachePolicy, error) {
	build, step, err := s.cache.cacheExecutionStep(ctx, executionJobID)
	if err != nil {
		return domain.Build{}, "", err
	}
	components, err := cachepkg.ResolvePresetComponents(step.Cache.Preset, step.WorkingDir)
	if err != nil {
		return domain.Build{}, "", err
	}
	for _, component := range components {
		if component.Name == name {
			policy := step.Cache.Policy
			if override, exists := step.Cache.ComponentPolicies[name]; exists {
				policy = override
			}
			return build, domain.NormalizeCachePolicy(policy), nil
		}
	}
	return domain.Build{}, "", repository.ErrExecutionEvidenceInvalid
}

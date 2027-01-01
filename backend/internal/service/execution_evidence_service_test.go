package service

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

type evidenceAuthorityRepository struct {
	repository.ExecutionEvidenceRepository
	evidence domain.ExecutionAttemptEvidence
	report   repository.ExecutionEvidenceReport
	writeErr error
}

func (repo *evidenceAuthorityRepository) ReadEvidence(context.Context, string) (domain.ExecutionAttemptEvidence, error) {
	return repo.evidence, nil
}

func (repo *evidenceAuthorityRepository) GrantLaunch(_ context.Context, _ repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, requestID string) (domain.ExecutionLaunchGrant, error) {
	if repo.writeErr != nil {
		return domain.ExecutionLaunchGrant{}, repo.writeErr
	}
	if workload.LauncherArgsDigest != repo.evidence.Descriptor.LauncherArgsDigest {
		return domain.ExecutionLaunchGrant{}, repository.ErrWorkloadDenied
	}
	grant := domain.ExecutionLaunchGrant{RequestID: requestID, RuntimeInstanceID: workload.RuntimeInstanceID}
	repo.evidence.Launch = &grant
	return grant, nil
}

func (repo *evidenceAuthorityRepository) RecordEvidence(_ context.Context, report repository.ExecutionEvidenceReport) error {
	repo.report = report
	return repo.writeErr
}

type evidenceAuthorityIdentity struct {
	identity   VerifiedWorkloadIdentity
	runtime    string
	argsDigest string
	err        error
}

func (identity *evidenceAuthorityIdentity) VerifyEvidence(ctx context.Context, token, _, _ string, _ domain.WorkspaceHelperRole, _ bool) (VerifiedWorkloadIdentity, VerifiedEvidenceRuntime, error) {
	if token != "projected" {
		return VerifiedWorkloadIdentity{}, VerifiedEvidenceRuntime{}, ErrWorkspaceHelperUnauthorized
	}
	runtime, err := identity.CheckEvidence(ctx, identity.identity, false, nil)
	return identity.identity, runtime, err
}

func (identity *evidenceAuthorityIdentity) CheckEvidence(context.Context, VerifiedWorkloadIdentity, bool, *domain.ExecutionResources) (VerifiedEvidenceRuntime, error) {
	return VerifiedEvidenceRuntime{InstanceID: identity.runtime, LauncherArgsDigest: identity.argsDigest}, identity.err
}

func TestExecutionEvidenceAuthorityIsScopedAndReauthorizes(t *testing.T) {
	now := time.Now().UTC()
	job := activeWorkspaceHelperJob(now)
	job.ID = uuid.NewString()
	jobs := &workspaceHelperExecutionJobs{job: job}
	argsDigest := domain.ExecutionLauncherArgsDigest([]string{"0", "sh"})
	identity := &evidenceAuthorityIdentity{identity: verifiedWorkspaceHelperIdentity("pod-1", *job.ClaimToken), runtime: "runtime-original", argsDigest: argsDigest}
	identity.identity.ExecutionJobID = job.ID
	repo := &evidenceAuthorityRepository{evidence: domain.ExecutionAttemptEvidence{Descriptor: domain.ExecutionEvidenceDescriptor{ProtocolVersion: 1, Backend: domain.EvidenceBackendKubernetes}}}
	caps := &WorkspaceHelperCapabilityService{executionJobs: jobs, signingKey: []byte(strings.Repeat("z", 32)), now: func() time.Time { return now }}
	authority, err := NewExecutionEvidenceService(caps, identity, repo)
	if err != nil {
		t.Fatal(err)
	}
	roleLaunch, roleObserve := domain.WorkspaceHelperRoleEvidenceLaunch, domain.WorkspaceHelperRoleEvidenceObserve
	exchange := func(role domain.WorkspaceHelperRole) (string, error) {
		return authority.Exchange(t.Context(), "projected", job.ID, "pod-1", role, false)
	}
	if _, unboundErr := exchange(roleLaunch); !errors.Is(unboundErr, repository.ErrWorkloadDenied) {
		t.Fatalf("attempt without prepared arguments obtained launch capability: %v", unboundErr)
	}
	repo.evidence.Descriptor.LauncherArgsDigest = argsDigest
	if _, prelaunchErr := exchange(roleObserve); !errors.Is(prelaunchErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("observer authorized before launch: %v", prelaunchErr)
	}
	launch, err := exchange(roleLaunch)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := caps.sign(domain.WorkspaceHelperCapability{ExecutionJobID: job.ID, PodUID: "pod-1", Role: domain.WorkspaceHelperRolePrepare, ClaimDigest: identity.identity.ClaimDigest, ExpiresAt: now.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	request := uuid.NewString()
	if _, legacyErr := authority.GrantLaunch(t.Context(), legacy, request); !errors.Is(legacyErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("legacy capability authorized launch: %v", legacyErr)
	}
	if _, wrongIssuerErr := caps.verify(launch); !errors.Is(wrongIssuerErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("evidence capability authorized legacy service: %v", wrongIssuerErr)
	}
	identity.argsDigest = domain.ExecutionLauncherArgsDigest([]string{"90", "sh"})
	if _, changedArgsErr := authority.GrantLaunch(t.Context(), launch, request); !errors.Is(changedArgsErr, repository.ErrWorkloadDenied) || repo.evidence.Launch != nil {
		t.Fatalf("issued capability granted launch after arguments changed: %v", changedArgsErr)
	}
	identity.argsDigest = argsDigest
	if _, err = authority.GrantLaunch(t.Context(), launch, request); err != nil {
		t.Fatal(err)
	}
	observer, err := exchange(roleObserve)
	if err != nil {
		t.Fatal(err)
	}
	fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: now}
	if reportErr := authority.ReportObservation(t.Context(), launch, fact); !errors.Is(reportErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("launcher could report: %v", reportErr)
	}
	if reportErr := authority.ReportObservation(t.Context(), observer, domain.ExecutionEvidenceFact{Kind: domain.EvidenceRuntimeInterrupted, ObservedAt: now}); !errors.Is(reportErr, repository.ErrExecutionEvidenceInvalid) {
		t.Fatalf("workload could set controller evidence: %v", reportErr)
	}
	newClaim := "rotated-claim"
	jobs.job.ClaimToken = &newClaim
	if staleErr := authority.ReportObservation(t.Context(), observer, fact); !errors.Is(staleErr, repository.ErrWorkloadLeaseTransition) {
		t.Fatalf("stale capability wrote: %v", staleErr)
	}
	observer, err = exchange(roleObserve)
	if err != nil {
		t.Fatal(err)
	}
	if err = authority.ReportObservation(t.Context(), observer, fact); err != nil || repo.report.Fact != fact || repo.report.Workload.Binding.Namespace != "ci" ||
		repo.report.Workload.Binding.JobUID != "job-uid" || repo.report.Workload.RuntimeInstanceID != identity.runtime || repo.report.Producer != repository.EvidenceRuntimeObserver ||
		repo.report.Claim.ClaimDigest != domain.ExecutionJobClaimDigest(newClaim) {
		t.Fatalf("rotation changed evidence or lost verified authority: %+v, %v", repo.report, err)
	}
	repo.writeErr = errors.New("commit fault")
	if writeErr := authority.ReportObservation(t.Context(), observer, fact); !errors.Is(writeErr, repo.writeErr) {
		t.Fatalf("commit failure was hidden: %v", writeErr)
	}
	identity.runtime = "container-replacement"
	if replaceErr := authority.ReportObservation(t.Context(), observer, fact); !errors.Is(replaceErr, repository.ErrWorkloadDenied) {
		t.Fatalf("replacement container used existing authority: %v", replaceErr)
	}
	if _, replaceErr := exchange(roleObserve); !errors.Is(replaceErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("replacement container obtained fresh authority: %v", replaceErr)
	}
	identity.runtime = "runtime-original"
	for _, status := range []domain.ExecutionJobStatus{domain.ExecutionJobStatusCanceled, domain.ExecutionJobStatusSuccess} {
		jobs.job.Status = status
		if reportErr := authority.ReportObservation(t.Context(), observer, fact); !errors.Is(reportErr, ErrWorkspaceHelperUnauthorized) {
			t.Fatalf("%s job still accepted observations: %v", status, reportErr)
		}
	}
	jobs.job.Status = domain.ExecutionJobStatusRunning
	if invalidErr := authority.ReportObservation(t.Context(), observer+".invalid", fact); !errors.Is(invalidErr, ErrWorkspaceHelperUnauthorized) || errors.Is(invalidErr, ErrEvidenceCapabilityExpired) {
		t.Fatalf("invalid capability did not fail permanently: %v", invalidErr)
	}
	now = now.Add(workspaceHelperCapabilityLifetime)
	if expiredErr := authority.ReportObservation(t.Context(), observer, fact); !errors.Is(expiredErr, ErrEvidenceCapabilityExpired) || !errors.Is(expiredErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("expired observer capability was not rejected: %v", expiredErr)
	}
	if _, expiredErr := authority.GrantLaunch(t.Context(), launch, request); !errors.Is(expiredErr, ErrWorkspaceHelperUnauthorized) || errors.Is(expiredErr, ErrEvidenceCapabilityExpired) {
		t.Fatalf("expired launch capability did not fail permanently: %v", expiredErr)
	}
}

type executionTransferIdentity struct {
	*evidenceAuthorityIdentity
	draining bool
	gone     bool
}

func (identity *executionTransferIdentity) VerifyEvidence(ctx context.Context, token, _, _ string, role domain.WorkspaceHelperRole, renew bool) (VerifiedWorkloadIdentity, VerifiedEvidenceRuntime, error) {
	if token != "projected" {
		return VerifiedWorkloadIdentity{}, VerifiedEvidenceRuntime{}, ErrWorkspaceHelperUnauthorized
	}
	check := identity.CheckEvidencePostCommand
	if role.EvidenceOperation().BeforeLaunch() {
		check = identity.CheckEvidencePreparation
	}
	runtime, err := check(ctx, identity.identity, !renew, nil)
	return identity.identity, runtime, err
}

func (identity *executionTransferIdentity) CheckEvidencePreparation(_ context.Context, _ VerifiedWorkloadIdentity, starting bool, _ *domain.ExecutionResources) (VerifiedEvidenceRuntime, error) {
	if identity.gone || (starting && identity.draining) {
		return VerifiedEvidenceRuntime{}, ErrResourceEvidenceUnavailable
	}
	return VerifiedEvidenceRuntime{LauncherArgsDigest: identity.argsDigest}, identity.err
}

func (identity *executionTransferIdentity) CheckEvidencePostCommand(_ context.Context, _ VerifiedWorkloadIdentity, starting bool, _ *domain.ExecutionResources) (VerifiedEvidenceRuntime, error) {
	if identity.gone || (starting && identity.draining) {
		return VerifiedEvidenceRuntime{}, ErrResourceEvidenceUnavailable
	}
	return VerifiedEvidenceRuntime{InstanceID: identity.runtime, LauncherArgsDigest: identity.argsDigest}, identity.err
}

type executionTransferRepository struct {
	*evidenceAuthorityRepository
	repository.WorkspaceRevisionRepository
	repository.CacheEntryRepository
	preparation domain.ExecutionEvidenceOperation
	beginErr    error
	workspace   domain.WorkspaceRevision
	cache       *domain.ExecutionEvidenceFact
	cacheInput  repository.CacheEntryUpsertInput
	cacheClaims repository.ExecutionCachePublication
}

func (repo *executionTransferRepository) BeginExecutionPreparation(_ context.Context, _ repository.ExecutionEvidenceClaim, _ repository.ExecutionEvidenceWorkload, operation domain.ExecutionEvidenceOperation) error {
	repo.preparation = operation
	return repo.beginErr
}

func (repo *executionTransferRepository) BeginExecutionWorkspacePublication(context.Context, repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, string) (domain.WorkspaceRevision, error) {
	return repo.workspace, repo.beginErr
}

func (repo *executionTransferRepository) ReadExecutionWorkspacePublication(context.Context, repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, string) (domain.WorkspaceRevision, error) {
	if repo.workspace.ID == "" {
		return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionNotFound
	}
	return repo.workspace, nil
}

func (repo *executionTransferRepository) PublishExecutionWorkspace(_ context.Context, claim repository.ExecutionEvidenceClaim, _ repository.ExecutionEvidenceWorkload, _ string, input domain.WorkspaceRevisionPublication) (domain.WorkspaceRevision, error) {
	repo.workspace = domain.WorkspaceRevision{ID: domain.WorkspaceRevisionIDForExecutionJob(claim.JobID), Status: domain.WorkspaceRevisionStatusPublished, ContentDigest: &input.ContentDigest}
	return repo.workspace, repo.writeErr
}

func (repo *executionTransferRepository) BeginExecutionCachePublication(_ context.Context, _ repository.ExecutionEvidenceClaim, _ repository.ExecutionEvidenceWorkload, input repository.ExecutionCachePublication, _ time.Duration) (*domain.ExecutionEvidenceFact, error) {
	repo.cacheClaims = input
	return repo.cache, repo.beginErr
}

func (repo *executionTransferRepository) ReadExecutionCachePublication(context.Context, repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, repository.ExecutionCachePublication) (domain.ExecutionEvidenceFact, error) {
	if repo.cache == nil {
		return domain.ExecutionEvidenceFact{}, repository.ErrCacheEntryNotFound
	}
	return *repo.cache, nil
}

func (repo *executionTransferRepository) CompleteExecutionCachePublication(_ context.Context, _ repository.ExecutionEvidenceClaim, _ repository.ExecutionEvidenceWorkload, publication repository.ExecutionCachePublication, input repository.CacheEntryUpsertInput, unchanged bool) (domain.ExecutionEvidenceFact, error) {
	repo.cacheInput = input
	fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheSave, Outcome: domain.EvidenceSucceeded, ObservedAt: time.Now().UTC(),
		Component: publication.CacheClaim.Preset, CacheKey: publication.CacheClaim.CacheKey, CacheClaimDigest: domain.ExecutionJobClaimDigest(publication.CacheClaim.ClaimToken), InputDigest: publication.UploadDigest}
	if unchanged {
		fact.Outcome, fact.SkipReason = domain.EvidenceSkipped, domain.EvidenceCacheUnchanged
	}
	repo.cache = &fact
	return fact, repo.writeErr
}

func newExecutionTransferFixture(t *testing.T) (*ExecutionEvidenceService, *executionTransferIdentity, *executionTransferRepository, domain.ExecutionJob) {
	t.Helper()
	now := time.Now().UTC()
	job := activeWorkspaceHelperJob(now)
	job.ID = uuid.NewString()
	identity := &executionTransferIdentity{evidenceAuthorityIdentity: &evidenceAuthorityIdentity{identity: verifiedWorkspaceHelperIdentity("pod-1", *job.ClaimToken),
		runtime: "original-runtime", argsDigest: domain.ExecutionLauncherArgsDigest([]string{"0", "sh"})}}
	identity.identity.ExecutionJobID = job.ID
	repo := &executionTransferRepository{evidenceAuthorityRepository: &evidenceAuthorityRepository{evidence: domain.ExecutionAttemptEvidence{
		Descriptor: domain.ExecutionEvidenceDescriptor{ProtocolVersion: 1, Backend: domain.EvidenceBackendKubernetes, LauncherArgsDigest: identity.argsDigest,
			Operations: map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{
				domain.EvidenceWorkspacePrepare: domain.EvidenceRequired, domain.EvidenceWorkspacePublish: domain.EvidenceConditional, domain.EvidenceTimeoutPrepare: domain.EvidenceRequired,
				domain.EvidenceCacheRestore.ForCacheComponent("node"): domain.EvidenceConditional, domain.EvidenceCacheSave.ForCacheComponent("node"): domain.EvidenceAdvisory,
			}}, Facts: make(map[string]domain.ExecutionEvidenceFact)}}}
	caps := &WorkspaceHelperCapabilityService{executionJobs: &workspaceHelperExecutionJobs{job: job}, signingKey: []byte(strings.Repeat("z", 32)), now: func() time.Time { return now }}
	authority, err := NewExecutionEvidenceService(caps, identity, repo)
	if err != nil {
		t.Fatal(err)
	}
	return authority, identity, repo, job
}

func TestExecutionEvidenceTimeoutPreparationAdmission(t *testing.T) {
	authority, identity, repo, job := newExecutionTransferFixture(t)
	ctx := t.Context()
	role := domain.WorkspaceHelperRoleEvidenceTimeout
	exchange := func(renewal bool) (string, error) {
		return authority.Exchange(ctx, "projected", job.ID, "pod-1", role, renewal)
	}
	identity.draining = true
	if token, err := exchange(false); token != "" || !errors.Is(err, ErrResourceEvidenceUnavailable) || repo.preparation != "" {
		t.Fatalf("terminating Pod passed start checks: token issued=%t, admission=%s, err=%v", token != "", repo.preparation, err)
	}
	identity.draining = false
	repo.beginErr = repository.ErrExecutionEvidenceConflict
	if token, err := exchange(false); token != "" || !errors.Is(err, repo.beginErr) || repo.preparation != domain.EvidenceTimeoutPrepare {
		t.Fatalf("repository denial did not fence timeout start: token issued=%t, admission=%s, err=%v", token != "", repo.preparation, err)
	}
	repo.beginErr = nil
	if token, err := exchange(false); token == "" || err != nil {
		t.Fatalf("timeout preparation did not receive admitted start authority: %v", err)
	}
	identity.draining = true
	repo.preparation, repo.beginErr = "", repository.ErrExecutionEvidenceConflict
	token, err := exchange(true)
	if err != nil || token == "" || repo.preparation != "" {
		t.Fatalf("receipt redelivery attempted new admission: admission=%s, err=%v", repo.preparation, err)
	}
	fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceTimeoutPrepare, Outcome: domain.EvidenceSucceeded,
		InputDigest: strings.Repeat("a", 64), ObservedAt: time.Now().UTC()}
	if reportErr := authority.ReportOperation(ctx, token, fact); reportErr != nil || repo.report.Fact != fact {
		t.Fatalf("admitted launcher receipt could not be redelivered: %v", reportErr)
	}
	identity.draining = false
	authority.repository = repo.evidenceAuthorityRepository
	if token, exchangeErr := exchange(false); token != "" || !errors.Is(exchangeErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("timeout preparation bypassed missing repository admission: %v", exchangeErr)
	}
}

func TestExecutionEvidenceWorkspaceTransferAuthorization(t *testing.T) {
	ctx := t.Context()
	authority, identity, repo, job := newExecutionTransferFixture(t)
	job.ResolvedSpecJSON = `{"version":1,"workspace_input":{"mode":"source"}}`
	prepare := newWorkspacePrepareServiceForTest(t, job)
	publish := newWorkspacePublishServiceHarness(t)
	publish.service.revisions = repo
	service, err := NewExecutionWorkspaceService(authority, prepare.service, publish.service)
	if err != nil {
		t.Fatal(err)
	}
	prepareToken, err := authority.Exchange(ctx, "projected", job.ID, "pod-1", domain.WorkspaceHelperRoleEvidencePrepare, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, rejectErr := service.OpenPreparation(ctx, "legacy"); !errors.Is(rejectErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("legacy token authorized preparation: %v", rejectErr)
	}
	repo.beginErr = repository.ErrExecutionEvidenceConflict
	if _, blockedErr := service.OpenPreparation(ctx, prepareToken); !errors.Is(blockedErr, repo.beginErr) || prepare.sources.calls != 0 {
		t.Fatalf("blocked preparation opened source: %v", blockedErr)
	}
	repo.beginErr = nil
	prepared, err := service.OpenPreparation(ctx, prepareToken)
	if err != nil || repo.preparation != domain.EvidenceWorkspacePrepare || prepare.sources.calls != 1 {
		t.Fatalf("preparation not admitted: %v", err)
	}
	_ = prepared.Archive.Close()
	now := time.Now().UTC()
	prepareFact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceWorkspacePrepare, Outcome: domain.EvidenceSucceeded, ObservedAt: now, InputDigest: strings.Repeat("a", 64)}
	if reportErr := authority.ReportOperation(ctx, prepareToken, prepareFact); reportErr != nil || repo.report.Fact != prepareFact {
		t.Fatalf("preparation receipt not delivered: %v", reportErr)
	}
	if _, wrongRole := service.Publish(ctx, prepareToken, prepareFact.InputDigest, nil); !errors.Is(wrongRole, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("prepare credentials allowed upload: %v", wrongRole)
	}
	repo.evidence.Launch = &domain.ExecutionLaunchGrant{RuntimeInstanceID: identity.runtime}
	code := 0
	repo.evidence.Facts[string(domain.EvidenceCommandExited)] = domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code, ObservedAt: now}
	role := domain.WorkspaceHelperRoleEvidencePublish
	if _, earlyErr := authority.Exchange(ctx, "projected", job.ID, "pod-1", role, false); !errors.Is(earlyErr, repository.ErrExecutionEvidencePrerequisite) {
		t.Fatalf("terminal-only runtime started upload: %v", earlyErr)
	}
	repo.evidence.Facts[string(domain.EvidenceWorkspaceQuiesced)] = domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: now}
	token, err := authority.Exchange(ctx, "projected", job.ID, "pod-1", role, false)
	if err != nil {
		t.Fatal(err)
	}
	archive := workspacePublishArchiveForTest(t, "output")
	digest := domain.ExecutionJobClaimDigest(string(archive))
	if _, missingErr := service.ReadPublication(ctx, token, digest); !errors.Is(missingErr, repository.ErrWorkspaceRevisionNotFound) {
		t.Fatalf("missing receipt: %v", missingErr)
	}
	if _, digestErr := service.Publish(ctx, token, strings.Repeat("b", 64), bytes.NewReader(archive)); !errors.Is(digestErr, ErrWorkspacePublishInvalidArchive) || publish.store.calls != 0 {
		t.Fatalf("wrong digest reached storage: %v", digestErr)
	}
	publish.store.afterPublish = func() { identity.draining = true }
	first, err := service.Publish(ctx, token, digest, bytes.NewReader(archive))
	if err != nil || first.ID != domain.WorkspaceRevisionIDForExecutionJob(job.ID) || publish.store.calls != 1 {
		t.Fatalf("admitted upload did not drain: %+v, %v", first, err)
	}
	if _, startErr := service.Publish(ctx, token, digest, bytes.NewReader(archive)); !errors.Is(startErr, ErrResourceEvidenceUnavailable) {
		t.Fatalf("draining runtime started a new upload: %v", startErr)
	}
	recovered, err := service.ReadPublication(ctx, token, digest)
	if err != nil || recovered.ID != first.ID || publish.store.calls != 1 {
		t.Fatalf("draining receipt changed publication: %+v, %v", recovered, err)
	}
	identity.gone = true
	if _, goneErr := service.ReadPublication(ctx, token, digest); !errors.Is(goneErr, ErrResourceEvidenceUnavailable) {
		t.Fatalf("disappeared runtime retained authority: %v", goneErr)
	}
}

func TestExecutionEvidenceCacheTransferAuthorization(t *testing.T) {
	ctx := t.Context()
	authority, identity, repo, job := newExecutionTransferFixture(t)
	cache := newWorkspaceHelperCacheServiceTestHarnessForPreset(t, "node")
	job.BuildID, job.StepID = cache.build.ID, cache.step.ID
	cache.service.executionJobs = &workspaceHelperCacheExecutionJobFake{job: job}
	repo.CacheEntryRepository, cache.service.entries = cache.entries, repo
	service, err := NewExecutionCacheService(authority, cache.service)
	if err != nil {
		t.Fatal(err)
	}
	component := "node"
	restore, err := authority.Exchange(ctx, "projected", job.ID, "pod-1", domain.WorkspaceHelperRoleEvidenceCacheRestore, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, invalidErr := service.Restore(ctx, restore, component, "foreign:key"); !errors.Is(invalidErr, repository.ErrExecutionEvidenceInvalid) {
		t.Fatalf("foreign cache key allowed: %v", invalidErr)
	}
	if _, _, unknownErr := service.Restore(ctx, restore, "unknown", cache.cacheKey); !errors.Is(unknownErr, repository.ErrExecutionEvidenceInvalid) {
		t.Fatalf("foreign component accepted: %v", unknownErr)
	}
	if _, found, openErr := service.Restore(ctx, restore, component, cache.cacheKey); openErr != nil || found || repo.preparation != domain.EvidenceCacheRestore.ForCacheComponent(component) {
		t.Fatalf("restore did not produce an admitted miss: found=%t err=%v", found, openErr)
	}
	now := time.Now().UTC()
	fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheRestore, Component: component,
		Outcome: domain.EvidenceSkipped, SkipReason: domain.EvidenceCacheMiss, CacheKey: cache.cacheKey, InputDigest: strings.Repeat("a", 64), ObservedAt: now}
	if reportErr := service.ReportOperation(ctx, restore, fact); reportErr != nil || repo.report.Fact != fact {
		t.Fatalf("miss was not recorded: %v", reportErr)
	}
	invalid := fact
	invalid.InputDigest = ""
	if reportErr := service.ReportOperation(ctx, restore, invalid); !errors.Is(reportErr, repository.ErrExecutionEvidenceInvalid) {
		t.Fatalf("incomplete preparation receipt accepted: %v", reportErr)
	}
	missing := fact
	missing.SkipReason = domain.EvidenceCacheFingerprintMissing
	if reportErr := service.ReportOperation(ctx, restore, missing); !errors.Is(reportErr, repository.ErrExecutionEvidenceInvalid) {
		t.Fatalf("missing fingerprint allowed a cache key: %v", reportErr)
	}
	missing.CacheKey = ""
	if reportErr := service.ReportOperation(ctx, restore, missing); reportErr != nil || repo.report.Fact != missing {
		t.Fatalf("missing fingerprint restore skip was not recorded: %v", reportErr)
	}
	repo.evidence.Launch = &domain.ExecutionLaunchGrant{RuntimeInstanceID: identity.runtime}
	code := 0
	repo.evidence.Facts[string(domain.EvidenceCommandExited)] = domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code, ObservedAt: now}
	repo.evidence.Facts[string(domain.EvidenceWorkspaceQuiesced)] = domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: now}
	token, err := authority.Exchange(ctx, "projected", job.ID, "pod-1", domain.WorkspaceHelperRoleEvidenceCacheSave, false)
	if err != nil {
		t.Fatal(err)
	}
	missing.Operation, missing.InputDigest = domain.EvidenceCacheSave, ""
	if reportErr := service.ReportOperation(ctx, token, missing); reportErr != nil || repo.report.Fact != missing {
		t.Fatalf("missing fingerprint save skip was not recorded: %v", reportErr)
	}
	archive := workspacePublishArchiveForTest(t, "cache contents")
	digest := domain.ExecutionJobClaimDigest(string(archive))
	request := repository.ExecutionCachePublication{CacheClaim: domain.CachePublishClaim{JobID: "untrusted-job", Preset: component, CacheKey: cache.cacheKey, ClaimToken: uuid.NewString()}, UploadDigest: digest}
	if _, rejectErr := service.Publish(ctx, restore, request, int64(len(archive)), bytes.NewReader(archive)); !errors.Is(rejectErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("restore credentials allowed save: %v", rejectErr)
	}
	if _, missingErr := service.ReadPublication(ctx, token, request); !errors.Is(missingErr, repository.ErrCacheEntryNotFound) {
		t.Fatalf("missing cache receipt: %v", missingErr)
	}
	first, err := service.Publish(ctx, token, request, int64(len(archive)), bytes.NewReader(archive))
	if err != nil || first.Outcome != domain.EvidenceSucceeded || repo.cacheClaims.CacheClaim.JobID != cacheJobID(cache.build) || cache.store.archivePromoteCalls != 1 {
		t.Fatalf("cache was not saved under its trusted namespace: %+v, %v", first, err)
	}
	if repeated, duplicateErr := service.Publish(ctx, token, request, int64(len(archive)), bytes.NewReader(nil)); duplicateErr != nil || repeated != first || cache.store.archivePromoteCalls != 1 {
		t.Fatalf("repeat uploaded again: %+v, %v", repeated, duplicateErr)
	}
	repo.cache = nil
	entry := repo.cacheInput
	entry.JobID, entry.Preset, entry.CacheKey = cacheJobID(cache.build), component, cache.cacheKey
	entry.CreatedByBuildID, entry.CreatedByStepID = cache.build.ID, cache.step.ID
	if _, upsertErr := cache.entries.Upsert(ctx, entry); upsertErr != nil {
		t.Fatal(upsertErr)
	}
	request.CacheClaim.ClaimToken = uuid.NewString()
	if _, invalidErr := service.Publish(ctx, token, request, int64(len(archive)), bytes.NewReader(make([]byte, len(archive)))); !errors.Is(invalidErr, ErrWorkspaceHelperCacheInvalidInput) || repo.cache != nil {
		t.Fatalf("unchanged receipt skipped archive verification: %v", invalidErr)
	}
	unchanged, err := service.Publish(ctx, token, request, int64(len(archive)), bytes.NewReader(archive))
	if err != nil || unchanged.SkipReason != domain.EvidenceCacheUnchanged || cache.store.archivePromoteCalls != 1 {
		t.Fatalf("unchanged archive unexpectedly uploaded: %+v, %v", unchanged, err)
	}
	identity.draining = true
	if recovered, readErr := service.ReadPublication(ctx, token, request); readErr != nil || recovered != unchanged {
		t.Fatalf("read-only recovery changed result: %+v, %v", recovered, readErr)
	}
	identity.draining = false
	repo.cache = nil
	replacement := workspacePublishArchiveForTest(t, "replacement cache contents")
	request.CacheClaim.ClaimToken = uuid.NewString()
	request.UploadDigest = domain.ExecutionJobClaimDigest(string(replacement))
	replaced, replaceErr := service.Publish(ctx, token, request, int64(len(replacement)), bytes.NewReader(replacement))
	if replaceErr != nil || replaced.Outcome != domain.EvidenceSucceeded || repo.cacheInput.ObjectKey == entry.ObjectKey {
		t.Fatalf("replacement failed: %+v, %v", replaced, replaceErr)
	}
	for key, wantHit := range map[string]bool{entry.ObjectKey: false, repo.cacheInput.ObjectKey: true} {
		reader, result, openErr := cache.store.inner.Open(ctx, key)
		if reader != nil {
			_ = reader.Close()
		}
		if openErr != nil || result.Hit != wantHit {
			t.Fatalf("archive %s: hit=%t, want %t, err=%v", key, result.Hit, wantHit, openErr)
		}
	}
}

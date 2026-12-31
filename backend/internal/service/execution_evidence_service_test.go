package service

import (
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

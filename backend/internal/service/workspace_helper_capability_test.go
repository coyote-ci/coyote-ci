package service

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestWorkspaceHelperCapabilityServiceExchangeAndAuthorize(t *testing.T) {
	now := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
	jobs := &workspaceHelperExecutionJobs{job: activeWorkspaceHelperJob(now)}
	jobs.job.BuildID, jobs.job.StepID, jobs.job.AttemptNumber = "build-1", "step-1", 2
	identities := &workspaceHelperIdentityVerifier{identity: verifiedWorkspaceHelperIdentity("pod-1", "claim")}
	service, err := NewWorkspaceHelperCapabilityService(jobs, &workspaceHelperCacheBuildFake{}, identities, strings.Repeat("a", 32))
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	service.now = func() time.Time { return now }

	exchangeContext, exchangeOperation := observability.ObserveWorkspaceHelper(t.Context())
	token, capability, exchangeErr := service.Exchange(exchangeContext, "projected-token", domain.WorkspaceHelperCapability{ExecutionJobID: "job-1", PodUID: "pod-1", Role: domain.WorkspaceHelperRolePrepare})
	if exchangeErr != nil {
		t.Fatalf("exchange: %v", exchangeErr)
	}
	if capability.ExpiresAt.Sub(now) != workspaceHelperCapabilityLifetime {
		t.Fatalf("expiration=%s", capability.ExpiresAt)
	}
	authorizeContext, authorizeOperation := observability.ObserveWorkspaceHelper(t.Context())
	if _, authorizeErr := service.Authorize(authorizeContext, token, "job-1", "pod-1", domain.WorkspaceHelperRolePrepare); authorizeErr != nil {
		t.Fatalf("authorize: %v", authorizeErr)
	}
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	observability.LogExecutionLifecycle("INFO", "exchange", "control_plane", exchangeOperation.Fields...)
	observability.LogExecutionLifecycle("INFO", "authorized", "control_plane", authorizeOperation.Fields...)
	if logged := output.String(); strings.Count(logged, "build_id=build-1 step_id=step-1 execution_job_id=job-1") != 2 || strings.Count(logged, "helper_role=prepare k8s_pod_uid=pod-1") != 2 ||
		strings.Contains(logged, token) || strings.Contains(logged, "projected-token") || jobs.getCalls != 2 {
		t.Fatalf("job lookups=%d; verified records=%s", jobs.getCalls, logged)
	}
	for _, testCase := range []struct {
		name string
		job  string
		pod  string
		role domain.WorkspaceHelperRole
	}{
		{name: "wrong job", job: "job-2", pod: "pod-1", role: domain.WorkspaceHelperRolePrepare},
		{name: "wrong pod", job: "job-1", pod: "pod-2", role: domain.WorkspaceHelperRolePrepare},
		{name: "wrong role", job: "job-1", pod: "pod-1", role: domain.WorkspaceHelperRolePublish},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if _, authorizeErr := service.Authorize(context.Background(), token, testCase.job, testCase.pod, testCase.role); !errors.Is(authorizeErr, ErrWorkspaceHelperUnauthorized) {
				t.Fatalf("authorize error=%v", authorizeErr)
			}
		})
	}
	invalidContext, invalidOperation := observability.ObserveWorkspaceHelper(t.Context())
	if _, authorizeErr := service.Authorize(invalidContext, token+"x", "job-1", "pod-1", domain.WorkspaceHelperRolePrepare); !errors.Is(authorizeErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("tampered token error=%v", authorizeErr)
	}
	if len(invalidOperation.Fields) != 0 || jobs.getCalls != 2 {
		t.Fatalf("unverified request recorded identity or queried for it: %+v, lookups=%d", invalidOperation.Fields, jobs.getCalls)
	}
	service.now = func() time.Time { return capability.ExpiresAt }
	if _, authorizeErr := service.Authorize(context.Background(), token, "job-1", "pod-1", domain.WorkspaceHelperRolePrepare); !errors.Is(authorizeErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("expired token error=%v", authorizeErr)
	}
}

func TestWorkspaceHelperCapabilityReclaimsBoundWorkload(t *testing.T) {
	now := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
	jobs := &workspaceHelperExecutionJobs{job: activeWorkspaceHelperJob(now)}
	identity := &workspaceHelperIdentityVerifier{identity: verifiedWorkspaceHelperIdentity("pod-1", "claim")}
	svc, err := NewWorkspaceHelperCapabilityService(jobs, &workspaceHelperCacheBuildFake{}, identity, strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return now }
	request := domain.WorkspaceHelperCapability{ExecutionJobID: "job-1", PodUID: "pod-1", Role: domain.WorkspaceHelperRolePublish}
	old, _, issueErr := svc.Exchange(t.Context(), "projected", request)
	if issueErr != nil {
		t.Fatal(issueErr)
	}
	expired := now.Add(-time.Second)
	jobs.job.ClaimExpiresAt = &expired
	if _, _, gapErr := svc.Exchange(t.Context(), "projected", request); !errors.Is(gapErr, repository.ErrWorkloadLeaseTransition) {
		t.Fatal(gapErr)
	}
	newClaim, live := "next", now.Add(time.Minute)
	jobs.job.ClaimToken, jobs.job.ClaimExpiresAt = &newClaim, &live
	if _, staleErr := svc.Authorize(t.Context(), old, "job-1", "pod-1", request.Role); !errors.Is(staleErr, repository.ErrWorkloadLeaseTransition) {
		t.Fatal(staleErr)
	}
	fresh, capability, freshErr := svc.Exchange(t.Context(), "projected", request)
	if freshErr != nil || fresh == old || capability.ClaimDigest != domain.ExecutionJobClaimDigest(newClaim) {
		t.Fatal(freshErr)
	}
	if _, authErr := svc.Authorize(t.Context(), fresh, "job-1", "pod-1", request.Role); authErr != nil {
		t.Fatal(authErr)
	}
	jobs.job.Status = domain.ExecutionJobStatusCanceled
	if _, _, cancelErr := svc.Exchange(t.Context(), "projected", request); !errors.Is(cancelErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatal(cancelErr)
	}
}

func TestWorkspaceHelperCapabilityServiceExchangeRejectsIdentityAndExecutionState(t *testing.T) {
	now := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
	request := domain.WorkspaceHelperCapability{ExecutionJobID: "job-1", PodUID: "pod-1", Role: domain.WorkspaceHelperRolePrepare}
	executionLookupErr := errors.New("database unavailable")
	for _, testCase := range []struct {
		name        string
		identity    VerifiedWorkloadIdentity
		identityErr error
		job         domain.ExecutionJob
		jobErr      error
		wantErr     error
	}{
		{name: "identity failure", identityErr: errors.New("invalid identity"), job: activeWorkspaceHelperJob(now), wantErr: ErrWorkspaceHelperUnauthorized},
		{name: "pod mismatch", identity: verifiedWorkspaceHelperIdentity("pod-2", "claim"), job: activeWorkspaceHelperJob(now), wantErr: ErrWorkspaceHelperUnauthorized},
		{name: "stale claim", identity: verifiedWorkspaceHelperIdentity("pod-1", "stale-claim"), job: activeWorkspaceHelperJob(now), wantErr: ErrWorkspaceHelperUnauthorized},
		{name: "canceled", identity: verifiedWorkspaceHelperIdentity("pod-1", "claim"), job: domain.ExecutionJob{ID: "job-1", Status: domain.ExecutionJobStatusCanceled}, wantErr: ErrWorkspaceHelperUnauthorized},
		{name: "expired claim", identity: verifiedWorkspaceHelperIdentity("pod-1", "claim"), job: activeWorkspaceHelperJob(now.Add(-time.Hour)), wantErr: ErrWorkspaceHelperUnauthorized},
		{name: "missing execution", identity: verifiedWorkspaceHelperIdentity("pod-1", "claim"), jobErr: repository.ErrExecutionJobNotFound, wantErr: ErrWorkspaceHelperUnauthorized},
		{name: "execution lookup failure", identity: verifiedWorkspaceHelperIdentity("pod-1", "claim"), jobErr: executionLookupErr, wantErr: executionLookupErr},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			service, err := NewWorkspaceHelperCapabilityService(&workspaceHelperExecutionJobs{job: testCase.job, err: testCase.jobErr}, &workspaceHelperCacheBuildFake{}, &workspaceHelperIdentityVerifier{identity: testCase.identity, err: testCase.identityErr}, strings.Repeat("a", 32))
			if err != nil {
				t.Fatalf("new service: %v", err)
			}
			service.now = func() time.Time { return now }
			_, _, exchangeErr := service.Exchange(context.Background(), "projected-token", request)
			if !errors.Is(exchangeErr, testCase.wantErr) {
				t.Fatalf("exchange error=%v", exchangeErr)
			}
		})
	}
}

func TestNewWorkspaceHelperCapabilityServiceValidatesDependenciesAndSecret(t *testing.T) {
	_, nilDependenciesErr := NewWorkspaceHelperCapabilityService(nil, nil, nil, strings.Repeat("a", 32))
	if nilDependenciesErr == nil {
		t.Fatal("expected missing dependencies to fail")
	}
	_, shortSecretErr := NewWorkspaceHelperCapabilityService(&workspaceHelperExecutionJobs{}, &workspaceHelperCacheBuildFake{}, &workspaceHelperIdentityVerifier{}, "short")
	if shortSecretErr == nil {
		t.Fatal("expected short signing secret to fail")
	}
}

func TestWorkspaceHelperCapabilityServiceRejectsMalformedRequestsAndTokens(t *testing.T) {
	service, err := NewWorkspaceHelperCapabilityService(&workspaceHelperExecutionJobs{}, &workspaceHelperCacheBuildFake{}, &workspaceHelperIdentityVerifier{}, strings.Repeat("a", 32))
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	_, _, exchangeErr := service.Exchange(context.Background(), "projected-token", domain.WorkspaceHelperCapability{})
	if !errors.Is(exchangeErr, ErrWorkspaceHelperCapabilityMalformed) {
		t.Fatalf("exchange error=%v", exchangeErr)
	}
	if _, authorizeErr := service.Authorize(context.Background(), "not-a-capability", "job-1", "pod-1", domain.WorkspaceHelperRolePrepare); !errors.Is(authorizeErr, ErrWorkspaceHelperUnauthorized) {
		t.Fatalf("authorize error=%v", authorizeErr)
	}
	for _, testCase := range []struct {
		name  string
		token string
	}{
		{name: "empty signature", token: "payload."},
		{name: "invalid signature encoding", token: "payload.***"},
		{name: "invalid payload encoding", token: "***.mJz43bU3-7h8SL32_Sro-jyjwcxPFRxJSfo7EISy1AQ"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if _, verifyErr := service.verify(testCase.token); !errors.Is(verifyErr, ErrWorkspaceHelperCapabilityMalformed) {
				t.Fatalf("verify error=%v", verifyErr)
			}
		})
	}
	for _, testCase := range []struct {
		name string
		job  string
		pod  string
		role domain.WorkspaceHelperRole
	}{
		{name: "blank job", job: " ", pod: "pod-1", role: domain.WorkspaceHelperRolePrepare},
		{name: "blank pod", job: "job-1", pod: " ", role: domain.WorkspaceHelperRolePrepare},
		{name: "invalid role", job: "job-1", pod: "pod-1", role: "invalid"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if _, authorizeErr := service.Authorize(context.Background(), "token", testCase.job, testCase.pod, testCase.role); !errors.Is(authorizeErr, ErrWorkspaceHelperUnauthorized) {
				t.Fatalf("authorize error=%v", authorizeErr)
			}
		})
	}
	malformedToken, signErr := service.sign(domain.WorkspaceHelperCapability{ExecutionJobID: "job-1", PodUID: "pod-1", Role: domain.WorkspaceHelperRolePrepare, ExpiresAt: time.Now().Add(time.Minute)})
	if signErr != nil {
		t.Fatalf("sign malformed capability: %v", signErr)
	}
	if _, verifyErr := service.verify(malformedToken); !errors.Is(verifyErr, ErrWorkspaceHelperCapabilityMalformed) {
		t.Fatalf("verify signed malformed capability: %v", verifyErr)
	}
}

func TestWorkspaceHelperCapabilityServiceAuthorizeRevalidatesExecution(t *testing.T) {
	now := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
	jobs := &workspaceHelperExecutionJobs{job: activeWorkspaceHelperJob(now)}
	service, err := NewWorkspaceHelperCapabilityService(jobs, &workspaceHelperCacheBuildFake{}, &workspaceHelperIdentityVerifier{identity: verifiedWorkspaceHelperIdentity("pod-1", "claim")}, strings.Repeat("a", 32))
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	service.now = func() time.Time { return now }
	token, _, exchangeErr := service.Exchange(context.Background(), "projected-token", domain.WorkspaceHelperCapability{ExecutionJobID: "job-1", PodUID: "pod-1", Role: domain.WorkspaceHelperRolePrepare})
	if exchangeErr != nil {
		t.Fatalf("exchange: %v", exchangeErr)
	}

	for _, testCase := range []struct {
		name   string
		mutate func(*domain.ExecutionJob)
	}{
		{name: "canceled", mutate: func(job *domain.ExecutionJob) { job.Status = domain.ExecutionJobStatusCanceled }},
		{name: "completed", mutate: func(job *domain.ExecutionJob) { job.Status = domain.ExecutionJobStatusSuccess }},
		{name: "expired claim", mutate: func(job *domain.ExecutionJob) { expired := now.Add(-time.Second); job.ClaimExpiresAt = &expired }},
		{name: "removed claim", mutate: func(job *domain.ExecutionJob) { job.ClaimToken = nil }},
		{name: "superseded claim", mutate: func(job *domain.ExecutionJob) { replacement := "replacement-claim"; job.ClaimToken = &replacement }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			jobs.job = activeWorkspaceHelperJob(now)
			testCase.mutate(&jobs.job)
			if _, authorizeErr := service.Authorize(context.Background(), token, "job-1", "pod-1", domain.WorkspaceHelperRolePrepare); !errors.Is(authorizeErr, ErrWorkspaceHelperUnauthorized) {
				t.Fatalf("authorize error=%v", authorizeErr)
			}
		})
	}
}

func activeWorkspaceHelperJob(now time.Time) domain.ExecutionJob {
	claimToken := "claim"
	claimExpiresAt := now.Add(time.Minute)
	return domain.ExecutionJob{ID: "job-1", Status: domain.ExecutionJobStatusRunning, ClaimToken: &claimToken, ClaimExpiresAt: &claimExpiresAt}
}

func verifiedWorkspaceHelperIdentity(podUID string, claimToken string) VerifiedWorkloadIdentity {
	return VerifiedWorkloadIdentity{Namespace: "ci", JobUID: "job-uid", ExecutionJobID: "job-1", PodUID: podUID, ClaimDigest: domain.ExecutionJobClaimDigest(claimToken)}
}

type workspaceHelperIdentityVerifier struct {
	identity VerifiedWorkloadIdentity
	err      error
}

func (v *workspaceHelperIdentityVerifier) VerifyWorkspaceHelper(context.Context, string, string, string, domain.WorkspaceHelperRole) (VerifiedWorkloadIdentity, error) {
	return v.identity, v.err
}

type workspaceHelperExecutionJobs struct {
	binding  repository.WorkloadBinding
	job      domain.ExecutionJob
	err      error
	getCalls int
}

func (r *workspaceHelperExecutionJobs) BindWorkload(_ context.Context, _ string, binding repository.WorkloadBinding, launch string) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	digest, err := repository.WorkloadClaim(r.job, r.binding, binding, launch, time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC))
	if err == nil {
		r.binding = binding
	}
	return digest, err
}

func (r *workspaceHelperExecutionJobs) GetJobByID(context.Context, string) (domain.ExecutionJob, error) {
	r.getCalls++
	return r.job, r.err
}
func (*workspaceHelperExecutionJobs) CreateJobsForBuild(context.Context, []domain.ExecutionJob) ([]domain.ExecutionJob, error) {
	return nil, nil
}
func (*workspaceHelperExecutionJobs) GetJobsByBuildID(context.Context, string) ([]domain.ExecutionJob, error) {
	return nil, nil
}
func (*workspaceHelperExecutionJobs) GetJobByStepID(context.Context, string) (domain.ExecutionJob, error) {
	return domain.ExecutionJob{}, repository.ErrExecutionJobNotFound
}
func (*workspaceHelperExecutionJobs) ClaimNextRunnableJob(context.Context, repository.StepClaim) (domain.ExecutionJob, bool, error) {
	return domain.ExecutionJob{}, false, nil
}
func (*workspaceHelperExecutionJobs) ClaimJobByStepID(context.Context, string, repository.StepClaim) (domain.ExecutionJob, bool, error) {
	return domain.ExecutionJob{}, false, nil
}
func (*workspaceHelperExecutionJobs) RenewJobLease(context.Context, string, string, time.Time) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	return domain.ExecutionJob{}, "", nil
}
func (*workspaceHelperExecutionJobs) CompleteJobSuccess(context.Context, string, string, time.Time, int, []domain.ArtifactRef) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	return domain.ExecutionJob{}, "", nil
}
func (*workspaceHelperExecutionJobs) CompleteJobFailure(context.Context, string, string, time.Time, string, domain.ExecutionFailureKind, *int, []domain.ArtifactRef) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	return domain.ExecutionJob{}, "", nil
}

var _ repository.ExecutionJobRepository = (*workspaceHelperExecutionJobs)(nil)

package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
)

type kubernetesBoundary struct {
	*fakeExecutionWorkerBoundary
	job           domain.ExecutionJob
	jobErr        error
	result        runner.RunStepResult
	resultErr     error
	resultOutcome repository.StepCompletionOutcome
	sideEffectErr error
}

func (b *kubernetesBoundary) GetJobByID(context.Context, string) (domain.ExecutionJob, error) {
	return b.job, b.jobErr
}

func (b *kubernetesBoundary) HandleStepResult(_ context.Context, _ runner.RunStepRequest, result runner.RunStepResult) (buildsvc.StepCompletionReport, error) {
	b.result = result
	return buildsvc.StepCompletionReport{CompletionOutcome: b.resultOutcome, SideEffectErr: b.sideEffectErr}, b.resultErr
}

func TestClaimRunnableStepSCMRejectionContinuesScanning(t *testing.T) {
	denied := domain.Build{ID: "denied", Status: domain.BuildStatusRunning, SourceMode: domain.BuildSourceRegisteredSCM}
	allowed := domain.Build{ID: "allowed", Status: domain.BuildStatusRunning}
	boundary := &kubernetesBoundary{
		fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{
			listBuildsResp: []domain.Build{denied, allowed},
			stepsByBuildID: map[string][]domain.BuildStep{
				denied.ID:  {{ID: "denied-step", BuildID: denied.ID, Status: domain.BuildStepStatusPending}},
				allowed.ID: {{ID: "allowed-step", BuildID: allowed.ID, Status: domain.BuildStepStatusPending}},
			},
			jobsQueue: []domain.ExecutionJob{
				{ID: "denied-job", BuildID: denied.ID, StepID: "denied-step", Status: domain.ExecutionJobStatusQueued, SCMStartDenied: true},
				{ID: "allowed-job", BuildID: allowed.ID, StepID: "allowed-step", Status: domain.ExecutionJobStatusQueued, Command: []string{"true"}},
			},
		},
		resultOutcome: repository.StepCompletionCompleted,
	}
	worker := NewExecutionWorkerServiceWithLease(boundary, "worker", time.Minute)
	runnable, found, claimErr := worker.ClaimRunnableStep(t.Context())
	if claimErr != nil || !found || runnable.JobID != "allowed-job" || boundary.result.Status != runner.RunStepStatusFailed || boundary.result.Stderr != repository.ErrSCMProjectAccessDenied.Error() {
		t.Fatalf("runnable=%s found=%t err=%v denied result=%+v", runnable.JobID, found, claimErr, boundary.result)
	}
}

func TestCorruptClaimFailsWithoutDispatch(t *testing.T) {
	for _, test := range []struct{ name, source, spec, diagnostic string }{
		{"corrupt-spec", "", "{", "invalid durable execution specification"},
		{"unreadable-source", "version: 1\nimage: obsolete", "", "cannot verify original pipeline"},
		{"missing-allocation", "version: 1\npipeline: {image: alpine}\nsteps:\n  - {name: test, run: echo, resource_profile: large}\n", "", "does not match the admitted resource profile"},
	} {
		t.Run(test.name, func(t *testing.T) {
			build := domain.Build{ID: "build", Status: domain.BuildStatusRunning, PipelineConfigYAML: &test.source}
			step := domain.BuildStep{ID: "step", BuildID: build.ID, NodeID: "node-000", Status: domain.BuildStepStatusPending}
			job := domain.ExecutionJob{ID: "job", BuildID: build.ID, StepID: step.ID, NodeID: step.NodeID, Status: domain.ExecutionJobStatusQueued, ResolvedSpecJSON: test.spec}
			boundary := &kubernetesBoundary{fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{listBuildsResp: []domain.Build{build}, stepsByBuildID: map[string][]domain.BuildStep{build.ID: {step}}, jobsQueue: []domain.ExecutionJob{job}}}
			worker := NewExecutionWorkerServiceWithLease(boundary, "worker", time.Minute)
			_, found, err := worker.ClaimRunnableStep(t.Context())
			if err == nil || found || boundary.result.Status != runner.RunStepStatusFailed || !strings.Contains(boundary.result.Stderr, test.diagnostic) {
				t.Fatalf("found=%t result=%+v err=%v", found, boundary.result, err)
			}
		})
	}
}

type evidenceWorkerBoundary struct {
	*kubernetesBoundary
	claim   repository.StepClaim
	state   repository.ExecutionEvidenceReconciliation
	desc    domain.ExecutionEvidenceDescriptor
	report  repository.ExecutionEvidenceReport
	request repository.FinalizeExecutionEvidenceRequest
}

func (boundary *evidenceWorkerBoundary) ClaimNextRunnableJob(ctx context.Context, claim repository.StepClaim) (domain.ExecutionJob, bool, error) {
	boundary.claim = claim
	return boundary.kubernetesBoundary.ClaimNextRunnableJob(ctx, claim)
}

func (boundary *evidenceWorkerBoundary) ReadEvidenceReconciliation(context.Context, string) (repository.ExecutionEvidenceReconciliation, error) {
	return boundary.state, nil
}

func (boundary *evidenceWorkerBoundary) PrepareEvidence(_ context.Context, _ repository.ExecutionEvidenceClaim, descriptor domain.ExecutionEvidenceDescriptor) error {
	boundary.desc = descriptor
	return nil
}

func (boundary *evidenceWorkerBoundary) RecordEvidence(_ context.Context, report repository.ExecutionEvidenceReport) error {
	boundary.report = report
	return nil
}

func (boundary *evidenceWorkerBoundary) FinalizeExecutionEvidence(_ context.Context, request repository.FinalizeExecutionEvidenceRequest) (repository.ExecutionEvidenceFinalization, error) {
	boundary.request = request
	return repository.ExecutionEvidenceFinalization{Step: repository.CompleteStepResult{Outcome: repository.StepCompletionCompleted}}, nil
}

func TestEvidenceWorkerReclaimsWithoutLegacyCompletion(t *testing.T) {
	build := domain.Build{ID: "build", Status: domain.BuildStatusRunning}
	job := domain.ExecutionJob{ID: "job", BuildID: build.ID, StepID: "step", Status: domain.ExecutionJobStatusRunning, EvidenceBacked: true}
	base := &kubernetesBoundary{fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{
		listBuildsResp: []domain.Build{build}, jobsQueue: []domain.ExecutionJob{job},
		stepsByBuildID: map[string][]domain.BuildStep{build.ID: {{ID: "step", BuildID: build.ID, Status: domain.BuildStepStatusPending}}},
	}}
	boundary := &evidenceWorkerBoundary{kubernetesBoundary: base, state: repository.ExecutionEvidenceReconciliation{Status: job.Status}}
	worker := NewExecutionWorkerServiceWithLease(boundary, "worker", time.Minute)
	step, found, claimErr := worker.ClaimKubernetesRunnableStep(t.Context())
	if claimErr != nil || !found || !step.EvidenceBacked || step.FreshClaim || step.JobID != job.ID || !boundary.claim.KubernetesEvidenceV1 {
		t.Fatalf("unexpected recovery claim: %+v %t %v", step, found, claimErr)
	}
	if _, completeErr := worker.CompleteKubernetesRunnableStep(t.Context(), step, runner.RunStepResult{}); !errors.Is(completeErr, repository.ErrExecutionEvidenceRequired) {
		t.Fatalf("legacy completion was not fenced: %v", completeErr)
	}
	if state, readErr := worker.ReadEvidenceReconciliation(t.Context(), job.ID); readErr != nil || state.Status != job.Status {
		t.Fatalf("read evidence snapshot: %+v %v", state, readErr)
	}
	desc := domain.ExecutionEvidenceDescriptor{Backend: domain.EvidenceBackendKubernetes, ProtocolVersion: 1}
	if prepareErr := worker.PrepareEvidence(t.Context(), repository.ExecutionEvidenceClaim{JobID: job.ID}, desc); prepareErr != nil || boundary.desc.Backend != desc.Backend {
		t.Fatalf("prepare evidence: %v", prepareErr)
	}
	report := repository.ExecutionEvidenceReport{Producer: repository.EvidenceController}
	if recordErr := worker.RecordEvidence(t.Context(), report); recordErr != nil || boundary.report.Producer != report.Producer {
		t.Fatalf("record evidence: %v", recordErr)
	}
	request := repository.FinalizeExecutionEvidenceRequest{JobID: job.ID, ClaimToken: step.ClaimToken}
	if result, finalizeErr := worker.FinalizeExecutionEvidence(t.Context(), request); finalizeErr != nil || result.Step.Outcome != repository.StepCompletionCompleted || boundary.request != request {
		t.Fatalf("finalize evidence: %+v %v", result, finalizeErr)
	}
	unsupported := NewExecutionWorkerServiceWithLease(base, "worker", time.Minute)
	_, readErr := unsupported.ReadEvidenceReconciliation(t.Context(), job.ID)
	prepareErr := unsupported.PrepareEvidence(t.Context(), repository.ExecutionEvidenceClaim{}, desc)
	recordErr := unsupported.RecordEvidence(t.Context(), report)
	_, finalizeErr := unsupported.FinalizeExecutionEvidence(t.Context(), request)
	for _, capabilityErr := range []error{readErr, prepareErr, recordErr, finalizeErr} {
		if !IsKubernetesExecutionCapabilityError(capabilityErr) {
			t.Fatalf("unsupported evidence capability did not fail closed: %v", capabilityErr)
		}
	}
}

func TestEvidenceWorkerDeniesGenericDispatch(t *testing.T) {
	job := domain.ExecutionJob{ID: "job", BuildID: "build", StepID: "step", EvidenceBacked: true}
	base := &kubernetesBoundary{fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{
		jobsQueue: []domain.ExecutionJob{job}, jobsByStepID: map[string]domain.ExecutionJob{job.StepID: job},
	}}
	boundary := &evidenceWorkerBoundary{kubernetesBoundary: base}
	worker := NewExecutionWorkerServiceWithLease(boundary, "worker", time.Minute)
	if _, found, claimErr := worker.ClaimRunnableStep(t.Context()); found || !errors.Is(claimErr, repository.ErrExecutionEvidenceRequired) || boundary.claim.KubernetesEvidenceV1 {
		t.Fatalf("generic dispatch accepted an evidence job: found=%t err=%v", found, claimErr)
	}
	step := WorkerRunnableStep{StepID: job.StepID, EvidenceBacked: true}
	if _, bindErr := worker.bindRunnableStepFromJob(t.Context(), step, repository.StepClaim{}); !errors.Is(bindErr, repository.ErrExecutionEvidenceRequired) {
		t.Fatalf("legacy fallback accepted an evidence job: %v", bindErr)
	}
	if _, runErr := worker.ExecuteRunnableStep(t.Context(), step); !errors.Is(runErr, repository.ErrExecutionEvidenceRequired) {
		t.Fatalf("generic executor accepted an evidence job: %v", runErr)
	}
}

func TestEvidenceWorkerRetainsRecoveryOnResourceMismatch(t *testing.T) {
	source := "version: 1\npipeline: {image: alpine}\nsteps:\n  - {name: test, run: echo, resource_profile: large}\n"
	build := domain.Build{ID: "build", Status: domain.BuildStatusRunning, PipelineConfigYAML: &source}
	step := domain.BuildStep{ID: "step", BuildID: build.ID, NodeID: "node-000", Status: domain.BuildStepStatusPending}
	job := domain.ExecutionJob{ID: "job", BuildID: build.ID, StepID: step.ID, NodeID: step.NodeID, EvidenceBacked: true}
	base := &kubernetesBoundary{fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{
		listBuildsResp: []domain.Build{build}, jobsQueue: []domain.ExecutionJob{job}, stepsByBuildID: map[string][]domain.BuildStep{build.ID: {step}},
	}}
	worker := NewExecutionWorkerServiceWithLease(&evidenceWorkerBoundary{kubernetesBoundary: base}, "worker", time.Minute)
	recovered, found, err := worker.ClaimKubernetesRunnableStep(t.Context())
	if err != nil || !found || !recovered.EvidenceBacked || recovered.EvidenceWorkloadError == nil ||
		!strings.Contains(recovered.EvidenceWorkloadError.Error(), "does not match the admitted resource profile") || base.result.Status != "" {
		t.Fatalf("resource mismatch lost its fence or recovery claim: %+v, found=%t, err=%v", recovered, found, err)
	}
}

func TestLocalExecutionCannotRunProfiledSource(t *testing.T) {
	source := "version: 1\npipeline: {image: alpine}\nsteps:\n  - {name: test, run: echo, resource_profile: large}\n"
	build := domain.Build{ID: "build", Status: domain.BuildStatusRunning, PipelineConfigYAML: &source}
	boundary := &kubernetesBoundary{fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{listBuildsResp: []domain.Build{build}}}
	worker := NewExecutionWorkerServiceWithLease(boundary, "worker", time.Minute)
	step := WorkerRunnableStep{BuildID: build.ID, StepID: "step", NodeID: "node-000", JobID: "job"}
	report, err := worker.ExecuteRunnableStep(t.Context(), step)
	if err != nil || boundary.runStepCalls != 0 || boundary.result.Status != runner.RunStepStatusFailed || report.Result.Status != runner.RunStepStatusFailed {
		t.Fatal(report, err)
	}
	step.JobID = ""
	source = "invalid yaml: ["
	if _, localErr := worker.ExecuteRunnableStep(t.Context(), step); localErr == nil || boundary.runStepCalls != 0 {
		t.Fatal("unreadable source dispatched", localErr)
	}
}

func TestValidateKubernetesRunnableStep(t *testing.T) {
	validSpec := `{"workspace_input":{"mode":"source"}}`
	validJob := domain.ExecutionJob{ID: "job-1", ResolvedSpecJSON: validSpec}
	validBuild := domain.Build{ID: "build-1"}
	validSteps := []domain.BuildStep{{ID: "step-1"}}

	tests := []struct {
		name        string
		step        WorkerRunnableStep
		job         domain.ExecutionJob
		jobErr      error
		build       domain.Build
		steps       []domain.BuildStep
		stepsErr    error
		helper      bool
		cacheHelper bool
		want        string
	}{
		{name: "valid source input", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, build: validBuild, steps: validSteps},
		{name: "legacy job", step: WorkerRunnableStep{}, want: "legacy execution jobs"},
		{name: "job lookup error", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, jobErr: errors.New("lookup failed"), want: "lookup failed"},
		{name: "invalid workspace plan", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: domain.ExecutionJob{ResolvedSpecJSON: "{"}, want: "valid workspace input plan"},
		{name: "predecessor workspace without helper", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: domain.ExecutionJob{ResolvedSpecJSON: `{"workspace_input":{"mode":"predecessor"}}`}, want: "without trusted workspace helpers"},
		{name: "predecessor workspace with helper", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: domain.ExecutionJob{ResolvedSpecJSON: `{"workspace_input":{"mode":"predecessor"}}`}, build: validBuild, steps: validSteps, helper: true},
		{name: "source checkout without helper", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: domain.ExecutionJob{ResolvedSpecJSON: validSpec, Source: domain.SourceSnapshotRef{RepositoryURL: "https://example.test/repo.git"}}, want: "repository checkout without trusted workspace helpers"},
		{name: "source checkout with helper", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: domain.ExecutionJob{ResolvedSpecJSON: validSpec, Source: domain.SourceSnapshotRef{RepositoryURL: "https://example.test/repo.git"}}, build: validBuild, steps: validSteps, helper: true},
		{name: "step lookup error", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, stepsErr: errors.New("steps failed"), want: "steps failed"},
		{name: "multiple steps without helper", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, build: validBuild, steps: []domain.BuildStep{{}, {}}, want: "multi-step pipelines without trusted workspace helpers"},
		{name: "multiple steps with helper", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, build: validBuild, steps: []domain.BuildStep{{}, {}}, helper: true},
		{name: "fan in without helper", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: domain.ExecutionJob{ResolvedSpecJSON: `{"workspace_input":{"mode":"fan_in"}}`}, want: "without trusted workspace helpers"},
		{name: "fan in with helper", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: domain.ExecutionJob{ResolvedSpecJSON: `{"workspace_input":{"mode":"fan_in","common_ancestor_node_id":"root"}}`}, build: validBuild, steps: validSteps, helper: true},
		{name: "cache", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, steps: []domain.BuildStep{{Cache: &domain.StepCacheConfig{}}}, want: "cache restore or save"},
		{name: "cache with helpers", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, build: validBuild, steps: []domain.BuildStep{{Cache: &domain.StepCacheConfig{Preset: "go"}}}, helper: true, cacheHelper: true},
		{name: "invalid cache preset", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, steps: []domain.BuildStep{{Cache: &domain.StepCacheConfig{Preset: "unknown"}}}, helper: true, cacheHelper: true, want: "unsupported cache preset"},
		{name: "step artifacts", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, steps: []domain.BuildStep{{ArtifactPaths: []string{"dist"}}}, want: "artifact collection"},
		{name: "artifacts", step: WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"}, job: validJob, build: domain.Build{PipelineConfigYAML: stringPointer("version: 1\nsteps:\n  - name: test\n    run: echo ok\nartifacts:\n  paths: [dist]\n")}, steps: validSteps, want: "artifact collection"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			build := test.build
			if build.ID == "" {
				build.ID = "build-1"
			}
			boundary := &kubernetesBoundary{fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{listBuildsResp: []domain.Build{build}, stepsByBuildID: map[string][]domain.BuildStep{"build-1": test.steps}, getStepsErr: test.stepsErr}, job: test.job, jobErr: test.jobErr}
			service := NewExecutionWorkerService(boundary)
			service.SetKubernetesWorkspaceLifecycleEnabled(test.helper)
			service.SetKubernetesCacheLifecycleEnabled(test.cacheHelper)
			err := service.ValidateKubernetesRunnableStep(context.Background(), test.step)
			if test.want == "" && err != nil {
				t.Fatalf("validate: %v", err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestIsKubernetesExecutionCapabilityError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "typed", err: &KubernetesExecutionCapabilityError{Feature: "cache restore or save"}, want: true},
		{name: "wrapped typed", err: fmt.Errorf("validation: %w", &KubernetesExecutionCapabilityError{Feature: "artifact collection"}), want: true},
		{name: "unavailable boundary", err: errKubernetesExecutionCapabilityUnavailable, want: true},
		{name: "operational error", err: errors.New("database unavailable")},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := IsKubernetesExecutionCapabilityError(testCase.err); got != testCase.want {
				t.Fatalf("IsKubernetesExecutionCapabilityError(%v) = %t, want %t", testCase.err, got, testCase.want)
			}
		})
	}
}

func TestValidateKubernetesRunnableStepRequiresKubernetesBoundary(t *testing.T) {
	service := NewExecutionWorkerService(&fakeExecutionWorkerBoundary{})
	err := service.ValidateKubernetesRunnableStep(context.Background(), WorkerRunnableStep{JobID: "job-1", BuildID: "build-1"})
	if !errors.Is(err, errKubernetesExecutionCapabilityUnavailable) {
		t.Fatalf("validate error = %v", err)
	}
}

func TestSetKubernetesWorkspaceLifecycleEnabled(t *testing.T) {
	service := NewExecutionWorkerService(nil)
	service.SetKubernetesWorkspaceLifecycleEnabled(true)
	if !service.kubernetesWorkspaceLifecycleEnabled {
		t.Fatal("expected workspace lifecycle to be enabled")
	}
}

func TestKubernetesExecutionAdapter(t *testing.T) {
	boundary := &kubernetesBoundary{fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{}, job: domain.ExecutionJob{ID: "job-1"}}
	service := NewExecutionWorkerService(boundary)
	step := WorkerRunnableStep{BuildID: "build-1", JobID: "job-1", StepID: "step-1", StepIndex: 2, StepName: "test", WorkerID: "worker-1", ClaimToken: "claim-1"}
	if job, err := service.GetExecutionJob(context.Background(), step.JobID); err != nil || job.ID != step.JobID {
		t.Fatalf("get job=%#v err=%v", job, err)
	}
	if _, err := service.CompleteKubernetesRunnableStep(context.Background(), step, runner.RunStepResult{Status: runner.RunStepStatusSuccess}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if boundary.result.Status != runner.RunStepStatusSuccess {
		t.Fatalf("result=%#v", boundary.result)
	}
}

func TestKubernetesExecutionAdapterReturnsCompletionSideEffectError(t *testing.T) {
	wantErr := errors.New("execution completion unavailable")
	boundary := &kubernetesBoundary{fakeExecutionWorkerBoundary: &fakeExecutionWorkerBoundary{}, sideEffectErr: wantErr}
	service := NewExecutionWorkerService(boundary)
	step := WorkerRunnableStep{BuildID: "build-1", JobID: "job-1", StepID: "step-1", StepIndex: 2, StepName: "test", WorkerID: "worker-1", ClaimToken: "claim-1"}

	if _, err := service.CompleteKubernetesRunnableStep(context.Background(), step, runner.RunStepResult{}); !errors.Is(err, wantErr) {
		t.Fatalf("expected side effect error %v, got %v", wantErr, err)
	}
}

func TestKubernetesExecutionAdapterRequiresKubernetesBoundary(t *testing.T) {
	service := NewExecutionWorkerService(nil)
	step := WorkerRunnableStep{BuildID: "build-1", JobID: "job-1"}

	if _, getErr := service.GetExecutionJob(context.Background(), step.JobID); !errors.Is(getErr, errKubernetesExecutionCapabilityUnavailable) {
		t.Fatalf("get execution job error = %v", getErr)
	}
	if _, completeErr := service.CompleteKubernetesRunnableStep(context.Background(), step, runner.RunStepResult{}); !errors.Is(completeErr, errKubernetesExecutionCapabilityUnavailable) {
		t.Fatalf("complete execution job error = %v", completeErr)
	}
	if service.KubernetesLeaseDuration() != 45*time.Second {
		t.Fatalf("lease duration = %s, want 45s", service.KubernetesLeaseDuration())
	}
}

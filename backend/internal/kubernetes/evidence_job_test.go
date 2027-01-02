package kubernetes

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	workersvc "github.com/coyote-ci/coyote-ci/backend/internal/service/worker"
	"github.com/google/uuid"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type controllerEvidenceFixture struct {
	fakeExecutionService
	state                repository.ExecutionEvidenceReconciliation
	durableJob           domain.ExecutionJob
	readErr              error
	prepareErr           error
	prepareWithoutCommit bool
	finalizeErr          error
	beforeCreate         func()
	requests             []repository.FinalizeExecutionEvidenceRequest
	reports              []repository.ExecutionEvidenceReport
	now                  time.Time
}

func (fixture *controllerEvidenceFixture) GetExecutionJob(ctx context.Context, jobID string) (domain.ExecutionJob, error) {
	if fixture.durableJob.ID != "" && fixture.getErr == nil {
		return fixture.durableJob, nil
	}
	return fixture.fakeExecutionService.GetExecutionJob(ctx, jobID)
}

func (fixture *controllerEvidenceFixture) AuthorizeFreshLaunch(ctx context.Context, step workersvc.WorkerRunnableStep) error {
	if fixture.beforeCreate != nil {
		fixture.beforeCreate()
	}
	return fixture.fakeExecutionService.AuthorizeFreshLaunch(ctx, step)
}

func (fixture *controllerEvidenceFixture) ReadEvidenceReconciliation(context.Context, string) (repository.ExecutionEvidenceReconciliation, error) {
	state := fixture.state
	state.Evidence.Facts = maps.Clone(state.Evidence.Facts)
	return state, fixture.readErr
}

func (fixture *controllerEvidenceFixture) ReadEvidence(_ context.Context, jobID string) (domain.ExecutionAttemptEvidence, error) {
	if fixture.state.Evidence.ExecutionJobID != jobID {
		return domain.ExecutionAttemptEvidence{}, repository.ErrExecutionEvidenceNotFound
	}
	return fixture.state.Evidence, fixture.readErr
}

func preparedEvidenceFixture(t *testing.T, step workersvc.WorkerRunnableStep, config EvidenceJobConfig) *controllerEvidenceFixture {
	t.Helper()
	fixture := &controllerEvidenceFixture{}
	if _, prepareErr := PrepareEvidenceJob(t.Context(), fixture, "ci", step, config); prepareErr != nil {
		t.Fatal(prepareErr)
	}
	return fixture
}

func (fixture *controllerEvidenceFixture) PrepareEvidence(_ context.Context, claim repository.ExecutionEvidenceClaim, descriptor domain.ExecutionEvidenceDescriptor) error {
	if !fixture.prepareWithoutCommit {
		fixture.state.Evidence = domain.ExecutionAttemptEvidence{ExecutionJobID: claim.JobID, Descriptor: descriptor, Facts: map[string]domain.ExecutionEvidenceFact{}}
	}
	return fixture.prepareErr
}

func (fixture *controllerEvidenceFixture) RecordEvidence(_ context.Context, report repository.ExecutionEvidenceReport) error {
	fixture.reports = append(fixture.reports, report)
	fixture.state.Evidence.Facts[report.Fact.Key()] = report.Fact
	return nil
}

func (fixture *controllerEvidenceFixture) FinalizeExecutionEvidence(_ context.Context, request repository.FinalizeExecutionEvidenceRequest) (repository.ExecutionEvidenceFinalization, error) {
	fixture.requests = append(fixture.requests, request)
	state := &fixture.state
	phase := state.Evidence.ReconciliationPhase()
	expired := state.Deadline != nil && !fixture.now.Before(*state.Deadline)
	decision := domain.EvaluateExecutionEvidence(state.Evidence, state.ArtifactFailed, expired)
	result := repository.ExecutionEvidenceFinalization{Phase: phase, Deadline: state.Deadline, Decision: decision}
	if decision.Status != "" {
		state.Status = decision.Status
		result.Step.Outcome = repository.StepCompletionCompleted
	}
	return result, fixture.finalizeErr
}

type evidenceCleanupClient struct {
	*fakeClient
	deletedUID   string
	getCalls     int
	beforeDelete func()
}

func (client *evidenceCleanupClient) GetJob(ctx context.Context, namespace, name string) (*batchv1.Job, error) {
	client.getCalls++
	return client.fakeClient.GetJob(ctx, namespace, name)
}

func (client *evidenceCleanupClient) DeleteJob(ctx context.Context, namespace, name, expectedUID string) error {
	if client.beforeDelete != nil {
		client.beforeDelete()
	}
	client.deletedUID = expectedUID
	return client.fakeClient.DeleteJob(ctx, namespace, name, expectedUID)
}

func newControllerEvidenceFixture() (*controllerEvidenceFixture, *evidenceCleanupClient, EvidenceJobConfig) {
	now := time.Now().UTC()
	step := workersvc.WorkerRunnableStep{JobID: "evidence-job", BuildID: "build", ClaimToken: "claim", FreshClaim: true, Image: "busybox", Command: "sh"}
	expires := now.Add(time.Hour)
	state := repository.ExecutionEvidenceReconciliation{Status: domain.ExecutionJobStatusRunning, ClaimToken: &step.ClaimToken, ClaimExpiresAt: &expires}
	fixture := &controllerEvidenceFixture{fakeExecutionService: fakeExecutionService{step: step, found: true}, state: state, now: now}
	config := EvidenceJobConfig{WorkerImage: "trusted:version", ServiceAccount: "execution", HTTPSOrigin: "https://coyote.internal"}
	return fixture, &evidenceCleanupClient{fakeClient: newFakeClient()}, config
}

func (fixture *controllerEvidenceFixture) bindWorkload(t *testing.T, client *evidenceCleanupClient, config EvidenceJobConfig) (*batchv1.Job, *corev1.Pod) {
	t.Helper()
	step := fixture.step
	job, err := PrepareEvidenceJob(t.Context(), fixture, "ci", step, config)
	if err != nil {
		t.Fatal(err)
	}
	job.UID = "bound-job"
	pod := corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
	pod.Name, pod.Namespace, pod.UID = "pod", job.Namespace, "bound-pod"
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "build", ContainerID: "containerd://original"}}}
	fixture.state.Binding = repository.WorkloadBinding{Namespace: "ci", JobUID: string(job.UID), PodUID: string(pod.UID)}
	fixture.state.Evidence.Launch = &domain.ExecutionLaunchGrant{RequestID: "original", RuntimeInstanceID: "bound-job/bound-pod/containerd://original"}
	fixture.step.EvidenceBacked, fixture.step.FreshClaim = true, false
	client.jobs[job.Name], client.pods = job, []corev1.Pod{pod}
	return job, &client.pods[0]
}

func (fixture *controllerEvidenceFixture) observe(fact domain.ExecutionEvidenceFact) {
	fact.ObservedAt = fixture.now
	fixture.state.Evidence.Facts[fact.Key()] = fact
}

func (fixture *controllerEvidenceFixture) controller(client *evidenceCleanupClient) *Controller {
	controller := NewController(client, fixture, nil, "ci")
	controller.now = func() time.Time { return fixture.now }
	return controller
}

type evidenceClaimFixture struct {
	*controllerEvidenceFixture
	compatibleClaims int
}

func (fixture *evidenceClaimFixture) ClaimKubernetesRunnableStep(ctx context.Context) (workersvc.WorkerRunnableStep, bool, error) {
	fixture.compatibleClaims++
	return fixture.ClaimRunnableStep(ctx)
}

func TestEvidenceControllerAdmissionAndRecoveryAreIndependent(t *testing.T) {
	for _, scenario := range []struct {
		name                           string
		configured, admission, recover bool
	}{
		{name: "unconfigured"},
		{name: "configured without admission", configured: true},
		{name: "recover with admission off", configured: true, recover: true},
		{name: "fresh evidence admission", configured: true, admission: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			if scenario.recover {
				fixture.bindWorkload(t, client, config)
			}
			claims := &evidenceClaimFixture{controllerEvidenceFixture: fixture}
			controller := NewController(client, claims, nil, "ci")
			controller.now = func() time.Time { return fixture.now }
			if scenario.configured {
				controller.WithEvidenceJobs(config, scenario.admission)
			}
			if reconcileErr := controller.Reconcile(t.Context()); reconcileErr != nil {
				t.Fatal(reconcileErr)
			}
			if compatible := claims.compatibleClaims > 0; compatible != scenario.configured {
				t.Fatalf("compatible claim path = %t, want %t", compatible, scenario.configured)
			}
			if evidence := controller.evidenceActive[fixture.step.JobID] != nil; evidence != (scenario.admission || scenario.recover) {
				t.Fatalf("unexpected reconciliation path: evidence = %t", evidence)
			}
			if scenario.recover && client.createCalls != 0 {
				t.Fatal("recovery must not create another Job")
			}
		})
	}
}

func TestEvidenceControllerRetriesFreshPreparationBeforeCommit(t *testing.T) {
	for _, scenario := range []string{"read", "validation dependency", "prepare"} {
		t.Run(scenario, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			transient := errors.New("temporarily unavailable")
			switch scenario {
			case "read":
				fixture.readErr = transient
			case "validation dependency":
				fixture.validateErr = transient
			case "prepare":
				fixture.prepareErr, fixture.prepareWithoutCommit = transient, true
			}
			controller := fixture.controller(client).WithEvidenceJobs(config, true)
			if err := controller.Reconcile(t.Context()); !errors.Is(err, transient) || fixture.state.Evidence.ExecutionJobID != "" ||
				fixture.renewCalls != 1 || fixture.completeCalls != 0 || client.createCalls != 0 || len(controller.active) != 1 {
				t.Fatalf("transient failure did not retain the descriptor-less claim: %v", err)
			}
			fixture.readErr, fixture.validateErr, fixture.prepareErr, fixture.prepareWithoutCommit = nil, nil, nil, false
			if err := controller.Reconcile(t.Context()); err != nil || fixture.state.Evidence.ExecutionJobID != fixture.step.JobID ||
				client.createCalls != 1 || fixture.completeCalls != 0 || fixture.claimCalls != 1 {
				t.Fatalf("retry did not prepare and create under the original claim: %v", err)
			}
			client.jobs[jobName(fixture.step.JobID)].UID = "created-job"
			if err := controller.Reconcile(t.Context()); err != nil || client.createCalls != 1 {
				t.Fatalf("descriptor allowed a second create: %v", err)
			}
		})
	}
}

func TestEvidenceControllerPermanentlyRejectsFreshPreparation(t *testing.T) {
	for _, scenario := range []string{"service unavailable", "read capability", "prepare capability", "invalid capabilities", "invalid origin", "validation"} {
		t.Run(scenario, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			var service executionService = fixture
			switch scenario {
			case "service unavailable":
				service = &fixture.fakeExecutionService
			case "read capability":
				fixture.readErr = repository.ErrExecutionEvidenceRequired
			case "prepare capability":
				fixture.prepareErr, fixture.prepareWithoutCommit = repository.ErrExecutionEvidenceRequired, true
			case "invalid capabilities":
				fixture.step.TimeoutSeconds = 1
			case "invalid origin":
				config.HTTPSOrigin = "http://coyote.internal"
			case "validation":
				fixture.validateErr = &workersvc.KubernetesExecutionCapabilityError{Feature: "the requested execution"}
			}
			controller := NewController(client, service, nil, "ci").WithEvidenceJobs(config, true)
			controller.now = func() time.Time { return fixture.now }
			writeErr := errors.New("completion write unavailable")
			fixture.completeErr = writeErr
			if err := controller.Reconcile(t.Context()); !errors.Is(err, writeErr) || fixture.renewCalls != 1 || len(controller.active) != 1 {
				t.Fatalf("failed rejection write did not retain the claim: %v", err)
			}
			fixture.completeErr = nil
			if err := controller.Reconcile(t.Context()); err != nil || fixture.completeCalls != 2 || fixture.result.Status != runner.RunStepStatusFailed ||
				fixture.result.Diagnostic == nil || fixture.result.Diagnostic.Code != domain.DiagnosticExecutionConfiguration ||
				fixture.state.Evidence.ExecutionJobID != "" || client.createCalls != 0 || len(controller.active) != 0 {
				t.Fatalf("permanent preflight error did not complete the attempt as failed: %v %+v", err, fixture.result)
			}
		})
	}
}

func TestEvidenceControllerNeverRepeatsFirstCreate(t *testing.T) {
	for _, failure := range []string{"create response lost", "descriptor response lost", "lookup unavailable", "SCM denied"} {
		t.Run(failure, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			transient := errors.New("unavailable")
			switch failure {
			case "create response lost":
				client.createErr = transient
			case "descriptor response lost":
				fixture.prepareErr = transient
			case "lookup unavailable":
				client.getErr = transient
			case "SCM denied":
				fixture.launchErr = repository.ErrSCMProjectAccessDenied
			}
			controller := fixture.controller(client).WithEvidenceJobs(config, true)
			if err := controller.Reconcile(t.Context()); err == nil || fixture.state.Evidence.ExecutionJobID == "" {
				t.Fatalf("first create did not leave a recoverable descriptor: %v", err)
			}
			wantCreates := client.createCalls
			if (failure == "create response lost") != (wantCreates == 1) {
				t.Fatalf("unexpected first create calls: %d", wantCreates)
			}
			client.getErr, client.createErr = nil, nil
			if err := controller.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			fixture.claimUsed = false
			fixture.step.ClaimToken, fixture.step.FreshClaim, fixture.step.EvidenceBacked = "rotated", false, true
			fixture.state.ClaimToken = &fixture.step.ClaimToken
			if err := fixture.controller(client).WithEvidenceJobs(config, true).Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			if client.createCalls != wantCreates || fixture.completeCalls != 0 || len(fixture.requests) != 2 || fixture.requests[1].ClaimToken != "rotated" {
				t.Fatalf("recovery relaunched or used legacy completion: creates=%d legacy=%d requests=%+v", client.createCalls, fixture.completeCalls, fixture.requests)
			}
		})
	}
}

func TestEvidenceControllerRechecksPreCreateAuthority(t *testing.T) {
	for _, scenario := range []string{"claim rotated", "canceled", "read failed", "launch already granted", "different workload trust"} {
		t.Run(scenario, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			want := repository.ErrExecutionLaunchStaleClaim
			fixture.beforeCreate = func() {
				switch scenario {
				case "claim rotated":
					rotated := "rotated"
					fixture.state.ClaimToken = &rotated
				case "canceled":
					fixture.state.Status = domain.ExecutionJobStatusCanceled
				case "read failed":
					fixture.readErr = errors.New("snapshot unavailable")
					want = fixture.readErr
				case "launch already granted":
					fixture.state.Evidence.Launch = &domain.ExecutionLaunchGrant{}
					want = repository.ErrExecutionEvidenceConflict
				case "different workload trust":
					fixture.state.Evidence.Descriptor.KubernetesTrust.WorkerImage = "different:version"
					want = repository.ErrExecutionEvidenceConflict
				}
			}
			if err := fixture.controller(client).WithEvidenceJobs(config, true).Reconcile(t.Context()); !errors.Is(err, want) || client.createCalls != 0 {
				t.Fatalf("stale launch authority allowed create: err=%v want=%v creates=%d", err, want, client.createCalls)
			}
		})
	}
}

func TestEvidenceControllerEvidenceWinsWithoutKubernetes(t *testing.T) {
	for _, scenario := range []string{"pod deleted", "backoff", "API unavailable", "resource mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			config.WorkspaceEnabled = true
			job, _ := fixture.bindWorkload(t, client, config)
			zero := 0
			fixture.observe(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &zero})
			fixture.observe(domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced})
			fixture.observe(domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceWorkspacePrepare, Outcome: domain.EvidenceSucceeded})
			fixture.observe(domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceWorkspacePublish, Outcome: domain.EvidenceSucceeded})
			switch scenario {
			case "pod deleted":
				client.pods = nil
			case "backoff":
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}
			case "API unavailable":
				client.getErr = errors.New("API unavailable")
			case "resource mismatch":
				fixture.step.EvidenceWorkloadError = errors.New("admitted resource profile changed")
			}
			if err := fixture.controller(client).Reconcile(t.Context()); (err != nil) != (client.getErr != nil) {
				t.Fatalf("unexpected reconcile error: %v", err)
			}
			if fixture.state.Status != domain.ExecutionJobStatusSuccess || len(fixture.requests) != 1 || len(fixture.reports) != 0 || client.createCalls != 0 || fixture.completeCalls != 0 {
				t.Fatalf("durable result lost: state=%s requests=%d reports=%d", fixture.state.Status, len(fixture.requests), len(fixture.reports))
			}
			if client.getErr == nil && client.deletedUID != string(job.UID) {
				t.Fatalf("cleanup did not use the bound UID: %q", client.deletedUID)
			}
		})
	}
}

func TestEvidenceControllerReconcilesChangesAndDeadlines(t *testing.T) {
	fixture, client, config := newControllerEvidenceFixture()
	config.ArtifactEnabled = true
	job, pod := fixture.bindWorkload(t, client, config)
	fixture.observe(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted})
	controller := fixture.controller(client)
	if err := controller.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	fixture.now = fixture.now.Add(30 * time.Minute)
	for _, failList := range []bool{false, true} {
		failure := errors.New("transient Kubernetes API failure")
		if failList {
			client.listPodsErr = failure
		} else {
			client.getErr = failure
		}
		if err := controller.Reconcile(t.Context()); !errors.Is(err, failure) {
			t.Fatalf("expected retryable API error: %v", err)
		}
		client.getErr, client.listPodsErr = nil, nil
	}
	if len(fixture.requests) != 1 || len(fixture.reports) != 0 || fixture.renewCalls != 3 || fixture.state.Status != domain.ExecutionJobStatusRunning || job.Spec.ActiveDeadlineSeconds != nil {
		t.Fatalf("healthy untimed execution changed state: %+v", fixture)
	}
	zero := 0
	fixture.observe(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &zero})
	fixture.observe(domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced})
	if err := controller.Reconcile(t.Context()); err != nil || len(fixture.requests) != 2 {
		t.Fatalf("command evidence change ignored: %v", err)
	}
	pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted"
	if err := controller.Reconcile(t.Context()); err != nil || len(fixture.reports) != 1 || fixture.reports[0].Fact.Interruption != domain.EvidencePodEviction {
		t.Fatalf("verified interruption not recorded: %v %+v", err, fixture.reports)
	}
	fixture.state.ArtifactFailed = true
	if err := controller.Reconcile(t.Context()); err != nil || len(fixture.requests) != 3 || fixture.state.Status != domain.ExecutionJobStatusFailed {
		t.Fatalf("failed artifact scope did not reconcile: %v %+v", err, fixture.state)
	}
}

func TestEvidenceControllerRecordsLossWhenEvictedRuntimeCannotBeVerified(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		containerID  string
		restartCount int32
	}{
		{name: "missing container ID"},
		{name: "restarted container", containerID: "containerd://original", restartCount: 1},
		{name: "replacement container ID", containerID: "containerd://replacement"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			_, pod := fixture.bindWorkload(t, client, config)
			fixture.observe(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted})
			pod.Status.ContainerStatuses[0].ContainerID = scenario.containerID
			pod.Status.ContainerStatuses[0].RestartCount = scenario.restartCount
			controller := fixture.controller(client).WithEvidenceJobs(config, true)
			if err := controller.Reconcile(t.Context()); err != nil || len(fixture.reports) != 0 || fixture.state.Deadline != nil {
				t.Fatalf("running Pod status should not imply loss: %v %+v", err, fixture.reports)
			}
			pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted"
			if err := controller.Reconcile(t.Context()); err != nil || len(fixture.reports) != 1 || fixture.reports[0].Fact.Kind != domain.EvidenceObservationLost {
				t.Fatalf("eviction without the granted runtime should record only observation loss: %v %+v", err, fixture.reports)
			}
			if err := controller.Reconcile(t.Context()); err != nil || len(fixture.requests) != 2 || len(fixture.reports) != 1 {
				t.Fatalf("observation loss was not reconciled once: %v, finalizer calls: %d, reports: %+v", err, len(fixture.requests), fixture.reports)
			}
			fixture.state.Deadline = &fixture.now
			if err := controller.Reconcile(t.Context()); err != nil || fixture.state.Status != domain.ExecutionJobStatusFailed {
				t.Fatalf("attempt did not fail after the interruption drain deadline: %v %+v", err, fixture.state)
			}
		})
	}
}

func TestEvidenceControllerConsumedGrantAndCleanupFences(t *testing.T) {
	for _, scenario := range []string{"missing pod", "canceled replacement", "canceled bound", "canceled without binding"} {
		t.Run(scenario, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			job, _ := fixture.bindWorkload(t, client, config)
			controller := fixture.controller(client).WithEvidenceJobs(config, true)
			switch scenario {
			case "missing pod":
				client.pods = nil
				if err := controller.Reconcile(t.Context()); err != nil || len(fixture.reports) != 1 || fixture.reports[0].Fact.Kind != domain.EvidenceObservationLost {
					t.Fatalf("bound Pod disappearance did not record loss: %v %+v", err, fixture.reports)
				}
				if err := controller.Reconcile(t.Context()); err != nil || len(fixture.requests) != 2 {
					t.Fatalf("changed loss fact was not evaluated: %v", err)
				}
				fixture.state.Deadline = &fixture.now
				if err := controller.Reconcile(t.Context()); err != nil || len(fixture.requests) != 3 || fixture.state.Status != domain.ExecutionJobStatusFailed {
					t.Fatalf("persisted deadline was ignored: %v %+v", err, fixture.state)
				}
			case "canceled replacement", "canceled bound", "canceled without binding":
				fixture.state.Status = domain.ExecutionJobStatusCanceled
				fixture.found = false
				switch scenario {
				case "canceled replacement":
					job.UID = "replacement"
				case "canceled without binding":
					fixture.state.Binding = repository.WorkloadBinding{}
				}
				if err := controller.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			wantDeletion := scenario == "missing pod" || scenario == "canceled bound"
			if client.createCalls != 0 || fixture.completeCalls != 0 || (client.deleteCalls == 1) != wantDeletion || (wantDeletion && client.deletedUID != "bound-job") {
				t.Fatalf("incorrect recovery or cleanup: creates=%d deletes=%d uid=%q legacy=%d", client.createCalls, client.deleteCalls, client.deletedUID, fixture.completeCalls)
			}
		})
	}
}

func TestEvidenceControllerRetriesUnboundTerminalCleanup(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		finalize    bool
		lookupFails bool
		replace     bool
	}{
		{name: "canceled Job lookup fails", lookupFails: true},
		{name: "finalized Job delete fails", finalize: true},
		{name: "Job replaced before retry", replace: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			controller := fixture.controller(client).WithEvidenceJobs(config, true)
			if err := controller.Reconcile(t.Context()); err != nil || client.createCalls != 1 {
				t.Fatalf("failed to create evidence Job: %v", err)
			}
			jobID := fixture.step.JobID
			name := jobName(jobID)
			job := client.jobs[name]
			job.UID = "created-job"
			if err := controller.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			fixture.found = false
			transient := errors.New("Kubernetes unavailable")
			if scenario.finalize {
				fixture.state.Deadline = &fixture.now
			} else {
				fixture.state.Status = domain.ExecutionJobStatusCanceled
			}
			if scenario.lookupFails {
				client.getErr = transient
			} else {
				client.deleteErr = transient
			}
			renewals := fixture.renewCalls
			if err := controller.Reconcile(t.Context()); !errors.Is(err, transient) || controller.inFlightCount() != 0 || controller.pendingEvidenceCleanup[jobID] != string(job.UID) {
				t.Fatalf("failed cleanup lost the verified UID or kept the claim active: %v", err)
			}
			client.getErr, client.deleteErr = nil, nil
			deletes := client.deleteCalls
			if scenario.replace {
				replacement := job.DeepCopy()
				replacement.UID = "replacement"
				client.jobs[name] = replacement
			}
			fixture.readErr = transient
			if err := controller.Reconcile(t.Context()); !errors.Is(err, transient) || client.deleteCalls != deletes || controller.pendingEvidenceCleanup[jobID] != string(job.UID) {
				t.Fatalf("failed evidence read lost the cleanup retry or allowed deletion: %v", err)
			}
			fixture.readErr = nil
			if err := controller.Reconcile(t.Context()); err != nil || len(controller.pendingEvidenceCleanup) != 0 || fixture.renewCalls != renewals || client.createCalls != 1 {
				t.Fatalf("terminal cleanup retry did not finish without renewing or relaunching: %v", err)
			}
			if scenario.replace {
				if client.deleteCalls != deletes || client.jobs[name] == nil || client.jobs[name].UID != "replacement" {
					t.Fatal("cleanup retry touched a same-name replacement")
				}
			} else if client.deleteCalls != deletes+1 || client.deletedUID != string(job.UID) || client.jobs[name] != nil {
				t.Fatal("cleanup retry did not delete the original Job with its verified UID")
			}
		})
	}
}

func TestEvidenceControllerRecoversTerminalLogsBeforeCleanup(t *testing.T) {
	for _, status := range []domain.ExecutionJobStatus{domain.ExecutionJobStatusSuccess, domain.ExecutionJobStatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			fixture, client, config := newControllerEvidenceFixture()
			job, pod := fixture.bindWorkload(t, client, config)
			pod.Status = terminatedBuildPod(0, "Completed", "").Status
			fixture.found = false
			fixture.state.Status = status
			fixture.state.ClaimToken, fixture.state.ClaimExpiresAt = nil, nil
			durable := domain.ExecutionJob{ID: fixture.step.JobID, BuildID: "durable-build", StepID: "durable-step", StepIndex: 3, Name: "durable step", Status: status}
			fixture.durableJob = durable
			client.logs = "terminal stdout and stderr\n"
			sink := &recordingLogSink{}
			controller := fixture.controller(client)
			controller.logSink = sink
			client.beforeDelete = func() {
				if len(sink.chunks) != 1 {
					t.Fatalf("deleted before persisting terminal logs: %+v", sink.chunks)
				}
				chunk := sink.chunks[0]
				if chunk.BuildID != durable.BuildID || chunk.StepID != durable.StepID || chunk.StepIndex != durable.StepIndex || chunk.StepName != durable.Name || chunk.ChunkText != client.logs {
					t.Fatalf("terminal logs used the wrong step identity or contents: %+v", chunk)
				}
			}
			transient := errors.New("temporarily unavailable")
			fixture.getErr = transient
			if err := controller.Reconcile(t.Context()); !errors.Is(err, transient) || client.deleteCalls != 0 {
				t.Fatalf("durable identity lookup failure allowed deletion: %v", err)
			}
			fixture.getErr, client.getLogsErr = nil, transient
			if err := controller.Reconcile(t.Context()); !errors.Is(err, transient) || client.deleteCalls != 0 {
				t.Fatalf("Pod log retrieval failure allowed deletion: %v", err)
			}
			client.getLogsErr, sink.err = nil, transient
			if err := controller.Reconcile(t.Context()); !errors.Is(err, transient) || client.deleteCalls != 0 {
				t.Fatalf("log persistence failure allowed deletion: %v", err)
			}
			sink.err = nil
			if err := controller.Reconcile(t.Context()); err != nil || client.deleteCalls != 1 || client.deletedUID != string(job.UID) || client.logContainer != "build" || len(fixture.requests) != 0 || fixture.completeCalls != 0 {
				t.Fatalf("restart cleanup did not persist then delete the bound workload: %v", err)
			}
		})
	}
}

func TestEvidenceControllerFailsClosed(t *testing.T) {
	for _, lookupFails := range []bool{false, true} {
		fixture, client, config := newControllerEvidenceFixture()
		fixture.bindWorkload(t, client, config)
		fixture.state.Evidence.Descriptor.ProtocolVersion++
		wantErr := repository.ErrExecutionEvidenceInvalid
		if lookupFails {
			fixture.readErr = errors.New("evidence read unavailable")
			wantErr = fixture.readErr
		}
		err := fixture.controller(client).Reconcile(t.Context())
		if !errors.Is(err, wantErr) || client.getCalls != 0 || client.createCalls != 0 || client.deleteCalls != 0 || fixture.completeCalls != 0 || len(fixture.requests) != 0 {
			t.Fatalf("failed evidence lookup or descriptor authorized work: %v", err)
		}
	}
}

func TestEvidenceControllerUnavailableSnapshotDoesNotDeleteByName(t *testing.T) {
	for _, readErr := range []error{repository.ErrExecutionEvidenceRequired, nil} {
		fixture, client, config := newControllerEvidenceFixture()
		fixture.bindWorkload(t, client, config)
		fixture.state = repository.ExecutionEvidenceReconciliation{}
		fixture.readErr = readErr
		if err := fixture.controller(client).cleanupCanceledJobs(t.Context()); !errors.Is(err, repository.ErrExecutionEvidenceRequired) || client.deleteCalls != 0 {
			t.Fatalf("unavailable snapshot authorized cleanup: %v deletes=%d", err, client.deleteCalls)
		}
	}
}

func TestEvidenceControllerResourceMismatchDoesNotAdoptWorkload(t *testing.T) {
	fixture, client, config := newControllerEvidenceFixture()
	fixture.bindWorkload(t, client, config)
	fixture.step.EvidenceWorkloadError = errors.New("admitted resource profile changed")
	if err := fixture.controller(client).reconcileClaimed(t.Context(), fixture.step); !errors.Is(err, fixture.step.EvidenceWorkloadError) || client.getCalls != 0 || len(fixture.requests) != 1 {
		t.Fatalf("resource mismatch reached workload observation or blocked reconciliation: %v", err)
	}
}

type evidenceJobRepository struct {
	repository.ExecutionEvidenceRepository
	claim      repository.ExecutionEvidenceClaim
	descriptor domain.ExecutionEvidenceDescriptor
	err        error
	reports    []repository.ExecutionEvidenceReport
	grant      *domain.ExecutionLaunchGrant
}

func (repo *evidenceJobRepository) PrepareEvidence(_ context.Context, claim repository.ExecutionEvidenceClaim, descriptor domain.ExecutionEvidenceDescriptor) error {
	repo.claim, repo.descriptor = claim, descriptor
	return repo.err
}

func (repo *evidenceJobRepository) RecordEvidence(_ context.Context, report repository.ExecutionEvidenceReport) error {
	repo.reports = append(repo.reports, report)
	return repo.err
}

func (repo *evidenceJobRepository) ReadEvidence(context.Context, string) (domain.ExecutionAttemptEvidence, error) {
	return domain.ExecutionAttemptEvidence{ExecutionJobID: repo.claim.JobID, Descriptor: repo.descriptor, Launch: repo.grant}, nil
}

type evidenceActiveJob struct {
	repository.ExecutionJobRepository
	job domain.ExecutionJob
}

func (store *evidenceActiveJob) GetJobByID(context.Context, string) (domain.ExecutionJob, error) {
	return store.job, nil
}

func TestPrepareEvidenceJobIsDetached(t *testing.T) {
	step := workersvc.WorkerRunnableStep{JobID: "job-1", ClaimToken: "secret-claim", Image: "busybox", Command: "/bin/sh", Args: []string{"-c", "exit 0"}, WorkingDir: "src", TimeoutSeconds: 30}
	config := EvidenceJobConfig{WorkerImage: "managed:version", ServiceAccount: "coyote-workspace-helper", HTTPSOrigin: "https://coyote.internal", CAConfigMap: "evidence-trust"}
	repo := &evidenceJobRepository{}
	legacy := buildJob("ci", step)
	job, err := PrepareEvidenceJob(t.Context(), repo, "ci", step, config)
	if err != nil {
		t.Fatal(err)
	}
	if *job.Spec.ActiveDeadlineSeconds != *legacy.Spec.ActiveDeadlineSeconds || repo.claim.ClaimDigest != domain.ExecutionJobClaimDigest(step.ClaimToken) || repo.descriptor.Backend != domain.EvidenceBackendKubernetes {
		t.Fatal("lost existing deadline or evidence authority")
	}
	build, oldBuild := job.Spec.Template.Spec.Containers[0], legacy.Spec.Template.Spec.Containers[0]
	if !repo.descriptor.Valid() || repo.descriptor.LauncherArgsDigest != domain.ExecutionLauncherArgsDigest(build.Args) {
		t.Fatal("prepared descriptor did not bind rendered launcher arguments")
	}
	if build.Args[0] != "0" || build.Args[1] != oldBuild.Command[0] || !reflect.DeepEqual(build.Args[2:], oldBuild.Args) ||
		build.WorkingDir != oldBuild.WorkingDir || !reflect.DeepEqual(build.Env, oldBuild.Env) || !reflect.DeepEqual(build.Resources, oldBuild.Resources) || build.Image != oldBuild.Image {
		t.Fatalf("new launcher changed original command settings: %+v", build)
	}
	if len(legacy.Spec.Template.Spec.Containers) != 1 || oldBuild.SecurityContext != nil || len(legacy.Spec.Template.Spec.InitContainers) != 0 {
		t.Fatal("legacy Job renderer activated experimental behavior")
	}
	config.CommandTimeoutEnabled = true
	if applied := renderEvidenceJob("ci", step, config).Spec.Template.Spec.Containers[0].Args[0]; applied != "30" {
		t.Fatalf("existing command timeout not preserved: %s", applied)
	}
	repo.err = repository.ErrExecutionLaunchStaleClaim
	if denied, deniedErr := PrepareEvidenceJob(t.Context(), repo, "ci", step, config); denied != nil || !errors.Is(deniedErr, repo.err) {
		t.Fatalf("returned an unprepared Job: %+v %v", denied, deniedErr)
	}
	config.HTTPSOrigin = "http://legacy.internal"
	if _, plaintextErr := PrepareEvidenceJob(t.Context(), repo, "ci", step, config); plaintextErr == nil || errors.Is(plaintextErr, repo.err) {
		t.Fatalf("plaintext reached persistence: %v", plaintextErr)
	}
}

type evidenceIdentityClient struct {
	fakeWorkloadIdentityClient
	job *batchv1.Job
}

func (client *evidenceIdentityClient) GetJob(context.Context, string, string) (*batchv1.Job, error) {
	return client.job, nil
}

func TestAdmittedEvidenceRuntimeBinding(t *testing.T) {
	step := workersvc.WorkerRunnableStep{JobID: "job-1", ClaimToken: "claim", Command: "sh"}
	config := EvidenceJobConfig{WorkerImage: "managed:version", ServiceAccount: "coyote-workspace-helper", HTTPSOrigin: "https://coyote.internal", CAConfigMap: "evidence-trust"}
	job := renderEvidenceJob("ci", step, config)
	job.UID = "job-uid"
	pod := validHelperPod()
	pod.Spec = *job.Spec.Template.Spec.DeepCopy()
	pod.Annotations[executionClaimDigestAnnotation] = job.Spec.Template.Annotations[executionClaimDigestAnnotation]
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "build", ContainerID: "containerd://original", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	for _, scenario := range []struct {
		name   string
		mutate func(*evidenceIdentityClient)
		want   error
	}{
		{"verified", func(*evidenceIdentityClient) {}, nil},
		{"wrong audience", func(client *evidenceIdentityClient) {
			client.review.Status.Audiences = []string{workspaceHelperPrepareAudience}
		}, ErrWorkloadIdentityUnauthorized},
		{"foreign Pod", func(client *evidenceIdentityClient) { client.pod.UID = "replacement" }, ErrWorkloadIdentityUnauthorized},
		{"foreign Job", func(client *evidenceIdentityClient) { client.job.UID = "replacement" }, ErrWorkloadIdentityUnauthorized},
		{"startup", func(client *evidenceIdentityClient) { client.pod.Status.ContainerStatuses = nil }, service.ErrResourceEvidenceUnavailable},
		{"restarted build", func(client *evidenceIdentityClient) { client.pod.Status.ContainerStatuses[0].RestartCount = 1 }, ErrWorkloadIdentityUnauthorized},
		{"admission mutation", func(client *evidenceIdentityClient) {
			client.pod.Spec.Containers[0].SecurityContext.Capabilities = &corev1.Capabilities{Add: []corev1.Capability{"SYS_PTRACE"}}
		}, service.ErrEvidenceIsolation},
		{"missing observer", func(client *evidenceIdentityClient) { client.pod.Spec.Containers = client.pod.Spec.Containers[:1] }, service.ErrEvidenceIsolation},
		{"modified volume", func(client *evidenceIdentityClient) { client.pod.Spec.Volumes[0].EmptyDir = nil }, service.ErrEvidenceIsolation},
		{"changed installer", func(client *evidenceIdentityClient) { client.pod.Spec.InitContainers[0].Image = "foreign" }, service.ErrEvidenceIsolation},
		{"observer removed token", func(client *evidenceIdentityClient) {
			client.pod.Spec.Containers[1].VolumeMounts = client.pod.Spec.Containers[1].VolumeMounts[:1]
		}, service.ErrEvidenceIsolation},
		{"observer endpoint changed", func(client *evidenceIdentityClient) {
			client.pod.Spec.Containers[1].Env[0].Value = "https://different.internal"
		}, service.ErrEvidenceIsolation},
		{"observer environment injected", func(client *evidenceIdentityClient) {
			client.pod.Spec.Containers[1].EnvFrom = []corev1.EnvFromSource{{Prefix: "UNEXPECTED_"}}
		}, service.ErrEvidenceIsolation},
		{"installer environment injected", func(client *evidenceIdentityClient) {
			client.pod.Spec.InitContainers[0].Env = []corev1.EnvVar{{Name: "UNEXPECTED", Value: "1"}}
		}, service.ErrEvidenceIsolation},
		{"observer probe injected", func(client *evidenceIdentityClient) {
			client.pod.Spec.Containers[1].LivenessProbe = &corev1.Probe{}
		}, service.ErrEvidenceIsolation},
		{"trust bundle replaced", func(client *evidenceIdentityClient) {
			client.pod.Spec.Volumes[5].ConfigMap.Name = "different-trust"
		}, service.ErrEvidenceIsolation},
		{"token projection replaced", func(client *evidenceIdentityClient) {
			client.pod.Spec.Volumes[3].Projected.Sources[0].ServiceAccountToken.Audience = workspaceHelperPrepareAudience
		}, service.ErrEvidenceIsolation},
		{"credential defaulting", func(client *evidenceIdentityClient) {
			mode, expiry := int32(0644), int64(3600)
			client.pod.Spec.Volumes[3].Projected.DefaultMode = &mode
			client.pod.Spec.Volumes[3].Projected.Sources[0].ServiceAccountToken.ExpirationSeconds = &expiry
			client.pod.Spec.Volumes[5].ConfigMap.DefaultMode = &mode
		}, nil},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			client := &evidenceIdentityClient{fakeWorkloadIdentityClient: fakeWorkloadIdentityClient{pod: pod.DeepCopy(), review: validTokenReview()}, job: job.DeepCopy()}
			client.review.Status.Audiences = []string{"coyote-ci-evidence-launch"}
			scenario.mutate(client)
			base, err := NewWorkloadIdentityVerifierWithClient(client, "coyote-workspace-helper", "ci")
			if err != nil {
				t.Fatal(err)
			}
			verifier := EvidenceIdentityVerifier{Workloads: base, Evidence: preparedEvidenceFixture(t, step, config)}
			identity, runtime, err := verifier.VerifyEvidence(t.Context(), "projected", "job-1", "pod-1", domain.WorkspaceHelperRoleEvidenceLaunch, false)
			if !errors.Is(err, scenario.want) {
				t.Fatalf("identity=%+v runtime=%+v error=%v want %v", identity, runtime, err, scenario.want)
			}
			if err == nil && (runtime.InstanceID != "job-uid/pod-1/containerd://original" || runtime.LauncherArgsDigest != domain.ExecutionLauncherArgsDigest(job.Spec.Template.Spec.Containers[0].Args) || identity.Namespace != "ci") {
				t.Fatalf("incomplete identity: %+v %+v", identity, runtime)
			}
		})
	}
}

func TestEvidenceIdentityUsesAttemptTrust(t *testing.T) {
	step := workersvc.WorkerRunnableStep{JobID: "job-1", ClaimToken: "claim", Command: "sh"}
	config := EvidenceJobConfig{WorkerImage: "worker@sha256:" + strings.Repeat("a", 64), ServiceAccount: "coyote-workspace-helper", HTTPSOrigin: "https://coyote.internal", CAConfigMap: "evidence-trust"}
	job := renderEvidenceJob("ci", step, config)
	job.UID = "job-uid"
	pod := validHelperPod()
	pod.Spec = *job.Spec.Template.Spec.DeepCopy()
	pod.Annotations = job.Spec.Template.DeepCopy().Annotations
	client := &evidenceIdentityClient{fakeWorkloadIdentityClient: fakeWorkloadIdentityClient{pod: pod, review: validTokenReview()}, job: job}
	audience, audienceErr := workspaceHelperAudience(domain.WorkspaceHelperRoleEvidencePrepare)
	if audienceErr != nil {
		t.Fatal(audienceErr)
	}
	client.review.Status.Audiences = []string{audience}
	base, err := NewWorkloadIdentityVerifierWithClient(client, config.ServiceAccount, "ci")
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name   string
		mutate func(*controllerEvidenceFixture)
		want   error
	}{
		{"persisted digest", func(*controllerEvidenceFixture) {}, nil},
		{"different admitted digest", func(fixture *controllerEvidenceFixture) {
			fixture.state.Evidence.Descriptor.KubernetesTrust.WorkerImage = "worker@sha256:" + strings.Repeat("b", 64)
		}, service.ErrEvidenceIsolation},
		{"missing attempt", func(fixture *controllerEvidenceFixture) { fixture.state.Evidence.ExecutionJobID = "other" }, ErrWorkloadIdentityUnauthorized},
		{"missing trust", func(fixture *controllerEvidenceFixture) {
			fixture.state.Evidence.Descriptor.KubernetesTrust = domain.ExecutionEvidenceKubernetesTrust{}
		}, ErrWorkloadIdentityUnauthorized},
		{"unavailable ledger", func(fixture *controllerEvidenceFixture) { fixture.readErr = errors.New("unavailable") }, service.ErrResourceEvidenceUnavailable},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := preparedEvidenceFixture(t, step, config)
			scenario.mutate(fixture)
			verifier := EvidenceIdentityVerifier{Workloads: base, Evidence: fixture}
			if _, _, verifyErr := verifier.VerifyEvidence(t.Context(), "projected", step.JobID, "pod-1", domain.WorkspaceHelperRoleEvidencePrepare, false); !errors.Is(verifyErr, scenario.want) {
				t.Fatalf("got %v, want %v", verifyErr, scenario.want)
			}
		})
	}
}

func TestAdmittedEvidencePreparationAndPublicationDrain(t *testing.T) {
	step := workersvc.WorkerRunnableStep{JobID: "job-1", ClaimToken: "claim", Command: "sh", Image: "golang:1.27.1", WorkingDir: "src", TimeoutSeconds: 30,
		Cache: &domain.StepCacheConfig{Preset: "go", ComponentPolicies: map[string]domain.CachePolicy{"go-module": domain.CachePolicyPull}}}
	config := EvidenceJobConfig{WorkerImage: "managed:version", ServiceAccount: "coyote-workspace-helper", HTTPSOrigin: "https://coyote.internal",
		WorkspaceEnabled: true, CacheEnabled: true, CommandTimeoutEnabled: true, CAConfigMap: "evidence-trust"}
	repo := &evidenceJobRepository{}
	job, err := PrepareEvidenceJob(t.Context(), repo, "ci", step, config)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []domain.ExecutionEvidenceOperation{domain.EvidenceTimeoutPrepare, domain.EvidenceWorkspacePrepare, domain.EvidenceWorkspacePublish,
		domain.EvidenceCacheRestore.ForCacheComponent("go-module"), domain.EvidenceCacheRestore.ForCacheComponent("go-build"), domain.EvidenceCacheSave.ForCacheComponent("go-build")} {
		if repo.descriptor.Operations[operation] == "" {
			t.Fatalf("renderer did not freeze %s", operation)
		}
	}
	job.UID = "job-uid"
	pod := validHelperPod()
	pod.Spec = *job.Spec.Template.Spec.DeepCopy()
	pod.Annotations = job.Spec.Template.DeepCopy().Annotations
	if err = validateEvidencePodLayout(pod, step.JobID, config); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name   string
		mutate func(*corev1.Pod)
	}{
		{"working directory", func(pod *corev1.Pod) { pod.Spec.Containers[0].WorkingDir = "/workspace/other" }},
		{"workspace helper swap", func(pod *corev1.Pod) {
			pod.Spec.InitContainers[1], pod.Spec.InitContainers[2] = pod.Spec.InitContainers[2], pod.Spec.InitContainers[1]
		}},
		{"cache helper environment", func(pod *corev1.Pod) { pod.Spec.InitContainers[2].Env = nil }},
		{"cache subpath", func(pod *corev1.Pod) { pod.Spec.Containers[0].VolumeMounts[3].SubPath = "other" }},
		{"observer writes cache", func(pod *corev1.Pod) {
			for index := range pod.Spec.Containers[1].VolumeMounts {
				if pod.Spec.Containers[1].VolumeMounts[index].Name == "cache" {
					pod.Spec.Containers[1].VolumeMounts[index].ReadOnly = false
				}
			}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			drift := pod.DeepCopy()
			scenario.mutate(drift)
			if layoutErr := validateEvidencePodLayout(drift, step.JobID, config); !errors.Is(layoutErr, errIncompatibleEvidencePod) {
				t.Fatalf("mutated layout accepted: %v", layoutErr)
			}
		})
	}
	client := &evidenceIdentityClient{fakeWorkloadIdentityClient: fakeWorkloadIdentityClient{pod: pod, review: validTokenReview()}, job: job}
	base, err := NewWorkloadIdentityVerifierWithClient(client, config.ServiceAccount, "ci")
	if err != nil {
		t.Fatal(err)
	}
	verifier := EvidenceIdentityVerifier{Workloads: base, Evidence: preparedEvidenceFixture(t, step, config)}
	audience, audienceErr := workspaceHelperAudience(domain.WorkspaceHelperRoleEvidencePrepare)
	if audienceErr != nil {
		t.Fatal(audienceErr)
	}
	client.review.Status.Audiences = []string{audience}
	identity, runtime, err := verifier.VerifyEvidence(t.Context(), "projected", step.JobID, "pod-1", domain.WorkspaceHelperRoleEvidencePrepare, false)
	if err != nil || runtime.LauncherArgsDigest != repo.descriptor.LauncherArgsDigest || runtime.InstanceID != "" {
		t.Fatalf("admitted init runtime was not bound to plan: %+v, %v", runtime, err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}}
	if _, startErr := verifier.CheckEvidencePreparation(t.Context(), identity, true, nil); !errors.Is(startErr, service.ErrResourceEvidenceUnavailable) {
		t.Fatalf("disrupted Pod obtained preparation authority: %v", startErr)
	}
	pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "build", ContainerID: "containerd://original", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}
	if _, startErr := verifier.CheckEvidencePostCommand(t.Context(), identity, true, nil); !errors.Is(startErr, ErrWorkloadIdentityUnauthorized) {
		t.Fatalf("terminating Pod started a new publication: %v", startErr)
	}
	if drained, drainErr := verifier.CheckEvidencePostCommand(t.Context(), identity, false, nil); drainErr != nil || drained.InstanceID != "job-uid/pod-1/containerd://original" {
		t.Fatalf("original runtime failed to drain: %+v, %v", drained, drainErr)
	}
	pod.Status.ContainerStatuses = nil
	if _, drainErr := verifier.CheckEvidencePostCommand(t.Context(), identity, false, nil); !errors.Is(drainErr, service.ErrResourceEvidenceUnavailable) {
		t.Fatalf("runtime without original container ID could drain: %v", drainErr)
	}
}

func TestExecutionArtifactPodCredentialIsObserverOnly(t *testing.T) {
	step := workersvc.WorkerRunnableStep{JobID: "job-1", ClaimToken: "claim", Command: "sh", Image: "golang:1.27.1"}
	config := EvidenceJobConfig{WorkerImage: "managed:version", ServiceAccount: "coyote-workspace-helper", HTTPSOrigin: "https://coyote.internal", ArtifactEnabled: true}
	repo := &evidenceJobRepository{}
	job, err := PrepareEvidenceJob(t.Context(), repo, "ci", step, config)
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.descriptor.Operations) != 1 || repo.descriptor.Operations[domain.EvidenceArtifactCollect] != domain.EvidenceConditional {
		t.Fatalf("unexpected artifact-only operations: %+v", repo.descriptor.Operations)
	}
	role := domain.WorkspaceHelperRoleEvidenceArtifact
	audience, audienceErr := workspaceHelperAudience(role)
	if audienceErr != nil || audience == "" {
		t.Fatal(audience, audienceErr)
	}
	pod := validHelperPod()
	pod.Spec = *job.Spec.Template.Spec.DeepCopy()
	pod.Annotations = job.Spec.Template.DeepCopy().Annotations
	volumeName := ""
	for _, volume := range pod.Spec.Volumes {
		if volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if source.ServiceAccountToken != nil && source.ServiceAccountToken.Audience == audience {
				volumeName = volume.Name
			}
		}
	}
	if volumeName == "" {
		t.Fatal("artifact role token not projected")
	}
	observer := &pod.Spec.Containers[1]
	var roleMount corev1.VolumeMount
	var workspaceIndex = -1
	for index, mount := range observer.VolumeMounts {
		if mount.Name == volumeName {
			roleMount = mount
		}
		if mount.Name == "workspace" && mount.MountPath == "/workspace" && mount.ReadOnly {
			workspaceIndex = index
		}
	}
	if roleMount.Name == "" || !roleMount.ReadOnly || workspaceIndex < 0 {
		t.Fatal("observer lacks read-only artifact authority or workspace")
	}
	for _, container := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers[0]) {
		for _, mount := range container.VolumeMounts {
			if mount.Name == volumeName {
				t.Fatalf("artifact credential leaked to %s", container.Name)
			}
		}
	}
	if layoutErr := validateEvidencePodLayout(pod, step.JobID, config); layoutErr != nil {
		t.Fatal(layoutErr)
	}
	observer.VolumeMounts[workspaceIndex].ReadOnly = false
	if layoutErr := validateEvidencePodLayout(pod, step.JobID, config); !errors.Is(layoutErr, errIncompatibleEvidencePod) {
		t.Fatalf("writable artifact scanner mount accepted: %v", layoutErr)
	}
	observer.VolumeMounts[workspaceIndex].ReadOnly = true
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, roleMount)
	if layoutErr := validateEvidencePodLayout(pod, step.JobID, config); !errors.Is(layoutErr, errIncompatibleEvidencePod) {
		t.Fatalf("build artifact credential accepted: %v", layoutErr)
	}
}

func TestExecutionEvidenceLaunchAvailability(t *testing.T) {
	for _, scenario := range []struct {
		name string
		want error
	}{
		{name: "deleting pod", want: ErrWorkloadIdentityUnauthorized},
		{name: "deleting job", want: ErrWorkloadIdentityUnauthorized},
		{name: "disruption target", want: service.ErrResourceEvidenceUnavailable},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			step := workersvc.WorkerRunnableStep{JobID: uuid.NewString(), ClaimToken: "claim", Command: "sh", Args: []string{"-c", "exit 0"}}
			config := EvidenceJobConfig{WorkerImage: "managed:version", ServiceAccount: "coyote-workspace-helper", HTTPSOrigin: "https://coyote.internal"}
			repo := &evidenceJobRepository{grant: &domain.ExecutionLaunchGrant{RuntimeInstanceID: "job-uid/pod-1/containerd://original"}}
			job, err := PrepareEvidenceJob(t.Context(), repo, "ci", step, config)
			if err != nil {
				t.Fatal(err)
			}
			job.UID = "job-uid"
			pod := validHelperPod()
			pod.Spec = *job.Spec.Template.Spec.DeepCopy()
			pod.Labels["coyote-ci.io/execution-job-id"] = step.JobID
			pod.OwnerReferences[0].Name = job.Name
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "build", ContainerID: "containerd://original", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			client := &evidenceIdentityClient{fakeWorkloadIdentityClient: fakeWorkloadIdentityClient{pod: pod, review: validTokenReview()}, job: job}
			base, err := NewWorkloadIdentityVerifierWithClient(client, config.ServiceAccount, "ci")
			if err != nil {
				t.Fatal(err)
			}
			lease := time.Now().Add(time.Hour)
			jobs := &evidenceActiveJob{job: domain.ExecutionJob{ID: step.JobID, Status: domain.ExecutionJobStatusRunning, ClaimToken: &step.ClaimToken, ClaimExpiresAt: &lease}}
			caps, err := service.NewWorkspaceHelperCapabilityService(jobs, memory.NewBuildRepository(), base, strings.Repeat("z", 32))
			if err != nil {
				t.Fatal(err)
			}
			authority, err := service.NewExecutionEvidenceService(caps, EvidenceIdentityVerifier{Workloads: base, Evidence: repo}, repo)
			if err != nil {
				t.Fatal(err)
			}
			exchange := func(role domain.WorkspaceHelperRole, renewObservation bool) (string, error) {
				audience, _ := workspaceHelperAudience(role)
				client.review.Status.Audiences = []string{audience}
				return authority.Exchange(t.Context(), "projected", step.JobID, "pod-1", role, renewObservation)
			}
			originalArgs, templateArgs := pod.Spec.Containers[0].Args, job.Spec.Template.Spec.Containers[0].Args
			rewritten := []string{"0", "sh", "-c", "exit 42"}
			pod.Spec.Containers[0].Args, job.Spec.Template.Spec.Containers[0].Args = rewritten, rewritten
			if _, exchangeErr := exchange(domain.WorkspaceHelperRoleEvidenceLaunch, false); !errors.Is(exchangeErr, repository.ErrWorkloadDenied) {
				t.Fatalf("rewritten command authorized by matching live Job template: %v", exchangeErr)
			}
			pod.Spec.Containers[0].Args, job.Spec.Template.Spec.Containers[0].Args = originalArgs, templateArgs
			launch, err := exchange(domain.WorkspaceHelperRoleEvidenceLaunch, false)
			if err != nil {
				t.Fatal(err)
			}
			pod.Spec.Containers[0].Args = append([]string{"90"}, originalArgs[1:]...)
			if _, exchangeErr := exchange(domain.WorkspaceHelperRoleEvidenceObserve, false); !errors.Is(exchangeErr, service.ErrEvidenceIsolation) {
				t.Fatalf("admitted timeout rewrite authorized observer handoff after durable grant: %v", exchangeErr)
			}
			pod.Spec.Containers[0].Args = originalArgs
			observer, err := exchange(domain.WorkspaceHelperRoleEvidenceObserve, false)
			if err != nil {
				t.Fatal(err)
			}
			deleting := metav1.Now()
			switch scenario.name {
			case "deleting pod":
				pod.DeletionTimestamp = &deleting
			case "deleting job":
				job.DeletionTimestamp = &deleting
			case "disruption target":
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}}
			}
			if _, exchangeErr := exchange(domain.WorkspaceHelperRoleEvidenceObserve, false); !errors.Is(exchangeErr, scenario.want) {
				t.Fatalf("observer handoff after durable grant: got %v, want %v", exchangeErr, scenario.want)
			}
			if _, exchangeErr := exchange(domain.WorkspaceHelperRoleEvidenceLaunch, true); !errors.Is(exchangeErr, scenario.want) {
				t.Fatalf("launch capability exchange: got %v, want %v", exchangeErr, scenario.want)
			}
			if _, grantErr := authority.GrantLaunch(t.Context(), launch, uuid.NewString()); !errors.Is(grantErr, scenario.want) {
				t.Fatalf("grant with existing capability: got %v, want %v", grantErr, scenario.want)
			}
			if scenario.name != "disruption target" {
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 143}}
			}
			refreshed, err := exchange(domain.WorkspaceHelperRoleEvidenceObserve, true)
			if err != nil {
				t.Fatalf("authorized terminating workload could not exchange: %v", err)
			}
			client.review.Status.Authenticated = false
			if _, exchangeErr := exchange(domain.WorkspaceHelperRoleEvidenceObserve, true); !errors.Is(exchangeErr, ErrWorkloadIdentityUnauthorized) {
				t.Fatalf("unauthenticated terminating workload obtained a capability: %v", exchangeErr)
			}
			fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandSignaled, Signal: 15, ObservedAt: time.Now().UTC()}
			for _, token := range []string{observer, refreshed} {
				if reportErr := authority.ReportObservation(t.Context(), token, fact); reportErr != nil {
					t.Fatalf("bound workload could not report during deletion: %v", reportErr)
				}
			}
			pod.Status.ContainerStatuses[0].ContainerID = "containerd://replacement"
			if reportErr := authority.ReportObservation(t.Context(), observer, fact); !errors.Is(reportErr, repository.ErrWorkloadDenied) {
				t.Fatalf("replacement runtime could report: %v", reportErr)
			}
			pod.Status.ContainerStatuses[0].ContainerID = "containerd://original"
			pod.UID = "replacement-pod"
			if reportErr := authority.ReportObservation(t.Context(), observer, fact); !errors.Is(reportErr, ErrWorkloadIdentityUnauthorized) {
				t.Fatalf("replacement Pod could report: %v", reportErr)
			}
			if len(repo.reports) != 2 || repo.reports[0].Fact != fact || repo.reports[0].Workload.RuntimeInstanceID != repo.grant.RuntimeInstanceID ||
				repo.reports[0].Producer != repository.EvidenceRuntimeObserver || repo.reports[0].Claim.ClaimDigest != domain.ExecutionJobClaimDigest(step.ClaimToken) {
				t.Fatalf("unexpected persistence requests: %+v", repo.reports)
			}
			pod.UID = "pod-1"
			client.review.Status.Authenticated = true
			if scenario.name == "disruption target" {
				pod.Status.Conditions[0].Status = corev1.ConditionFalse
				if _, exchangeErr := exchange(domain.WorkspaceHelperRoleEvidenceObserve, false); exchangeErr != nil {
					t.Fatalf("handoff stayed blocked after disruption cleared: %v", exchangeErr)
				}
			}
			client.review.Status.Audiences = []string{workspaceHelperPrepareAudience}
			if _, legacyErr := base.VerifyWorkspaceHelper(t.Context(), "projected", step.JobID, "pod-1", domain.WorkspaceHelperRolePrepare); legacyErr != nil {
				t.Fatalf("legacy TokenReview-backed identity verification changed: %v", legacyErr)
			}
		})
	}
}

func TestRecordEvidenceInterruptionUsesBoundRuntime(t *testing.T) {
	claim := repository.ExecutionEvidenceClaim{JobID: "job-1", ClaimDigest: "active"}
	workload := repository.ExecutionEvidenceWorkload{Binding: repository.WorkloadBinding{Namespace: "ci", JobUID: "job-uid", PodUID: "pod-1"},
		RuntimeInstanceID: "job-uid/pod-1/containerd://original", LaunchDigest: "launch-digest"}
	for _, scenario := range []struct {
		name      string
		podReason string
		jobReason string
		mutate    func(*corev1.Pod)
		want      domain.ExecutionInterruptionReason
		failure   error
	}{
		{name: "active deadline", jobReason: "DeadlineExceeded", want: domain.EvidenceJobDeadline},
		{name: "eviction", podReason: "Evicted", want: domain.EvidencePodEviction},
		{name: "preemption", podReason: "Preempted", want: domain.EvidencePreempted},
		{name: "node loss", podReason: "NodeLost", want: domain.EvidenceNodeLoss},
		{name: "generic failure not attributed", jobReason: "BackoffLimitExceeded"},
		{name: "replaced", podReason: "Evicted", mutate: func(pod *corev1.Pod) { pod.UID = "other" }, failure: repository.ErrWorkloadDenied},
		{name: "wrong owner", podReason: "Evicted", mutate: func(pod *corev1.Pod) { pod.OwnerReferences[0].UID = "other" }, failure: repository.ErrWorkloadDenied},
		{name: "new runtime", podReason: "Evicted", mutate: func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].RestartCount++ }, failure: repository.ErrWorkloadDenied},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName(claim.JobID), Namespace: "ci", UID: "job-uid"}}
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: scenario.jobReason}}
			pod := validHelperPod()
			pod.Annotations[executionClaimDigestAnnotation] = workload.LaunchDigest
			pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: scenario.podReason, ContainerStatuses: []corev1.ContainerStatus{{Name: "build", ContainerID: "containerd://original"}}}
			if scenario.mutate != nil {
				scenario.mutate(pod)
			}
			repo := &evidenceJobRepository{}
			observedAt := time.Now().UTC()
			recorded, err := RecordEvidenceInterruption(t.Context(), repo, claim, workload, job, pod, observedAt)
			if !errors.Is(err, scenario.failure) || recorded != (scenario.want != "") {
				t.Fatalf("recorded=%t error=%v want reason=%q error=%v", recorded, err, scenario.want, scenario.failure)
			}
			if !recorded {
				if len(repo.reports) != 0 {
					t.Fatal("recorded interruption for an unconfirmed or foreign runtime")
				}
				return
			}
			want := domain.ExecutionEvidenceFact{Kind: domain.EvidenceRuntimeInterrupted, ObservedAt: observedAt, Interruption: scenario.want}
			if len(repo.reports) != 1 || repo.reports[0] != (repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceController, Fact: want}) || !want.Valid() {
				t.Fatalf("wrong interruption report: %+v", repo.reports)
			}
		})
	}
}

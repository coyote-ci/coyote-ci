package kubernetes

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	workersvc "github.com/coyote-ci/coyote-ci/backend/internal/service/worker"
	"github.com/google/uuid"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
	return domain.ExecutionAttemptEvidence{Descriptor: repo.descriptor, Launch: repo.grant}, nil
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
			verifier := EvidenceIdentityVerifier{Workloads: base, Config: config}
			identity, runtime, err := verifier.VerifyEvidence(t.Context(), "projected", "job-1", "pod-1", domain.WorkspaceHelperRoleEvidenceLaunch)
			if !errors.Is(err, scenario.want) {
				t.Fatalf("identity=%+v runtime=%q error=%v want %v", identity, runtime, err, scenario.want)
			}
			if err == nil && (runtime != "job-uid/pod-1/containerd://original" || identity.Namespace != "ci") {
				t.Fatalf("incomplete identity: %+v %s", identity, runtime)
			}
		})
	}
}

func TestExecutionEvidenceTerminatingWorkload(t *testing.T) {
	for _, target := range []string{"pod", "job"} {
		t.Run(target, func(t *testing.T) {
			step := workersvc.WorkerRunnableStep{JobID: uuid.NewString(), ClaimToken: "claim", Command: "sh"}
			config := EvidenceJobConfig{WorkerImage: "managed:version", ServiceAccount: "coyote-workspace-helper", HTTPSOrigin: "https://coyote.internal"}
			job := renderEvidenceJob("ci", step, config)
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
			repo := &evidenceJobRepository{descriptor: domain.ExecutionEvidenceDescriptor{ProtocolVersion: 1, Backend: domain.EvidenceBackendKubernetes},
				grant: &domain.ExecutionLaunchGrant{RuntimeInstanceID: "job-uid/pod-1/containerd://original"}}
			authority, err := service.NewExecutionEvidenceService(caps, EvidenceIdentityVerifier{Workloads: base, Config: config}, repo)
			if err != nil {
				t.Fatal(err)
			}
			exchange := func(role domain.WorkspaceHelperRole) (string, error) {
				audience, _ := workspaceHelperAudience(role)
				client.review.Status.Audiences = []string{audience}
				return authority.Exchange(t.Context(), "projected", step.JobID, "pod-1", role)
			}
			launch, err := exchange(domain.WorkspaceHelperRoleEvidenceLaunch)
			if err != nil {
				t.Fatal(err)
			}
			observer, err := exchange(domain.WorkspaceHelperRoleEvidenceObserve)
			if err != nil {
				t.Fatal(err)
			}
			deleting := metav1.Now()
			if target == "pod" {
				pod.DeletionTimestamp = &deleting
			} else {
				job.DeletionTimestamp = &deleting
			}
			if _, exchangeErr := exchange(domain.WorkspaceHelperRoleEvidenceLaunch); !errors.Is(exchangeErr, ErrWorkloadIdentityUnauthorized) {
				t.Fatalf("terminating %s obtained launch capability: %v", target, exchangeErr)
			}
			if _, grantErr := authority.GrantLaunch(t.Context(), launch, uuid.NewString()); !errors.Is(grantErr, ErrWorkloadIdentityUnauthorized) {
				t.Fatalf("existing capability authorized launch on terminating %s: %v", target, grantErr)
			}
			pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 143}}
			refreshed, err := exchange(domain.WorkspaceHelperRoleEvidenceObserve)
			if err != nil {
				t.Fatalf("authorized terminating workload could not exchange: %v", err)
			}
			client.review.Status.Authenticated = false
			if _, exchangeErr := exchange(domain.WorkspaceHelperRoleEvidenceObserve); !errors.Is(exchangeErr, ErrWorkloadIdentityUnauthorized) {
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

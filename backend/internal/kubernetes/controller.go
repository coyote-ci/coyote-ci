// Package kubernetes provides the asynchronous Kubernetes execution backend.
package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	cachepkg "github.com/coyote-ci/coyote-ci/backend/internal/cache"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/logs"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
	workersvc "github.com/coyote-ci/coyote-ci/backend/internal/service/worker"
	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
)

const (
	managedByLabel                = "app.kubernetes.io/managed-by"
	terminalLogChunkSize          = 32 * 1024
	cancellationCleanupInterval   = 30 * time.Second
	profileEvidenceGracePeriod    = 5 * time.Minute
	workspaceHelperTokenPath      = "/var/run/secrets/coyote/workspace/token"
	workspaceKubernetesTokenDir   = "/var/run/secrets/kubernetes.io/serviceaccount"
	cacheHelperRoot               = "/coyote-cache"
	cacheHelperStateRoot          = "/coyote-cache-state"
	buildEphemeralStorageRequest  = "3Gi"
	buildEphemeralStorageLimit    = "8Gi"
	buildCPURequest               = "2"
	buildCPULimit                 = "2"
	buildMemoryRequest            = "4Gi"
	buildMemoryLimit              = "4Gi"
	helperEphemeralStorageRequest = "1Gi"
	helperEphemeralStorageLimit   = "4Gi"
	jobLifecycleAllowanceSeconds  = 15 * 60
	commandTimeoutToolsVolume     = "command-timeout-tools"
	commandTimeoutToolsPath       = "/coyote-tools/worker"
)

type WorkspaceHelperConfig struct {
	Image                  string
	InternalAPIURL         string
	ServiceAccountName     string
	CacheEnabled           bool
	ArtifactCollectEnabled bool
}

type Client interface {
	GetJob(context.Context, string, string) (*batchv1.Job, error)
	CreateJob(context.Context, string, *batchv1.Job) (*batchv1.Job, error)
	DeleteJob(context.Context, string, string, string) error
	ListJobs(context.Context, string, string) ([]batchv1.Job, error)
	ListPods(context.Context, string, string) ([]corev1.Pod, error)
	GetPodLogs(context.Context, string, string, string) (io.ReadCloser, error)
}

type executionService interface {
	AuthorizeFreshLaunch(context.Context, workersvc.WorkerRunnableStep) error
	ClaimRunnableStep(context.Context) (workersvc.WorkerRunnableStep, bool, error)
	ValidateKubernetesRunnableStep(context.Context, workersvc.WorkerRunnableStep) error
	RenewRunnableStepLease(context.Context, workersvc.WorkerRunnableStep) (bool, error)
	GetExecutionJob(context.Context, string) (domain.ExecutionJob, error)
	UpdateRunnableStepTiming(context.Context, workersvc.WorkerRunnableStep, domain.ExecutionTiming) (bool, error)
	CompleteKubernetesRunnableStep(context.Context, workersvc.WorkerRunnableStep, runner.RunStepResult) (repository.StepCompletionOutcome, error)
}

type freshLaunchError struct{ error }

func (err freshLaunchError) Unwrap() error { return err.error }

type imageBuildController interface {
	ReconcileClaimed(context.Context, workersvc.WorkerRunnableStep) (bool, error)
}

type workloadObservation struct {
	jobUID          string
	podUID          string
	buildStarted    bool
	buildTerminated bool
}

type Controller struct {
	client                      Client
	service                     executionService
	logSink                     logs.LogSink
	namespace                   string
	workspacePublicationEnabled bool
	workspaceHelper             WorkspaceHelperConfig
	evidenceJobs                *EvidenceJobConfig
	evidenceAdmission           bool
	evidenceActive              map[string]*evidenceProgress
	pendingEvidenceCleanup      map[string]string
	testStepNodeNames           []string
	maxInFlightJobs             int
	active                      map[string]*workersvc.WorkerRunnableStep
	activeImageBuilds           map[string]*workersvc.WorkerRunnableStep
	imageBuildController        imageBuildController
	terminalLogsPersisted       map[string]bool
	evidenceUnavailableSince    map[string]time.Time
	observedWorkloads           map[string]workloadObservation
	lastCancellationCleanupAt   time.Time
	now                         func() time.Time
}

func (c *Controller) WithImageBuildController(controller imageBuildController) *Controller {
	c.imageBuildController = controller
	return c
}

func NewController(client Client, service executionService, logSink logs.LogSink, namespace string) *Controller {
	return &Controller{client: client, service: service, logSink: logSink, namespace: defaultNamespace(namespace), maxInFlightJobs: 1, active: map[string]*workersvc.WorkerRunnableStep{}, activeImageBuilds: map[string]*workersvc.WorkerRunnableStep{}, evidenceActive: map[string]*evidenceProgress{}, terminalLogsPersisted: map[string]bool{}, evidenceUnavailableSince: map[string]time.Time{}, observedWorkloads: map[string]workloadObservation{}, now: func() time.Time { return time.Now().UTC() }}
}

func (c *Controller) WithEvidenceJobs(config EvidenceJobConfig, admit bool) *Controller {
	c.evidenceJobs = &config
	c.evidenceAdmission = admit
	return c
}

func (c *Controller) WithMaxInFlightJobs(maxInFlightJobs int) *Controller {
	if maxInFlightJobs < 1 {
		maxInFlightJobs = 1
	}
	c.maxInFlightJobs = maxInFlightJobs
	return c
}

// WithWorkspacePublicationEnabled prevents this initial backend from bypassing
// the durable workspace publication requirement used by Docker execution.
func (c *Controller) WithWorkspacePublicationEnabled(enabled bool) *Controller {
	c.workspacePublicationEnabled = enabled
	return c
}

func (c *Controller) WithWorkspaceHelper(config WorkspaceHelperConfig) *Controller {
	c.workspaceHelper = config
	c.workspacePublicationEnabled = true
	return c
}

// WithTestStepNodeNames pins sequential steps to Kubernetes nodes for local integration testing.
func (c *Controller) WithTestStepNodeNames(names []string) *Controller {
	c.testStepNodeNames = c.testStepNodeNames[:0]
	for _, name := range names {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			c.testStepNodeNames = append(c.testStepNodeNames, trimmed)
		}
	}
	return c
}

func (c *Controller) Reconcile(ctx context.Context) error {
	var reconcileErrors []error
	if cleanupErr := c.retryEvidenceCleanup(ctx); cleanupErr != nil {
		reconcileErrors = append(reconcileErrors, cleanupErr)
	}
	for _, step := range c.activeSteps() {
		if err := c.reconcileActive(ctx, step); err != nil {
			reconcileErrors = append(reconcileErrors, err)
		}
	}
	for _, step := range c.activeImageBuildSteps() {
		stillActive, err := c.imageBuildController.ReconcileClaimed(ctx, step)
		if !stillActive {
			delete(c.activeImageBuilds, step.JobID)
		}
		if err != nil {
			reconcileErrors = append(reconcileErrors, err)
		}
	}

	if cleanupErr := c.cleanupCanceledJobsIfDue(ctx); cleanupErr != nil {
		reconcileErrors = append(reconcileErrors, cleanupErr)
	}
	claim := c.service.ClaimRunnableStep
	if evidenceClaimer, ok := c.service.(interface {
		ClaimKubernetesRunnableStep(context.Context) (workersvc.WorkerRunnableStep, bool, error)
	}); ok && c.evidenceJobs != nil {
		claim = evidenceClaimer.ClaimKubernetesRunnableStep
	}
	for c.inFlightCount() < c.maxInFlightJobs {
		step, found, err := claim(ctx)
		if err != nil {
			reconcileErrors = append(reconcileErrors, err)
			break
		}
		if !found {
			break
		}
		if err := c.reconcileClaimed(ctx, step); err != nil {
			reconcileErrors = append(reconcileErrors, err)
			break
		}
	}
	return errors.Join(reconcileErrors...)
}

func (c *Controller) reconcileClaimed(ctx context.Context, step workersvc.WorkerRunnableStep) error {
	freshEvidence := !step.EvidenceBacked && step.FreshClaim && c.evidenceAdmission && step.ExecutionKind != domain.ExecutionKindImageBuild
	if step.EvidenceBacked || freshEvidence {
		step.EvidenceBacked = true
		c.active[step.JobID] = &step
		c.evidenceActive[step.JobID] = &evidenceProgress{canPrepare: freshEvidence}
		return c.reconcileEvidence(ctx, step)
	}
	if step.Resources != nil && (!step.Resources.Valid() || step.ExecutionKind == domain.ExecutionKindImageBuild) {
		return c.complete(ctx, step, runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: "invalid resource profile or unsupported execution kind", StartedAt: c.now(), FinishedAt: c.now()})
	}
	if step.ExecutionKind == domain.ExecutionKindImageBuild {
		if c.imageBuildController == nil {
			return c.complete(ctx, step, runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: "image build execution controller is not configured", StartedAt: c.now(), FinishedAt: c.now()})
		}
		c.activeImageBuilds[step.JobID] = &step
		stillActive, imageBuildErr := c.imageBuildController.ReconcileClaimed(ctx, step)
		if !stillActive {
			delete(c.activeImageBuilds, step.JobID)
		}
		return imageBuildErr
	}
	if c.workspacePublicationEnabled && (strings.TrimSpace(c.workspaceHelper.Image) == "" || strings.TrimSpace(c.workspaceHelper.InternalAPIURL) == "" || strings.TrimSpace(c.workspaceHelper.ServiceAccountName) == "") {
		return c.complete(ctx, step, runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: "kubernetes workspace helper configuration is incomplete", StartedAt: c.now(), FinishedAt: c.now()})
	}
	if step.TimeoutSeconds > 0 && strings.TrimSpace(c.workspaceHelper.Image) == "" {
		return c.complete(ctx, step, runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: "kubernetes command timeout requires a workspace helper image", StartedAt: c.now(), FinishedAt: c.now()})
	}
	if validationErr := c.service.ValidateKubernetesRunnableStep(ctx, step); validationErr != nil {
		if !workersvc.IsKubernetesExecutionCapabilityError(validationErr) {
			return validationErr
		}
		return c.complete(ctx, step, runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: validationErr.Error(), StartedAt: c.now(), FinishedAt: c.now()})
	}
	delete(c.observedWorkloads, step.JobID)
	c.active[step.JobID] = &step
	return c.reconcileActive(ctx, step)
}

func (c *Controller) inFlightCount() int {
	return len(c.active) + len(c.activeImageBuilds)
}

func (c *Controller) activeSteps() []workersvc.WorkerRunnableStep {
	steps := make([]workersvc.WorkerRunnableStep, 0, len(c.active))
	for _, step := range c.active {
		steps = append(steps, *step)
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i].JobID < steps[j].JobID })
	return steps
}

func (c *Controller) activeImageBuildSteps() []workersvc.WorkerRunnableStep {
	steps := make([]workersvc.WorkerRunnableStep, 0, len(c.activeImageBuilds))
	for _, step := range c.activeImageBuilds {
		steps = append(steps, *step)
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i].JobID < steps[j].JobID })
	return steps
}

func (c *Controller) reconcileActive(ctx context.Context, step workersvc.WorkerRunnableStep) error {
	if step.EvidenceBacked {
		return c.reconcileEvidence(ctx, step)
	}
	defer func() {
		if _, active := c.active[step.JobID]; !active {
			delete(c.evidenceUnavailableSince, step.JobID)
			delete(c.observedWorkloads, step.JobID)
		}
	}()
	durable, err := c.service.GetExecutionJob(ctx, step.JobID)
	if err != nil {
		logWorkloadLifecycle("ERROR", "k8s_reconcile_failed", step, nil, nil, observability.LifecycleValue("reason", "execution_job_lookup_failed"))
		return err
	}
	if durable.Status == domain.ExecutionJobStatusCanceled {
		delete(c.active, step.JobID)
		return c.deleteJob(ctx, jobName(step.JobID))
	}
	if domain.IsTerminalExecutionJobStatus(durable.Status) {
		if target := profileCleanupTarget(durable); target != nil {
			return c.cleanupActiveFailure(ctx, step, target)
		}
		delete(c.active, step.JobID)
		return nil
	}
	var target *domain.WorkloadCleanupTarget
	if durable.Timing != nil && durable.Timing.ObservedAllocation != nil {
		prior := durable.Timing.ObservedAllocation
		target = &domain.WorkloadCleanupTarget{JobUID: prior.JobUID, LaunchDigest: prior.LaunchDigest}
	}
	job, ensureErr := c.ensureJob(ctx, step)
	if ensureErr != nil {
		var launchErr freshLaunchError
		if errors.As(ensureErr, &launchErr) {
			switch {
			case errors.Is(launchErr, repository.ErrExecutionLaunchStaleClaim):
				delete(c.active, step.JobID)
				return nil
			case errors.Is(launchErr, repository.ErrSCMProjectAccessDenied):
				return c.complete(ctx, step, runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: repository.ErrSCMProjectAccessDenied.Error(), StartedAt: c.now(), FinishedAt: c.now()})
			default:
				return ensureErr
			}
		}
		if step.Resources != nil {
			return c.handleProfileEvidenceError(ctx, step, durable, target, fmt.Errorf("cannot obtain admitted Kubernetes Job: %w", errPodEvidenceUnavailable))
		}
		logWorkloadLifecycle("ERROR", "k8s_reconcile_failed", step, nil, nil, observability.LifecycleValue("reason", "ensure_job_failed"))
		return ensureErr
	}
	c.observeJob(step, job)
	var observed *corev1.Pod
	if step.Resources != nil {
		launchDigest := job.Spec.Template.Annotations[executionClaimDigestAnnotation]
		if target == nil && job.UID != "" && step.ClaimToken != "" && launchDigest == domain.ExecutionJobClaimDigest(step.ClaimToken) {
			target = &domain.WorkloadCleanupTarget{JobUID: string(job.UID), LaunchDigest: launchDigest}
		}
		pods, listErr := c.client.ListPods(ctx, c.namespace, labels.Set{"job-name": job.Name}.String())
		if listErr == nil && len(pods) == 1 && job.UID != "" && pods[0].UID != "" && pods[0].Namespace == c.namespace && metav1.IsControlledBy(&pods[0], job) && pods[0].Labels["coyote-ci.io/execution-job-id"] == step.JobID {
			observed = &pods[0]
		}
		evidenceErr := errPodEvidenceUnavailable
		if observed != nil {
			binder, ok := c.service.(interface {
				VerifyKubernetesWorkload(context.Context, workersvc.WorkerRunnableStep, repository.WorkloadBinding, string) error
			})
			if ok {
				binding := repository.WorkloadBinding{Namespace: c.namespace, JobUID: string(job.UID), PodUID: string(observed.UID)}
				bindErr := binder.VerifyKubernetesWorkload(ctx, step, binding, observed.Annotations[executionClaimDigestAnnotation])
				if durable.Timing != nil && durable.Timing.ObservedAllocation != nil {
					prior := durable.Timing.ObservedAllocation
					if prior.JobUID != binding.JobUID || prior.PodUID != binding.PodUID {
						bindErr = repository.ErrWorkloadDenied
					}
				}
				if bindErr == nil {
					if launchDigest != "" && launchDigest == observed.Annotations[executionClaimDigestAnnotation] {
						target = &domain.WorkloadCleanupTarget{JobUID: binding.JobUID, LaunchDigest: launchDigest}
					}
					evidenceErr = verifyPodResources(observed, step.Resources)
				} else if errors.Is(bindErr, repository.ErrWorkloadDenied) {
					evidenceErr = errors.New("observed Pod does not match the durable execution workload binding")
				}
			}
			for _, condition := range job.Status.Conditions {
				if evidenceErr == nil && condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue && (observed.Status.Phase != corev1.PodSucceeded || !buildContainerTerminated(*observed)) {
					evidenceErr = errPodEvidenceUnavailable
				}
			}
		}
		if evidenceErr == nil {
			timing := executionTiming(durable, job, observed)
			timing.ObservedAllocation = &domain.ObservedExecutionAllocation{LaunchDigest: observed.Annotations[executionClaimDigestAnnotation], JobUID: string(job.UID), PodUID: string(observed.UID), CPUMillis: step.Resources.CPUMillis, MemoryMiB: step.Resources.MemoryMiB, ObservedAt: c.now().UTC()}
			accepted, writeErr := c.service.UpdateRunnableStepTiming(ctx, step, timing)
			if writeErr != nil {
				evidenceErr = fmt.Errorf("persist admitted Pod observation: %w", errPodEvidenceUnavailable)
			} else if !accepted {
				delete(c.active, step.JobID)
				return nil
			} else {
				delete(c.evidenceUnavailableSince, step.JobID)
			}
		}
		if evidenceErr != nil {
			return c.handleProfileEvidenceError(ctx, step, durable, target, evidenceErr)
		}
	}
	if observed == nil {
		c.recordTiming(ctx, step, durable, job)
	} else {
		c.observePod(step, job, observed)
	}
	if terminal, result := c.terminalResult(ctx, job, step, observed); terminal {
		c.persistHelperDiagnosticLog(ctx, step, result)
		if result.WorkspacePrepareFailed {
			if sink, ok := c.logSink.(logs.WorkspacePrepareDiagnosticAppender); ok {
				logContext, cancel := context.WithTimeout(ctx, 3*time.Second)
				logErr := sink.AppendWorkspacePrepareDiagnostic(logContext, step.JobID, step.ClaimToken, result.Stderr, c.now())
				cancel()
				if logErr != nil {
					logWorkloadLifecycle("WARN", "k8s_log_persistence_failed", step, job, nil, observability.LifecycleValue("reason", "prepare_diagnostic_write_failed"))
				}
			}
		} else if logErr := c.collectTerminalLogs(ctx, step, job.Name); logErr != nil {
			logWorkloadLifecycle("WARN", "k8s_log_persistence_failed", step, job, nil, observability.LifecycleValue("reason", "terminal_log_collection_failed"))
		}
		return c.complete(ctx, step, result)
	}
	continued, renewErr := c.service.RenewRunnableStepLease(ctx, step)
	if renewErr != nil {
		logWorkloadLifecycle("DEBUG", "execution_lease_renewal_failed", step, job, nil, observability.LifecycleValue("reason", "lease_persist_failed"))
		return renewErr
	}
	if !continued {
		refreshed, refreshErr := c.service.GetExecutionJob(ctx, step.JobID)
		delete(c.active, step.JobID)
		if refreshErr != nil {
			return refreshErr
		}
		if refreshed.Status == domain.ExecutionJobStatusCanceled {
			return c.deleteJob(ctx, jobName(step.JobID))
		}
	}
	return nil
}

func (c *Controller) handleProfileEvidenceError(ctx context.Context, step workersvc.WorkerRunnableStep, durable domain.ExecutionJob, target *domain.WorkloadCleanupTarget, evidenceErr error) error {
	now := c.now().UTC()
	if errors.Is(evidenceErr, errPodEvidenceUnavailable) {
		var timing domain.ExecutionTiming
		if durable.Timing != nil {
			timing = *durable.Timing
		}
		since := timing.EvidenceUnavailableSince
		if since == nil {
			first, recorded := c.evidenceUnavailableSince[step.JobID]
			if !recorded {
				first = now
				c.evidenceUnavailableSince[step.JobID] = first
			}
			since = &first
			timing.EvidenceUnavailableSince = since
			accepted, writeErr := c.service.UpdateRunnableStepTiming(ctx, step, timing)
			if writeErr == nil && !accepted {
				delete(c.active, step.JobID)
				return nil
			}
		}
		if now.Before(since.Add(profileEvidenceGracePeriod)) {
			continued, renewErr := c.service.RenewRunnableStepLease(ctx, step)
			if !continued && renewErr == nil {
				delete(c.active, step.JobID)
			}
			return renewErr
		}
		logWorkloadLifecycle("ERROR", "k8s_reconcile_failed", step, nil, nil, observability.LifecycleValue("reason", "workload_evidence_unavailable"))
	} else {
		logWorkloadLifecycle("WARN", "k8s_workload_mismatch", step, nil, nil, observability.LifecycleValue("reason", "workload_verification_failed"))
	}
	started := durable.CreatedAt
	if durable.StartedAt != nil {
		started = *durable.StartedAt
	}
	return c.complete(ctx, step, runner.RunStepResult{CleanupTarget: target, Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: evidenceErr.Error(), StartedAt: started, FinishedAt: now})
}

func (c *Controller) recordTiming(ctx context.Context, step workersvc.WorkerRunnableStep, durable domain.ExecutionJob, job *batchv1.Job) {
	pods, err := c.client.ListPods(ctx, c.namespace, labels.Set{"job-name": job.Name}.String())
	if err != nil {
		return
	}
	var pod *corev1.Pod
	if len(pods) > 0 {
		selected := newestPod(pods)
		pod = &selected
		c.observePod(step, job, pod)
	}
	if _, updateErr := c.service.UpdateRunnableStepTiming(ctx, step, executionTiming(durable, job, pod)); updateErr != nil {
		logWorkloadLifecycle("DEBUG", "k8s_timing_write_failed", step, job, nil)
	}
}

func (c *Controller) ensureJob(ctx context.Context, step workersvc.WorkerRunnableStep) (*batchv1.Job, error) {
	name := jobName(step.JobID)
	job, err := c.client.GetJob(ctx, c.namespace, name)
	if err == nil {
		if !belongsToExecution(job, step.JobID) {
			return nil, fmt.Errorf("kubernetes job %s does not belong to execution job %s", name, step.JobID)
		}
		return job, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	if launchErr := c.service.AuthorizeFreshLaunch(ctx, step); launchErr != nil {
		return nil, freshLaunchError{launchErr}
	}
	created, createErr := c.client.CreateJob(ctx, c.namespace, buildJobWithNodeName(c.namespace, step, c.workspaceHelper, c.testStepNodeName(step.StepIndex)))
	if createErr == nil {
		logWorkloadLifecycle("INFO", "k8s_workload_created", step, created, nil)
		return created, nil
	}
	if !apierrors.IsAlreadyExists(createErr) {
		return nil, createErr
	}
	job, err = c.client.GetJob(ctx, c.namespace, name)
	if err != nil {
		return nil, err
	}
	if !belongsToExecution(job, step.JobID) {
		return nil, fmt.Errorf("kubernetes job %s does not belong to execution job %s", name, step.JobID)
	}
	return job, nil
}

func (c *Controller) observeJob(step workersvc.WorkerRunnableStep, job *batchv1.Job) {
	previous, attached := c.observedWorkloads[step.JobID]
	uid := string(job.UID)
	if attached && (uid == "" || previous.jobUID == uid) {
		return
	}
	c.observedWorkloads[step.JobID] = workloadObservation{jobUID: uid}
	if !attached || previous.jobUID == "" {
		logWorkloadLifecycle("INFO", "k8s_workload_attached", step, job, nil)
	} else {
		logWorkloadLifecycle("INFO", "k8s_workload_replaced", step, job, nil, observability.LifecycleValue("previous_k8s_job_uid", previous.jobUID))
	}
}

func (c *Controller) observePod(step workersvc.WorkerRunnableStep, job *batchv1.Job, pod *corev1.Pod) {
	if pod.UID == "" || job.UID == "" || pod.Namespace != job.Namespace || !metav1.IsControlledBy(pod, job) {
		return
	}
	observation := c.observedWorkloads[step.JobID]
	if observation.podUID != string(pod.UID) {
		observation.podUID = string(pod.UID)
		observation.buildStarted = false
		observation.buildTerminated = false
		logWorkloadLifecycle("INFO", "k8s_pod_observed", step, job, pod)
	}
	for _, container := range pod.Status.ContainerStatuses {
		if container.Name != "build" {
			continue
		}
		terminated := container.State.Terminated
		if !observation.buildStarted && (container.State.Running != nil || (terminated != nil && !terminated.StartedAt.IsZero())) {
			logWorkloadLifecycle("INFO", "execution_started", step, job, pod, observability.LifecycleValue("outcome", "observed"))
			observation.buildStarted = true
		}
		if !observation.buildTerminated && terminated != nil && !terminated.StartedAt.IsZero() && !terminated.FinishedAt.Before(&terminated.StartedAt) {
			logWorkloadLifecycle("INFO", "execution_result_observed", step, job, pod,
				observability.LifecycleNumber("exit_code", int64(terminated.ExitCode)),
				observability.LifecycleNumber("duration_ms", terminated.FinishedAt.Sub(terminated.StartedAt.Time).Milliseconds()))
			observation.buildTerminated = true
		}
		break
	}
	c.observedWorkloads[step.JobID] = observation
}

func logWorkloadLifecycle(level, event string, step workersvc.WorkerRunnableStep, job *batchv1.Job, pod *corev1.Pod, extra ...observability.LifecycleField) {
	fields := step.LifecycleFields()
	if job != nil {
		fields = append(fields, observability.LifecycleValue("k8s_namespace", job.Namespace), observability.LifecycleValue("k8s_job_name", job.Name), observability.LifecycleValue("k8s_job_uid", string(job.UID)))
	}
	if pod != nil {
		fields = append(fields, observability.LifecycleValue("k8s_pod_name", pod.Name), observability.LifecycleValue("k8s_pod_uid", string(pod.UID)))
	}
	observability.LogExecutionLifecycle(level, event, "kubernetes_controller", append(fields, extra...)...)
}

func (c *Controller) terminalResult(ctx context.Context, job *batchv1.Job, step workersvc.WorkerRunnableStep, observed *corev1.Pod) (bool, runner.RunStepResult) {
	for _, condition := range job.Status.Conditions {
		if (condition.Type != batchv1.JobComplete && condition.Type != batchv1.JobFailed) || condition.Status != corev1.ConditionTrue {
			continue
		}
		result := terminalJobResult(condition, c.now())
		if observed != nil {
			result = podResult(*observed, c.now())
		} else {
			pods, listErr := c.client.ListPods(ctx, c.namespace, labels.Set{"job-name": job.Name}.String())
			if listErr == nil && len(pods) > 0 {
				selected := newestPod(pods)
				c.observePod(step, job, &selected)
				result = podResult(selected, c.now())
			}
		}
		if condition.Type == batchv1.JobComplete && observed == nil && !result.WorkspacePrepareFailed {
			result.Status = runner.RunStepStatusSuccess
			result.ExitCode = 0
		}
		if condition.Type == batchv1.JobFailed {
			result.Status = runner.RunStepStatusFailed
			if condition.Reason == "DeadlineExceeded" {
				result.TimedOut = true
				setExecutionDiagnostic(&result, domain.DiagnosticExecutionDeadline, nil)
			}
			if strings.TrimSpace(result.Stderr) == "" {
				result.Stderr = terminalJobFailureMessage(condition)
			}
		}
		return true, result
	}
	return false, runner.RunStepResult{}
}

func terminalJobResult(condition batchv1.JobCondition, now time.Time) runner.RunStepResult {
	result := runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, StartedAt: now, FinishedAt: now}
	if condition.Type == batchv1.JobComplete {
		result.Status = runner.RunStepStatusSuccess
		result.ExitCode = 0
		return result
	}
	result.Stderr = terminalJobFailureMessage(condition)
	return result
}

func terminalJobFailureMessage(condition batchv1.JobCondition) string {
	details := strings.TrimSpace(strings.Join([]string{condition.Reason, condition.Message}, ": "))
	if details == "" {
		return "kubernetes job failed without a recoverable build container exit status"
	}
	return "kubernetes job failed: " + details
}

func (c *Controller) collectTerminalLogs(ctx context.Context, step workersvc.WorkerRunnableStep, jobName string) error {
	if c.terminalLogsPersisted[step.JobID] {
		return nil
	}
	if c.logSink == nil {
		return nil
	}
	pods, err := c.client.ListPods(ctx, c.namespace, labels.Set{"job-name": jobName}.String())
	if err != nil || len(pods) == 0 {
		return err
	}
	pod := newestPod(pods)
	return c.collectTerminatedPodLogs(ctx, step, pod)
}

func (c *Controller) collectTerminatedPodLogs(ctx context.Context, step workersvc.WorkerRunnableStep, pod corev1.Pod) error {
	if !buildContainerTerminated(pod) {
		return nil
	}
	stream, err := c.client.GetPodLogs(ctx, c.namespace, pod.Name, "build")
	if err != nil {
		return err
	}
	buffer := make([]byte, terminalLogChunkSize)
	for {
		count, readErr := stream.Read(buffer)
		if count > 0 {
			if writeErr := c.writeTerminalLogChunk(ctx, step, string(buffer[:count])); writeErr != nil {
				return errors.Join(writeErr, stream.Close())
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return errors.Join(readErr, stream.Close())
		}
	}
	if closeErr := stream.Close(); closeErr != nil {
		return closeErr
	}
	c.terminalLogsPersisted[step.JobID] = true
	return nil
}

func (c *Controller) writeTerminalLogChunk(ctx context.Context, step workersvc.WorkerRunnableStep, text string) error {
	if appender, ok := c.logSink.(logs.StepLogChunkAppender); ok {
		_, err := appender.AppendStepLogChunk(ctx, logs.StepLogChunk{
			BuildID: step.BuildID, StepID: step.StepID, StepIndex: step.StepIndex, StepName: step.StepName,
			Stream: logs.StepLogStreamStdout, ChunkText: text, CreatedAt: c.now(),
		})
		return err
	}
	return c.logSink.WriteStepLog(ctx, step.BuildID, step.StepName, text)
}

func (c *Controller) complete(ctx context.Context, step workersvc.WorkerRunnableStep, result runner.RunStepResult) error {
	outcome, err := c.service.CompleteKubernetesRunnableStep(ctx, step, result)
	if err != nil {
		return err
	}
	if outcome == repository.StepCompletionCompleted && result.CleanupTarget != nil {
		return c.cleanupActiveFailure(ctx, step, result.CleanupTarget)
	}
	delete(c.active, step.JobID)
	return nil
}

func (c *Controller) deleteJob(ctx context.Context, name string) error {
	err := c.client.DeleteJob(ctx, c.namespace, name, "")
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func profileCleanupTarget(job domain.ExecutionJob) *domain.WorkloadCleanupTarget {
	if job.Status == domain.ExecutionJobStatusFailed && job.Timing != nil {
		return job.Timing.CleanupTarget
	}
	return nil
}

func (c *Controller) deleteFailedWorkload(ctx context.Context, job *batchv1.Job, executionID string, target *domain.WorkloadCleanupTarget) (bool, error) {
	if target.JobUID == "" || target.LaunchDigest == "" || job.Namespace != c.namespace || job.Name != jobName(executionID) || !belongsToExecution(job, executionID) || string(job.UID) != target.JobUID || job.Spec.Template.Annotations[executionClaimDigestAnnotation] != target.LaunchDigest {
		return false, nil
	}
	if job.DeletionTimestamp != nil {
		return true, nil
	}
	err := c.client.DeleteJob(ctx, c.namespace, job.Name, target.JobUID)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return true, err
}

func (c *Controller) cleanupActiveFailure(ctx context.Context, step workersvc.WorkerRunnableStep, target *domain.WorkloadCleanupTarget) error {
	job, err := c.client.GetJob(ctx, c.namespace, jobName(step.JobID))
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil {
		pending, deleteErr := c.deleteFailedWorkload(ctx, job, step.JobID, target)
		if pending || deleteErr != nil {
			return deleteErr
		}
	}
	delete(c.active, step.JobID)
	return nil
}

func (c *Controller) cleanupCanceledJobs(ctx context.Context) error {
	jobs, err := c.client.ListJobs(ctx, c.namespace, labels.Set{managedByLabel: "coyote-ci"}.String())
	if err != nil {
		return err
	}
	var cleanupErrors []error
	for _, job := range jobs {
		executionJobID := strings.TrimSpace(job.Labels["coyote-ci.io/execution-job-id"])
		if executionJobID == "" || job.Name != jobName(executionJobID) {
			continue
		}
		if _, active := c.active[executionJobID]; active {
			continue
		}
		if c.pendingEvidenceCleanup[executionJobID] != "" {
			continue
		}
		if evidence, ok := c.service.(evidenceExecutionService); ok {
			state, readErr := evidence.ReadEvidenceReconciliation(ctx, executionJobID)
			if readErr != nil {
				cleanupErrors = append(cleanupErrors, readErr)
				continue
			}
			if state.Evidence.ExecutionJobID != "" {
				if domain.IsTerminalExecutionJobStatus(state.Status) {
					cleanupErr := c.cleanupEvidenceJob(ctx, workersvc.WorkerRunnableStep{JobID: executionJobID}, &job, state, "")
					delete(c.terminalLogsPersisted, executionJobID)
					if cleanupErr != nil {
						cleanupErrors = append(cleanupErrors, cleanupErr)
					}
				}
				continue
			}
			if state.Status == "" {
				cleanupErrors = append(cleanupErrors, repository.ErrExecutionEvidenceRequired)
				continue
			}
			if state.Status != "" && state.Status != domain.ExecutionJobStatusCanceled && state.Status != domain.ExecutionJobStatusFailed {
				continue
			}
			if state.Status == domain.ExecutionJobStatusCanceled {
				if deleteErr := c.deleteJob(ctx, job.Name); deleteErr != nil {
					cleanupErrors = append(cleanupErrors, deleteErr)
				}
				continue
			}
		}
		durable, getErr := c.service.GetExecutionJob(ctx, executionJobID)
		if getErr != nil {
			cleanupErrors = append(cleanupErrors, getErr)
			continue
		}
		if durable.Status == domain.ExecutionJobStatusCanceled {
			if deleteErr := c.deleteJob(ctx, job.Name); deleteErr != nil {
				cleanupErrors = append(cleanupErrors, deleteErr)
			}
		} else if target := profileCleanupTarget(durable); target != nil {
			pending, deleteErr := c.deleteFailedWorkload(ctx, &job, executionJobID, target)
			if pending {
				c.active[executionJobID] = &workersvc.WorkerRunnableStep{JobID: executionJobID}
			}
			if deleteErr != nil {
				cleanupErrors = append(cleanupErrors, deleteErr)
			}
		}
	}
	return errors.Join(cleanupErrors...)
}

func (c *Controller) cleanupCanceledJobsIfDue(ctx context.Context) error {
	if !c.lastCancellationCleanupAt.IsZero() && c.now().Sub(c.lastCancellationCleanupAt) < cancellationCleanupInterval {
		return nil
	}
	if err := c.cleanupCanceledJobs(ctx); err != nil {
		return err
	}
	c.lastCancellationCleanupAt = c.now()
	return nil
}

func buildJob(namespace string, step workersvc.WorkerRunnableStep, helpers ...WorkspaceHelperConfig) *batchv1.Job {
	return buildJobWithNodeName(namespace, step, WorkspaceHelperConfig{}, "", helpers...)
}

func buildJobWithNodeName(namespace string, step workersvc.WorkerRunnableStep, helper WorkspaceHelperConfig, nodeName string, helpers ...WorkspaceHelperConfig) *batchv1.Job {
	backoffLimit := int32(0)
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName(step.JobID), Namespace: namespace, Labels: executionLabels(step)}}
	job.Spec.BackoffLimit = &backoffLimit
	if step.TimeoutSeconds > 0 {
		deadline := int64(step.TimeoutSeconds + jobLifecycleAllowanceSeconds)
		job.Spec.ActiveDeadlineSeconds = &deadline
	}
	if len(helpers) > 0 {
		helper = helpers[0]
	}
	podSpec := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: boolPtr(false),
		Volumes:                      []corev1.Volume{{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		Containers: []corev1.Container{{
			Name: "build", Image: step.Image, Command: []string{step.Command}, Args: append([]string(nil), step.Args...),
			Env: environment(step.Env), WorkingDir: workspace.ResolveVisibleWorkingDir(workspace.DefaultContainerRoot, step.WorkingDir),
			VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: workspace.DefaultContainerRoot}},
			Resources:    buildContainerResources(step.Resources),
		}},
	}
	podSpec.NodeName = strings.TrimSpace(nodeName)
	if strings.TrimSpace(helper.Image) != "" {
		podSpec.ServiceAccountName = helper.ServiceAccountName
		podSpec.Volumes = append(podSpec.Volumes, helperCapabilityVolume("workspace-prepare-token", workspaceHelperPrepareAudience), helperCapabilityVolume("workspace-publish-token", workspaceHelperPublishAudience), kubernetesAPIIdentityVolume())
		podSpec.InitContainers = []corev1.Container{workspacePrepareContainer(helper, step)}
		if step.TimeoutSeconds > 0 {
			podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{Name: commandTimeoutToolsVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
			podSpec.InitContainers = append([]corev1.Container{commandTimeoutInstallContainer(helper)}, podSpec.InitContainers...)
			podSpec.Containers[0] = commandTimeoutBuildContainer(podSpec.Containers[0], step.TimeoutSeconds)
		}
		podSpec.Containers = append(podSpec.Containers, workspacePublishContainer(helper, step))
		if helper.ArtifactCollectEnabled {
			podSpec.Volumes = append(podSpec.Volumes, helperCapabilityVolume("artifact-collect-token", workspaceHelperArtifactCollectAudience))
			podSpec.Containers = append(podSpec.Containers, artifactCollectContainer(helper, step))
		}
		if step.Cache != nil && helper.CacheEnabled {
			preset, presetErr := cachepkg.ResolvePreset(step.Cache.Preset, step.WorkingDir)
			if presetErr != nil {
				panic(fmt.Sprintf("validated Kubernetes cache preset: %v", presetErr))
			}
			podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}, corev1.Volume{Name: "cache-helper-state", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}, helperCapabilityVolume("cache-restore-token", workspaceHelperCacheRestoreAudience), helperCapabilityVolume("cache-save-token", workspaceHelperCacheSaveAudience))
			podSpec.InitContainers = append(podSpec.InitContainers, cacheRestoreContainer(helper, step, preset))
			podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, cacheBuildMounts(preset)...)
			podSpec.Containers = append(podSpec.Containers, cacheSaveContainer(helper, step, preset))
		}
	}
	job.Spec.Template = corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: executionLabels(step), Annotations: executionAnnotations(step)},
		Spec:       podSpec,
	}
	return job
}

func cacheBuildMounts(preset cachepkg.Preset) []corev1.VolumeMount {
	mounts := make([]corev1.VolumeMount, 0, len(preset.CachePaths))
	for index, target := range preset.CachePaths {
		mounts = append(mounts, corev1.VolumeMount{Name: "cache", MountPath: target, SubPath: fmt.Sprintf("paths/%03d", index)})
	}
	return mounts
}

func cacheHelperEnvironment(config WorkspaceHelperConfig, step workersvc.WorkerRunnableStep, preset cachepkg.Preset, role domain.WorkspaceHelperRole) []corev1.EnvVar {
	env := append(workspaceHelperEnvironment(config, step), corev1.EnvVar{Name: "COYOTE_WORKSPACE_PATH", Value: workspace.DefaultContainerRoot}, corev1.EnvVar{Name: "COYOTE_WORKSPACE_HELPER_POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}, corev1.EnvVar{Name: "COYOTE_WORKSPACE_HELPER_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}, corev1.EnvVar{Name: "COYOTE_CACHE_ROOT", Value: cacheHelperRoot}, corev1.EnvVar{Name: "COYOTE_CACHE_STATE_ROOT", Value: cacheHelperStateRoot}, corev1.EnvVar{Name: "COYOTE_CACHE_PRESET", Value: preset.Name}, corev1.EnvVar{Name: "COYOTE_CACHE_POLICY", Value: string(domain.NormalizeCachePolicy(step.Cache.Policy))}, corev1.EnvVar{Name: "COYOTE_CACHE_WORKING_DIR", Value: step.WorkingDir}, corev1.EnvVar{Name: "COYOTE_CACHE_BUILD_IMAGE", Value: step.Image})
	if len(step.Cache.ComponentPolicies) > 0 {
		componentPolicies, marshalErr := json.Marshal(step.Cache.ComponentPolicies)
		if marshalErr != nil {
			panic(fmt.Sprintf("marshal validated cache component policies: %v", marshalErr))
		}
		env = append(env, corev1.EnvVar{Name: "COYOTE_CACHE_COMPONENT_POLICIES", Value: string(componentPolicies)})
	}
	if preset.Name == "go" {
		env = append(env, corev1.EnvVar{Name: "COYOTE_CACHE_COMPONENTS", Value: "split"})
	}
	return append(env, corev1.EnvVar{Name: "COYOTE_WORKSPACE_HELPER_ROLE", Value: string(role)})
}

func cacheRestoreContainer(config WorkspaceHelperConfig, step workersvc.WorkerRunnableStep, preset cachepkg.Preset) corev1.Container {
	return corev1.Container{Name: "cache-restore", Image: config.Image, ImagePullPolicy: corev1.PullAlways, Command: []string{"/app/worker", "cache", "restore"}, Env: cacheHelperEnvironment(config, step, preset, domain.WorkspaceHelperRoleCacheRestore), VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: workspace.DefaultContainerRoot}, {Name: "cache", MountPath: cacheHelperRoot}, {Name: "cache-helper-state", MountPath: cacheHelperStateRoot}, {Name: "cache-restore-token", MountPath: "/var/run/secrets/coyote/workspace", ReadOnly: true}}, Resources: helperContainerResources()}
}

func cacheSaveContainer(config WorkspaceHelperConfig, step workersvc.WorkerRunnableStep, preset cachepkg.Preset) corev1.Container {
	return corev1.Container{Name: "cache-save", Image: config.Image, ImagePullPolicy: corev1.PullAlways, Command: []string{"/app/worker", "cache", "save-after-build"}, Env: cacheHelperEnvironment(config, step, preset, domain.WorkspaceHelperRoleCacheSave), VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: workspace.DefaultContainerRoot}, {Name: "cache", MountPath: cacheHelperRoot}, {Name: "cache-helper-state", MountPath: cacheHelperStateRoot}, {Name: "cache-save-token", MountPath: "/var/run/secrets/coyote/workspace", ReadOnly: true}, {Name: "workspace-kubernetes-api", MountPath: workspaceKubernetesTokenDir, ReadOnly: true}}, Resources: helperContainerResources()}
}

func (c *Controller) testStepNodeName(stepIndex int) string {
	if stepIndex < 0 || stepIndex >= len(c.testStepNodeNames) {
		return ""
	}
	return c.testStepNodeNames[stepIndex]
}

func helperCapabilityVolume(name, audience string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: audience, Path: "token"}}}}}}
}

func kubernetesAPIIdentityVolume() corev1.Volume {
	return corev1.Volume{Name: "workspace-kubernetes-api", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}}, {ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}}, {DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}}}}}}}
}

func workspaceHelperEnvironment(config WorkspaceHelperConfig, step workersvc.WorkerRunnableStep) []corev1.EnvVar {
	return []corev1.EnvVar{{Name: "COYOTE_INTERNAL_API_URL", Value: config.InternalAPIURL}, {Name: "COYOTE_WORKSPACE_HELPER_EXECUTION_JOB_ID", Value: step.JobID}, {Name: "COYOTE_WORKSPACE_HELPER_TOKEN_PATH", Value: workspaceHelperTokenPath}, {Name: "COYOTE_WORKSPACE_HELPER_POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}}}
}

func workspacePrepareContainer(config WorkspaceHelperConfig, step workersvc.WorkerRunnableStep) corev1.Container {
	env := append(workspaceHelperEnvironment(config, step), corev1.EnvVar{Name: "COYOTE_WORKSPACE_DESTINATION", Value: workspace.DefaultContainerRoot})
	return corev1.Container{Name: "workspace-prepare", Image: config.Image, ImagePullPolicy: corev1.PullAlways, Command: []string{"/app/worker", "workspace", "prepare"}, Env: env, VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: workspace.DefaultContainerRoot}, {Name: "workspace-prepare-token", MountPath: "/var/run/secrets/coyote/workspace", ReadOnly: true}}, Resources: helperContainerResources(), TerminationMessagePath: workspace.PrepareTerminationMessagePath, TerminationMessagePolicy: corev1.TerminationMessageReadFile}
}

func commandTimeoutInstallContainer(config WorkspaceHelperConfig) corev1.Container {
	return corev1.Container{Name: "command-timeout-install", Image: config.Image, ImagePullPolicy: corev1.PullAlways, Command: []string{"/app/worker", "timeout", "install"}, VolumeMounts: []corev1.VolumeMount{{Name: commandTimeoutToolsVolume, MountPath: "/coyote-tools"}}, Resources: helperContainerResources()}
}

func commandTimeoutBuildContainer(container corev1.Container, timeoutSeconds int) corev1.Container {
	command := container.Command[0]
	container.Command = []string{commandTimeoutToolsPath}
	container.Args = append([]string{"timeout", fmt.Sprintf("%d", timeoutSeconds), command}, container.Args...)
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: commandTimeoutToolsVolume, MountPath: "/coyote-tools", ReadOnly: true})
	return container
}

func workspacePublishContainer(config WorkspaceHelperConfig, step workersvc.WorkerRunnableStep) corev1.Container {
	env := append(workspaceHelperEnvironment(config, step), corev1.EnvVar{Name: "COYOTE_WORKSPACE_PATH", Value: workspace.DefaultContainerRoot}, corev1.EnvVar{Name: "COYOTE_WORKSPACE_HELPER_POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}, corev1.EnvVar{Name: "COYOTE_WORKSPACE_HELPER_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}})
	return corev1.Container{Name: "workspace-publish", Image: config.Image, ImagePullPolicy: corev1.PullAlways, Command: []string{"/app/worker", "workspace", "publish-after-build"}, Env: env, VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: workspace.DefaultContainerRoot}, {Name: "workspace-publish-token", MountPath: "/var/run/secrets/coyote/workspace", ReadOnly: true}, {Name: "workspace-kubernetes-api", MountPath: workspaceKubernetesTokenDir, ReadOnly: true}}, Resources: helperContainerResources()}
}

func artifactCollectContainer(config WorkspaceHelperConfig, step workersvc.WorkerRunnableStep) corev1.Container {
	env := append(workspaceHelperEnvironment(config, step), corev1.EnvVar{Name: "COYOTE_WORKSPACE_PATH", Value: workspace.DefaultContainerRoot}, corev1.EnvVar{Name: "COYOTE_WORKSPACE_HELPER_POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}, corev1.EnvVar{Name: "COYOTE_WORKSPACE_HELPER_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}})
	return corev1.Container{Name: "artifact-collect", Image: config.Image, ImagePullPolicy: corev1.PullAlways, Command: []string{"/app/worker", "artifact", "collect-after-build"}, Env: env, VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: workspace.DefaultContainerRoot}, {Name: "artifact-collect-token", MountPath: "/var/run/secrets/coyote/workspace", ReadOnly: true}, {Name: "workspace-kubernetes-api", MountPath: workspaceKubernetesTokenDir, ReadOnly: true}}, Resources: helperContainerResources()}
}

func buildContainerResources(profiles ...*domain.ExecutionResources) corev1.ResourceRequirements {
	resources := ephemeralStorageResources(buildEphemeralStorageRequest, buildEphemeralStorageLimit)
	resources.Requests[corev1.ResourceCPU] = resource.MustParse(buildCPURequest)
	resources.Limits[corev1.ResourceCPU] = resource.MustParse(buildCPULimit)
	resources.Requests[corev1.ResourceMemory] = resource.MustParse(buildMemoryRequest)
	resources.Limits[corev1.ResourceMemory] = resource.MustParse(buildMemoryLimit)
	if len(profiles) != 0 && profiles[0] != nil {
		cpu := *resource.NewMilliQuantity(profiles[0].CPUMillis, resource.DecimalSI)
		memory := *resource.NewQuantity(profiles[0].MemoryMiB*1024*1024, resource.BinarySI)
		resources.Requests[corev1.ResourceCPU], resources.Limits[corev1.ResourceCPU] = cpu, cpu
		resources.Requests[corev1.ResourceMemory], resources.Limits[corev1.ResourceMemory] = memory, memory
	}
	return resources
}

func helperContainerResources() corev1.ResourceRequirements {
	return ephemeralStorageResources(helperEphemeralStorageRequest, helperEphemeralStorageLimit)
}

func ephemeralStorageResources(request, limit string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse(request)}, Limits: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse(limit)}}
}

func jobName(executionJobID string) string {
	return "coyote-exec-" + strings.ToLower(strings.TrimSpace(executionJobID))
}

func executionLabels(step workersvc.WorkerRunnableStep) map[string]string {
	labels := map[string]string{managedByLabel: "coyote-ci", "coyote-ci.io/execution-job-id": step.JobID, "coyote-ci.io/build-id": step.BuildID}
	if nodeID := sanitizeLabel(step.NodeID); nodeID != "" {
		labels["coyote-ci.io/node-id"] = nodeID
	}
	if step.AttemptNumber > 0 {
		labels["coyote-ci.io/attempt"] = fmt.Sprintf("%d", step.AttemptNumber)
	}
	return labels
}

func executionAnnotations(step workersvc.WorkerRunnableStep) map[string]string {
	if strings.TrimSpace(step.ClaimToken) == "" {
		return nil
	}
	return map[string]string{executionClaimDigestAnnotation: domain.ExecutionJobClaimDigest(step.ClaimToken)}
}

func belongsToExecution(job *batchv1.Job, executionJobID string) bool {
	return job != nil && job.Labels[managedByLabel] == "coyote-ci" && job.Labels["coyote-ci.io/execution-job-id"] == executionJobID
}
func defaultNamespace(namespace string) string {
	if strings.TrimSpace(namespace) == "" {
		return "default"
	}
	return strings.TrimSpace(namespace)
}
func boolPtr(value bool) *bool { return &value }

func environment(values map[string]string) []corev1.EnvVar {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]corev1.EnvVar, 0, len(keys))
	for _, key := range keys {
		result = append(result, corev1.EnvVar{Name: key, Value: values[key]})
	}
	return result
}

func sanitizeLabel(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			return r
		}
		return '-'
	}, value)
	return strings.Trim(value, "-.")
}

func newestPod(pods []corev1.Pod) corev1.Pod {
	sort.SliceStable(pods, func(i, j int) bool { return pods[i].CreationTimestamp.After(pods[j].CreationTimestamp.Time) })
	return pods[0]
}

func podResult(pod corev1.Pod, now time.Time) runner.RunStepResult {
	result := runner.RunStepResult{Status: runner.RunStepStatusFailed, ExitCode: -1, StartedAt: pod.CreationTimestamp.Time, FinishedAt: now}
	if result.StartedAt.IsZero() {
		result.StartedAt = now
	}
	if strings.EqualFold(strings.TrimSpace(pod.Status.Reason), "Evicted") {
		setExecutionDiagnostic(&result, domain.DiagnosticExecutionEvicted, nil)
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == "build" && status.State.Terminated != nil {
				result.ExitCode = int(status.State.Terminated.ExitCode)
			}
		}
		message := strings.TrimSpace(pod.Status.Message)
		if message == "" {
			message = "kubernetes node eviction"
		}
		result.Stderr = "execution pod evicted: " + message
		return result
	}
	collectHelperObservations(&result, pod.Status.InitContainerStatuses)
	collectHelperObservations(&result, pod.Status.ContainerStatuses)
	for _, status := range pod.Status.InitContainerStatuses {
		if status.Name == "workspace-prepare" && status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
			result.WorkspacePrepareFailed = true
			result.ExitCode = int(status.State.Terminated.ExitCode)
			diagnostic, exhausted := strings.CutSuffix(status.State.Terminated.Message, "\n"+workspace.HelperRetryExhausted)
			message := workspace.PrepareDiagnostic(diagnostic).Message()
			code := domain.DiagnosticWorkspacePrepare
			switch workspace.PrepareDiagnostic(diagnostic) {
			case workspace.PrepareCapabilityConnectTimeout, workspace.PrepareDownloadConnectTimeout:
				code = domain.DiagnosticWorkspaceHelperTimeout
			case workspace.PrepareSourceCheckoutFailed:
				code = domain.DiagnosticWorkspaceSource
			case workspace.PrepareRevisionUnavailable:
				code = domain.DiagnosticWorkspaceRevision
			}
			if exhausted && message != "" {
				if code != domain.DiagnosticWorkspaceHelperTimeout {
					code = domain.DiagnosticWorkspacePrepareRetry
				}
				message += " (retry budget exhausted)"
			}
			if status.State.Terminated.Reason == "OOMKilled" {
				code = domain.DiagnosticWorkspaceOOM
				message = "workspace helper was killed due to an out-of-memory condition (OOMKilled)"
			} else if message == "" {
				message = workspace.PrepareUnexpectedFailure.Message()
			}
			setExecutionDiagnostic(&result, code, &result.ExitCode)
			result.Stderr = fmt.Sprintf("workspace revision prepare: %s; pipeline command did not start (helper exit code %d)", message, result.ExitCode)
			return result
		}
		if status.Name == "cache-restore" && status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
			result.ExitCode = int(status.State.Terminated.ExitCode)
			setExecutionDiagnostic(&result, domain.DiagnosticCacheRestore, &result.ExitCode)
			result.Stderr = "cache restore: " + strings.TrimSpace(strings.Join([]string{status.State.Terminated.Reason, status.State.Terminated.Message}, ": "))
			return result
		}
		if status.Name == "command-timeout-install" && status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
			exitCode := int(status.State.Terminated.ExitCode)
			setExecutionDiagnostic(&result, domain.DiagnosticTimeoutTool, &exitCode)
		}
	}
	cacheSaveFailure := ""
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "cache-save" && status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
			cacheSaveFailure = strings.TrimSpace(strings.Join([]string{status.State.Terminated.Reason, status.State.Terminated.Message}, ": "))
			continue
		}
		if status.Name == "workspace-publish" && status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
			result.ExitCode = int(status.State.Terminated.ExitCode)
			code := domain.DiagnosticWorkspacePublish
			result.Stderr = "workspace revision publish: workspace publication helper failed"
			if status.State.Terminated.Message == workspace.HelperRetryExhausted {
				code = domain.DiagnosticWorkspacePublishRetry
				result.Stderr += " (retry budget exhausted)"
			}
			setExecutionDiagnostic(&result, code, &result.ExitCode)
			return result
		}
		if status.Name != "build" || status.State.Terminated == nil {
			continue
		}
		terminated := status.State.Terminated
		result.ExitCode = int(terminated.ExitCode)
		if terminated.Reason == "OOMKilled" {
			setExecutionDiagnostic(&result, domain.DiagnosticExecutionOOM, nil)
		}
		result.Stderr = strings.TrimSpace(strings.Join([]string{terminated.Reason, terminated.Message}, ": "))
		if !terminated.StartedAt.IsZero() {
			result.StartedAt = terminated.StartedAt.Time
		}
		if !terminated.FinishedAt.IsZero() {
			result.FinishedAt = terminated.FinishedAt.Time
		}
		if terminated.ExitCode == 0 {
			result.Status = runner.RunStepStatusSuccess
		}
	}
	if cacheSaveFailure != "" {
		stdlog.Print("WARN Kubernetes cache save side effect failed")
	}
	if pod.Status.Phase == corev1.PodFailed && result.Status == runner.RunStepStatusSuccess {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == "artifact-collect" && status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
				exitCode := int(status.State.Terminated.ExitCode)
				code := domain.DiagnosticArtifactCollect
				if status.State.Terminated.Message == workspace.HelperRetryExhausted {
					code = domain.DiagnosticArtifactCollectRetry
				}
				setExecutionDiagnostic(&result, code, &exitCode)
			}
		}
	}
	return result
}

func collectHelperObservations(result *runner.RunStepResult, statuses []corev1.ContainerStatus) {
	for _, status := range statuses {
		terminated := status.State.Terminated
		if terminated == nil {
			continue
		}
		switch status.Name {
		case "workspace-prepare", "workspace-publish", "artifact-collect", "cache-restore", "cache-save":
		default:
			continue
		}
		if terminated.ExitCode == 0 && terminated.Message == workspace.HelperRecovered {
			result.HelperRecoveries = append(result.HelperRecoveries, status.Name)
		}
		if status.Name == "cache-restore" && terminated.ExitCode == 0 && terminated.Message == workspace.HelperCacheWarning {
			addExecutionNotice(result, domain.DiagnosticCacheRestoreWarning)
		}
		if status.Name == "cache-save" && (terminated.ExitCode != 0 || terminated.Message == workspace.HelperCacheWarning) {
			addExecutionNotice(result, domain.DiagnosticCacheSaveWarning)
		}
	}
}

func (c *Controller) persistHelperDiagnosticLog(ctx context.Context, step workersvc.WorkerRunnableStep, result runner.RunStepResult) {
	sink, ok := c.logSink.(logs.ExecutionDiagnosticAppender)
	if !ok {
		return
	}
	var messages []string
	if len(result.HelperRecoveries) > 0 {
		messages = append(messages, "Helpers recovered after transient failures: "+strings.Join(result.HelperRecoveries, ", ")+".")
	}
	if result.Diagnostic != nil {
		switch result.Diagnostic.Code {
		case domain.DiagnosticWorkspacePublishRetry:
			messages = append(messages, "Workspace publication helper exhausted retries.")
		case domain.DiagnosticArtifactCollectRetry:
			messages = append(messages, "Artifact collection helper exhausted retries.")
		}
	}
	if len(messages) == 0 {
		return
	}
	logContext, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if logErr := sink.AppendExecutionDiagnostic(logContext, step.JobID, step.ClaimToken, strings.Join(messages, " "), c.now()); logErr != nil {
		stdlog.Printf("WARN Kubernetes diagnostic persistence failed execution_job_id=%s", step.JobID)
	}
}

func setExecutionDiagnostic(result *runner.RunStepResult, code domain.ExecutionDiagnosticCode, exitCode *int) {
	if result.Diagnostic == nil {
		result.Diagnostic = &domain.ExecutionDiagnostic{}
	}
	result.Diagnostic.Code = code
	result.Diagnostic.ExitCode = exitCode
}

func addExecutionNotice(result *runner.RunStepResult, code domain.ExecutionDiagnosticCode) {
	if result.Diagnostic == nil {
		result.Diagnostic = &domain.ExecutionDiagnostic{}
	}
	result.Diagnostic.Notices = append(result.Diagnostic.Notices, code)
}

func buildContainerTerminated(pod corev1.Pod) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "build" && status.State.Terminated != nil {
			return true
		}
	}
	return false
}

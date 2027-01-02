package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	cachepkg "github.com/coyote-ci/coyote-ci/backend/internal/cache"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
	workersvc "github.com/coyote-ci/coyote-ci/backend/internal/service/worker"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const evidenceTokenDirectory = "/var/run/secrets/coyote/execution/"
const evidenceCachePlanAnnotation = "coyote-ci.io/execution-cache-plan"

type EvidenceJobConfig struct {
	WorkerImage           string
	ServiceAccount        string
	HTTPSOrigin           string
	CAConfigMap           string
	CommandTimeoutEnabled bool
	WorkspaceEnabled      bool
	CacheEnabled          bool
	ArtifactEnabled       bool
}

type evidencePreparer interface {
	PrepareEvidence(context.Context, repository.ExecutionEvidenceClaim, domain.ExecutionEvidenceDescriptor) error
}

type evidenceExecutionService interface {
	evidencePreparer
	evidenceRecorder
	ReadEvidenceReconciliation(context.Context, string) (repository.ExecutionEvidenceReconciliation, error)
	FinalizeExecutionEvidence(context.Context, repository.FinalizeExecutionEvidenceRequest) (repository.ExecutionEvidenceFinalization, error)
}

type evidenceProgress struct {
	canPrepare     bool
	evidence       *domain.ExecutionAttemptEvidence
	artifactFailed bool
	jobUID         string
}

func (config EvidenceJobConfig) workloadTrust() domain.ExecutionEvidenceKubernetesTrust {
	return domain.ExecutionEvidenceKubernetesTrust{
		WorkerImage: config.WorkerImage, HTTPSOrigin: config.HTTPSOrigin, CAConfigMap: config.CAConfigMap,
	}
}

func PrepareEvidenceJob(ctx context.Context, evidence evidencePreparer, namespace string, step workersvc.WorkerRunnableStep, config EvidenceJobConfig) (*batchv1.Job, error) {
	if evidence == nil || step.ClaimToken == "" || step.Command == "" || config.WorkerImage == "" || config.ServiceAccount == "" {
		return nil, fmt.Errorf("evidence Job requires a claimed command, trusted worker image, service account and durable repository: %w", repository.ErrExecutionEvidenceInvalid)
	}
	if _, err := executionprotocol.NewClient(config.HTTPSOrigin, nil); err != nil {
		return nil, fmt.Errorf("%w: %v", repository.ErrExecutionEvidenceInvalid, err)
	}
	var components []cachepkg.Component
	if config.CacheEnabled && step.Cache != nil {
		var err error
		components, err = cachepkg.ResolvePresetComponents(step.Cache.Preset, step.WorkingDir)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", repository.ErrExecutionEvidenceInvalid, err)
		}
	}
	job := renderEvidenceJob(namespace, step, config)
	claim := repository.ExecutionEvidenceClaim{JobID: step.JobID, ClaimDigest: domain.ExecutionJobClaimDigest(step.ClaimToken)}
	descriptor := domain.ExecutionEvidenceDescriptor{
		ProtocolVersion: 1, Backend: domain.EvidenceBackendKubernetes,
		LauncherArgsDigest: evidenceWorkloadDigest(job.Spec.Template.Spec.Containers[0].Args, job.Spec.Template.Annotations[evidenceCachePlanAnnotation]),
		Operations:         make(map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy),
		KubernetesTrust:    config.workloadTrust(),
	}
	if config.CommandTimeoutEnabled && step.TimeoutSeconds > 0 {
		descriptor.Operations[domain.EvidenceTimeoutPrepare] = domain.EvidenceRequired
	}
	if config.WorkspaceEnabled {
		descriptor.Operations[domain.EvidenceWorkspacePrepare] = domain.EvidenceRequired
		descriptor.Operations[domain.EvidenceWorkspacePublish] = domain.EvidenceConditional
	}
	if config.ArtifactEnabled {
		descriptor.Operations[domain.EvidenceArtifactCollect] = domain.EvidenceConditional
	}
	for _, component := range components {
		descriptor.Operations[domain.EvidenceCacheRestore.ForCacheComponent(component.Name)] = domain.EvidenceConditional
		descriptor.Operations[domain.EvidenceCacheSave.ForCacheComponent(component.Name)] = domain.EvidenceAdvisory
	}
	if err := evidence.PrepareEvidence(ctx, claim, descriptor); err != nil {
		return nil, err
	}
	return job, nil
}

func (c *Controller) reconcileEvidence(ctx context.Context, step workersvc.WorkerRunnableStep) error {
	progress := c.evidenceActive[step.JobID]
	defer func() {
		if _, active := c.active[step.JobID]; !active {
			delete(c.evidenceActive, step.JobID)
			delete(c.observedWorkloads, step.JobID)
			delete(c.terminalLogsPersisted, step.JobID)
		}
	}()
	service, ok := c.service.(evidenceExecutionService)
	if !ok {
		if progress.canPrepare {
			return c.rejectEvidencePreparation(ctx, step, repository.ErrExecutionEvidenceRequired)
		}
		delete(c.active, step.JobID)
		return repository.ErrExecutionEvidenceRequired
	}
	state, err := service.ReadEvidenceReconciliation(ctx, step.JobID)
	if err != nil {
		if progress.canPrepare && isPermanentEvidencePreparationError(err) {
			return c.rejectEvidencePreparation(ctx, step, err)
		}
		return c.renewEvidenceClaim(ctx, step, err)
	}
	if domain.IsTerminalExecutionJobStatus(state.Status) {
		delete(c.active, step.JobID)
		return c.cleanupEvidence(ctx, step, state, progress.jobUID)
	}
	if !c.isCurrentEvidenceClaim(step, state) {
		delete(c.active, step.JobID)
		return nil
	}
	if state.Evidence.ExecutionJobID == "" {
		if !progress.canPrepare {
			delete(c.active, step.JobID)
			return repository.ErrExecutionEvidenceNotFound
		}
		createErr := c.createEvidenceJob(ctx, service, step, progress)
		if progress.canPrepare && isPermanentEvidencePreparationError(createErr) {
			return c.rejectEvidencePreparation(ctx, step, createErr)
		}
		return c.renewEvidenceClaim(ctx, step, createErr)
	}
	progress.canPrepare = false
	if state.Evidence.ExecutionJobID != step.JobID || !supportedEvidenceDescriptor(state.Evidence.Descriptor) {
		delete(c.active, step.JobID)
		return repository.ErrExecutionEvidenceInvalid
	}
	if !reflect.DeepEqual(progress.evidence, &state.Evidence) || progress.artifactFailed != state.ArtifactFailed ||
		(state.Deadline != nil && !c.now().Before(*state.Deadline)) {
		result, finalizeErr := service.FinalizeExecutionEvidence(ctx, repository.FinalizeExecutionEvidenceRequest{
			BuildID: step.BuildID, JobID: step.JobID, ClaimToken: step.ClaimToken,
			PrelaunchLimit: 15 * time.Minute, PostCommandLimit: 15 * time.Minute,
			InterruptionDrain: 20 * time.Second, AdvisoryDrain: time.Second,
		})
		if result.Step.Outcome != "" {
			delete(c.active, step.JobID)
			if result.Step.Outcome == repository.StepCompletionCompleted {
				return errors.Join(finalizeErr, c.cleanupEvidence(ctx, step, state, progress.jobUID))
			}
			return finalizeErr
		}
		if finalizeErr != nil {
			return c.renewEvidenceClaim(ctx, step, finalizeErr)
		}
		progress.evidence, progress.artifactFailed = &state.Evidence, state.ArtifactFailed
	}
	if step.EvidenceWorkloadError != nil {
		return c.renewEvidenceClaim(ctx, step, step.EvidenceWorkloadError)
	}
	return c.renewEvidenceClaim(ctx, step, c.observeEvidenceJob(ctx, service, step, state, progress))
}

func supportedEvidenceDescriptor(descriptor domain.ExecutionEvidenceDescriptor) bool {
	return descriptor.Backend == domain.EvidenceBackendKubernetes && descriptor.Valid()
}

func isPermanentEvidencePreparationError(err error) bool {
	return errors.Is(err, repository.ErrExecutionEvidenceInvalid) || errors.Is(err, repository.ErrExecutionEvidenceRequired) || workersvc.IsKubernetesExecutionCapabilityError(err)
}

func (c *Controller) rejectEvidencePreparation(ctx context.Context, step workersvc.WorkerRunnableStep, cause error) error {
	step.EvidenceBacked = false
	now := c.now()
	result := runner.RunStepResult{
		Status: runner.RunStepStatusFailed, ExitCode: -1, Stderr: cause.Error(), StartedAt: now, FinishedAt: now,
	}
	setExecutionDiagnostic(&result, domain.DiagnosticExecutionConfiguration, nil)
	if err := c.complete(ctx, step, result); err != nil {
		return c.renewEvidenceClaim(ctx, step, err)
	}
	return nil
}

func (c *Controller) isCurrentEvidenceClaim(step workersvc.WorkerRunnableStep, state repository.ExecutionEvidenceReconciliation) bool {
	return state.Status == domain.ExecutionJobStatusRunning && state.ClaimToken != nil && *state.ClaimToken == step.ClaimToken &&
		state.ClaimExpiresAt != nil && state.ClaimExpiresAt.After(c.now())
}

func evidenceClaim(step workersvc.WorkerRunnableStep) repository.ExecutionEvidenceClaim {
	return repository.ExecutionEvidenceClaim{JobID: step.JobID, ClaimDigest: domain.ExecutionJobClaimDigest(step.ClaimToken)}
}

func (c *Controller) renewEvidenceClaim(ctx context.Context, step workersvc.WorkerRunnableStep, priorErr error) error {
	if ctx.Err() != nil {
		return errors.Join(priorErr, ctx.Err())
	}
	continued, err := c.service.RenewRunnableStepLease(ctx, step)
	if !continued && err == nil {
		delete(c.active, step.JobID)
	}
	return errors.Join(priorErr, err)
}

func (c *Controller) createEvidenceJob(ctx context.Context, service evidenceExecutionService, step workersvc.WorkerRunnableStep, progress *evidenceProgress) error {
	config := *c.evidenceJobs
	if (step.Resources != nil && !step.Resources.Valid()) || (step.TimeoutSeconds > 0 && !config.CommandTimeoutEnabled) ||
		(c.workspacePublicationEnabled && !config.WorkspaceEnabled) || (step.Cache != nil && !config.CacheEnabled) ||
		(c.workspaceHelper.ArtifactCollectEnabled && !config.ArtifactEnabled) {
		return fmt.Errorf("incomplete evidence Job capabilities: %w", repository.ErrExecutionEvidenceInvalid)
	}
	if err := c.service.ValidateKubernetesRunnableStep(ctx, step); err != nil {
		return err
	}
	job, err := PrepareEvidenceJob(ctx, service, c.namespace, step, config)
	if err != nil {
		return err
	}
	progress.canPrepare = false
	job.Spec.Template.Spec.NodeName = c.testStepNodeName(step.StepIndex)
	if _, lookupErr := c.client.GetJob(ctx, c.namespace, job.Name); !apierrors.IsNotFound(lookupErr) {
		return lookupErr
	}
	if launchErr := c.service.AuthorizeFreshLaunch(ctx, step); launchErr != nil {
		return launchErr
	}
	state, err := service.ReadEvidenceReconciliation(ctx, step.JobID)
	if err != nil {
		return err
	}
	if !c.isCurrentEvidenceClaim(step, state) {
		return repository.ErrExecutionLaunchStaleClaim
	}
	if state.Evidence.ExecutionJobID != step.JobID || !supportedEvidenceDescriptor(state.Evidence.Descriptor) ||
		state.Evidence.Descriptor.KubernetesTrust != config.workloadTrust() ||
		state.Evidence.Descriptor.LauncherArgsDigest != evidenceWorkloadDigest(job.Spec.Template.Spec.Containers[0].Args, job.Spec.Template.Annotations[evidenceCachePlanAnnotation]) ||
		state.Evidence.Launch != nil || state.Binding != (repository.WorkloadBinding{}) {
		return repository.ErrExecutionEvidenceConflict
	}
	created, err := c.client.CreateJob(ctx, c.namespace, job)
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if created != nil && created.UID != "" && created.Namespace == c.namespace && created.Name == job.Name && belongsToExecution(created, step.JobID) &&
		created.Spec.Template.Annotations[executionClaimDigestAnnotation] == evidenceClaim(step).ClaimDigest {
		progress.jobUID = string(created.UID)
		logWorkloadLifecycle("INFO", "k8s_workload_created", step, created, nil)
	}
	return nil
}

func (c *Controller) observeEvidenceJob(ctx context.Context, service evidenceRecorder, step workersvc.WorkerRunnableStep, state repository.ExecutionEvidenceReconciliation, progress *evidenceProgress) error {
	if state.Evidence.Interrupted() {
		return nil
	}
	name := jobName(step.JobID)
	job, err := c.client.GetJob(ctx, c.namespace, name)
	if apierrors.IsNotFound(err) {
		if c.evidenceJobUID(state, progress.jobUID) != "" {
			return c.recordEvidenceLoss(ctx, service, step)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if job == nil || job.Namespace != c.namespace || job.Name != name || job.UID == "" {
		return repository.ErrWorkloadDenied
	}
	if expected := c.evidenceJobUID(state, progress.jobUID); expected != "" && string(job.UID) != expected {
		return c.recordEvidenceLoss(ctx, service, step)
	}
	launchDigest := job.Spec.Template.Annotations[executionClaimDigestAnnotation]
	if !matchesEvidenceJob(job, state.Evidence) || launchDigest == "" ||
		(state.Binding.JobUID == "" && launchDigest != evidenceClaim(step).ClaimDigest) ||
		(state.Binding.JobUID != "" && state.Binding.Namespace != c.namespace) {
		return repository.ErrWorkloadDenied
	}
	progress.jobUID = string(job.UID)
	c.observeJob(step, job)
	if state.Binding.PodUID == "" {
		if terminalEvidenceJob(job) {
			return c.recordEvidenceLoss(ctx, service, step)
		}
		return nil
	}
	pod, err := c.boundEvidencePod(ctx, job, state.Binding)
	if err != nil {
		return err
	}
	if pod == nil {
		return c.recordEvidenceLoss(ctx, service, step)
	}
	if step.Resources != nil {
		if verifyErr := verifyPodResources(pod, step.Resources); verifyErr != nil {
			return verifyErr
		}
	}
	c.observePod(step, job, pod)
	if runtimeInterruption(job, pod) != "" && state.Evidence.Launch != nil {
		workload := repository.ExecutionEvidenceWorkload{Binding: state.Binding, LaunchDigest: launchDigest, RuntimeInstanceID: state.Evidence.Launch.RuntimeInstanceID}
		if !matchesEvidenceRuntime(job, pod, workload.RuntimeInstanceID) {
			return c.recordEvidenceLoss(ctx, service, step)
		}
		_, recordErr := RecordEvidenceInterruption(ctx, service, evidenceClaim(step), workload, job, pod, c.now())
		return recordErr
	}
	if (pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded) && terminalEvidenceJob(job) {
		return c.recordEvidenceLoss(ctx, service, step)
	}
	return nil
}

func matchesEvidenceJob(job *batchv1.Job, evidence domain.ExecutionAttemptEvidence) bool {
	if !belongsToExecution(job, evidence.ExecutionJobID) || len(job.Spec.Template.Spec.Containers) == 0 {
		return false
	}
	build := job.Spec.Template.Spec.Containers[0]
	return build.Name == "build" && len(build.Command) == 1 && build.Command[0] == evidenceLauncherPath &&
		evidenceWorkloadDigest(build.Args, job.Spec.Template.Annotations[evidenceCachePlanAnnotation]) == evidence.Descriptor.LauncherArgsDigest
}

func terminalEvidenceJob(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if (condition.Type == batchv1.JobFailed || condition.Type == batchv1.JobComplete) && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (c *Controller) boundEvidencePod(ctx context.Context, job *batchv1.Job, binding repository.WorkloadBinding) (*corev1.Pod, error) {
	pods, err := c.client.ListPods(ctx, c.namespace, labels.Set{"job-name": job.Name}.String())
	if err != nil {
		return nil, err
	}
	for index := range pods {
		pod := &pods[index]
		if string(pod.UID) != binding.PodUID {
			continue
		}
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != job.Name || owner.UID != job.UID || pod.Namespace != c.namespace ||
			pod.Labels["coyote-ci.io/execution-job-id"] != job.Labels["coyote-ci.io/execution-job-id"] ||
			pod.Annotations[executionClaimDigestAnnotation] != job.Spec.Template.Annotations[executionClaimDigestAnnotation] {
			return nil, repository.ErrWorkloadDenied
		}
		return pod, nil
	}
	return nil, nil
}

func (c *Controller) recordEvidenceLoss(ctx context.Context, service evidenceRecorder, step workersvc.WorkerRunnableStep) error {
	return service.RecordEvidence(ctx, repository.ExecutionEvidenceReport{Claim: evidenceClaim(step), Producer: repository.EvidenceController,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceObservationLost, ObservedAt: c.now()}})
}

func (c *Controller) evidenceJobUID(state repository.ExecutionEvidenceReconciliation, observedUID string) string {
	if state.Binding.JobUID != "" {
		if state.Binding.Namespace != c.namespace {
			return ""
		}
		return state.Binding.JobUID
	}
	return observedUID
}

func (c *Controller) cleanupEvidence(ctx context.Context, step workersvc.WorkerRunnableStep, state repository.ExecutionEvidenceReconciliation, observedUID string) error {
	if !supportedEvidenceDescriptor(state.Evidence.Descriptor) || c.evidenceJobUID(state, observedUID) == "" {
		return nil
	}
	job, err := c.client.GetJob(ctx, c.namespace, jobName(step.JobID))
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err == nil {
		err = c.cleanupEvidenceJob(ctx, step, job, state, observedUID)
	}
	if err != nil && state.Binding.JobUID == "" && observedUID != "" {
		if c.pendingEvidenceCleanup == nil {
			c.pendingEvidenceCleanup = make(map[string]string)
		}
		c.pendingEvidenceCleanup[step.JobID] = observedUID
	}
	return err
}

func (c *Controller) retryEvidenceCleanup(ctx context.Context) error {
	if len(c.pendingEvidenceCleanup) == 0 {
		return nil
	}
	service, ok := c.service.(evidenceExecutionService)
	if !ok {
		return repository.ErrExecutionEvidenceRequired
	}
	var cleanupErrors []error
	for jobID, observedUID := range c.pendingEvidenceCleanup {
		state, err := service.ReadEvidenceReconciliation(ctx, jobID)
		if err == nil {
			if state.Evidence.ExecutionJobID != jobID || !supportedEvidenceDescriptor(state.Evidence.Descriptor) || !domain.IsTerminalExecutionJobStatus(state.Status) {
				err = repository.ErrExecutionEvidenceInvalid
			} else {
				err = c.cleanupEvidence(ctx, workersvc.WorkerRunnableStep{JobID: jobID}, state, observedUID)
				delete(c.terminalLogsPersisted, jobID)
			}
		}
		if err != nil {
			cleanupErrors = append(cleanupErrors, err)
			continue
		}
		delete(c.pendingEvidenceCleanup, jobID)
	}
	return errors.Join(cleanupErrors...)
}

func (c *Controller) matchesEvidenceCleanup(job *batchv1.Job, state repository.ExecutionEvidenceReconciliation, observedUID string) bool {
	expectedUID := c.evidenceJobUID(state, observedUID)
	return expectedUID != "" && job != nil && string(job.UID) == expectedUID && job.Namespace == c.namespace &&
		job.Name == jobName(state.Evidence.ExecutionJobID) && matchesEvidenceJob(job, state.Evidence)
}

func (c *Controller) cleanupEvidenceJob(ctx context.Context, step workersvc.WorkerRunnableStep, job *batchv1.Job, state repository.ExecutionEvidenceReconciliation, observedUID string) error {
	if !supportedEvidenceDescriptor(state.Evidence.Descriptor) || !c.matchesEvidenceCleanup(job, state, observedUID) || job.DeletionTimestamp != nil {
		return nil
	}
	if c.logSink != nil && state.Status != domain.ExecutionJobStatusCanceled && state.Binding.PodUID != "" {
		if logErr := c.collectEvidenceTerminalLogs(ctx, step, job, state.Binding); logErr != nil {
			logWorkloadLifecycle("WARN", "k8s_log_persistence_failed", step, job, nil, observability.LifecycleValue("reason", "terminal_log_collection_failed"))
			return logErr
		}
	}
	err := c.client.DeleteJob(ctx, c.namespace, job.Name, string(job.UID))
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

func (c *Controller) collectEvidenceTerminalLogs(ctx context.Context, step workersvc.WorkerRunnableStep, job *batchv1.Job, binding repository.WorkloadBinding) error {
	pod, err := c.boundEvidencePod(ctx, job, binding)
	if err != nil || pod == nil || !buildContainerTerminated(*pod) {
		return err
	}
	if step.StepID == "" {
		durable, readErr := c.service.GetExecutionJob(ctx, step.JobID)
		if readErr != nil {
			return readErr
		}
		if durable.ID != step.JobID || durable.BuildID == "" || durable.StepID == "" {
			return fmt.Errorf("execution job %q has no valid step log identity", step.JobID)
		}
		step.BuildID, step.StepID, step.StepIndex, step.StepName = durable.BuildID, durable.StepID, durable.StepIndex, durable.Name
	}
	return c.collectTerminatedPodLogs(ctx, step, *pod)
}

func evidenceWorkloadDigest(args []string, cachePlan string) string {
	if cachePlan != "" {
		args = append([]string{cachePlan}, args...)
	}
	return domain.ExecutionLauncherArgsDigest(args)
}

func renderEvidenceJob(namespace string, step workersvc.WorkerRunnableStep, config EvidenceJobConfig) *batchv1.Job {
	job := buildJob(namespace, step)
	spec := &job.Spec.Template.Spec
	spec.ServiceAccountName = config.ServiceAccount
	for _, name := range []string{"execution-tools", "execution-control"} {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}
	timeout := 0
	if config.CommandTimeoutEnabled {
		timeout = step.TimeoutSeconds
	}
	build := &spec.Containers[0]
	build.Command = []string{evidenceLauncherPath}
	build.Args = append([]string{strconv.Itoa(timeout), step.Command}, build.Args...)
	build.SecurityContext = &corev1.SecurityContext{AllowPrivilegeEscalation: boolPtr(false)}
	build.VolumeMounts = append(build.VolumeMounts,
		corev1.VolumeMount{Name: "execution-tools", MountPath: "/coyote-execution", ReadOnly: true},
		corev1.VolumeMount{Name: "execution-control", MountPath: "/coyote-execution-control", ReadOnly: true},
	)
	installer, installerVolumes := evidenceInstallerSpec(step.JobID, config, timeout > 0)
	spec.InitContainers = []corev1.Container{installer}
	spec.Volumes = append(spec.Volumes, installerVolumes...)
	if config.WorkspaceEnabled {
		prepare, tokenVolume := evidenceWorkspacePrepareSpec(step.JobID, config)
		spec.InitContainers = append(spec.InitContainers, prepare)
		spec.Volumes = append(spec.Volumes, tokenVolume, corev1.Volume{Name: "execution-preparation", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}
	observer, volumes := evidenceObserverSpec(step.JobID, config)
	if config.CacheEnabled && step.Cache != nil {
		plan, _ := json.Marshal(executionprotocol.CachePlan{Config: *step.Cache, Image: step.Image, WorkingDir: step.WorkingDir})
		job.Spec.Template.Annotations[evidenceCachePlanAnnotation] = string(plan)
		preset, _ := cachepkg.ResolvePreset(step.Cache.Preset, step.WorkingDir)
		build.VolumeMounts = append(build.VolumeMounts, cacheBuildMounts(preset)...)
		prepare, tokenVolume := evidenceCachePrepareSpec(step.JobID, config, string(plan))
		spec.InitContainers = append(spec.InitContainers, prepare)
		spec.Volumes = append(spec.Volumes, tokenVolume)
		for _, name := range []string{"cache", "cache-helper-state"} {
			spec.Volumes = append(spec.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		}
		volumes = append(volumes, addEvidenceCacheSave(&observer, string(plan)))
	}
	spec.Containers = append(spec.Containers, observer)
	spec.Volumes = append(spec.Volumes, volumes...)
	return job
}

func evidenceCachePrepareSpec(jobID string, config EvidenceJobConfig, cachePlan string) (corev1.Container, corev1.Volume) {
	container := corev1.Container{Name: "execution-cache-restore", Image: config.WorkerImage, ImagePullPolicy: corev1.PullIfNotPresent, Resources: helperContainerResources(),
		Command:      []string{"/app/worker", "execution-evidence", "prepare-cache"},
		Env:          append(evidenceHelperEnvironment(jobID, config), corev1.EnvVar{Name: "COYOTE_EXECUTION_CACHE_PLAN", Value: cachePlan}),
		VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace", ReadOnly: true}, {Name: "cache", MountPath: cacheHelperRoot}, {Name: "cache-helper-state", MountPath: cacheHelperStateRoot}},
	}
	token := mountEvidenceRole(&container, domain.WorkspaceHelperRoleEvidenceCacheRestore)
	mountEvidenceCA(&container, config)
	return container, token
}

func addEvidenceCacheSave(observer *corev1.Container, cachePlan string) corev1.Volume {
	observer.Env = append(observer.Env, corev1.EnvVar{Name: "COYOTE_EXECUTION_CACHE_PLAN", Value: cachePlan})
	observer.VolumeMounts = append(observer.VolumeMounts, corev1.VolumeMount{Name: "cache", MountPath: cacheHelperRoot, ReadOnly: true}, corev1.VolumeMount{Name: "cache-helper-state", MountPath: cacheHelperStateRoot, ReadOnly: true})
	return mountEvidenceRole(observer, domain.WorkspaceHelperRoleEvidenceCacheSave)
}

func evidenceWorkspacePrepareSpec(jobID string, config EvidenceJobConfig) (corev1.Container, corev1.Volume) {
	container := corev1.Container{Name: "execution-workspace-prepare", Image: config.WorkerImage, ImagePullPolicy: corev1.PullIfNotPresent, Resources: helperContainerResources(),
		Command: []string{"/app/worker", "execution-evidence", "prepare-workspace"}, Env: evidenceHelperEnvironment(jobID, config),
		VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace"}, {Name: "execution-preparation", MountPath: "/coyote-execution-preparation"}},
	}
	token := mountEvidenceRole(&container, domain.WorkspaceHelperRoleEvidencePrepare)
	mountEvidenceCA(&container, config)
	return container, token
}

func evidenceInstallerSpec(jobID string, config EvidenceJobConfig, timed bool) (corev1.Container, []corev1.Volume) {
	installer := corev1.Container{
		Name: evidenceInstallerName, Image: config.WorkerImage, ImagePullPolicy: corev1.PullIfNotPresent, Resources: evidenceCompanionResources(),
		Command: []string{"/app/worker", "execution-evidence", "install"}, VolumeMounts: []corev1.VolumeMount{{Name: "execution-tools", MountPath: "/coyote-execution"}},
	}
	if !timed {
		return installer, nil
	}
	installer.Command[2] = "install-timed"
	installer.Env = evidenceHelperEnvironment(jobID, config)
	token := mountEvidenceRole(&installer, domain.WorkspaceHelperRoleEvidenceTimeout)
	mountEvidenceCA(&installer, config)
	return installer, []corev1.Volume{token}
}

func evidenceObserverSpec(jobID string, config EvidenceJobConfig) (corev1.Container, []corev1.Volume) {
	observer := corev1.Container{
		Name: evidenceObserverName, Image: config.WorkerImage, ImagePullPolicy: corev1.PullIfNotPresent, Resources: evidenceCompanionResources(),
		Command:      []string{"/app/worker", "execution-evidence", "observe"},
		Env:          evidenceHelperEnvironment(jobID, config),
		VolumeMounts: []corev1.VolumeMount{{Name: "execution-control", MountPath: "/coyote-execution-control"}},
	}
	var volumes []corev1.Volume
	for _, role := range []domain.WorkspaceHelperRole{domain.WorkspaceHelperRoleEvidenceLaunch, domain.WorkspaceHelperRoleEvidenceObserve} {
		volumes = append(volumes, mountEvidenceRole(&observer, role))
	}
	if config.WorkspaceEnabled || config.ArtifactEnabled {
		observer.VolumeMounts = append(observer.VolumeMounts, corev1.VolumeMount{Name: "workspace", MountPath: "/workspace", ReadOnly: true})
	}
	if config.WorkspaceEnabled {
		observer.Env = append(observer.Env, corev1.EnvVar{Name: "COYOTE_EXECUTION_EVIDENCE_WORKSPACE", Value: "/workspace"})
		volumes = append(volumes, mountEvidenceRole(&observer, domain.WorkspaceHelperRoleEvidencePublish))
	}
	if config.ArtifactEnabled {
		observer.Env = append(observer.Env, corev1.EnvVar{Name: "COYOTE_EXECUTION_EVIDENCE_ARTIFACT_ROOT", Value: "/workspace"})
		volumes = append(volumes, mountEvidenceRole(&observer, domain.WorkspaceHelperRoleEvidenceArtifact))
	}
	if config.CAConfigMap != "" {
		volumes = append(volumes, corev1.Volume{Name: "execution-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: config.CAConfigMap}}}})
		mountEvidenceCA(&observer, config)
	}
	return observer, volumes
}

func evidenceHelperEnvironment(jobID string, config EvidenceJobConfig) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "COYOTE_EXECUTION_EVIDENCE_ORIGIN", Value: config.HTTPSOrigin},
		{Name: "COYOTE_WORKSPACE_HELPER_EXECUTION_JOB_ID", Value: jobID},
		{Name: "COYOTE_WORKSPACE_HELPER_POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"}}},
	}
	if config.CAConfigMap != "" {
		env = append(env, corev1.EnvVar{Name: "COYOTE_EXECUTION_EVIDENCE_CA_FILE", Value: evidenceTokenDirectory + "trust/ca.crt"})
	}
	return env
}

func mountEvidenceCA(container *corev1.Container, config EvidenceJobConfig) {
	if config.CAConfigMap != "" {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "execution-ca", MountPath: evidenceTokenDirectory + "trust", ReadOnly: true})
	}
}

func mountEvidenceRole(container *corev1.Container, role domain.WorkspaceHelperRole) corev1.Volume {
	audience, _ := workspaceHelperAudience(role)
	name := string(role) + "-token"
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: evidenceTokenDirectory + string(role), ReadOnly: true})
	return helperCapabilityVolume(name, audience)
}

func evidenceCompanionResources() corev1.ResourceRequirements {
	resources := helperContainerResources()
	resources.Requests[corev1.ResourceCPU] = resource.MustParse("25m")
	resources.Limits[corev1.ResourceCPU] = resource.MustParse("150m")
	resources.Requests[corev1.ResourceMemory] = resource.MustParse("32Mi")
	resources.Limits[corev1.ResourceMemory] = resource.MustParse("96Mi")
	return resources
}

package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	cachepkg "github.com/coyote-ci/coyote-ci/backend/internal/cache"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	workersvc "github.com/coyote-ci/coyote-ci/backend/internal/service/worker"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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

func PrepareEvidenceJob(ctx context.Context, evidence repository.ExecutionEvidenceRepository, namespace string, step workersvc.WorkerRunnableStep, config EvidenceJobConfig) (*batchv1.Job, error) {
	if evidence == nil || step.ClaimToken == "" || step.Command == "" || config.WorkerImage == "" || config.ServiceAccount == "" {
		return nil, errors.New("evidence Job requires a claimed command, trusted worker image, service account and durable repository")
	}
	if _, err := executionprotocol.NewClient(config.HTTPSOrigin, nil); err != nil {
		return nil, err
	}
	var components []cachepkg.Component
	if config.CacheEnabled && step.Cache != nil {
		var err error
		components, err = cachepkg.ResolvePresetComponents(step.Cache.Preset, step.WorkingDir)
		if err != nil {
			return nil, err
		}
	}
	job := renderEvidenceJob(namespace, step, config)
	claim := repository.ExecutionEvidenceClaim{JobID: step.JobID, ClaimDigest: domain.ExecutionJobClaimDigest(step.ClaimToken)}
	descriptor := domain.ExecutionEvidenceDescriptor{
		ProtocolVersion: 1, Backend: domain.EvidenceBackendKubernetes,
		LauncherArgsDigest: evidenceWorkloadDigest(job.Spec.Template.Spec.Containers[0].Args, job.Spec.Template.Annotations[evidenceCachePlanAnnotation]),
		Operations:         make(map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy),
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
	container := corev1.Container{Name: "execution-cache-restore", Image: config.WorkerImage, ImagePullPolicy: corev1.PullAlways, Resources: helperContainerResources(),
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
	container := corev1.Container{Name: "execution-workspace-prepare", Image: config.WorkerImage, ImagePullPolicy: corev1.PullAlways, Resources: helperContainerResources(),
		Command: []string{"/app/worker", "execution-evidence", "prepare-workspace"}, Env: evidenceHelperEnvironment(jobID, config),
		VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace"}, {Name: "execution-preparation", MountPath: "/coyote-execution-preparation"}},
	}
	token := mountEvidenceRole(&container, domain.WorkspaceHelperRoleEvidencePrepare)
	mountEvidenceCA(&container, config)
	return container, token
}

func evidenceInstallerSpec(jobID string, config EvidenceJobConfig, timed bool) (corev1.Container, []corev1.Volume) {
	installer := corev1.Container{
		Name: evidenceInstallerName, Image: config.WorkerImage, ImagePullPolicy: corev1.PullAlways, Resources: evidenceCompanionResources(),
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
		Name: evidenceObserverName, Image: config.WorkerImage, ImagePullPolicy: corev1.PullAlways, Resources: evidenceCompanionResources(),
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

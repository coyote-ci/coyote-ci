package kubernetes

import (
	"context"
	"errors"
	"strconv"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	workersvc "github.com/coyote-ci/coyote-ci/backend/internal/service/worker"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const evidenceTokenDirectory = "/var/run/secrets/coyote/execution/"

type EvidenceJobConfig struct {
	WorkerImage           string
	ServiceAccount        string
	HTTPSOrigin           string
	CAConfigMap           string
	CommandTimeoutEnabled bool
}

func PrepareEvidenceJob(ctx context.Context, evidence repository.ExecutionEvidenceRepository, namespace string, step workersvc.WorkerRunnableStep, config EvidenceJobConfig) (*batchv1.Job, error) {
	if evidence == nil || step.ClaimToken == "" || step.Command == "" || config.WorkerImage == "" || config.ServiceAccount == "" {
		return nil, errors.New("evidence Job requires a claimed command, trusted worker image, service account and durable repository")
	}
	if _, err := executionprotocol.NewClient(config.HTTPSOrigin, nil); err != nil {
		return nil, err
	}
	job := renderEvidenceJob(namespace, step, config)
	claim := repository.ExecutionEvidenceClaim{JobID: step.JobID, ClaimDigest: domain.ExecutionJobClaimDigest(step.ClaimToken)}
	descriptor := domain.ExecutionEvidenceDescriptor{
		ProtocolVersion: 1, Backend: domain.EvidenceBackendKubernetes,
		LauncherArgsDigest: domain.ExecutionLauncherArgsDigest(job.Spec.Template.Spec.Containers[0].Args),
	}
	if err := evidence.PrepareEvidence(ctx, claim, descriptor); err != nil {
		return nil, err
	}
	return job, nil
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
	spec.InitContainers = []corev1.Container{{
		Name: evidenceInstallerName, Image: config.WorkerImage, ImagePullPolicy: corev1.PullAlways, Resources: evidenceCompanionResources(),
		Command: []string{"/app/worker", "execution-evidence", "install"}, VolumeMounts: []corev1.VolumeMount{{Name: "execution-tools", MountPath: "/coyote-execution"}},
	}}
	observer, volumes := evidenceObserverSpec(step.JobID, config)
	spec.Containers = append(spec.Containers, observer)
	spec.Volumes = append(spec.Volumes, volumes...)
	return job
}

func evidenceObserverSpec(jobID string, config EvidenceJobConfig) (corev1.Container, []corev1.Volume) {
	observer := corev1.Container{
		Name: evidenceObserverName, Image: config.WorkerImage, ImagePullPolicy: corev1.PullAlways, Resources: evidenceCompanionResources(),
		Command: []string{"/app/worker", "execution-evidence", "observe"},
		Env: []corev1.EnvVar{
			{Name: "COYOTE_EXECUTION_EVIDENCE_ORIGIN", Value: config.HTTPSOrigin},
			{Name: "COYOTE_WORKSPACE_HELPER_EXECUTION_JOB_ID", Value: jobID},
			{Name: "COYOTE_WORKSPACE_HELPER_POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"}}},
		},
		VolumeMounts: []corev1.VolumeMount{{Name: "execution-control", MountPath: "/coyote-execution-control"}},
	}
	var volumes []corev1.Volume
	for _, role := range []domain.WorkspaceHelperRole{domain.WorkspaceHelperRoleEvidenceLaunch, domain.WorkspaceHelperRoleEvidenceObserve} {
		audience, _ := workspaceHelperAudience(role)
		name := string(role) + "-token"
		volumes = append(volumes, helperCapabilityVolume(name, audience))
		observer.VolumeMounts = append(observer.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: evidenceTokenDirectory + string(role), ReadOnly: true})
	}
	if config.CAConfigMap != "" {
		volumes = append(volumes, corev1.Volume{Name: "execution-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: config.CAConfigMap}}}})
		observer.VolumeMounts = append(observer.VolumeMounts, corev1.VolumeMount{Name: "execution-ca", MountPath: evidenceTokenDirectory + "trust", ReadOnly: true})
		observer.Env = append(observer.Env, corev1.EnvVar{Name: "COYOTE_EXECUTION_EVIDENCE_CA_FILE", Value: evidenceTokenDirectory + "trust/ca.crt"})
	}
	return observer, volumes
}

func evidenceCompanionResources() corev1.ResourceRequirements {
	resources := helperContainerResources()
	resources.Requests[corev1.ResourceCPU] = resource.MustParse("25m")
	resources.Limits[corev1.ResourceCPU] = resource.MustParse("150m")
	resources.Requests[corev1.ResourceMemory] = resource.MustParse("32Mi")
	resources.Limits[corev1.ResourceMemory] = resource.MustParse("96Mi")
	return resources
}

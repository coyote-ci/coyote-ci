package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"

	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

const workspaceHelperPrepareAudience = "coyote-ci-workspace-helper-prepare"
const workspaceHelperPublishAudience = "coyote-ci-workspace-helper-publish"
const workspaceHelperCacheRestoreAudience = "coyote-ci-workspace-helper-cache-restore"
const workspaceHelperCacheSaveAudience = "coyote-ci-workspace-helper-cache-save"
const workspaceHelperArtifactCollectAudience = "coyote-ci-workspace-helper-artifact-collect"
const executionClaimDigestAnnotation = "coyote-ci.io/execution-claim-digest"

var ErrWorkloadIdentityUnauthorized = errors.New("kubernetes workload identity is unauthorized")

type workloadIdentityClient interface {
	CreateTokenReview(context.Context, *authenticationv1.TokenReview) (*authenticationv1.TokenReview, error)
	GetPod(context.Context, string, string) (*corev1.Pod, error)
}

type WorkloadIdentityVerifier struct {
	expectedNamespace      string
	client                 workloadIdentityClient
	expectedServiceAccount string
}

func NewWorkloadIdentityVerifier(kubeconfig string, expectedServiceAccount string, namespace string) (*WorkloadIdentityVerifier, error) {
	config, err := kubernetesConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return NewWorkloadIdentityVerifierWithClient(&workloadIdentityClientset{client: client}, expectedServiceAccount, namespace)
}

func NewWorkloadIdentityVerifierWithClient(client workloadIdentityClient, expectedServiceAccount string, namespace string) (*WorkloadIdentityVerifier, error) {
	if client == nil || strings.TrimSpace(expectedServiceAccount) == "" || strings.TrimSpace(namespace) == "" {
		return nil, errors.New("workload identity verifier requires client and service account")
	}
	return &WorkloadIdentityVerifier{client: client, expectedServiceAccount: strings.TrimSpace(expectedServiceAccount), expectedNamespace: strings.TrimSpace(namespace)}, nil
}

func (v *WorkloadIdentityVerifier) VerifyWorkspaceHelper(ctx context.Context, token string, executionJobID string, podUID string, role domain.WorkspaceHelperRole) (service.VerifiedWorkloadIdentity, error) {
	audience, err := workspaceHelperAudience(role)
	if err != nil || strings.TrimSpace(token) == "" || strings.TrimSpace(executionJobID) == "" || strings.TrimSpace(podUID) == "" {
		return service.VerifiedWorkloadIdentity{}, ErrWorkloadIdentityUnauthorized
	}
	review, err := v.client.CreateTokenReview(ctx, &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{audience}}})
	if err != nil {
		return service.VerifiedWorkloadIdentity{}, classifyHelperEvidenceError(err)
	}
	if review == nil {
		return service.VerifiedWorkloadIdentity{}, ErrWorkloadIdentityUnauthorized
	}
	if review.Status.Error != "" {
		return service.VerifiedWorkloadIdentity{}, service.ErrResourceEvidenceUnavailable
	}
	if !review.Status.Authenticated || !containsString(review.Status.Audiences, audience) {
		return service.VerifiedWorkloadIdentity{}, ErrWorkloadIdentityUnauthorized
	}
	namespace, serviceAccountOK := serviceAccountNamespace(review.Status.User.Username, v.expectedServiceAccount)
	podName := tokenExtra(review.Status.User.Extra, "authentication.kubernetes.io/pod-name")
	tokenPodUID := tokenExtra(review.Status.User.Extra, "authentication.kubernetes.io/pod-uid")
	if !serviceAccountOK || namespace != v.expectedNamespace || podName == "" || tokenPodUID != strings.TrimSpace(podUID) {
		return service.VerifiedWorkloadIdentity{}, ErrWorkloadIdentityUnauthorized
	}
	pod, err := v.client.GetPod(ctx, namespace, podName)
	if err != nil {
		return service.VerifiedWorkloadIdentity{}, classifyHelperEvidenceError(err)
	}
	if pod == nil || string(pod.UID) != tokenPodUID || pod.Labels["coyote-ci.io/execution-job-id"] != strings.TrimSpace(executionJobID) {
		return service.VerifiedWorkloadIdentity{}, ErrWorkloadIdentityUnauthorized
	}
	claimDigest := strings.TrimSpace(pod.Annotations[executionClaimDigestAnnotation])
	if claimDigest == "" {
		return service.VerifiedWorkloadIdentity{}, ErrWorkloadIdentityUnauthorized
	}
	owner := metav1.GetControllerOf(pod)
	if pod.Namespace != namespace || owner == nil || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != jobName(executionJobID) || owner.UID == "" {
		return service.VerifiedWorkloadIdentity{}, ErrWorkloadIdentityUnauthorized
	}
	return service.VerifiedWorkloadIdentity{PodName: podName, Namespace: namespace, JobUID: string(owner.UID), ExecutionJobID: strings.TrimSpace(executionJobID), PodUID: tokenPodUID, ClaimDigest: claimDigest}, nil
}

func (v *WorkloadIdentityVerifier) VerifyPodResources(ctx context.Context, capability domain.WorkspaceHelperCapability, resources domain.ExecutionResources) error {
	pod, err := v.client.GetPod(ctx, v.expectedNamespace, capability.PodName)
	if err != nil {
		return classifyHelperEvidenceError(err)
	}
	if pod == nil {
		return errors.Join(ErrWorkloadIdentityUnauthorized, service.ErrWorkspaceHelperUnauthorized)
	}
	owner := metav1.GetControllerOf(pod)
	if pod.Namespace != v.expectedNamespace || string(pod.UID) != capability.PodUID || pod.Labels["coyote-ci.io/execution-job-id"] != capability.ExecutionJobID || owner == nil || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != jobName(capability.ExecutionJobID) || string(owner.UID) != capability.JobUID {
		return errors.Join(ErrWorkloadIdentityUnauthorized, service.ErrWorkspaceHelperUnauthorized)
	}
	if evidenceErr := verifyPodResources(pod, &resources); evidenceErr != nil {
		return fmt.Errorf("%w: %v", service.ErrResourceMismatch, evidenceErr)
	}
	return nil
}

func classifyHelperEvidenceError(err error) error {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		switch status.Status().Code {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return service.ErrResourceEvidenceUnavailable
		}
		if apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) {
			return service.ErrResourceEvidenceUnavailable
		}
	} else {
		var networkError net.Error
		var dnsError *net.DNSError
		if errors.As(err, &networkError) && networkError.Timeout() || errors.As(err, &dnsError) && dnsError.IsTemporary ||
			errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
			errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return service.ErrResourceEvidenceUnavailable
		}
	}
	return errors.Join(ErrWorkloadIdentityUnauthorized, service.ErrWorkspaceHelperUnauthorized)
}

func workspaceHelperAudience(role domain.WorkspaceHelperRole) (string, error) {
	switch role {
	case domain.WorkspaceHelperRolePrepare:
		return workspaceHelperPrepareAudience, nil
	case domain.WorkspaceHelperRolePublish:
		return workspaceHelperPublishAudience, nil
	case domain.WorkspaceHelperRoleCacheRestore:
		return workspaceHelperCacheRestoreAudience, nil
	case domain.WorkspaceHelperRoleCacheSave:
		return workspaceHelperCacheSaveAudience, nil
	case domain.WorkspaceHelperRoleArtifactCollect:
		return workspaceHelperArtifactCollectAudience, nil
	case domain.WorkspaceHelperRoleEvidenceLaunch:
		return "coyote-ci-evidence-launch", nil
	case domain.WorkspaceHelperRoleEvidenceObserve:
		return "coyote-ci-evidence-observe", nil
	case domain.WorkspaceHelperRoleEvidenceTimeout:
		return "coyote-ci-evidence-timeout-prepare", nil
	case domain.WorkspaceHelperRoleEvidencePrepare, domain.WorkspaceHelperRoleEvidencePublish, domain.WorkspaceHelperRoleEvidenceCacheRestore, domain.WorkspaceHelperRoleEvidenceCacheSave, domain.WorkspaceHelperRoleEvidenceArtifact:
		return "coyote-ci-" + string(role), nil
	default:
		return "", fmt.Errorf("%w: unsupported helper role", ErrWorkloadIdentityUnauthorized)
	}
}

func tokenExtra(extra map[string]authenticationv1.ExtraValue, key string) string {
	values := extra[key]
	if len(values) != 1 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

func serviceAccountNamespace(username string, expectedServiceAccount string) (string, bool) {
	parts := strings.Split(strings.TrimSpace(username), ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" || strings.TrimSpace(parts[2]) == "" || parts[3] != expectedServiceAccount {
		return "", false
	}
	return parts[2], true
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

type workloadIdentityClientset struct{ client kubernetes.Interface }

func (c *workloadIdentityClientset) CreateTokenReview(ctx context.Context, review *authenticationv1.TokenReview) (*authenticationv1.TokenReview, error) {
	return c.client.AuthenticationV1().TokenReviews().Create(ctx, review, metav1.CreateOptions{})
}

func (c *workloadIdentityClientset) GetPod(ctx context.Context, namespace string, name string) (*corev1.Pod, error) {
	return c.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c *workloadIdentityClientset) GetJob(ctx context.Context, namespace string, name string) (*batchv1.Job, error) {
	return c.client.BatchV1().Jobs(namespace).Get(ctx, name, metav1.GetOptions{})
}

func kubernetesConfig(kubeconfig string) (*rest.Config, error) {
	config, err := rest.InClusterConfig()
	if err == nil {
		return config, nil
	}
	return clientcmd.BuildConfigFromFlags("", kubeconfig)
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	workspacepkg "github.com/coyote-ci/coyote-ci/backend/internal/workspace"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const workspaceHelperWorkspacePath = "COYOTE_WORKSPACE_PATH"

const (
	workspaceHelperPodName   = "COYOTE_WORKSPACE_HELPER_POD_NAME"
	workspaceHelperNamespace = "COYOTE_WORKSPACE_HELPER_NAMESPACE"
)

type workspacePublishPodClient interface {
	Get(context.Context, string, metav1.GetOptions) (*corev1.Pod, error)
}

var newWorkspacePublishPodClient = func() (workspacePublishPodClient, error) {
	config, configErr := rest.InClusterConfig()
	if configErr != nil {
		return nil, errors.New("in-cluster Kubernetes configuration is unavailable")
	}
	return newHelperPodClient(config, strings.TrimSpace(os.Getenv(workspaceHelperNamespace)))
}

func newHelperPodClient(config *rest.Config, namespace string) (workspacePublishPodClient, error) {
	config = rest.CopyConfig(config)
	config.Wrap(func(transport http.RoundTripper) http.RoundTripper { return helperPodTransport{transport} })
	client, clientErr := kubernetes.NewForConfig(config)
	if clientErr != nil {
		return nil, errors.New("invalid Kubernetes Pod client configuration")
	}
	return helperPodClient{client.CoreV1().RESTClient(), namespace}, nil
}

type helperPodClient struct {
	client    rest.Interface
	namespace string
}

type helperPodRetryAfterKey struct{}

type helperPodTransport struct{ http.RoundTripper }

func (transport helperPodTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.RoundTripper.RoundTrip(request)
	if response != nil {
		if retryAfter, ok := request.Context().Value(helperPodRetryAfterKey{}).(*time.Time); ok {
			*retryAfter = helperRetryAfter(response.Header.Get("Retry-After"), time.Now())
		}
	}
	return response, err
}

func (client helperPodClient) Get(ctx context.Context, name string, options metav1.GetOptions) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	var retryAfter time.Time
	requestCtx := context.WithValue(ctx, helperPodRetryAfterKey{}, &retryAfter)
	err := client.client.Get().Namespace(client.namespace).Resource("pods").Name(name).
		VersionedParams(&options, metav1.ParameterCodec).MaxRetries(0).Do(requestCtx).Into(pod)
	if err != nil {
		failure := helperPodFailure(err)
		if retryAfter.After(failure.retryAfter) {
			failure.retryAfter = retryAfter
		}
		return nil, failure
	}
	return pod, nil
}

func helperPodFailure(err error) *helperRequestError {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Code == 0 {
		return helperTransportFailure(err)
	}
	failure := &helperRequestError{status: int(status.Status().Code), cause: err}
	switch failure.status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		failure.transient = true
	case http.StatusInternalServerError:
		failure.transient = apierrors.IsServerTimeout(err)
	}
	if seconds, suggested := apierrors.SuggestsClientDelay(err); suggested {
		failure.retryAfter = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	return failure
}

func runWorkspacePublish(ctx context.Context) error {
	apiURL := strings.TrimRight(strings.TrimSpace(os.Getenv(workspaceHelperAPIURL)), "/")
	tokenPath := strings.TrimSpace(os.Getenv(workspaceHelperTokenPath))
	executionJobID := strings.TrimSpace(os.Getenv(workspaceHelperExecutionJobID))
	podUID := strings.TrimSpace(os.Getenv(workspaceHelperPodUID))
	workspacePath := strings.TrimSpace(os.Getenv(workspaceHelperWorkspacePath))
	if apiURL == "" || tokenPath == "" || executionJobID == "" || podUID == "" || workspacePath == "" {
		return errors.New("workspace publish requires internal API URL, token path, execution job ID, pod UID, and workspace path")
	}
	session := &helperSession{apiURL: apiURL, tokenPath: tokenPath, executionJobID: executionJobID, podUID: podUID, role: domain.WorkspaceHelperRolePublish}
	return runWithHelperCapability(ctx, session, "workspace publish", func(capability helperCapability) error {
		attemptCtx, cancel := capability.limit.context(ctx)
		defer cancel()
		return publishWorkspaceArchive(attemptCtx, session, capability.token, workspacePath)
	})
}

func publishWorkspaceArchive(ctx context.Context, session *helperSession, capability, workspacePath string) error {
	archive, publication, archiveErr := workspacepkg.ArchiveDirectory(ctx, workspacePath)
	if archiveErr != nil {
		return archiveErr
	}
	defer func() { _ = archive.Close() }()
	request, requestErr := http.NewRequestWithContext(ctx, http.MethodPost, session.apiURL+"/api/internal/workspace-helper/publish", archive)
	if requestErr != nil {
		return errors.New("invalid workspace publish request")
	}
	request.Header.Set("Authorization", "Bearer "+capability)
	request.Header.Set("Content-Type", "application/gzip")
	request.Header.Set("Coyote-Execution-Job-ID", session.executionJobID)
	request.Header.Set("Coyote-Pod-UID", session.podUID)
	response, doErr := doHelperRequest(request)
	if doErr != nil {
		return doErr
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("workspace publish: %w", helperResponseFailure(response))
	}
	var payload struct {
		Data api.WorkspaceHelperPublishResponse `json:"data"`
	}
	if decodeErr := json.NewDecoder(response.Body).Decode(&payload); decodeErr != nil {
		return errors.New("invalid workspace publish response")
	}
	if strings.TrimSpace(payload.Data.RevisionID) == "" || strings.TrimSpace(payload.Data.ContentDigest) == "" || payload.Data.SizeBytes < 0 {
		return errors.New("workspace publish returned an invalid publication result")
	}
	if payload.Data.RevisionID != domain.WorkspaceRevisionIDForExecutionJob(session.executionJobID) {
		return errors.New("workspace publish response has an unexpected revision ID")
	}
	if payload.Data.ContentDigest != publication.ContentDigest || publication.SizeBytes == nil || payload.Data.SizeBytes != *publication.SizeBytes {
		return errors.New("workspace publish response does not match local archive")
	}
	return nil
}

func runWorkspacePublishAfterBuild(ctx context.Context) error {
	podName := strings.TrimSpace(os.Getenv(workspaceHelperPodName))
	namespace := strings.TrimSpace(os.Getenv(workspaceHelperNamespace))
	podUID := strings.TrimSpace(os.Getenv(workspaceHelperPodUID))
	if podName == "" || namespace == "" || podUID == "" {
		return errors.New("workspace publish after build requires pod name, namespace, and pod UID")
	}
	client, clientErr := newWorkspacePublishPodClient()
	if clientErr != nil {
		return fmt.Errorf("create Kubernetes Pod client: %w", clientErr)
	}
	buildSucceeded, waitErr := waitForSuccessfulBuild(ctx, client, podName, podUID)
	if waitErr != nil {
		return waitErr
	}
	if !buildSucceeded {
		return nil
	}
	return runWorkspacePublish(ctx)
}

func waitForSuccessfulBuild(ctx context.Context, client workspacePublishPodClient, podName string, podUID string) (bool, error) {
	if client == nil {
		return false, errors.New("workspace publish requires a Kubernetes Pod client")
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		pod, getErr := retrySmallHelperRequest(ctx, "get workspace Pod status", helperRequestLimit{}, func(attemptCtx context.Context) (*corev1.Pod, error) {
			pod, err := client.Get(attemptCtx, strings.TrimSpace(podName), metav1.GetOptions{})
			if err != nil {
				var classified *helperRequestError
				if errors.As(err, &classified) {
					return nil, classified
				}
				return nil, helperPodFailure(err)
			}
			return pod, nil
		})
		if getErr != nil {
			return false, fmt.Errorf("get workspace Pod status: %w", getErr)
		}
		terminal, succeeded, statusErr := buildContainerStatus(pod, podUID)
		if statusErr != nil {
			return false, statusErr
		}
		if terminal {
			return succeeded, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ticker.C:
		}
	}
}

func buildContainerStatus(pod *corev1.Pod, expectedUID string) (bool, bool, error) {
	if pod == nil || string(pod.UID) != strings.TrimSpace(expectedUID) {
		return false, false, errors.New("workspace publish Pod UID does not match helper identity")
	}
	buildDeclared := false
	for _, container := range pod.Spec.Containers {
		if container.Name == "build" {
			buildDeclared = true
			break
		}
	}
	if !buildDeclared {
		return false, false, errors.New("workspace publish Pod has no build container")
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "build" && status.State.Terminated != nil {
			return true, status.State.Terminated.ExitCode == 0, nil
		}
	}
	return false, false, nil
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	workspacepkg "github.com/coyote-ci/coyote-ci/backend/internal/workspace"
)

const (
	workspaceHelperAPIURL         = "COYOTE_INTERNAL_API_URL"
	workspaceHelperTokenPath      = "COYOTE_WORKSPACE_HELPER_TOKEN_PATH"
	workspaceHelperExecutionJobID = "COYOTE_WORKSPACE_HELPER_EXECUTION_JOB_ID"
	workspaceHelperPodUID         = "COYOTE_WORKSPACE_HELPER_POD_UID"
	workspaceHelperDestination    = "COYOTE_WORKSPACE_DESTINATION"
)

var errLeaseTransition = errors.New("execution claim transition")

type workspacePrepareError struct {
	diagnostic workspacepkg.PrepareDiagnostic
	cause      error
}

func (err *workspacePrepareError) Error() string { return err.diagnostic.Message() }
func (err *workspacePrepareError) Unwrap() error { return err.cause }

func runWorkspacePrepareCommand(ctx context.Context, terminationPath string) error {
	observation, err := observeHelperCommand(ctx, domain.WorkspaceHelperRolePrepare, "workspace_prepare", runWorkspacePrepare)
	if err == nil {
		if observation.recovered {
			writeHelperDiagnostic(terminationPath, workspacepkg.HelperRecovered)
		}
		return nil
	}
	var prepareErr *workspacePrepareError
	if !errors.As(err, &prepareErr) {
		prepareErr = &workspacePrepareError{diagnostic: workspacepkg.PrepareUnexpectedFailure, cause: err}
	}
	marker := string(prepareErr.diagnostic)
	if helperRetryExhausted(err) {
		marker += "\n" + workspacepkg.HelperRetryExhausted
	}
	writeHelperDiagnostic(terminationPath, marker)
	return errors.New(prepareErr.Error())
}

func workspacePrepareTransportError(err error, failed, timeout workspacepkg.PrepareDiagnostic) error {
	var networkErr *net.OpError
	if errors.As(err, &networkErr) && networkErr.Op == "dial" && (networkErr.Timeout() || errors.Is(networkErr, os.ErrDeadlineExceeded) || errors.Is(networkErr, context.DeadlineExceeded)) {
		failed = timeout
	}
	return &workspacePrepareError{diagnostic: failed, cause: err}
}

func runWorkspacePrepare(ctx context.Context) error {
	apiURL := strings.TrimRight(strings.TrimSpace(os.Getenv(workspaceHelperAPIURL)), "/")
	tokenPath := strings.TrimSpace(os.Getenv(workspaceHelperTokenPath))
	executionJobID := strings.TrimSpace(os.Getenv(workspaceHelperExecutionJobID))
	podUID := strings.TrimSpace(os.Getenv(workspaceHelperPodUID))
	destination := strings.TrimSpace(os.Getenv(workspaceHelperDestination))
	if apiURL == "" || tokenPath == "" || executionJobID == "" || podUID == "" || destination == "" {
		return errors.New("workspace prepare requires internal API URL, token path, execution job ID, pod UID, and destination")
	}
	session := &helperSession{apiURL: apiURL, tokenPath: tokenPath, executionJobID: executionJobID, podUID: podUID, role: domain.WorkspaceHelperRolePrepare}
	_, err := withHelperCapability(ctx, session, "workspace prepare", func(capability helperCapability) (struct{}, error) {
		return struct{}{}, downloadAndRestoreWorkspace(ctx, apiURL, capability, executionJobID, podUID, destination)
	})
	var prepareErr *workspacePrepareError
	if err == nil || errors.As(err, &prepareErr) {
		return err
	}
	return workspacePrepareTransportError(err, workspacepkg.PrepareCapabilityFailed, workspacepkg.PrepareCapabilityConnectTimeout)
}

func exchangeWorkspacePrepareCapability(ctx context.Context, apiURL string, projectedToken string, executionJobID string, podUID string) (string, error) {
	capability, err := exchangeHelperCapability(ctx, apiURL, projectedToken, executionJobID, podUID, domain.WorkspaceHelperRolePrepare, helperRequestLimit{})
	return capability.token, err
}

func exchangeHelperCapability(ctx context.Context, apiURL, projectedToken, executionJobID, podUID string, role domain.WorkspaceHelperRole, limit helperRequestLimit) (helperCapability, error) {
	body, marshalErr := json.Marshal(api.WorkspaceHelperCapabilityExchangeRequest{ExecutionJobID: executionJobID, PodUID: podUID, Role: string(role)})
	if marshalErr != nil {
		return helperCapability{}, marshalErr
	}
	started := time.Now()
	observation, observed := ctx.Value(helperDiagnosticKey{}).(*helperObservation)
	var retriesBefore int
	if observed {
		retriesBefore = observation.httpRetries
	}
	capability, err := retrySmallHelperRequest(ctx, "workspace capability exchange", limit, func(attemptCtx context.Context) (helperCapability, error) {
		return requestWorkspaceCapability(attemptCtx, apiURL, projectedToken, body)
	})
	if observed {
		retries := observation.httpRetries - retriesBefore
		logHelperOperation(role, "capability_exchange", executionJobID, podUID, started, helperObservation{httpRetries: retries, recovered: retries > 0 && err == nil}, err)
	}
	return capability, err
}

func requestWorkspaceCapability(ctx context.Context, apiURL, projectedToken string, body []byte) (helperCapability, error) {
	response, doErr := postHelperJSON(ctx, apiURL+"/api/internal/workspace-helper/capabilities", projectedToken, bytes.NewReader(body))
	if doErr != nil {
		return helperCapability{}, doErr
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return helperCapability{}, helperResponseFailure(response)
	}
	var responsePayload struct {
		Data api.WorkspaceHelperCapabilityExchangeResponse `json:"data"`
	}
	if decodeErr := json.NewDecoder(response.Body).Decode(&responsePayload); decodeErr != nil {
		return helperCapability{}, helperJSONDecodeFailure("workspace capability", decodeErr)
	}
	if strings.TrimSpace(responsePayload.Data.Capability) == "" {
		return helperCapability{}, errors.New("workspace capability exchange returned no capability")
	}
	capability := helperCapability{token: responsePayload.Data.Capability}
	if responsePayload.Data.ExpiresAt != "" {
		expiresAt, parseErr := time.Parse(time.RFC3339, responsePayload.Data.ExpiresAt)
		if parseErr != nil {
			return helperCapability{}, errors.New("invalid workspace capability expiration")
		}
		capability.limit = helperRequestLimit{expiresAt, "capability expiration"}
	}
	return capability, nil
}

func downloadAndRestoreWorkspace(ctx context.Context, apiURL string, capability helperCapability, executionJobID string, podUID string, destination string) error {
	body, marshalErr := json.Marshal(api.WorkspaceHelperPrepareRequest{ExecutionJobID: executionJobID, PodUID: podUID})
	if marshalErr != nil {
		return &workspacePrepareError{diagnostic: workspacepkg.PrepareDownloadFailed, cause: marshalErr}
	}
	response, doErr := requestHelperArchive(ctx, "workspace prepare", apiURL+"/api/internal/workspace-helper/prepare", capability, body, false)
	if doErr != nil {
		var failure *helperRequestError
		if errors.As(doErr, &failure) && failure.status == http.StatusInternalServerError {
			switch diagnostic := workspacepkg.PrepareDiagnostic(failure.code); diagnostic {
			case workspacepkg.PrepareRevisionUnavailable, workspacepkg.PrepareSourceCheckoutFailed:
				return &workspacePrepareError{diagnostic: diagnostic, cause: doErr}
			}
		}
		return workspacePrepareTransportError(doErr, workspacepkg.PrepareDownloadFailed, workspacepkg.PrepareDownloadConnectTimeout)
	}
	defer func() { _ = response.Body.Close() }()
	digest := strings.TrimSpace(response.Header.Get("Content-Digest"))
	if response.ContentLength < 0 || digest == "" {
		return &workspacePrepareError{diagnostic: workspacepkg.PrepareRestoreFailed}
	}
	size := response.ContentLength
	publication := domain.WorkspaceRevisionPublication{StorageKey: "workspace-revisions/transport.tar.gz", ContentDigest: digest, StorageProvider: domain.StorageProviderFilesystem, SizeBytes: &size}
	archive := &workspaceArchiveDownload{Reader: response.Body}
	if restoreErr := workspacepkg.RestoreArchive(ctx, archive, publication, destination); restoreErr != nil {
		if archive.failed {
			return &workspacePrepareError{diagnostic: workspacepkg.PrepareDownloadFailed, cause: restoreErr}
		}
		return &workspacePrepareError{diagnostic: workspacepkg.PrepareRestoreFailed, cause: restoreErr}
	}
	return nil
}

type workspaceArchiveDownload struct {
	io.Reader
	failed bool
}

func (archive *workspaceArchiveDownload) Read(buffer []byte) (int, error) {
	count, err := archive.Reader.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) {
		archive.failed = true
	}
	return count, err
}

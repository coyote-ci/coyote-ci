package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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

func retryHelperOperation(ctx context.Context, operation func(context.Context) error) error {
	err := operation(ctx)
	if !errors.Is(err, errLeaseTransition) {
		return err
	}
	retryCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 4*time.Second) {
		select {
		case <-retryCtx.Done():
			return retryCtx.Err()
		case <-time.After(delay):
		}
		err = operation(retryCtx)
		if !errors.Is(err, errLeaseTransition) {
			return err
		}
	}
}

func helperHTTPError(operation string, status int) error {
	if status == http.StatusTooEarly {
		return errLeaseTransition
	}
	return fmt.Errorf("%s returned HTTP %d", operation, status)
}

type workspacePrepareError struct {
	diagnostic workspacepkg.PrepareDiagnostic
	cause      error
}

func (err *workspacePrepareError) Error() string { return err.diagnostic.Message() }
func (err *workspacePrepareError) Unwrap() error { return err.cause }

func runWorkspacePrepareCommand(ctx context.Context, terminationPath string) error {
	err := retryHelperOperation(ctx, runWorkspacePrepare)
	if err == nil {
		return nil
	}
	var prepareErr *workspacePrepareError
	if !errors.As(err, &prepareErr) {
		prepareErr = &workspacePrepareError{diagnostic: workspacepkg.PrepareUnexpectedFailure, cause: err}
	}
	if writeErr := os.WriteFile(terminationPath, []byte(prepareErr.diagnostic), 0o644); writeErr != nil {
		log.Print("WARN could not write workspace prepare termination diagnostic")
	}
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
	projectedTokenBytes, readErr := os.ReadFile(tokenPath)
	if readErr != nil {
		return &workspacePrepareError{diagnostic: workspacepkg.PrepareCapabilityFailed, cause: readErr}
	}
	projectedToken := strings.TrimSpace(string(projectedTokenBytes))
	if projectedToken == "" {
		return &workspacePrepareError{diagnostic: workspacepkg.PrepareCapabilityFailed}
	}
	capability, exchangeErr := exchangeWorkspacePrepareCapability(ctx, apiURL, projectedToken, executionJobID, podUID)
	if exchangeErr != nil {
		return workspacePrepareTransportError(exchangeErr, workspacepkg.PrepareCapabilityFailed, workspacepkg.PrepareCapabilityConnectTimeout)
	}
	return downloadAndRestoreWorkspace(ctx, apiURL, capability, executionJobID, podUID, destination)
}

func exchangeWorkspacePrepareCapability(ctx context.Context, apiURL string, projectedToken string, executionJobID string, podUID string) (string, error) {
	return exchangeWorkspaceCapability(ctx, apiURL, projectedToken, executionJobID, podUID, domain.WorkspaceHelperRolePrepare)
}

func exchangeWorkspaceCapability(ctx context.Context, apiURL string, projectedToken string, executionJobID string, podUID string, role domain.WorkspaceHelperRole) (string, error) {
	body, marshalErr := json.Marshal(api.WorkspaceHelperCapabilityExchangeRequest{ExecutionJobID: executionJobID, PodUID: podUID, Role: string(role)})
	if marshalErr != nil {
		return "", marshalErr
	}
	request, requestErr := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/api/internal/workspace-helper/capabilities", bytes.NewReader(body))
	if requestErr != nil {
		return "", requestErr
	}
	request.Header.Set("Authorization", "Bearer "+projectedToken)
	request.Header.Set("Content-Type", "application/json")
	response, doErr := http.DefaultClient.Do(request)
	if doErr != nil {
		return "", doErr
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return "", helperHTTPError("workspace capability exchange", response.StatusCode)
	}
	var responsePayload struct {
		Data api.WorkspaceHelperCapabilityExchangeResponse `json:"data"`
	}
	if decodeErr := json.NewDecoder(response.Body).Decode(&responsePayload); decodeErr != nil {
		return "", decodeErr
	}
	if strings.TrimSpace(responsePayload.Data.Capability) == "" {
		return "", errors.New("workspace capability exchange returned no capability")
	}
	return responsePayload.Data.Capability, nil
}

func downloadAndRestoreWorkspace(ctx context.Context, apiURL string, capability string, executionJobID string, podUID string, destination string) error {
	body, marshalErr := json.Marshal(api.WorkspaceHelperPrepareRequest{ExecutionJobID: executionJobID, PodUID: podUID})
	if marshalErr != nil {
		return &workspacePrepareError{diagnostic: workspacepkg.PrepareDownloadFailed, cause: marshalErr}
	}
	request, requestErr := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/api/internal/workspace-helper/prepare", bytes.NewReader(body))
	if requestErr != nil {
		return &workspacePrepareError{diagnostic: workspacepkg.PrepareDownloadFailed, cause: requestErr}
	}
	request.Header.Set("Authorization", "Bearer "+capability)
	request.Header.Set("Content-Type", "application/json")
	response, doErr := http.DefaultClient.Do(request)
	if doErr != nil {
		return workspacePrepareTransportError(doErr, workspacepkg.PrepareDownloadFailed, workspacepkg.PrepareDownloadConnectTimeout)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		diagnostic := workspacepkg.PrepareDownloadFailed
		if response.StatusCode == http.StatusInternalServerError {
			var payload api.ErrorResponse
			if json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&payload) == nil {
				switch reported := workspacepkg.PrepareDiagnostic(payload.Error.Code); reported {
				case workspacepkg.PrepareRevisionUnavailable, workspacepkg.PrepareSourceCheckoutFailed:
					diagnostic = reported
				}
			}
		}
		return &workspacePrepareError{diagnostic: diagnostic, cause: helperHTTPError("workspace prepare", response.StatusCode)}
	}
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

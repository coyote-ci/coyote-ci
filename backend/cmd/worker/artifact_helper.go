package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func runArtifactCollectAfterBuild(ctx context.Context) error {
	podName := strings.TrimSpace(os.Getenv(workspaceHelperPodName))
	namespace := strings.TrimSpace(os.Getenv(workspaceHelperNamespace))
	podUID := strings.TrimSpace(os.Getenv(workspaceHelperPodUID))
	if podName == "" || namespace == "" || podUID == "" {
		return errors.New("artifact collection requires pod name, namespace, and pod UID")
	}
	client, clientErr := newWorkspacePublishPodClient()
	if clientErr != nil {
		return fmt.Errorf("create Kubernetes Pod client: %w", clientErr)
	}
	buildSucceeded, waitErr := waitForSuccessfulBuild(ctx, client, podName, podUID)
	if waitErr != nil {
		return waitErr
	}
	return collectPodArtifacts(ctx, buildSucceeded)
}

func collectPodArtifacts(ctx context.Context, buildSucceeded bool) error {
	apiURL := strings.TrimRight(strings.TrimSpace(os.Getenv(workspaceHelperAPIURL)), "/")
	tokenPath := strings.TrimSpace(os.Getenv(workspaceHelperTokenPath))
	executionJobID := strings.TrimSpace(os.Getenv(workspaceHelperExecutionJobID))
	podUID := strings.TrimSpace(os.Getenv(workspaceHelperPodUID))
	workspacePath := strings.TrimSpace(os.Getenv(workspaceHelperWorkspacePath))
	if apiURL == "" || tokenPath == "" || executionJobID == "" || podUID == "" || workspacePath == "" {
		return errors.New("artifact collection requires internal API URL, token path, execution job ID, pod UID, and workspace path")
	}
	session := &helperSession{apiURL: apiURL, tokenPath: tokenPath, executionJobID: executionJobID, podUID: podUID, role: domain.WorkspaceHelperRoleArtifactCollect}
	planRequest := fmt.Sprintf(`{"execution_job_id":%q,"pod_uid":%q,"build_succeeded":%t}`, executionJobID, podUID, buildSucceeded)
	plan, err := withHelperCapability(ctx, session, "artifact plan", func(capability helperCapability) (artifactHelperPlan, error) {
		return retrySmallHelperRequest(ctx, "artifact plan", capability.limit, func(attemptCtx context.Context) (artifactHelperPlan, error) {
			return requestArtifactPlan(attemptCtx, apiURL, capability.token, planRequest)
		})
	})
	if err != nil || !plan.Collect {
		return err
	}
	for _, scope := range plan.Scopes {
		if uploadErr := uploadArtifactScope(ctx, session, workspacePath, buildSucceeded, scope.StepID, scope.Patterns); uploadErr != nil {
			return uploadErr
		}
	}
	return nil
}

type artifactHelperPlan struct {
	Collect bool `json:"collect"`
	Scopes  []struct {
		StepID   string   `json:"step_id"`
		Patterns []string `json:"patterns"`
	} `json:"scopes"`
}

func requestArtifactPlan(ctx context.Context, apiURL, capability, body string) (artifactHelperPlan, error) {
	response, doErr := postHelperJSON(ctx, apiURL+"/api/internal/workspace-helper/artifacts/plan", capability, strings.NewReader(body))
	if doErr != nil {
		return artifactHelperPlan{}, doErr
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return artifactHelperPlan{}, helperResponseFailure(response)
	}
	var payload struct {
		Data artifactHelperPlan `json:"data"`
	}
	if decodeErr := json.NewDecoder(response.Body).Decode(&payload); decodeErr != nil {
		return artifactHelperPlan{}, helperJSONDecodeFailure("artifact plan", decodeErr)
	}
	return payload.Data, nil
}

func uploadArtifactScope(ctx context.Context, session *helperSession, workspacePath string, buildSucceeded bool, stepID string, patterns []string) error {
	return filepath.WalkDir(workspacePath, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			return infoErr
		}
		logicalPath, relativeErr := filepath.Rel(workspacePath, path)
		if relativeErr != nil {
			return relativeErr
		}
		logicalPath = filepath.ToSlash(logicalPath)
		matched := false
		for _, pattern := range patterns {
			if artifact.MatchPathPattern(pattern, logicalPath) {
				matched = true
				break
			}
		}
		if !matched {
			return nil
		}
		return runWithHelperCapability(ctx, session, "artifact upload", func(capability helperCapability) error {
			attemptCtx, cancel := capability.limit.context(ctx)
			defer cancel()
			file, openErr := os.Open(path)
			if openErr != nil {
				return errors.New("could not open artifact for upload")
			}
			defer func() { _ = file.Close() }()
			upload, newRequestErr := http.NewRequestWithContext(attemptCtx, http.MethodPost, session.apiURL+"/api/internal/workspace-helper/artifacts/upload", file)
			if newRequestErr != nil {
				return errors.New("invalid artifact upload request")
			}
			upload.Header.Set("Authorization", "Bearer "+capability.token)
			upload.Header.Set("Coyote-Execution-Job-ID", session.executionJobID)
			upload.Header.Set("Coyote-Pod-UID", session.podUID)
			upload.Header.Set("Coyote-Step-ID", stepID)
			upload.Header.Set("Coyote-Artifact-Path", logicalPath)
			upload.Header.Set("Coyote-Build-Succeeded", fmt.Sprintf("%t", buildSucceeded))
			uploadResponse, uploadDoErr := doHelperRequest(upload)
			if uploadDoErr != nil {
				return fmt.Errorf("artifact upload: %w", uploadDoErr)
			}
			defer func() { _ = uploadResponse.Body.Close() }()
			if uploadResponse.StatusCode != http.StatusNoContent {
				return fmt.Errorf("artifact upload: %w", helperResponseFailure(uploadResponse))
			}
			return nil
		})
	})
}

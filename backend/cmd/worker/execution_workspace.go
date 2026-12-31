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
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
	"github.com/google/uuid"
)

type executionWorkspaceCheckpoint struct {
	JobID        string
	PodUID       string
	OutputDigest string
	Fact         domain.ExecutionEvidenceFact
}

func (observer *executionObserver) prepareWorkspace(ctx context.Context, client *executionprotocol.Client, root, checkpointPath string) error {
	role := domain.WorkspaceHelperRoleEvidencePrepare
	var capability string
	fact, err := workspacePreparationReceipt(ctx, observer.jobID, observer.podUID, root, checkpointPath, func() (string, error) {
		if exchangeErr := observer.deliver(ctx, role, false, &capability, nil); exchangeErr != nil {
			return "", exchangeErr
		}
		transfer, cancel := context.WithTimeout(ctx, executionprotocol.TransferLimit)
		defer cancel()
		response, transferErr := client.OpenWorkspacePreparation(transfer, capability)
		if transferErr != nil {
			return "", transferErr
		}
		defer func() { _ = response.Body.Close() }()
		publication, metadataErr := evidenceArchiveMetadata(response)
		if metadataErr != nil {
			return "", metadataErr
		}
		if restoreErr := workspace.RestoreArchive(transfer, response.Body, publication, root); restoreErr != nil {
			return "", restoreErr
		}
		return strings.TrimPrefix(publication.ContentDigest, "sha256:"), nil
	})
	if err != nil {
		return err
	}
	return observer.deliver(ctx, role, true, &capability, func(attempt context.Context, token string) error {
		return client.ReportOperation(attempt, token, fact)
	})
}

func workspacePreparationReceipt(ctx context.Context, jobID, podUID, root, checkpointPath string, restore func() (string, error)) (domain.ExecutionEvidenceFact, error) {
	var empty domain.ExecutionEvidenceFact
	if uuid.Validate(jobID) != nil || podUID == "" {
		return empty, errors.New("workspace preparation requires job and Pod identity")
	}
	if data, err := readEvidenceCheckpoint(checkpointPath); err == nil {
		var checkpoint executionWorkspaceCheckpoint
		if json.Unmarshal(data, &checkpoint) != nil || checkpoint.JobID != jobID || checkpoint.PodUID != podUID ||
			!checkpoint.Fact.Valid() || checkpoint.Fact.Operation != domain.EvidenceWorkspacePrepare || checkpoint.Fact.Outcome != domain.EvidenceSucceeded || checkpoint.Fact.InputDigest == "" {
			return empty, errors.New("invalid workspace preparation checkpoint")
		}
		actual, verifyErr := evidenceDirectoryDigest(ctx, root)
		if verifyErr != nil || actual != checkpoint.OutputDigest {
			return empty, errors.Join(errors.New("restored workspace differs from the preparation checkpoint"), verifyErr)
		}
		return checkpoint.Fact, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return empty, err
	}
	if entries, readErr := os.ReadDir(root); (readErr != nil && !errors.Is(readErr, os.ErrNotExist)) || len(entries) != 0 {
		return empty, errors.Join(errors.New("workspace output exists without a preparation checkpoint"), readErr)
	}
	started, err := os.OpenFile(checkpointPath+".started", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return empty, fmt.Errorf("workspace preparation has no verifiable checkpoint: %w", err)
	}
	if closeErr := started.Close(); closeErr != nil {
		return empty, closeErr
	}
	digest, err := restore()
	if err != nil {
		return empty, err
	}
	fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceWorkspacePrepare, Outcome: domain.EvidenceSucceeded, InputDigest: digest, ObservedAt: time.Now().UTC()}
	if digest == "" || !fact.Valid() {
		return empty, errors.New("invalid workspace input digest")
	}
	output, err := evidenceDirectoryDigest(ctx, root)
	if err != nil {
		return empty, err
	}
	if writeErr := writeEvidenceCheckpoint(checkpointPath, executionWorkspaceCheckpoint{JobID: jobID, PodUID: podUID, OutputDigest: output, Fact: fact}); writeErr != nil {
		return empty, writeErr
	}
	return fact, nil
}

func evidenceArchiveMetadata(response *http.Response) (domain.WorkspaceRevisionPublication, error) {
	var publication domain.WorkspaceRevisionPublication
	metadata := response.Header.Get(executionprotocol.ArchiveMetadataHeader)
	if len(metadata) > executionprotocol.MaxPayload || json.Unmarshal([]byte(metadata), &publication) != nil || publication.Validate() != nil || publication.SizeBytes == nil {
		return domain.WorkspaceRevisionPublication{}, errors.New("invalid execution archive metadata")
	}
	return publication, nil
}

func evidenceDirectoryDigest(ctx context.Context, root string) (string, error) {
	archive, publication, err := workspace.ArchiveDirectory(ctx, root)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(publication.ContentDigest, "sha256:"), archive.Close()
}

func readEvidenceCheckpoint(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > executionprotocol.MaxPayload {
		return nil, errors.New("unexpected execution preparation checkpoint type or size")
	}
	return os.ReadFile(path)
}

func writeEvidenceCheckpoint(path string, checkpoint any) error {
	staging, err := os.CreateTemp(filepath.Dir(path), ".execution-checkpoint-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(staging.Name()) }()
	if writeErr := errors.Join(json.NewEncoder(staging).Encode(checkpoint), staging.Close()); writeErr != nil {
		return writeErr
	}
	return os.Rename(staging.Name(), path)
}

func (observer *executionObserver) publishWorkspace(start, drain context.Context, client *executionprotocol.Client, root string, terminal domain.ExecutionEvidenceFact) error {
	role := domain.WorkspaceHelperRoleEvidencePublish
	var capability string
	if !terminal.CommandSucceeded() {
		fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceWorkspacePublish, Outcome: domain.EvidenceSkipped, SkipReason: domain.EvidenceCommandFailed, ObservedAt: terminal.ObservedAt}
		return observer.deliver(drain, role, true, &capability, func(attempt context.Context, token string) error {
			return client.ReportOperation(attempt, token, fact)
		})
	}
	if err := start.Err(); err != nil {
		return err
	}
	if err := observer.deliver(start, role, false, &capability, nil); err != nil {
		return err
	}
	archiveCtx, cancel := context.WithTimeout(start, executionprotocol.TransferLimit)
	defer cancel()
	archive, publication, err := workspace.ArchiveDirectory(archiveCtx, root)
	if err != nil {
		return err
	}
	defer func() { _ = archive.Close() }()
	if err = archiveCtx.Err(); err != nil {
		return err
	}
	deadline, _ := archiveCtx.Deadline()
	transfer, cancelTransfer := context.WithDeadline(drain, deadline)
	defer cancelTransfer()
	digest := strings.TrimPrefix(publication.ContentDigest, "sha256:")
	_, err = client.WorkspacePublication(transfer, capability, digest, archive)
	if err == nil {
		return nil
	}
	var status *executionprotocol.StatusError
	if errors.As(err, &status) && status.Status < http.StatusInternalServerError && status.Status != http.StatusTooEarly && status.Code != executionprotocol.CapabilityExpiredCode {
		return err
	}
	capability = ""
	recoverErr := observer.deliver(drain, role, true, &capability, func(attempt context.Context, token string) error {
		_, readErr := client.WorkspacePublication(attempt, token, digest, nil)
		var readStatus *executionprotocol.StatusError
		if errors.As(readErr, &readStatus) && readStatus.Code == "publication_not_recorded" {
			return &executionprotocol.StatusError{Status: http.StatusTooEarly, Code: "awaiting_publication"}
		}
		return readErr
	})
	if recoverErr != nil {
		return fmt.Errorf("workspace publication was not acknowledged: %w", errors.Join(err, recoverErr))
	}
	return nil
}

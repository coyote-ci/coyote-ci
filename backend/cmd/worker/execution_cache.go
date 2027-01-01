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

	cachepkg "github.com/coyote-ci/coyote-ci/backend/internal/cache"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
	"github.com/google/uuid"
)

type executionCacheHelper struct {
	plan       executionprotocol.CachePlan
	components []cachepkg.Component
	workspace  string
	root       string
	state      string
}

func newExecutionCacheHelper(encoded, workspaceRoot, cacheRoot, stateRoot string) (*executionCacheHelper, error) {
	helper := &executionCacheHelper{workspace: workspaceRoot, root: cacheRoot, state: stateRoot}
	if err := json.Unmarshal([]byte(encoded), &helper.plan); err != nil {
		return nil, err
	}
	components, err := cachepkg.ResolvePresetComponents(helper.plan.Config.Preset, helper.plan.WorkingDir)
	if err != nil {
		return nil, err
	}
	helper.components = components
	return helper, nil
}

func (h *executionCacheHelper) policy(component string) domain.CachePolicy {
	if override, ok := h.plan.Config.ComponentPolicies[component]; ok {
		return domain.NormalizeCachePolicy(override)
	}
	return domain.NormalizeCachePolicy(h.plan.Config.Policy)
}

func (h *executionCacheHelper) preparedKey(component cachepkg.Component) (string, error) {
	if h.policy(component.Name) == domain.CachePolicyOff {
		return "", nil
	}
	fingerprint, _, err := cachepkg.ComputeFingerprint(h.workspace, component.FingerprintFiles)
	if err != nil {
		return "", err
	}
	if len(component.KeyDimensions) > 0 {
		dimensions := append([]string(nil), component.KeyDimensions...)
		if component.Name == "go-build" {
			if h.plan.Image == "" {
				return "", errors.New("execution cache requires build image identity")
			}
			dimensions = append(dimensions, h.plan.Image)
		}
		fingerprint = domain.ExecutionJobClaimDigest(fingerprint + "\n" + strings.Join(dimensions, "\n"))
	}
	return component.Name + ":" + fingerprint, nil
}

func (h *executionCacheHelper) paths(index int, component string) (string, string) {
	return filepath.Join(h.root, "paths", fmt.Sprintf("%03d", index)), filepath.Join(h.state, component+".json")
}

func (h *executionCacheHelper) prepare(ctx context.Context, observer *executionObserver, client *executionprotocol.Client) error {
	role := domain.WorkspaceHelperRoleEvidenceCacheRestore
	var capability string
	for index, component := range h.components {
		root, path := h.paths(index, component.Name)
		fact, err := h.prepareComponent(ctx, observer.jobID, observer.podUID, component, root, path, func(key string) (domain.ExecutionEvidenceFact, error) {
			if exchangeErr := observer.deliver(ctx, role, false, &capability, nil); exchangeErr != nil {
				return domain.ExecutionEvidenceFact{}, exchangeErr
			}
			return restoreExecutionCacheComponent(ctx, client, capability, component.Name, key, root)
		})
		if err != nil && fact.Kind == "" {
			fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheRestore,
				Component: component.Name, Outcome: domain.EvidenceFailed, ObservedAt: time.Now().UTC()}
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				err = errors.Join(err, writeEvidenceCheckpoint(path, executionWorkspaceCheckpoint{JobID: observer.jobID, PodUID: observer.podUID, Fact: fact}))
			}
		}
		deliveryErr := observer.deliver(ctx, role, true, &capability, func(attempt context.Context, token string) error {
			return client.ReportOperation(attempt, token, fact)
		})
		if err != nil || deliveryErr != nil {
			return errors.Join(err, deliveryErr)
		}
	}
	return nil
}

func (h *executionCacheHelper) prepareComponent(ctx context.Context, jobID, podUID string, component cachepkg.Component, root, path string, restore func(string) (domain.ExecutionEvidenceFact, error)) (domain.ExecutionEvidenceFact, error) {
	var empty domain.ExecutionEvidenceFact
	if uuid.Validate(jobID) != nil || podUID == "" {
		return empty, errors.New("cache preparation requires job and Pod identity")
	}
	prior, readErr := readExecutionCacheCheckpoint(path, jobID, podUID, component.Name)
	if readErr == nil && prior.Fact.Outcome == domain.EvidenceFailed {
		return prior.Fact, errors.New("cache preparation previously failed")
	}
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return empty, readErr
	}
	key, err := h.preparedKey(component)
	missingFingerprint := errors.Is(err, cachepkg.ErrNoFingerprintFilesFound)
	if err != nil && !missingFingerprint {
		return empty, err
	}
	if readErr == nil {
		actual, verifyErr := verifiedCacheMountDigest(ctx, root)
		if verifyErr != nil || actual != prior.OutputDigest || key != prior.Fact.CacheKey ||
			missingFingerprint != (prior.Fact.SkipReason == domain.EvidenceCacheFingerprintMissing) {
			return empty, errors.Join(errors.New("cache preparation output or key differs from its checkpoint"), verifyErr)
		}
		return prior.Fact, nil
	}
	if _, statErr := os.Lstat(root); !errors.Is(statErr, os.ErrNotExist) {
		return empty, errors.Join(errors.New("cache mount exists without a preparation checkpoint"), statErr)
	}
	if err = os.MkdirAll(root, 0755); err != nil {
		return empty, err
	}
	if _, err = verifiedCacheMountDigest(ctx, root); err != nil {
		return empty, err
	}
	if err = clearCacheRoot(root); err != nil {
		return empty, err
	}
	fact := domain.ExecutionEvidenceFact{Outcome: domain.EvidenceSkipped, SkipReason: domain.EvidencePolicySkip}
	if missingFingerprint {
		fact.SkipReason = domain.EvidenceCacheFingerprintMissing
	} else if cachePolicyAllowsRestore(h.policy(component.Name)) {
		fact, err = restore(key)
		if err != nil {
			return empty, err
		}
	}
	if fact.Outcome != domain.EvidenceSucceeded {
		if err = clearCacheRoot(root); err != nil {
			return empty, err
		}
		entries, readErr := os.ReadDir(root)
		if readErr != nil || len(entries) != 0 {
			return empty, errors.Join(errors.New("cache mount was not left empty"), readErr)
		}
	}
	output, err := verifiedCacheMountDigest(ctx, root)
	if err != nil {
		return empty, err
	}
	if fact.InputDigest == "" {
		fact.InputDigest = output
	}
	fact.Kind, fact.Operation, fact.Component, fact.CacheKey, fact.ObservedAt = domain.EvidenceOperationReceipt, domain.EvidenceCacheRestore, component.Name, key, time.Now().UTC()
	if !fact.Valid() {
		return empty, errors.New("invalid cache preparation receipt")
	}
	err = writeEvidenceCheckpoint(path, executionWorkspaceCheckpoint{JobID: jobID, PodUID: podUID, OutputDigest: output, Fact: fact})
	return fact, err
}

func readExecutionCacheCheckpoint(path, jobID, podUID, component string) (executionWorkspaceCheckpoint, error) {
	var checkpoint executionWorkspaceCheckpoint
	data, err := readEvidenceCheckpoint(path)
	if err != nil {
		return checkpoint, err
	}
	if json.Unmarshal(data, &checkpoint) != nil || checkpoint.JobID != jobID || checkpoint.PodUID != podUID || podUID == "" || uuid.Validate(jobID) != nil ||
		!checkpoint.Fact.Valid() || checkpoint.Fact.Operation != domain.EvidenceCacheRestore || checkpoint.Fact.Component != component {
		return executionWorkspaceCheckpoint{}, errors.New("invalid execution cache checkpoint")
	}
	if checkpoint.Fact.Outcome == domain.EvidenceFailed && checkpoint.OutputDigest == "" && checkpoint.Fact.CacheKey == "" && checkpoint.Fact.InputDigest == "" {
		return checkpoint, nil
	}
	if checkpoint.Fact.InputDigest == "" || checkpoint.OutputDigest == "" || (checkpoint.Fact.Outcome != domain.EvidenceSucceeded && checkpoint.Fact.Outcome != domain.EvidenceSkipped && checkpoint.Fact.Outcome != domain.EvidenceWarning) {
		return executionWorkspaceCheckpoint{}, errors.New("invalid execution cache checkpoint")
	}
	return checkpoint, nil
}

func verifiedCacheMountDigest(ctx context.Context, root string) (string, error) {
	for _, path := range []string{filepath.Dir(root), root} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0700 != 0700 {
			return "", errors.Join(errors.New("cache mount is not an accessible directory"), err)
		}
	}
	return evidenceDirectoryDigest(ctx, root)
}

func restoreExecutionCacheComponent(ctx context.Context, client *executionprotocol.Client, token, component, key, root string) (domain.ExecutionEvidenceFact, error) {
	transfer, cancel := context.WithTimeout(ctx, executionprotocol.TransferLimit)
	defer cancel()
	response, err := client.OpenCacheRestore(transfer, token, executionprotocol.CacheRequest{Component: component, Key: key})
	if err != nil {
		var status *executionprotocol.StatusError
		if errors.As(err, &status) {
			if status.Status == http.StatusNotFound && status.Code == "cache_miss" {
				return domain.ExecutionEvidenceFact{Outcome: domain.EvidenceSkipped, SkipReason: domain.EvidenceCacheMiss}, nil
			}
			if status.Status < http.StatusInternalServerError {
				return domain.ExecutionEvidenceFact{}, err
			}
		}
		return domain.ExecutionEvidenceFact{Outcome: domain.EvidenceWarning}, ctx.Err()
	}
	defer func() { _ = response.Body.Close() }()
	metadata, err := evidenceArchiveMetadata(response)
	limits := workspace.WorkspaceRevisionRestoreLimits{MaxUncompressedBytes: 4 * 1024 * 1024 * 1024, MaxEntries: 100000}
	if err != nil || workspace.RestoreArchiveWithLimits(transfer, response.Body, metadata, root, limits) != nil {
		return domain.ExecutionEvidenceFact{Outcome: domain.EvidenceWarning}, ctx.Err()
	}
	return domain.ExecutionEvidenceFact{Outcome: domain.EvidenceSucceeded, InputDigest: strings.TrimPrefix(metadata.ContentDigest, "sha256:")}, nil
}

func (h *executionCacheHelper) save(start, drain context.Context, observer *executionObserver, client *executionprotocol.Client, terminal domain.ExecutionEvidenceFact) error {
	role := domain.WorkspaceHelperRoleEvidenceCacheSave
	var result error
	for index, component := range h.components {
		var capability string
		fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheSave, Component: component.Name, Outcome: domain.EvidenceSkipped, ObservedAt: terminal.ObservedAt}
		switch {
		case !terminal.CommandSucceeded():
			fact.SkipReason = domain.EvidenceCommandFailed
		case !cachePolicyAllowsSave(h.policy(component.Name)):
			fact.SkipReason = domain.EvidencePolicySkip
		default:
			root, path := h.paths(index, component.Name)
			checkpoint, err := readExecutionCacheCheckpoint(path, observer.jobID, observer.podUID, component.Name)
			if err == nil && checkpoint.Fact.SkipReason == domain.EvidenceCacheFingerprintMissing {
				fact.SkipReason = domain.EvidenceCacheFingerprintMissing
				break
			}
			if err == nil && checkpoint.Fact.CacheKey != "" {
				if err = start.Err(); err != nil {
					return errors.Join(result, err)
				}
				err = observer.deliver(start, role, false, &capability, nil)
				if err == nil {
					err = observer.publishCacheComponent(start, drain, client, capability, root, component.Name, checkpoint.Fact.CacheKey)
				}
				result = errors.Join(result, err)
				continue
			}
			result = errors.Join(result, err)
			fact.Outcome = domain.EvidenceWarning
			fact.ObservedAt = time.Now().UTC()
		}
		err := observer.deliver(drain, role, true, &capability, func(attempt context.Context, token string) error {
			return client.ReportOperation(attempt, token, fact)
		})
		result = errors.Join(result, err)
	}
	return result
}

func (observer *executionObserver) publishCacheComponent(start, drain context.Context, client *executionprotocol.Client, capability, root, component, key string) error {
	archiveCtx, cancel := context.WithTimeout(start, executionprotocol.TransferLimit)
	defer cancel()
	archive, publication, err := workspace.ArchiveDirectory(archiveCtx, root)
	if err != nil {
		fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheSave, Component: component, CacheKey: key,
			Outcome: domain.EvidenceWarning, ObservedAt: time.Now().UTC()}
		return errors.Join(err, observer.deliver(drain, domain.WorkspaceHelperRoleEvidenceCacheSave, true, &capability, func(attempt context.Context, token string) error {
			return client.ReportOperation(attempt, token, fact)
		}))
	}
	defer func() { _ = archive.Close() }()
	if err = archiveCtx.Err(); err != nil {
		return err
	}
	deadline, _ := archiveCtx.Deadline()
	transfer, cancelTransfer := context.WithDeadline(drain, deadline)
	defer cancelTransfer()
	request := executionprotocol.CacheRequest{Component: component, Key: key, PublicationID: uuid.NewString(), Digest: strings.TrimPrefix(publication.ContentDigest, "sha256:"), Size: *publication.SizeBytes}
	_, err = client.CachePublication(transfer, capability, request, archive)
	if err == nil {
		return nil
	}
	capability = ""
	recoverErr := observer.deliver(drain, domain.WorkspaceHelperRoleEvidenceCacheSave, true, &capability, func(attempt context.Context, token string) error {
		_, readErr := client.CachePublication(attempt, token, request, nil)
		var status *executionprotocol.StatusError
		if errors.As(readErr, &status) && status.Code == "publication_not_recorded" {
			return &executionprotocol.StatusError{Status: http.StatusTooEarly, Code: "awaiting_publication"}
		}
		return readErr
	})
	if recoverErr != nil {
		return errors.Join(err, recoverErr)
	}
	return nil
}

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"slices"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/google/uuid"
)

type executionArtifactClient interface {
	ArtifactPlan(context.Context, string) (domain.ExecutionArtifactPlan, error)
	ArtifactScope(context.Context, string, domain.ExecutionArtifactScopeRequest) (domain.ExecutionArtifactScope, error)
	ArtifactAdmit(context.Context, string, domain.ExecutionArtifactUpload) error
	ArtifactUpload(context.Context, string, domain.ExecutionArtifactUpload, io.Reader) (domain.ExecutionArtifactAck, error)
	ArtifactAck(context.Context, string, domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error)
	ArtifactSeal(context.Context, string, domain.ExecutionArtifactSeal) error
	ArtifactFail(context.Context, string, domain.ExecutionArtifactScopeRef) error
}

const executionArtifactRole = domain.WorkspaceHelperRoleEvidenceArtifact

func (observer *executionObserver) collectArtifacts(start, drain context.Context, client executionArtifactClient, root string) error {
	var capability string
	var plan domain.ExecutionArtifactPlan
	if err := observer.deliver(start, executionArtifactRole, false, &capability, func(attempt context.Context, token string) error {
		var planErr error
		plan, planErr = client.ArtifactPlan(attempt, token)
		return planErr
	}); err != nil {
		return err
	}
	if plan.ScopeCount < 0 || !domain.ValidArtifactEvidenceDigest(plan.Digest) {
		return errors.New("invalid frozen artifact plan")
	}
	for position := range plan.ScopeCount {
		request := domain.ExecutionArtifactScopeRequest{PlanDigest: plan.Digest, Position: position}
		var scope domain.ExecutionArtifactScope
		if startErr := start.Err(); startErr != nil {
			return startErr
		}
		if err := observer.deliver(start, executionArtifactRole, false, &capability, func(attempt context.Context, token string) error {
			var scopeErr error
			scope, scopeErr = client.ArtifactScope(attempt, token, request)
			return scopeErr
		}); err != nil {
			return err
		}
		ref := domain.ExecutionArtifactScopeRef{PlanDigest: scope.PlanDigest, ScopeKey: scope.Key()}
		if scope.ExecutionArtifactScopeRequest != request || !ref.Valid() || len(scope.Patterns) == 0 {
			return errors.New("invalid frozen artifact scope")
		}
		if scope.Seal != nil {
			continue
		}
		digest := domain.NewExecutionArtifactDigest("entries")
		var count int64
		walkErr := walkExecutionArtifacts(start, root, scope.Patterns, func(entry domain.ExecutionArtifactEntry, source io.Reader) error {
			entry.Ordinal = count
			domain.AppendExecutionArtifactEntry(digest, entry)
			count++
			return observer.uploadExecutionArtifact(start, drain, client, &capability, domain.ExecutionArtifactUpload{
				ExecutionArtifactScopeRef: ref, ExecutionArtifactEntry: entry,
			}, source)
		})
		if walkErr != nil {
			return errors.Join(walkErr, observer.deliver(drain, executionArtifactRole, true, &capability, func(attempt context.Context, token string) error {
				return client.ArtifactFail(attempt, token, ref)
			}))
		}
		seal := domain.ExecutionArtifactSeal{ExecutionArtifactScopeRef: ref, ExecutionArtifactSummary: domain.ExecutionArtifactSummary{
			Count: count, Digest: domain.ExecutionArtifactDigestHex(digest),
		}}
		if err := observer.deliver(drain, executionArtifactRole, true, &capability, func(attempt context.Context, token string) error {
			return client.ArtifactSeal(attempt, token, seal)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (observer *executionObserver) uploadExecutionArtifact(start, drain context.Context, client executionArtifactClient, capability *string, upload domain.ExecutionArtifactUpload, source io.Reader) error {
	if err := start.Err(); err != nil {
		return err
	}
	if err := observer.deliver(start, executionArtifactRole, false, capability, func(attempt context.Context, token string) error {
		return client.ArtifactAdmit(attempt, token, upload)
	}); err != nil {
		return err
	}
	transfer, cancel := context.WithTimeout(drain, executionprotocol.TransferLimit)
	ack, err := client.ArtifactUpload(transfer, *capability, upload, source)
	cancel()
	if err != nil {
		var status *executionprotocol.StatusError
		if errors.As(err, &status) && status.Status < http.StatusInternalServerError && status.Status != http.StatusTooEarly && status.Code != executionprotocol.CapabilityExpiredCode {
			return err
		}
		*capability = ""
		recoverErr := observer.deliver(drain, executionArtifactRole, true, capability, func(attempt context.Context, token string) error {
			var lookupErr error
			ack, lookupErr = client.ArtifactAck(attempt, token, upload)
			var lookupStatus *executionprotocol.StatusError
			if errors.As(lookupErr, &lookupStatus) && lookupStatus.Code == "publication_not_recorded" {
				return &executionprotocol.StatusError{Status: http.StatusTooEarly, Code: "awaiting_publication"}
			}
			return lookupErr
		})
		if recoverErr != nil {
			return fmt.Errorf("artifact upload was not acknowledged: %w", errors.Join(err, recoverErr))
		}
	}
	if ack.ExecutionArtifactUpload != upload || uuid.Validate(ack.ArtifactID) != nil {
		return errors.New("execution evidence returned an unrelated artifact acknowledgment")
	}
	return nil
}

func walkExecutionArtifacts(ctx context.Context, workspace string, patterns []string, visit func(domain.ExecutionArtifactEntry, io.Reader) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var walk func(string) error
	walk = func(dir string) error {
		return visitSortedArtifactDirectory(ctx, root, dir, func(base string) error {
			name := path.Join(dir, base)
			if cancelErr := ctx.Err(); cancelErr != nil {
				return cancelErr
			}
			info, infoErr := root.Lstat(name)
			if infoErr != nil {
				return infoErr
			}
			if info.IsDir() {
				return walk(name)
			}
			if !info.Mode().IsRegular() || !slices.ContainsFunc(patterns, func(pattern string) bool { return artifact.MatchPathPattern(pattern, name) }) {
				return nil
			}
			return readExecutionArtifact(ctx, root, name, info, visit)
		})
	}
	return walk(".")
}

func readExecutionArtifact(ctx context.Context, root *os.Root, name string, info fs.FileInfo, visit func(domain.ExecutionArtifactEntry, io.Reader) error) (err error) {
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(opened, info) {
		return errors.New("artifact changed during workspace scan")
	}
	digest := sha256.New()
	size, err := io.Copy(digest, executionArtifactReader{ctx: ctx, source: file})
	if err != nil {
		return err
	}
	entry := domain.ExecutionArtifactEntry{LogicalPath: name, Size: size, Checksum: domain.ExecutionArtifactDigestHex(digest)}
	if size != opened.Size() || !entry.Valid() {
		return errors.New("artifact size or path changed during workspace scan")
	}
	return visit(entry, io.NewSectionReader(file, 0, size))
}

type executionArtifactReader struct {
	ctx    context.Context
	source io.Reader
}

func (reader executionArtifactReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.source.Read(buffer)
}

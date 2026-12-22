package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
	"github.com/coyote-ci/coyote-ci/backend/internal/source"
	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
)

type ServerSourceArchivePreparer struct {
	resolver source.WorkspaceSourceResolver
	checkout *buildsvc.RepositoryAwareCheckoutResolver
}

func NewServerSourceArchivePreparer(resolver source.WorkspaceSourceResolver, checkout *buildsvc.RepositoryAwareCheckoutResolver) (*ServerSourceArchivePreparer, error) {
	if resolver == nil {
		return nil, errors.New("server source archive preparer requires workspace source resolver")
	}
	return &ServerSourceArchivePreparer{resolver: resolver, checkout: checkout}, nil
}

func (p *ServerSourceArchivePreparer) OpenSourceArchive(ctx context.Context, build domain.Build, job domain.ExecutionJob, spec domain.ExecutionJobSpec) (WorkspacePreparePayload, error) {
	identity, registered, err := repository.ExecutionSCMIdentity(build)
	if err != nil {
		return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, err)
	}
	checkoutRoot, err := os.MkdirTemp("", "coyote-source-prepare-*")
	if err != nil {
		return WorkspacePreparePayload{}, err
	}
	defer func() { _ = os.RemoveAll(checkoutRoot) }()
	workspacePath := filepath.Join(checkoutRoot, "source")
	repositoryURL := strings.TrimSpace(spec.Source.RepositoryURL)
	if repositoryURL == "" {
		repositoryURL = strings.TrimSpace(job.Source.RepositoryURL)
	}
	workspaceSpec := source.WorkspaceSourceSpec{RepositoryURL: repositoryURL, Ref: optionalSourceRef(spec.Source, job.Source), CommitSHA: optionalSourceCommit(spec.Source, job.Source)}
	var resolvedCommit string
	var authorizeHandoff func(context.Context) error
	if registered {
		if p.checkout == nil {
			return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, buildsvc.ErrRepositoryCheckoutConnectionInvalid)
		}
		checkout, checkoutErr := p.checkout.Resolve(ctx, build.ProjectID, identity)
		if checkoutErr != nil {
			return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, checkoutErr)
		}
		authenticatedResolver, ok := p.resolver.(source.AuthenticatedWorkspaceSourceResolver)
		if !ok {
			return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, buildsvc.ErrRepositoryCheckoutConnectionInvalid)
		}
		credentialErr := checkout.RunWithCredentialRetry(ctx, func(credential source.HTTPSCredential) error {
			cloneErr := authenticatedResolver.CloneIntoWorkspaceWithHTTPSCredential(ctx, workspacePath, checkout.RepositoryURL, credential)
			if cloneErr != nil {
				return cloneErr
			}
			var checkoutErr error
			resolvedCommit, checkoutErr = authenticatedResolver.CheckoutWorkspaceSourceWithHTTPSCredential(ctx, workspacePath, workspaceSpec, credential)
			return checkoutErr
		})
		if credentialErr != nil {
			return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, credentialErr)
		}
		authorizeHandoff = checkout.AuthorizeSourceHandoff
	} else if repositoryURL == "" {
		if mkdirErr := os.MkdirAll(workspacePath, 0o755); mkdirErr != nil {
			return WorkspacePreparePayload{}, mkdirErr
		}
	} else if cloneErr := p.resolver.CloneIntoWorkspace(ctx, workspacePath, repositoryURL); cloneErr != nil {
		return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, cloneErr)
	} else {
		checkoutCommit, checkoutErr := p.resolver.CheckoutWorkspaceSource(ctx, workspacePath, workspaceSpec)
		if checkoutErr != nil {
			return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, checkoutErr)
		}
		resolvedCommit = checkoutCommit
	}
	if expected := workspaceSpec.CommitSHA; (registered || repositoryURL != "") && expected != "" && strings.TrimSpace(resolvedCommit) != expected {
		return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, fmt.Errorf("%w: pinned commit mismatch", ErrWorkspacePrepareInvalidInput))
	}
	archive, publication, archiveErr := workspace.ArchiveDirectory(ctx, workspacePath)
	if archiveErr != nil {
		return WorkspacePreparePayload{}, archiveErr
	}
	if authorizeHandoff != nil {
		if handoffErr := authorizeHandoff(ctx); handoffErr != nil {
			_ = archive.Close()
			return WorkspacePreparePayload{}, errors.Join(ErrWorkspacePrepareSourceCheckout, handoffErr)
		}
	}
	return WorkspacePreparePayload{Archive: archive, Publication: publication}, nil
}

func optionalSourceRef(spec domain.SourceSnapshotRef, fallback domain.SourceSnapshotRef) string {
	if spec.RefName != nil {
		return strings.TrimSpace(*spec.RefName)
	}
	if fallback.RefName != nil {
		return strings.TrimSpace(*fallback.RefName)
	}
	return ""
}

func optionalSourceCommit(spec domain.SourceSnapshotRef, fallback domain.SourceSnapshotRef) string {
	if strings.TrimSpace(spec.CommitSHA) != "" {
		return strings.TrimSpace(spec.CommitSHA)
	}
	return strings.TrimSpace(fallback.CommitSHA)
}

var _ WorkspaceSourceArchivePreparer = (*ServerSourceArchivePreparer)(nil)

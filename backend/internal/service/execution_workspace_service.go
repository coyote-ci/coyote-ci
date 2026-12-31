package service

import (
	"context"
	"errors"
	"io"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type executionPreparationRepository interface {
	BeginExecutionPreparation(context.Context, repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, domain.ExecutionEvidenceOperation) error
}

type ExecutionWorkspaceService struct {
	authority   *ExecutionEvidenceService
	prepare     *WorkspacePrepareService
	publish     *WorkspacePublishService
	preparation executionPreparationRepository
	revisions   repository.ExecutionWorkspacePublicationRepository
}

func NewExecutionWorkspaceService(authority *ExecutionEvidenceService, prepare *WorkspacePrepareService, publish *WorkspacePublishService) (*ExecutionWorkspaceService, error) {
	if authority == nil || prepare == nil || publish == nil {
		return nil, errors.New("execution workspace requires evidence authority, preparation and publication")
	}
	preparation, canPrepare := authority.repository.(executionPreparationRepository)
	revisions, canPublish := publish.revisions.(repository.ExecutionWorkspacePublicationRepository)
	if !canPrepare || !canPublish {
		return nil, errors.New("execution workspace requires fenced preparation and publication repositories")
	}
	return &ExecutionWorkspaceService{authority: authority, prepare: prepare, publish: publish, preparation: preparation, revisions: revisions}, nil
}

func (s *ExecutionWorkspaceService) OpenPreparation(ctx context.Context, token string) (WorkspacePreparePayload, error) {
	claim, workload, err := s.authority.authorizeEvidence(ctx, token, domain.WorkspaceHelperRoleEvidencePrepare, true)
	if err != nil {
		return WorkspacePreparePayload{}, err
	}
	if beginErr := s.preparation.BeginExecutionPreparation(ctx, claim, workload, domain.EvidenceWorkspacePrepare); beginErr != nil {
		return WorkspacePreparePayload{}, beginErr
	}
	return s.prepare.openExecutionInput(ctx, claim.JobID)
}

func (s *ExecutionWorkspaceService) ReadPublication(ctx context.Context, token, uploadDigest string) (domain.WorkspaceRevision, error) {
	claim, workload, err := s.authority.authorize(ctx, token, domain.WorkspaceHelperRoleEvidencePublish)
	if err != nil {
		return domain.WorkspaceRevision{}, err
	}
	return s.revisions.ReadExecutionWorkspacePublication(ctx, claim, workload, uploadDigest)
}

func (s *ExecutionWorkspaceService) Publish(ctx context.Context, token, uploadDigest string, archive io.Reader) (domain.WorkspaceRevision, error) {
	role := domain.WorkspaceHelperRoleEvidencePublish
	claim, workload, err := s.authority.authorizeEvidence(ctx, token, role, true)
	if err != nil {
		return domain.WorkspaceRevision{}, err
	}
	if published, beginErr := s.revisions.BeginExecutionWorkspacePublication(ctx, claim, workload, uploadDigest); beginErr != nil || published.ID != "" {
		return published, beginErr
	}
	objectID := workspacePublishObjectID(domain.WorkspaceRevisionIDForExecutionJob(claim.JobID), claim.ClaimDigest) + "-" + uploadDigest
	return s.publish.publishArchive(ctx, claim.JobID, objectID, uploadDigest, archive, func() error {
		current, verified, checkErr := s.authority.authorize(ctx, token, role)
		if checkErr == nil && (claim != current || workload != verified) {
			return repository.ErrWorkloadDenied
		}
		return checkErr
	}, func(publication domain.WorkspaceRevisionPublication) (domain.WorkspaceRevision, error) {
		return s.revisions.PublishExecutionWorkspace(ctx, claim, workload, uploadDigest, publication)
	})
}

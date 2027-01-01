package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type executionArtifactAuthority interface {
	authorizeEvidence(context.Context, string, domain.WorkspaceHelperRole, bool) (repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, error)
}

type ExecutionArtifactService struct {
	authority  executionArtifactAuthority
	repository repository.ExecutionArtifactCollectionRepository
	collector  *artifact.Collector
	provider   domain.StorageProvider
}

func NewExecutionArtifactService(authority *ExecutionEvidenceService, publications repository.ExecutionArtifactCollectionRepository, collector *artifact.Collector, provider domain.StorageProvider) (*ExecutionArtifactService, error) {
	if authority == nil || publications == nil || collector == nil {
		return nil, errors.New("execution artifacts require evidence authority, collection repository and artifact collector")
	}
	return &ExecutionArtifactService{authority: authority, repository: publications, collector: collector, provider: provider}, nil
}

func planExecutionArtifacts(build domain.Build, job domain.ExecutionJob, steps []domain.BuildStep, succeeded bool) ([]domain.ExecutionArtifactDefinition, error) {
	if !artifactCollectionDue(steps, job, succeeded) {
		return nil, nil
	}
	scopes, err := artifactScopesForSnapshot(build, job, steps, succeeded)
	if err != nil || len(scopes) == 0 {
		return nil, err
	}
	declarations, err := artifactDeclarationsForJob(build, job, steps)
	if err != nil {
		return nil, err
	}
	definitions := make([]domain.ExecutionArtifactDefinition, 0, len(scopes))
	for _, scope := range scopes {
		definitions = append(definitions, domain.ExecutionArtifactDefinition{
			StepID: scope.StepID, Patterns: scope.Patterns, Declarations: declarations,
		})
	}
	return definitions, nil
}

func (s *ExecutionArtifactService) authorize(ctx context.Context, token string, starting bool) (repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, error) {
	return s.authority.authorizeEvidence(ctx, token, domain.WorkspaceHelperRoleEvidenceArtifact, starting)
}

func (s *ExecutionArtifactService) FreezePlan(ctx context.Context, token string) (domain.ExecutionArtifactPlan, error) {
	claim, workload, err := s.authorize(ctx, token, true)
	if err != nil {
		return domain.ExecutionArtifactPlan{}, err
	}
	return s.repository.FreezeExecutionArtifactPlan(ctx, claim, workload, planExecutionArtifacts)
}

func (s *ExecutionArtifactService) BeginScope(ctx context.Context, token string, request domain.ExecutionArtifactScopeRequest) (domain.ExecutionArtifactScope, error) {
	claim, workload, err := s.authorize(ctx, token, true)
	if err != nil {
		return domain.ExecutionArtifactScope{}, err
	}
	return s.repository.BeginExecutionArtifactScope(ctx, claim, workload, request)
}

func (s *ExecutionArtifactService) AdmitUpload(ctx context.Context, token string, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	claim, workload, err := s.authorize(ctx, token, true)
	if err != nil {
		return domain.ExecutionArtifactAck{}, err
	}
	return s.repository.AdmitExecutionArtifactUpload(ctx, claim, workload, upload)
}

func (s *ExecutionArtifactService) ReadAck(ctx context.Context, token string, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	claim, workload, err := s.authorize(ctx, token, false)
	if err != nil {
		return domain.ExecutionArtifactAck{}, err
	}
	return s.repository.ReadExecutionArtifactAck(ctx, claim, workload, upload)
}

func (s *ExecutionArtifactService) Upload(ctx context.Context, token string, upload domain.ExecutionArtifactUpload, source io.Reader) (domain.ExecutionArtifactAck, error) {
	if source == nil || !upload.ExecutionArtifactEntry.Valid() || !upload.ExecutionArtifactScopeRef.Valid() {
		return domain.ExecutionArtifactAck{}, repository.ErrExecutionEvidenceInvalid
	}
	claim, workload, err := s.authorize(ctx, token, false)
	if err != nil {
		return domain.ExecutionArtifactAck{}, err
	}
	ack, target, err := s.repository.ReadExecutionArtifactAdmission(ctx, claim, workload, upload)
	if err != nil {
		return domain.ExecutionArtifactAck{}, err
	}
	source = io.LimitReader(source, upload.Size+1)
	if ack.ArtifactID != "" {
		digest := sha256.New()
		size, readErr := io.Copy(digest, source)
		if readErr != nil {
			return domain.ExecutionArtifactAck{}, readErr
		}
		if size != upload.Size || domain.ExecutionArtifactDigestHex(digest) != upload.Checksum {
			return domain.ExecutionArtifactAck{}, repository.ErrExecutionEvidenceInvalid
		}
		return s.ReadAck(ctx, token, upload)
	}
	collected, err := s.collector.CollectReader(ctx, artifact.CollectReaderRequest{BuildID: target.BuildID, StepID: target.Definition.StepID,
		LogicalPath: upload.LogicalPath, Source: source})
	if err != nil {
		return domain.ExecutionArtifactAck{}, err
	}
	if collected.SizeBytes != upload.Size || collected.ChecksumSHA256 == nil || *collected.ChecksumSHA256 != upload.Checksum {
		return domain.ExecutionArtifactAck{}, repository.ErrExecutionEvidenceInvalid
	}
	current, verified, err := s.authorize(ctx, token, false)
	if err != nil {
		return domain.ExecutionArtifactAck{}, err
	}
	if current != claim || verified != workload {
		return domain.ExecutionArtifactAck{}, repository.ErrWorkloadDenied
	}
	declaration := matchingArtifactDeclaration(target.Definition.Declarations, upload.LogicalPath)
	artifactType := declaration.Type
	if artifactType == "" {
		artifactType = domain.InferArtifactType(collected.LogicalPath, collected.ContentType)
	}
	return s.repository.CommitExecutionArtifactUpload(ctx, claim, workload, upload, domain.BuildArtifact{
		ID: collected.GeneratedID, BuildID: target.BuildID, LogicalPath: collected.LogicalPath, Name: declaration.Name, TargetPlatform: declaration.Platform,
		ArtifactType: artifactType, StorageKey: collected.StorageKey, StorageProvider: s.provider, SizeBytes: collected.SizeBytes,
		ContentType: collected.ContentType, ChecksumSHA256: collected.ChecksumSHA256, CreatedAt: time.Now().UTC(),
	})
}

func (s *ExecutionArtifactService) SealScope(ctx context.Context, token string, seal domain.ExecutionArtifactSeal) error {
	claim, workload, err := s.authorize(ctx, token, false)
	if err != nil {
		return err
	}
	return s.repository.SealExecutionArtifactScope(ctx, claim, workload, seal)
}

func (s *ExecutionArtifactService) FailScope(ctx context.Context, token string, scope domain.ExecutionArtifactScopeRef) error {
	claim, workload, err := s.authorize(ctx, token, false)
	if err != nil {
		return err
	}
	return s.repository.FailExecutionArtifactScope(ctx, claim, workload, scope)
}

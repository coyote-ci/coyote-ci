package repository

import (
	"context"
	"errors"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

var ErrExecutionArtifactScopeTooLarge = errors.New("execution artifact scope exceeds response size limit")

type ExecutionArtifactPlanner func(domain.Build, domain.ExecutionJob, []domain.BuildStep, bool) ([]domain.ExecutionArtifactDefinition, error)

type ExecutionArtifactUploadTarget struct {
	BuildID    string
	Definition domain.ExecutionArtifactDefinition
}

type ExecutionArtifactCollectionRepository interface {
	FreezeExecutionArtifactPlan(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, ExecutionArtifactPlanner) (domain.ExecutionArtifactPlan, error)
	BeginExecutionArtifactScope(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, domain.ExecutionArtifactScopeRequest) (domain.ExecutionArtifactScope, error)
	AdmitExecutionArtifactUpload(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error)
	ReadExecutionArtifactAck(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error)
	ReadExecutionArtifactAdmission(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, ExecutionArtifactUploadTarget, error)
	CommitExecutionArtifactUpload(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, domain.ExecutionArtifactUpload, domain.BuildArtifact) (domain.ExecutionArtifactAck, error)
	SealExecutionArtifactScope(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, domain.ExecutionArtifactSeal) error
	FailExecutionArtifactScope(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, domain.ExecutionArtifactScopeRef) error
}

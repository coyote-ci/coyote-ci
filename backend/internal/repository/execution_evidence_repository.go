package repository

import (
	"context"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

var (
	ErrExecutionEvidenceNotFound     = errors.New("execution attempt evidence not found")
	ErrExecutionEvidenceInvalid      = errors.New("invalid execution attempt evidence")
	ErrExecutionEvidenceConflict     = errors.New("conflicting execution attempt evidence")
	ErrExecutionEvidencePrerequisite = errors.New("execution attempt evidence prerequisite missing")
	ErrExecutionEvidenceInactive     = errors.New("execution attempt is no longer active")
)

type ExecutionEvidenceClaim struct {
	JobID       string
	ClaimDigest string
}

type ExecutionEvidenceWorkload struct {
	Binding            WorkloadBinding
	LaunchDigest       string
	RuntimeInstanceID  string
	LauncherArgsDigest string
}

type ExecutionEvidenceProducer string

const (
	EvidenceRuntimeObserver ExecutionEvidenceProducer = "runtime_observer"
	EvidenceController      ExecutionEvidenceProducer = "controller"
)

// ExecutionEvidenceReport is an authenticated internal request. The caller derives
// Producer, ClaimDigest and Workload from trusted authority, not report payloads.
type ExecutionEvidenceReport struct {
	Claim    ExecutionEvidenceClaim
	Workload ExecutionEvidenceWorkload
	Producer ExecutionEvidenceProducer
	Fact     domain.ExecutionEvidenceFact
}

type ExecutionEvidenceRepository interface {
	PrepareEvidence(context.Context, ExecutionEvidenceClaim, domain.ExecutionEvidenceDescriptor) error
	GrantLaunch(context.Context, ExecutionEvidenceClaim, ExecutionEvidenceWorkload, string) (domain.ExecutionLaunchGrant, error)
	RecordEvidence(context.Context, ExecutionEvidenceReport) error
	ReadEvidence(context.Context, string) (domain.ExecutionAttemptEvidence, error)
}

type ExecutionEvidenceReconciliation struct {
	Status         domain.ExecutionJobStatus
	ClaimToken     *string
	ClaimExpiresAt *time.Time
	Evidence       domain.ExecutionAttemptEvidence
	Binding        WorkloadBinding
	ArtifactFailed bool
	Deadline       *time.Time
}

type ExecutionEvidenceReconciliationRepository interface {
	ReadEvidenceReconciliation(context.Context, string) (ExecutionEvidenceReconciliation, error)
}

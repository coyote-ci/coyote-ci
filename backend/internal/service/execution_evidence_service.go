package service

import (
	"context"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

var ErrEvidenceIsolation = errors.New("execution supervisor isolation is not established")
var ErrEvidenceCapabilityExpired = errors.New("execution evidence capability expired")

const executionEvidenceIssuer = "coyote-ci-execution-evidence"

type ExecutionEvidenceIdentityVerifier interface {
	VerifyEvidence(context.Context, string, string, string, domain.WorkspaceHelperRole, bool) (VerifiedWorkloadIdentity, VerifiedEvidenceRuntime, error)
	CheckEvidence(context.Context, VerifiedWorkloadIdentity, bool, *domain.ExecutionResources) (VerifiedEvidenceRuntime, error)
}

type VerifiedEvidenceRuntime struct {
	InstanceID         string
	LauncherArgsDigest string
}

type ExecutionEvidenceService struct {
	capabilities *WorkspaceHelperCapabilityService
	identities   ExecutionEvidenceIdentityVerifier
	repository   repository.ExecutionEvidenceRepository
}

func NewExecutionEvidenceService(capabilities *WorkspaceHelperCapabilityService, identities ExecutionEvidenceIdentityVerifier, evidence repository.ExecutionEvidenceRepository) (*ExecutionEvidenceService, error) {
	if capabilities == nil || identities == nil || evidence == nil {
		return nil, errors.New("execution evidence requires capabilities, identity verification and durable evidence")
	}
	return &ExecutionEvidenceService{capabilities: capabilities, identities: identities, repository: evidence}, nil
}

func (s *ExecutionEvidenceService) Exchange(ctx context.Context, projectedToken, jobID, podUID string, role domain.WorkspaceHelperRole, renewObservation bool) (string, error) {
	if (role != domain.WorkspaceHelperRoleEvidenceLaunch && role != domain.WorkspaceHelperRoleEvidenceObserve) || uuid.Validate(jobID) != nil || podUID == "" {
		return "", ErrWorkspaceHelperUnauthorized
	}
	identity, runtime, err := s.identities.VerifyEvidence(ctx, projectedToken, jobID, podUID, role, renewObservation)
	if err != nil {
		return "", err
	}
	if identity.ExecutionJobID != jobID || identity.PodUID != podUID || identity.JobUID == "" || identity.Namespace == "" || runtime.InstanceID == "" {
		return "", ErrWorkspaceHelperUnauthorized
	}
	evidence, err := s.repository.ReadEvidence(ctx, jobID)
	if err != nil {
		return "", err
	}
	if evidence.Descriptor.Backend != domain.EvidenceBackendKubernetes || evidence.Descriptor.ProtocolVersion != 1 ||
		(evidence.Launch != nil && evidence.Launch.RuntimeInstanceID != runtime.InstanceID) || (role == domain.WorkspaceHelperRoleEvidenceObserve && evidence.Launch == nil) {
		return "", ErrWorkspaceHelperUnauthorized
	}
	if evidence.Descriptor.LauncherArgsDigest == "" || evidence.Descriptor.LauncherArgsDigest != runtime.LauncherArgsDigest {
		return "", repository.ErrWorkloadDenied
	}
	job, err := s.capabilities.validateActiveExecution(ctx, jobID)
	if err != nil {
		return "", err
	}
	digest := domain.ExecutionJobClaimDigest(*job.ClaimToken)
	if evidence.Launch == nil && identity.ClaimDigest != digest {
		return "", repository.ErrWorkloadDenied
	}
	return s.capabilities.signCapabilityClaims(workspaceHelperCapabilityClaims{
		Version: workspaceHelperCapabilityVersion, Issuer: executionEvidenceIssuer, Role: role, ExpiresAt: s.capabilities.now().Add(workspaceHelperCapabilityLifetime).Unix(),
		Namespace: identity.Namespace, JobUID: identity.JobUID, PodUID: identity.PodUID, PodName: identity.PodName, ExecutionJobID: jobID,
		ClaimDigest: digest, LaunchDigest: identity.ClaimDigest, Runtime: runtime.InstanceID,
	})
}

func (s *ExecutionEvidenceService) GrantLaunch(ctx context.Context, token, requestID string) (domain.ExecutionLaunchGrant, error) {
	claim, workload, err := s.authorize(ctx, token, domain.WorkspaceHelperRoleEvidenceLaunch)
	if err != nil {
		return domain.ExecutionLaunchGrant{}, err
	}
	return s.repository.GrantLaunch(ctx, claim, workload, requestID)
}

func (s *ExecutionEvidenceService) ReportObservation(ctx context.Context, token string, fact domain.ExecutionEvidenceFact) error {
	if !fact.Valid() || (!fact.IsCommandTerminal() && fact.Kind != domain.EvidenceCommandStarted && fact.Kind != domain.EvidenceSupervisorFailed) {
		return repository.ErrExecutionEvidenceInvalid
	}
	claim, workload, err := s.authorize(ctx, token, domain.WorkspaceHelperRoleEvidenceObserve)
	if err != nil {
		return err
	}
	return s.repository.RecordEvidence(ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver, Fact: fact})
}

func (s *ExecutionEvidenceService) authorize(ctx context.Context, token string, role domain.WorkspaceHelperRole) (repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, error) {
	claims, err := s.capabilities.readCapabilityClaims(token)
	if err != nil || claims.Role != role || claims.Issuer != executionEvidenceIssuer || claims.Version != workspaceHelperCapabilityVersion {
		return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, ErrWorkspaceHelperUnauthorized
	}
	if !time.Unix(claims.ExpiresAt, 0).After(s.capabilities.now()) {
		if role != domain.WorkspaceHelperRoleEvidenceObserve {
			return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, ErrWorkspaceHelperUnauthorized
		}
		return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, errors.Join(ErrWorkspaceHelperUnauthorized, ErrEvidenceCapabilityExpired)
	}
	job, err := s.capabilities.validateActiveExecution(ctx, claims.ExecutionJobID)
	if err != nil {
		return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, err
	}
	if claims.ClaimDigest != domain.ExecutionJobClaimDigest(*job.ClaimToken) {
		return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, repository.ErrWorkloadLeaseTransition
	}
	resources, err := job.ResourceSnapshot()
	if err != nil {
		return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, err
	}
	identity := VerifiedWorkloadIdentity{Namespace: claims.Namespace, JobUID: claims.JobUID, PodUID: claims.PodUID, PodName: claims.PodName, ExecutionJobID: claims.ExecutionJobID, ClaimDigest: claims.LaunchDigest}
	runtime, err := s.identities.CheckEvidence(ctx, identity, role == domain.WorkspaceHelperRoleEvidenceLaunch, resources)
	if err != nil {
		return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, err
	}
	if runtime.InstanceID != claims.Runtime {
		return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, repository.ErrWorkloadDenied
	}
	return repository.ExecutionEvidenceClaim{JobID: claims.ExecutionJobID, ClaimDigest: claims.ClaimDigest}, repository.ExecutionEvidenceWorkload{
		Binding: repository.WorkloadBinding{Namespace: claims.Namespace, JobUID: claims.JobUID, PodUID: claims.PodUID}, LaunchDigest: claims.LaunchDigest,
		RuntimeInstanceID: runtime.InstanceID, LauncherArgsDigest: runtime.LauncherArgsDigest,
	}, nil
}

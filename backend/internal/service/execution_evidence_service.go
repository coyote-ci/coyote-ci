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

type executionPreparationVerifier interface {
	CheckEvidencePreparation(context.Context, VerifiedWorkloadIdentity, bool, *domain.ExecutionResources) (VerifiedEvidenceRuntime, error)
}

type executionPostCommandVerifier interface {
	CheckEvidencePostCommand(context.Context, VerifiedWorkloadIdentity, bool, *domain.ExecutionResources) (VerifiedEvidenceRuntime, error)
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
	operation := role.EvidenceOperation()
	preparing := operation.BeforeLaunch()
	if (operation == "" && role != domain.WorkspaceHelperRoleEvidenceLaunch && role != domain.WorkspaceHelperRoleEvidenceObserve) || uuid.Validate(jobID) != nil || podUID == "" {
		return "", ErrWorkspaceHelperUnauthorized
	}
	identity, runtime, err := s.identities.VerifyEvidence(ctx, projectedToken, jobID, podUID, role, renewObservation)
	if err != nil {
		return "", err
	}
	if identity.ExecutionJobID != jobID || identity.PodUID != podUID || identity.JobUID == "" || identity.Namespace == "" || (!preparing && runtime.InstanceID == "") {
		return "", ErrWorkspaceHelperUnauthorized
	}
	evidence, err := s.repository.ReadEvidence(ctx, jobID)
	if err != nil {
		return "", err
	}
	if evidence.Descriptor.Backend != domain.EvidenceBackendKubernetes || evidence.Descriptor.ProtocolVersion != 1 ||
		(!preparing && evidence.Launch != nil && evidence.Launch.RuntimeInstanceID != runtime.InstanceID) || (!preparing && role != domain.WorkspaceHelperRoleEvidenceLaunch && evidence.Launch == nil) ||
		(operation != "" && !evidence.Descriptor.HasOperation(operation)) || (preparing && evidence.Launch != nil && !renewObservation) {
		return "", ErrWorkspaceHelperUnauthorized
	}
	if operation != "" && !preparing && !renewObservation {
		if evidence.Facts[string(domain.EvidenceRuntimeInterrupted)].Kind != "" || evidence.Facts[string(domain.EvidenceObservationLost)].Kind != "" {
			return "", repository.ErrExecutionEvidenceInactive
		}
		terminal := evidence.CommandTerminal()
		if !terminal.IsCommandTerminal() || (operation != domain.EvidenceArtifactCollect && !terminal.CommandSucceeded()) || evidence.Facts[string(domain.EvidenceWorkspaceQuiesced)].Kind != domain.EvidenceWorkspaceQuiesced {
			return "", repository.ErrExecutionEvidencePrerequisite
		}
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
		verifier, ok := s.repository.(interface {
			VerifyWorkload(context.Context, string, repository.WorkloadBinding, string) (string, error)
		})
		if !ok {
			return "", repository.ErrWorkloadDenied
		}
		binding := repository.WorkloadBinding{Namespace: identity.Namespace, JobUID: identity.JobUID, PodUID: identity.PodUID}
		verified, verifyErr := verifier.VerifyWorkload(ctx, jobID, binding, identity.ClaimDigest)
		if verifyErr != nil || verified != digest {
			return "", errors.Join(repository.ErrWorkloadDenied, verifyErr)
		}
	}
	if role == domain.WorkspaceHelperRoleEvidenceTimeout && !renewObservation {
		preparation, ok := s.repository.(executionPreparationRepository)
		if !ok {
			return "", ErrWorkspaceHelperUnauthorized
		}
		claim := repository.ExecutionEvidenceClaim{JobID: jobID, ClaimDigest: digest}
		workload := repository.ExecutionEvidenceWorkload{
			Binding:      repository.WorkloadBinding{Namespace: identity.Namespace, JobUID: identity.JobUID, PodUID: identity.PodUID},
			LaunchDigest: identity.ClaimDigest, RuntimeInstanceID: runtime.InstanceID, LauncherArgsDigest: runtime.LauncherArgsDigest,
		}
		if beginErr := preparation.BeginExecutionPreparation(ctx, claim, workload, operation); beginErr != nil {
			return "", beginErr
		}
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
	if !fact.Valid() || (!fact.IsCommandTerminal() && fact.Kind != domain.EvidenceCommandStarted && fact.Kind != domain.EvidenceWorkspaceQuiesced && fact.Kind != domain.EvidenceSupervisorFailed) {
		return repository.ErrExecutionEvidenceInvalid
	}
	claim, workload, err := s.authorize(ctx, token, domain.WorkspaceHelperRoleEvidenceObserve)
	if err != nil {
		return err
	}
	return s.repository.RecordEvidence(ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver, Fact: fact})
}

func (s *ExecutionEvidenceService) ReportOperation(ctx context.Context, token string, fact domain.ExecutionEvidenceFact) error {
	if !fact.Valid() || fact.Kind != domain.EvidenceOperationReceipt {
		return repository.ErrExecutionEvidenceInvalid
	}
	var role domain.WorkspaceHelperRole
	switch fact.Operation {
	case domain.EvidenceTimeoutPrepare, domain.EvidenceWorkspacePrepare:
		if fact.Outcome == domain.EvidenceSucceeded && fact.InputDigest == "" {
			return repository.ErrExecutionEvidenceInvalid
		}
		role = domain.WorkspaceHelperRoleEvidenceTimeout
		if fact.Operation == domain.EvidenceWorkspacePrepare {
			role = domain.WorkspaceHelperRoleEvidencePrepare
		}
	case domain.EvidenceWorkspacePublish:
		if fact.SkipReason != domain.EvidenceCommandFailed {
			return repository.ErrExecutionEvidenceInvalid
		}
		role = domain.WorkspaceHelperRoleEvidencePublish
	default:
		return repository.ErrExecutionEvidenceInvalid
	}
	claim, workload, err := s.authorize(ctx, token, role)
	if err != nil {
		return err
	}
	return s.repository.RecordEvidence(ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.ExecutionEvidenceProducer(fact.Operation), Fact: fact})
}

func (s *ExecutionEvidenceService) authorize(ctx context.Context, token string, role domain.WorkspaceHelperRole) (repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, error) {
	return s.authorizeEvidence(ctx, token, role, role == domain.WorkspaceHelperRoleEvidenceLaunch)
}

func (s *ExecutionEvidenceService) authorizeEvidence(ctx context.Context, token string, role domain.WorkspaceHelperRole, starting bool) (repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, error) {
	claims, err := s.readEvidenceClaims(token, role)
	if err != nil {
		return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, err
	}
	return s.verifyEvidenceClaims(ctx, claims, starting)
}

func (s *ExecutionEvidenceService) readEvidenceClaims(token string, role domain.WorkspaceHelperRole) (workspaceHelperCapabilityClaims, error) {
	claims, err := s.capabilities.readCapabilityClaims(token)
	if err != nil || claims.Role != role || claims.Issuer != executionEvidenceIssuer || claims.Version != workspaceHelperCapabilityVersion {
		return workspaceHelperCapabilityClaims{}, ErrWorkspaceHelperUnauthorized
	}
	if !time.Unix(claims.ExpiresAt, 0).After(s.capabilities.now()) {
		if role != domain.WorkspaceHelperRoleEvidenceObserve && role.EvidenceOperation() == "" {
			return workspaceHelperCapabilityClaims{}, ErrWorkspaceHelperUnauthorized
		}
		return workspaceHelperCapabilityClaims{}, errors.Join(ErrWorkspaceHelperUnauthorized, ErrEvidenceCapabilityExpired)
	}
	return claims, nil
}

func (s *ExecutionEvidenceService) verifyEvidenceClaims(ctx context.Context, claims workspaceHelperCapabilityClaims, starting bool) (repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, error) {
	role := claims.Role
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
	var runtime VerifiedEvidenceRuntime
	if role.EvidenceOperation().BeforeLaunch() {
		verifier, ok := s.identities.(executionPreparationVerifier)
		if !ok {
			return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, ErrWorkspaceHelperUnauthorized
		}
		runtime, err = verifier.CheckEvidencePreparation(ctx, identity, starting, resources)
	} else if role.EvidenceOperation() != "" {
		verifier, ok := s.identities.(executionPostCommandVerifier)
		if !ok {
			return repository.ExecutionEvidenceClaim{}, repository.ExecutionEvidenceWorkload{}, ErrWorkspaceHelperUnauthorized
		}
		runtime, err = verifier.CheckEvidencePostCommand(ctx, identity, starting, resources)
	} else {
		runtime, err = s.identities.CheckEvidence(ctx, identity, starting, resources)
	}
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

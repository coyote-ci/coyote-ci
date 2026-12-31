package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/pipeline"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

const workspaceHelperCapabilityIssuer = "coyote-ci-workspace-helper"
const workspaceHelperCapabilityVersion = 1
const workspaceHelperCapabilityLifetime = 10 * time.Minute

var (
	ErrWorkspaceHelperUnauthorized        = errors.New("workspace helper authorization failed")
	ErrWorkspaceHelperCapabilityMalformed = errors.New("workspace helper capability is malformed")
)

type VerifiedWorkloadIdentity struct {
	PodName        string
	Namespace      string
	JobUID         string
	ExecutionJobID string
	PodUID         string
	ClaimDigest    string
}

// WorkloadIdentityVerifier verifies a platform workload identity and binds it
// to Coyote's execution identity. Platform-specific types stay behind this seam.
type WorkloadIdentityVerifier interface {
	VerifyWorkspaceHelper(ctx context.Context, token string, executionJobID string, podUID string, role domain.WorkspaceHelperRole) (VerifiedWorkloadIdentity, error)
}

type WorkspaceHelperCapabilityService struct {
	builds        helperSourceReader
	executionJobs repository.ExecutionJobRepository
	identities    WorkloadIdentityVerifier
	signingKey    []byte
	now           func() time.Time
}

type helperSourceReader interface {
	GetByID(context.Context, string) (domain.Build, error)
}

func NewWorkspaceHelperCapabilityService(executionJobs repository.ExecutionJobRepository, builds helperSourceReader, identities WorkloadIdentityVerifier, signingSecret string) (*WorkspaceHelperCapabilityService, error) {
	if executionJobs == nil || builds == nil || identities == nil {
		return nil, errors.New("workspace helper capability service requires execution job repository and workload identity verifier")
	}
	key := []byte(strings.TrimSpace(signingSecret))
	if len(key) < 32 {
		return nil, errors.New("workspace helper capability signing secret must be at least 32 bytes")
	}
	return &WorkspaceHelperCapabilityService{executionJobs: executionJobs, builds: builds, identities: identities, signingKey: key, now: time.Now}, nil
}

func (s *WorkspaceHelperCapabilityService) Exchange(ctx context.Context, projectedToken string, requested domain.WorkspaceHelperCapability) (string, domain.WorkspaceHelperCapability, error) {
	if err := validateWorkspaceHelperCapability(requested, false); err != nil {
		return "", domain.WorkspaceHelperCapability{}, err
	}
	identity, err := s.identities.VerifyWorkspaceHelper(ctx, strings.TrimSpace(projectedToken), requested.ExecutionJobID, requested.PodUID, requested.Role)
	if errors.Is(err, ErrResourceEvidenceUnavailable) {
		return "", domain.WorkspaceHelperCapability{}, err
	}
	if err != nil || identity.ExecutionJobID != requested.ExecutionJobID || identity.PodUID != requested.PodUID {
		return "", domain.WorkspaceHelperCapability{}, ErrWorkspaceHelperUnauthorized
	}
	binder, ok := s.executionJobs.(interface {
		BindWorkload(context.Context, string, repository.WorkloadBinding, string) (string, error)
	})
	if !ok {
		return "", domain.WorkspaceHelperCapability{}, errors.New("execution repository lacks workload binding")
	}
	digest, bindErr := binder.BindWorkload(ctx, requested.ExecutionJobID, repository.WorkloadBinding{Namespace: identity.Namespace, JobUID: identity.JobUID, PodUID: identity.PodUID}, identity.ClaimDigest)
	if errors.Is(bindErr, repository.ErrWorkloadDenied) || errors.Is(bindErr, repository.ErrExecutionJobNotFound) {
		return "", domain.WorkspaceHelperCapability{}, ErrWorkspaceHelperUnauthorized
	}
	if bindErr != nil {
		return "", domain.WorkspaceHelperCapability{}, bindErr
	}
	capability := requested
	capability.ClaimDigest = digest
	job, lookupErr := s.validateActiveExecution(ctx, requested.ExecutionJobID)
	if lookupErr != nil {
		return "", domain.WorkspaceHelperCapability{}, lookupErr
	}
	capability.PodName, capability.JobUID = identity.PodName, identity.JobUID
	capability.LaunchDigest = identity.ClaimDigest
	if digest != domain.ExecutionJobClaimDigest(*job.ClaimToken) {
		return "", domain.WorkspaceHelperCapability{}, repository.ErrWorkloadLeaseTransition
	}
	profiled, evidenceErr := s.verifyResources(ctx, job, capability)
	if evidenceErr != nil {
		if errors.Is(evidenceErr, ErrResourceMismatch) {
			recordVerifiedHelper(ctx, job, capability, identity.PodName, identity.JobUID, identity.Namespace)
		}
		return "", domain.WorkspaceHelperCapability{}, evidenceErr
	}
	if !profiled {
		capability.PodName, capability.JobUID = "", ""
		capability.LaunchDigest = ""
	}
	capability.ExpiresAt = s.now().UTC().Add(workspaceHelperCapabilityLifetime)
	token, err := s.sign(capability)
	if err != nil {
		return "", domain.WorkspaceHelperCapability{}, err
	}
	recordVerifiedHelper(ctx, job, capability, identity.PodName, identity.JobUID, identity.Namespace)
	return token, capability, nil
}

func (s *WorkspaceHelperCapabilityService) Authorize(ctx context.Context, token string, executionJobID string, podUID string, requiredRole domain.WorkspaceHelperRole) (domain.WorkspaceHelperCapability, error) {
	if !requiredRole.Valid() || strings.TrimSpace(executionJobID) == "" || strings.TrimSpace(podUID) == "" {
		return domain.WorkspaceHelperCapability{}, ErrWorkspaceHelperUnauthorized
	}
	capability, err := s.verify(token)
	if err != nil || capability.ExecutionJobID != strings.TrimSpace(executionJobID) || capability.PodUID != strings.TrimSpace(podUID) || capability.Role != requiredRole {
		return domain.WorkspaceHelperCapability{}, ErrWorkspaceHelperUnauthorized
	}
	job, activeExecutionErr := s.validateActiveExecution(ctx, capability.ExecutionJobID)
	if activeExecutionErr != nil {
		return domain.WorkspaceHelperCapability{}, activeExecutionErr
	}
	if !hmac.Equal([]byte(capability.ClaimDigest), []byte(domain.ExecutionJobClaimDigest(*job.ClaimToken))) {
		return domain.WorkspaceHelperCapability{}, errors.Join(ErrWorkspaceHelperUnauthorized, repository.ErrWorkloadLeaseTransition)
	}
	if _, evidenceErr := s.verifyResources(ctx, job, capability); evidenceErr != nil {
		if errors.Is(evidenceErr, ErrResourceMismatch) {
			recordVerifiedHelper(ctx, job, capability, capability.PodName, capability.JobUID, "")
		}
		return domain.WorkspaceHelperCapability{}, evidenceErr
	}
	recordVerifiedHelper(ctx, job, capability, capability.PodName, capability.JobUID, "")
	return capability, nil
}

func recordVerifiedHelper(ctx context.Context, job domain.ExecutionJob, capability domain.WorkspaceHelperCapability, podName, jobUID, namespace string) {
	observability.RecordVerifiedHelper(ctx, observability.ExecutionIdentity{
		BuildID: job.BuildID, StepID: job.StepID, JobID: job.ID, StepIndex: job.StepIndex, AttemptNumber: job.AttemptNumber,
	}, string(capability.Role), capability.PodUID, podName, jobUID, namespace)
}

var ErrResourceEvidenceUnavailable = errors.New("resource evidence temporarily unavailable")
var ErrResourceMismatch = errors.New("admitted workload does not match the durable resource profile")

func (s *WorkspaceHelperCapabilityService) verifyResources(ctx context.Context, job domain.ExecutionJob, capability domain.WorkspaceHelperCapability) (bool, error) {
	snapshot, err := job.ResourceSnapshot()
	if err != nil {
		return true, err
	}
	build, readErr := s.builds.GetByID(ctx, job.BuildID)
	if readErr != nil {
		return true, ErrResourceEvidenceUnavailable
	}
	profile, sourceErr := pipeline.ResourceProfileForNode(build.PipelineConfigYAML, job.NodeID)
	if sourceErr != nil || (snapshot == nil && profile != "") || (snapshot != nil && snapshot.Profile != profile) {
		return true, ErrWorkspaceHelperUnauthorized
	}
	if snapshot == nil {
		return false, nil
	}
	verifier, ok := s.identities.(interface {
		VerifyPodResources(context.Context, domain.WorkspaceHelperCapability, domain.ExecutionResources) error
	})
	if !ok || capability.PodName == "" || capability.JobUID == "" {
		return true, ErrResourceEvidenceUnavailable
	}
	evidenceErr := verifier.VerifyPodResources(ctx, capability, *snapshot)
	if !errors.Is(evidenceErr, ErrResourceMismatch) {
		return true, evidenceErr
	}
	completion, supported := s.executionJobs.(repository.ExecutionJobCompletionRepository)
	if !supported {
		return true, errors.New("cannot record resource mismatch: execution repository lacks atomic completion")
	}
	finished := s.now().UTC()
	message := fmt.Sprintf("resource verification failed: profile=%s pod_uid=%s: %v", snapshot.Profile, capability.PodUID, evidenceErr)
	claim := *job.ClaimToken
	_, _, outcome, failureErr := completion.CompleteFailedStepAndJob(ctx, repository.CompleteFailedStepAndJobRequest{
		CleanupTarget: &domain.WorkloadCleanupTarget{JobUID: capability.JobUID, LaunchDigest: capability.LaunchDigest},
		JobID:         job.ID, ClaimToken: claim, FinishedAt: finished, ErrorMessage: message, FailureKind: domain.ExecutionFailureKindExecution,
		StepRequest: repository.CompleteStepRequest{BuildID: job.BuildID, StepIndex: job.StepIndex, ClaimToken: claim, RequireClaim: true,
			Update: repository.StepUpdate{Status: domain.BuildStepStatusFailed, FinishedAt: &finished, ErrorMessage: &message}},
	})
	if failureErr != nil {
		return true, fmt.Errorf("persist resource verification failure: %w", failureErr)
	}
	if outcome == repository.StepCompletionStaleClaim {
		return true, repository.ErrWorkloadLeaseTransition
	}
	if outcome != repository.StepCompletionCompleted && outcome != repository.StepCompletionDuplicateTerminal {
		return true, fmt.Errorf("cannot persist resource verification failure: %s", outcome)
	}
	return true, evidenceErr
}

func (s *WorkspaceHelperCapabilityService) validateActiveExecution(ctx context.Context, executionJobID string) (domain.ExecutionJob, error) {
	job, err := s.executionJobs.GetJobByID(ctx, executionJobID)
	if err != nil {
		if errors.Is(err, repository.ErrExecutionJobNotFound) {
			return domain.ExecutionJob{}, ErrWorkspaceHelperUnauthorized
		}
		return domain.ExecutionJob{}, err
	}
	if job.Status != domain.ExecutionJobStatusRunning {
		return domain.ExecutionJob{}, ErrWorkspaceHelperUnauthorized
	}
	if job.ClaimToken == nil || job.ClaimExpiresAt == nil || !job.ClaimExpiresAt.After(s.now().UTC()) {
		return domain.ExecutionJob{}, errors.Join(ErrWorkspaceHelperUnauthorized, repository.ErrWorkloadLeaseTransition)
	}
	return job, nil
}

type workspaceHelperCapabilityClaims struct {
	Namespace      string                     `json:"namespace,omitempty"`
	Runtime        string                     `json:"runtime,omitempty"`
	LaunchDigest   string                     `json:"launch_digest,omitempty"`
	PodName        string                     `json:"pod_name,omitempty"`
	JobUID         string                     `json:"job_uid,omitempty"`
	Version        int                        `json:"v"`
	Issuer         string                     `json:"iss"`
	ExecutionJobID string                     `json:"execution_job_id"`
	PodUID         string                     `json:"pod_uid"`
	Role           domain.WorkspaceHelperRole `json:"role"`
	ClaimDigest    string                     `json:"claim_digest"`
	ExpiresAt      int64                      `json:"exp"`
}

func (s *WorkspaceHelperCapabilityService) sign(capability domain.WorkspaceHelperCapability) (string, error) {
	return s.signCapabilityClaims(workspaceHelperCapabilityClaims{LaunchDigest: capability.LaunchDigest, PodName: capability.PodName, JobUID: capability.JobUID, Version: workspaceHelperCapabilityVersion, Issuer: workspaceHelperCapabilityIssuer, ExecutionJobID: capability.ExecutionJobID, PodUID: capability.PodUID, Role: capability.Role, ClaimDigest: capability.ClaimDigest, ExpiresAt: capability.ExpiresAt.UTC().Unix()})
}

func (s *WorkspaceHelperCapabilityService) signCapabilityClaims(value workspaceHelperCapabilityClaims) (string, error) {
	claims, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(claims)
	mac := hmac.New(sha256.New, s.signingKey)
	_, _ = mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (s *WorkspaceHelperCapabilityService) verify(token string) (domain.WorkspaceHelperCapability, error) {
	claims, err := s.readCapabilityClaims(token)
	if err != nil {
		return domain.WorkspaceHelperCapability{}, err
	}
	capability := domain.WorkspaceHelperCapability{LaunchDigest: claims.LaunchDigest, PodName: claims.PodName, JobUID: claims.JobUID, ExecutionJobID: claims.ExecutionJobID, PodUID: claims.PodUID, Role: claims.Role, ClaimDigest: claims.ClaimDigest, ExpiresAt: time.Unix(claims.ExpiresAt, 0).UTC()}
	if claims.Version != workspaceHelperCapabilityVersion || claims.Issuer != workspaceHelperCapabilityIssuer || !capability.ExpiresAt.After(s.now().UTC()) {
		return domain.WorkspaceHelperCapability{}, ErrWorkspaceHelperUnauthorized
	}
	if validateErr := validateWorkspaceHelperCapability(capability, true); validateErr != nil {
		return domain.WorkspaceHelperCapability{}, ErrWorkspaceHelperCapabilityMalformed
	}
	return capability, nil
}

func (s *WorkspaceHelperCapabilityService) readCapabilityClaims(token string) (workspaceHelperCapabilityClaims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return workspaceHelperCapabilityClaims{}, ErrWorkspaceHelperCapabilityMalformed
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return workspaceHelperCapabilityClaims{}, ErrWorkspaceHelperCapabilityMalformed
	}
	mac := hmac.New(sha256.New, s.signingKey)
	_, _ = mac.Write([]byte(parts[0]))
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return workspaceHelperCapabilityClaims{}, ErrWorkspaceHelperCapabilityMalformed
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return workspaceHelperCapabilityClaims{}, ErrWorkspaceHelperCapabilityMalformed
	}
	var claims workspaceHelperCapabilityClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return workspaceHelperCapabilityClaims{}, ErrWorkspaceHelperCapabilityMalformed
	}
	return claims, nil
}

func validateWorkspaceHelperCapability(capability domain.WorkspaceHelperCapability, requireClaimDigest bool) error {
	if strings.TrimSpace(capability.ExecutionJobID) == "" || strings.TrimSpace(capability.PodUID) == "" || !capability.Role.Valid() || requireClaimDigest && strings.TrimSpace(capability.ClaimDigest) == "" {
		return fmt.Errorf("%w: execution job id, pod uid, helper role, and claim digest are required", ErrWorkspaceHelperCapabilityMalformed)
	}
	return nil
}

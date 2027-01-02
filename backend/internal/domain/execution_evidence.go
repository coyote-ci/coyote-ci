package domain

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"regexp"
	"strings"
	"time"
)

type ExecutionEvidenceBackend string

const (
	EvidenceBackendKubernetes ExecutionEvidenceBackend = "kubernetes"
	EvidenceBackendDocker     ExecutionEvidenceBackend = "docker"
)

type ExecutionEvidenceOperation string

const (
	EvidenceWorkspacePrepare ExecutionEvidenceOperation = "workspace_prepare"
	EvidenceTimeoutPrepare   ExecutionEvidenceOperation = "timeout_prepare"
	EvidenceCacheRestore     ExecutionEvidenceOperation = "cache_restore"
	EvidenceWorkspacePublish ExecutionEvidenceOperation = "workspace_publish"
	EvidenceArtifactCollect  ExecutionEvidenceOperation = "artifact_collect"
	EvidenceCacheSave        ExecutionEvidenceOperation = "cache_save"
)

type ExecutionEvidencePolicy string

const (
	EvidenceRequired    ExecutionEvidencePolicy = "required"
	EvidenceConditional ExecutionEvidencePolicy = "conditional"
	EvidenceAdvisory    ExecutionEvidencePolicy = "advisory"
)

type ExecutionEvidenceDescriptor struct {
	ProtocolVersion    int
	Backend            ExecutionEvidenceBackend
	Operations         map[ExecutionEvidenceOperation]ExecutionEvidencePolicy
	LauncherArgsDigest string
	KubernetesTrust    ExecutionEvidenceKubernetesTrust
}

type ExecutionEvidenceKubernetesTrust struct {
	WorkerImage string `json:"worker_image,omitempty"`
	HTTPSOrigin string `json:"https_origin,omitempty"`
	CAConfigMap string `json:"ca_config_map,omitempty"`
}

var executionLauncherArgsDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func ExecutionLauncherArgsDigest(args []string) string {
	var encoded []byte
	for _, arg := range args {
		encoded = binary.BigEndian.AppendUint64(encoded, uint64(len(arg)))
		encoded = append(encoded, arg...)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (descriptor ExecutionEvidenceDescriptor) Valid() bool {
	if descriptor.ProtocolVersion != 1 || (descriptor.Backend != EvidenceBackendKubernetes && descriptor.Backend != EvidenceBackendDocker) {
		return false
	}
	if descriptor.Backend == EvidenceBackendKubernetes && !executionLauncherArgsDigestPattern.MatchString(descriptor.LauncherArgsDigest) ||
		descriptor.Backend == EvidenceBackendDocker && descriptor.LauncherArgsDigest != "" {
		return false
	}
	for operation, policy := range descriptor.Operations {
		base, component := operation.CacheComponent()
		if component != "" && !validEvidenceCacheComponent(component) {
			return false
		}
		var expected ExecutionEvidencePolicy
		switch base {
		case EvidenceWorkspacePrepare, EvidenceTimeoutPrepare:
			expected = EvidenceRequired
		case EvidenceCacheRestore, EvidenceWorkspacePublish, EvidenceArtifactCollect:
			expected = EvidenceConditional
		case EvidenceCacheSave:
			expected = EvidenceAdvisory
		default:
			return false
		}
		if policy != expected {
			return false
		}
	}
	return true
}

func (descriptor ExecutionEvidenceDescriptor) HasOperation(operation ExecutionEvidenceOperation) bool {
	for key := range descriptor.Operations {
		base, _ := key.CacheComponent()
		if base == operation {
			return true
		}
	}
	return false
}

func (operation ExecutionEvidenceOperation) BeforeLaunch() bool {
	base, _ := operation.CacheComponent()
	return base == EvidenceWorkspacePrepare || base == EvidenceTimeoutPrepare || base == EvidenceCacheRestore
}

func (operation ExecutionEvidenceOperation) ForCacheComponent(component string) ExecutionEvidenceOperation {
	if component == "" {
		return operation
	}
	return operation + ":" + ExecutionEvidenceOperation(component)
}

func (operation ExecutionEvidenceOperation) CacheComponent() (ExecutionEvidenceOperation, string) {
	base, component, split := strings.Cut(string(operation), ":")
	if split && component != "" && (base == string(EvidenceCacheRestore) || base == string(EvidenceCacheSave)) {
		return ExecutionEvidenceOperation(base), component
	}
	return operation, ""
}

func validEvidenceCacheComponent(component string) bool {
	switch component {
	case "node", "python-uv", "go-module", "go-build":
		return true
	default:
		return false
	}
}

type ExecutionLaunchGrant struct {
	RuntimeInstanceID string    `json:"runtime_instance_id"`
	RequestID         string    `json:"request_id"`
	AuthorizedAt      time.Time `json:"authorized_at"`
}

type ExecutionEvidenceKind string

const (
	EvidenceCommandStarted          ExecutionEvidenceKind = "command_started"
	EvidenceCommandExited           ExecutionEvidenceKind = "command_exited"
	EvidenceCommandSignaled         ExecutionEvidenceKind = "command_signaled"
	EvidenceCommandTimedOut         ExecutionEvidenceKind = "command_timed_out"
	EvidenceWorkspaceQuiesced       ExecutionEvidenceKind = "workspace_quiesced"
	EvidenceSupervisorFailed        ExecutionEvidenceKind = "supervisor_failed"
	EvidenceRuntimeInterrupted      ExecutionEvidenceKind = "runtime_interrupted"
	EvidenceObservationLost         ExecutionEvidenceKind = "observation_lost"
	EvidenceOperationReceipt        ExecutionEvidenceKind = "operation"
	EvidenceWorkspaceUploadAdmitted ExecutionEvidenceKind = "workspace_upload_admitted"
	EvidenceCacheUploadAdmitted     ExecutionEvidenceKind = "cache_upload_admitted"
)

type ExecutionEvidenceOutcome string

const (
	EvidenceSucceeded ExecutionEvidenceOutcome = "succeeded"
	EvidenceFailed    ExecutionEvidenceOutcome = "failed"
	EvidenceWarning   ExecutionEvidenceOutcome = "warning"
	EvidenceSkipped   ExecutionEvidenceOutcome = "skipped"
	EvidenceNoOutputs ExecutionEvidenceOutcome = "no_outputs"
)

type ExecutionEvidenceSkipReason string

const (
	EvidenceNotDue                  ExecutionEvidenceSkipReason = "not_due"
	EvidenceCommandFailed           ExecutionEvidenceSkipReason = "command_failed"
	EvidenceCacheMiss               ExecutionEvidenceSkipReason = "cache_miss"
	EvidenceCacheFingerprintMissing ExecutionEvidenceSkipReason = "cache_fingerprint_missing"
	EvidencePolicySkip              ExecutionEvidenceSkipReason = "policy"
	EvidenceCacheContended          ExecutionEvidenceSkipReason = "cache_publication_contended"
	EvidenceCacheUnchanged          ExecutionEvidenceSkipReason = "cache_unchanged"
)

type ExecutionSupervisorPhase string

const (
	EvidenceBeforeCommand ExecutionSupervisorPhase = "before_command"
	EvidenceDuringCommand ExecutionSupervisorPhase = "during_command"
	EvidenceAfterCommand  ExecutionSupervisorPhase = "after_command"
)

type ExecutionInterruptionReason string

const (
	EvidenceJobDeadline ExecutionInterruptionReason = "job_deadline"
	EvidencePodEviction ExecutionInterruptionReason = "pod_eviction"
	EvidencePreempted   ExecutionInterruptionReason = "preempted"
	EvidenceNodeLoss    ExecutionInterruptionReason = "node_loss"
)

type ExecutionEvidenceFact struct {
	Kind             ExecutionEvidenceKind       `json:"kind"`
	Operation        ExecutionEvidenceOperation  `json:"operation,omitempty"`
	Outcome          ExecutionEvidenceOutcome    `json:"outcome,omitempty"`
	SkipReason       ExecutionEvidenceSkipReason `json:"skip_reason,omitempty"`
	ObservedAt       time.Time                   `json:"observed_at"`
	ExitCode         *int                        `json:"exit_code,omitempty"`
	Signal           int                         `json:"signal,omitempty"`
	Phase            ExecutionSupervisorPhase    `json:"phase,omitempty"`
	Interruption     ExecutionInterruptionReason `json:"interruption,omitempty"`
	InputDigest      string                      `json:"input_digest,omitempty"`
	Component        string                      `json:"component,omitempty"`
	CacheKey         string                      `json:"cache_key,omitempty"`
	CacheClaimDigest string                      `json:"cache_claim_digest,omitempty"`
	OutputDigest     string                      `json:"output_digest,omitempty"`
	ClaimDigest      string                      `json:"claim_digest,omitempty"`
}

func (fact ExecutionEvidenceFact) Key() string {
	if fact.Kind == EvidenceCacheUploadAdmitted {
		return string(fact.Kind) + ":" + fact.Component
	}
	if fact.Kind == EvidenceOperationReceipt {
		return string(fact.Kind) + ":" + string(fact.Operation.ForCacheComponent(fact.Component))
	}
	if fact.IsCommandTerminal() {
		return string(EvidenceCommandExited)
	}
	return string(fact.Kind)
}

func (fact ExecutionEvidenceFact) IsCommandTerminal() bool {
	return fact.Kind == EvidenceCommandExited || fact.Kind == EvidenceCommandSignaled || fact.Kind == EvidenceCommandTimedOut
}

func (fact ExecutionEvidenceFact) Valid() bool {
	if fact.ObservedAt.IsZero() || fact.ObservedAt.Year() < 1 || fact.ObservedAt.Year() > 9999 {
		return false
	}
	if fact.Kind == EvidenceWorkspaceUploadAdmitted {
		return executionLauncherArgsDigestPattern.MatchString(fact.InputDigest) && executionLauncherArgsDigestPattern.MatchString(fact.ClaimDigest) &&
			fact == (ExecutionEvidenceFact{Kind: fact.Kind, ObservedAt: fact.ObservedAt, InputDigest: fact.InputDigest, ClaimDigest: fact.ClaimDigest})
	}
	if fact.Kind == EvidenceCacheUploadAdmitted {
		return executionLauncherArgsDigestPattern.MatchString(fact.ClaimDigest) && fact.CacheClaimDigest != "" &&
			fact == (ExecutionEvidenceFact{Kind: fact.Kind, ObservedAt: fact.ObservedAt, InputDigest: fact.InputDigest, ClaimDigest: fact.ClaimDigest, Component: fact.Component, CacheKey: fact.CacheKey, CacheClaimDigest: fact.CacheClaimDigest}) &&
			(ExecutionEvidenceFact{Kind: EvidenceOperationReceipt, Operation: EvidenceCacheSave, Outcome: EvidenceSucceeded, ObservedAt: fact.ObservedAt, InputDigest: fact.InputDigest, Component: fact.Component, CacheKey: fact.CacheKey, CacheClaimDigest: fact.CacheClaimDigest}).Valid()
	}
	if fact.ClaimDigest != "" {
		return false
	}
	if fact.Kind != EvidenceSupervisorFailed && fact.Phase != "" {
		return false
	}
	if fact.Kind == EvidenceOperationReceipt && fact.Operation == EvidenceArtifactCollect {
		if !ValidArtifactEvidenceDigest(fact.InputDigest) || !ValidArtifactEvidenceDigest(fact.OutputDigest) ||
			(fact.Outcome != EvidenceSucceeded && fact.Outcome != EvidenceNoOutputs && (fact.Outcome != EvidenceSkipped || fact.SkipReason != EvidenceNotDue)) {
			return false
		}
	}
	if fact.InputDigest != "" && (fact.Kind != EvidenceOperationReceipt || (!fact.Operation.BeforeLaunch() && fact.Operation != EvidenceWorkspacePublish && fact.Operation != EvidenceCacheSave && fact.Operation != EvidenceArtifactCollect) || !executionLauncherArgsDigestPattern.MatchString(fact.InputDigest)) {
		return false
	}
	if fact.OutputDigest != "" && (fact.Kind != EvidenceOperationReceipt || (fact.Operation != EvidenceArtifactCollect && (fact.Operation != EvidenceWorkspacePublish || fact.Outcome != EvidenceSucceeded)) || !executionLauncherArgsDigestPattern.MatchString(fact.OutputDigest)) {
		return false
	}
	if fact.Component != "" || fact.CacheKey != "" || fact.CacheClaimDigest != "" {
		if fact.Kind != EvidenceOperationReceipt || (fact.Operation != EvidenceCacheRestore && fact.Operation != EvidenceCacheSave) || !validEvidenceCacheComponent(fact.Component) {
			return false
		}
		if fact.CacheKey != "" && (!strings.HasPrefix(fact.CacheKey, fact.Component+":") || !executionLauncherArgsDigestPattern.MatchString(strings.TrimPrefix(fact.CacheKey, fact.Component+":"))) {
			return false
		}
		if fact.CacheClaimDigest != "" && (fact.Operation != EvidenceCacheSave || fact.CacheKey == "" || fact.InputDigest == "" || !executionLauncherArgsDigestPattern.MatchString(fact.CacheClaimDigest)) {
			return false
		}
	}
	if fact.Interruption != "" {
		if fact.Kind != EvidenceRuntimeInterrupted {
			return false
		}
		switch fact.Interruption {
		case EvidenceJobDeadline, EvidencePodEviction, EvidencePreempted, EvidenceNodeLoss:
		default:
			return false
		}
	}
	if fact.Kind != EvidenceCommandSignaled && fact.Kind != EvidenceCommandTimedOut && fact.Signal != 0 {
		return false
	}
	switch fact.Kind {
	case EvidenceCommandStarted, EvidenceCommandExited, EvidenceCommandSignaled, EvidenceCommandTimedOut, EvidenceWorkspaceQuiesced, EvidenceSupervisorFailed, EvidenceRuntimeInterrupted, EvidenceObservationLost:
		if fact.Operation != "" || fact.Outcome != "" || fact.SkipReason != "" {
			return false
		}
		switch fact.Kind {
		case EvidenceCommandExited:
			return fact.ExitCode != nil && *fact.ExitCode >= 0 && *fact.ExitCode <= 2147483647
		case EvidenceCommandSignaled:
			return fact.ExitCode == nil && fact.Signal > 0 && fact.Signal <= 64
		case EvidenceCommandTimedOut:
			return fact.ExitCode == nil && fact.Signal == 9
		case EvidenceSupervisorFailed:
			return fact.ExitCode == nil && (fact.Phase == EvidenceBeforeCommand || fact.Phase == EvidenceDuringCommand || fact.Phase == EvidenceAfterCommand)
		default:
			return fact.ExitCode == nil
		}
	case EvidenceOperationReceipt:
		if fact.Operation == "" || strings.Contains(string(fact.Operation), ":") || fact.ExitCode != nil {
			return false
		}
		switch fact.Outcome {
		case EvidenceSucceeded, EvidenceFailed:
			return fact.SkipReason == ""
		case EvidenceWarning:
			return (fact.Operation == EvidenceCacheRestore || fact.Operation == EvidenceCacheSave) && fact.SkipReason == ""
		case EvidenceNoOutputs:
			return fact.Operation == EvidenceArtifactCollect && fact.SkipReason == ""
		case EvidenceSkipped:
			switch fact.SkipReason {
			case EvidenceNotDue:
				return fact.Operation == EvidenceArtifactCollect
			case EvidenceCommandFailed:
				return fact.Operation == EvidenceWorkspacePublish || fact.Operation == EvidenceCacheSave
			case EvidenceCacheMiss:
				return fact.Operation == EvidenceCacheRestore
			case EvidenceCacheFingerprintMissing:
				return fact.Component != "" && fact.CacheKey == "" &&
					((fact.Operation == EvidenceCacheRestore && fact.InputDigest != "") || (fact.Operation == EvidenceCacheSave && fact.InputDigest == ""))
			case EvidencePolicySkip:
				return fact.Operation == EvidenceCacheRestore || fact.Operation == EvidenceCacheSave
			case EvidenceCacheContended, EvidenceCacheUnchanged:
				return fact.Operation == EvidenceCacheSave
			}
		}
	}
	return false
}

type ExecutionAttemptEvidence struct {
	ExecutionJobID string
	Descriptor     ExecutionEvidenceDescriptor
	Launch         *ExecutionLaunchGrant
	Facts          map[string]ExecutionEvidenceFact
}

func (evidence ExecutionAttemptEvidence) CommandTerminal() ExecutionEvidenceFact {
	return evidence.Facts[string(EvidenceCommandExited)]
}

func (fact ExecutionEvidenceFact) CommandSucceeded() bool {
	return fact.Kind == EvidenceCommandExited && fact.ExitCode != nil && *fact.ExitCode == 0
}

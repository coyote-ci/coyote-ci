package domain

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"regexp"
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
		var expected ExecutionEvidencePolicy
		switch operation {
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

func (operation ExecutionEvidenceOperation) BeforeLaunch() bool {
	return operation == EvidenceWorkspacePrepare || operation == EvidenceTimeoutPrepare || operation == EvidenceCacheRestore
}

type ExecutionLaunchGrant struct {
	RuntimeInstanceID string    `json:"runtime_instance_id"`
	RequestID         string    `json:"request_id"`
	AuthorizedAt      time.Time `json:"authorized_at"`
}

type ExecutionEvidenceKind string

const (
	EvidenceCommandStarted     ExecutionEvidenceKind = "command_started"
	EvidenceCommandExited      ExecutionEvidenceKind = "command_exited"
	EvidenceCommandSignaled    ExecutionEvidenceKind = "command_signaled"
	EvidenceCommandTimedOut    ExecutionEvidenceKind = "command_timed_out"
	EvidenceSupervisorFailed   ExecutionEvidenceKind = "supervisor_failed"
	EvidenceRuntimeInterrupted ExecutionEvidenceKind = "runtime_interrupted"
	EvidenceObservationLost    ExecutionEvidenceKind = "observation_lost"
	EvidenceOperationReceipt   ExecutionEvidenceKind = "operation"
)

type ExecutionEvidenceOutcome string

const (
	EvidenceSucceeded ExecutionEvidenceOutcome = "succeeded"
	EvidenceFailed    ExecutionEvidenceOutcome = "failed"
	EvidenceSkipped   ExecutionEvidenceOutcome = "skipped"
	EvidenceNoOutputs ExecutionEvidenceOutcome = "no_outputs"
)

type ExecutionEvidenceSkipReason string

const (
	EvidenceNotDue        ExecutionEvidenceSkipReason = "not_due"
	EvidenceCommandFailed ExecutionEvidenceSkipReason = "command_failed"
	EvidenceCacheMiss     ExecutionEvidenceSkipReason = "cache_miss"
	EvidencePolicySkip    ExecutionEvidenceSkipReason = "policy"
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
	Kind         ExecutionEvidenceKind       `json:"kind"`
	Operation    ExecutionEvidenceOperation  `json:"operation,omitempty"`
	Outcome      ExecutionEvidenceOutcome    `json:"outcome,omitempty"`
	SkipReason   ExecutionEvidenceSkipReason `json:"skip_reason,omitempty"`
	ObservedAt   time.Time                   `json:"observed_at"`
	ExitCode     *int                        `json:"exit_code,omitempty"`
	Signal       int                         `json:"signal,omitempty"`
	Phase        ExecutionSupervisorPhase    `json:"phase,omitempty"`
	Interruption ExecutionInterruptionReason `json:"interruption,omitempty"`
}

func (fact ExecutionEvidenceFact) Key() string {
	if fact.Kind == EvidenceOperationReceipt {
		return string(fact.Kind) + ":" + string(fact.Operation)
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
	if fact.Kind != EvidenceSupervisorFailed && fact.Phase != "" {
		return false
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
	case EvidenceCommandStarted, EvidenceCommandExited, EvidenceCommandSignaled, EvidenceCommandTimedOut, EvidenceSupervisorFailed, EvidenceRuntimeInterrupted, EvidenceObservationLost:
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
		if fact.Operation == "" || fact.ExitCode != nil {
			return false
		}
		switch fact.Outcome {
		case EvidenceSucceeded, EvidenceFailed:
			return fact.SkipReason == ""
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
			case EvidencePolicySkip:
				return fact.Operation == EvidenceCacheRestore || fact.Operation == EvidenceCacheSave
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

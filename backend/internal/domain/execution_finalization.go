package domain

import (
	"slices"
	"time"
)

type ExecutionReconciliationPhase string

const (
	ExecutionPrelaunch   ExecutionReconciliationPhase = "prelaunch"
	ExecutionCommand     ExecutionReconciliationPhase = "command"
	ExecutionPostCommand ExecutionReconciliationPhase = "post_command"
)

const (
	DiagnosticExecutionEvidenceInvalid ExecutionDiagnosticCode = "execution_evidence_invalid"
	DiagnosticExecutionEvidenceMissing ExecutionDiagnosticCode = "execution_evidence_missing"
	DiagnosticExecutionInterrupted     ExecutionDiagnosticCode = "execution_interrupted"
	DiagnosticExecutionSupervisor      ExecutionDiagnosticCode = "execution_supervisor_failed"
	DiagnosticCommandSignaled          ExecutionDiagnosticCode = "command_signaled"
)

type ExecutionEvidenceDecision struct {
	Status       ExecutionJobStatus
	FailureKind  ExecutionFailureKind
	Code         ExecutionDiagnosticCode
	Operation    ExecutionEvidenceOperation
	StartedAt    *time.Time
	Command      ExecutionEvidenceFact
	Notices      []ExecutionDiagnosticCode
	AdvisoryOnly bool
}

func (evidence ExecutionAttemptEvidence) ReconciliationPhase() ExecutionReconciliationPhase {
	if evidence.CommandTerminal().IsCommandTerminal() {
		return ExecutionPostCommand
	}
	started := evidence.Facts[string(EvidenceCommandStarted)]
	if started.Kind == EvidenceCommandStarted && started.Valid() {
		return ExecutionCommand
	}
	return ExecutionPrelaunch
}

func (evidence ExecutionAttemptEvidence) Interrupted() bool {
	return evidence.Facts[string(EvidenceRuntimeInterrupted)].Kind == EvidenceRuntimeInterrupted ||
		evidence.Facts[string(EvidenceObservationLost)].Kind == EvidenceObservationLost
}

func EvaluateExecutionEvidence(evidence ExecutionAttemptEvidence, artifactFailed, expired bool) ExecutionEvidenceDecision {
	decision := ExecutionEvidenceDecision{Command: evidence.CommandTerminal()}
	started := evidence.Facts[string(EvidenceCommandStarted)]
	if started.Kind == EvidenceCommandStarted && started.Valid() {
		decision.StartedAt = &started.ObservedAt
	}
	fail := func(kind ExecutionFailureKind, code ExecutionDiagnosticCode, operation ExecutionEvidenceOperation) ExecutionEvidenceDecision {
		decision.Status, decision.FailureKind, decision.Code, decision.Operation = ExecutionJobStatusFailed, kind, code, operation
		return decision
	}
	invalid := func() ExecutionEvidenceDecision {
		return fail(ExecutionFailureKindExecution, DiagnosticExecutionEvidenceInvalid, "")
	}
	if decision.Command.Kind != "" && (!decision.Command.IsCommandTerminal() || !decision.Command.Valid()) {
		decision.Command = ExecutionEvidenceFact{}
		return invalid()
	}
	if evidence.Launch == nil && (decision.StartedAt != nil || decision.Command.Kind != "") {
		decision.Command, decision.StartedAt = ExecutionEvidenceFact{}, nil
		return invalid()
	}
	if !evidence.Descriptor.Valid() || evidence.Descriptor.Backend != EvidenceBackendKubernetes {
		return invalid()
	}

	var missingPreparation ExecutionEvidenceOperation
	var advisoryPending bool
	operations := make([]ExecutionEvidenceOperation, 0, len(evidence.Descriptor.Operations))
	for operation := range evidence.Descriptor.Operations {
		operations = append(operations, operation)
	}
	slices.Sort(operations)
	for _, operation := range operations {
		base, component := operation.CacheComponent()
		outcome := evidence.Facts[(ExecutionEvidenceFact{Kind: EvidenceOperationReceipt, Operation: base, Component: component}).Key()].Outcome
		switch base {
		case EvidenceWorkspacePrepare, EvidenceTimeoutPrepare, EvidenceCacheRestore:
			kind, code := preparationFailure(base)
			switch {
			case outcome == EvidenceSucceeded || (base == EvidenceCacheRestore && outcome == EvidenceSkipped):
			case base == EvidenceCacheRestore && outcome == EvidenceWarning:
				decision.Notices = appendExecutionNotice(decision.Notices, DiagnosticCacheRestoreWarning)
			case evidence.Launch != nil:
				return invalid()
			case outcome == EvidenceFailed:
				return fail(kind, code, operation)
			case missingPreparation == "":
				missingPreparation = operation
			}
		case EvidenceCacheSave:
			advisoryPending = advisoryPending || outcome == ""
			if outcome == EvidenceWarning || outcome == EvidenceFailed {
				decision.Notices = appendExecutionNotice(decision.Notices, DiagnosticCacheSaveWarning)
			}
		}
	}

	command := decision.Command
	supervisor := evidence.Facts[string(EvidenceSupervisorFailed)]
	quiesced := evidence.Facts[string(EvidenceWorkspaceQuiesced)].Kind == EvidenceWorkspaceQuiesced
	if !command.IsCommandTerminal() {
		if supervisor.Kind == EvidenceSupervisorFailed {
			return fail(ExecutionFailureKindExecution, DiagnosticExecutionSupervisor, "")
		}
		if expired {
			interruption := evidence.Facts[string(EvidenceRuntimeInterrupted)]
			if interruption.Kind == EvidenceRuntimeInterrupted {
				switch interruption.Interruption {
				case EvidenceJobDeadline:
					return fail(ExecutionFailureKindTimeout, DiagnosticExecutionDeadline, "")
				case EvidencePodEviction:
					return fail(ExecutionFailureKindExecution, DiagnosticExecutionEvicted, "")
				default:
					return fail(ExecutionFailureKindExecution, DiagnosticExecutionInterrupted, "")
				}
			}
			return fail(ExecutionFailureKindExecution, DiagnosticExecutionEvidenceMissing, missingPreparation)
		}
		return decision
	}

	artifactRequired := evidence.Descriptor.HasOperation(EvidenceArtifactCollect)
	artifact := evidence.Facts[(ExecutionEvidenceFact{Kind: EvidenceOperationReceipt, Operation: EvidenceArtifactCollect}).Key()]
	artifactComplete := artifact.Outcome == EvidenceSucceeded || artifact.Outcome == EvidenceNoOutputs ||
		(artifact.Outcome == EvidenceSkipped && artifact.SkipReason == EvidenceNotDue)
	if !command.CommandSucceeded() {
		if artifactRequired && !artifactComplete && !artifactFailed && !expired && supervisor.Kind == "" {
			return decision
		}
		switch command.Kind {
		case EvidenceCommandTimedOut:
			return fail(ExecutionFailureKindTimeout, DiagnosticCommandTimeout, "")
		case EvidenceCommandSignaled:
			return fail(ExecutionFailureKindExecution, DiagnosticCommandSignaled, "")
		default:
			return fail(ExecutionFailureKindExecution, DiagnosticCommandFailed, "")
		}
	}
	if supervisor.Kind == EvidenceSupervisorFailed {
		return fail(ExecutionFailureKindExecution, DiagnosticExecutionSupervisor, "")
	}
	workspace := evidence.Facts[(ExecutionEvidenceFact{Kind: EvidenceOperationReceipt, Operation: EvidenceWorkspacePublish}).Key()]
	workspaceRequired := evidence.Descriptor.HasOperation(EvidenceWorkspacePublish)
	if workspaceRequired && workspace.Outcome == EvidenceFailed {
		return fail(ExecutionFailureKindWorkspace, DiagnosticWorkspacePublish, EvidenceWorkspacePublish)
	}
	if artifactRequired && artifactFailed {
		return fail(ExecutionFailureKindExecution, DiagnosticArtifactCollect, EvidenceArtifactCollect)
	}
	var missing ExecutionEvidenceOperation
	switch {
	case !quiesced:
	case workspaceRequired && workspace.Outcome != EvidenceSucceeded:
		missing = EvidenceWorkspacePublish
	case artifactRequired && !artifactComplete:
		missing = EvidenceArtifactCollect
	default:
		if advisoryPending && !evidence.Interrupted() && !expired {
			decision.AdvisoryOnly = true
			return decision
		}
		decision.Status = ExecutionJobStatusSuccess
		return decision
	}
	if expired {
		kind := ExecutionFailureKindExecution
		if missing == EvidenceWorkspacePublish {
			kind = ExecutionFailureKindWorkspace
		}
		return fail(kind, DiagnosticExecutionEvidenceMissing, missing)
	}
	return decision
}

func preparationFailure(operation ExecutionEvidenceOperation) (ExecutionFailureKind, ExecutionDiagnosticCode) {
	switch operation {
	case EvidenceWorkspacePrepare:
		return ExecutionFailureKindWorkspace, DiagnosticWorkspacePrepare
	case EvidenceTimeoutPrepare:
		return ExecutionFailureKindExecution, DiagnosticTimeoutTool
	default:
		return ExecutionFailureKindExecution, DiagnosticCacheRestore
	}
}

func appendExecutionNotice(notices []ExecutionDiagnosticCode, code ExecutionDiagnosticCode) []ExecutionDiagnosticCode {
	if slices.Contains(notices, code) {
		return notices
	}
	return append(notices, code)
}

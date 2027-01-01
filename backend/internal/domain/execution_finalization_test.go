package domain

import (
	"slices"
	"testing"
	"time"
)

func TestExecutionReconciliationPhase(t *testing.T) {
	now := time.Unix(10, 0).UTC()
	exitCode := 0
	started := ExecutionEvidenceFact{Kind: EvidenceCommandStarted, ObservedAt: now}
	exited := ExecutionEvidenceFact{Kind: EvidenceCommandExited, ObservedAt: now, ExitCode: &exitCode}
	for _, test := range []struct {
		name  string
		facts []ExecutionEvidenceFact
		want  ExecutionReconciliationPhase
	}{
		{name: "grant alone", want: ExecutionPrelaunch},
		{name: "invalid start", facts: []ExecutionEvidenceFact{{Kind: EvidenceCommandStarted}}, want: ExecutionPrelaunch},
		{name: "observed start", facts: []ExecutionEvidenceFact{started}, want: ExecutionCommand},
		{name: "terminal without start", facts: []ExecutionEvidenceFact{exited}, want: ExecutionPostCommand},
		{name: "terminal after start", facts: []ExecutionEvidenceFact{started, exited}, want: ExecutionPostCommand},
	} {
		t.Run(test.name, func(t *testing.T) {
			evidence := ExecutionAttemptEvidence{Launch: &ExecutionLaunchGrant{}, Facts: map[string]ExecutionEvidenceFact{}}
			for _, fact := range test.facts {
				evidence.Facts[fact.Key()] = fact
			}
			if got := evidence.ReconciliationPhase(); got != test.want {
				t.Fatalf("phase = %s, want %s", got, test.want)
			}
		})
	}
}

func TestEvaluateExecutionEvidence(t *testing.T) {
	now := time.Unix(10, 0).UTC()
	zero, nonzero := 0, 124
	started := ExecutionEvidenceFact{Kind: EvidenceCommandStarted, ObservedAt: now}
	exitZero := ExecutionEvidenceFact{Kind: EvidenceCommandExited, ObservedAt: now.Add(time.Second), ExitCode: &zero}
	exitNonzero := ExecutionEvidenceFact{Kind: EvidenceCommandExited, ObservedAt: now, ExitCode: &nonzero}
	signaled := ExecutionEvidenceFact{Kind: EvidenceCommandSignaled, ObservedAt: now, Signal: 15}
	timedOut := ExecutionEvidenceFact{Kind: EvidenceCommandTimedOut, ObservedAt: now, Signal: 9}
	quiesced := ExecutionEvidenceFact{Kind: EvidenceWorkspaceQuiesced, ObservedAt: now.Add(time.Second)}
	interrupted := ExecutionEvidenceFact{Kind: EvidenceRuntimeInterrupted, ObservedAt: now, Interruption: EvidenceJobDeadline}
	observationLost := ExecutionEvidenceFact{Kind: EvidenceObservationLost, ObservedAt: now}
	receipt := func(operation ExecutionEvidenceOperation, outcome ExecutionEvidenceOutcome) ExecutionEvidenceFact {
		base, component := operation.CacheComponent()
		return ExecutionEvidenceFact{Kind: EvidenceOperationReceipt, Operation: base, Component: component, Outcome: outcome, ObservedAt: now}
	}
	artifact := receipt(EvidenceArtifactCollect, EvidenceSucceeded)
	artifactEmpty := receipt(EvidenceArtifactCollect, EvidenceNoOutputs)
	artifactSkipped := receipt(EvidenceArtifactCollect, EvidenceSkipped)
	artifactSkipped.SkipReason = EvidenceNotDue
	cacheRestore := EvidenceCacheRestore.ForCacheComponent("node")
	cacheSave := EvidenceCacheSave.ForCacheComponent("node")
	cacheSkipped := receipt(cacheRestore, EvidenceSkipped)
	cacheSkipped.SkipReason = EvidenceCacheMiss
	workspace := receipt(EvidenceWorkspacePublish, EvidenceSucceeded)
	supervisor := ExecutionEvidenceFact{Kind: EvidenceSupervisorFailed, Phase: EvidenceAfterCommand, ObservedAt: now.Add(time.Second)}
	tests := []struct {
		name           string
		operations     []ExecutionEvidenceOperation
		facts          []ExecutionEvidenceFact
		launched       bool
		expired        bool
		artifactFailed bool
		invalid        bool
		status         ExecutionJobStatus
		kind           ExecutionFailureKind
		code           ExecutionDiagnosticCode
		operation      ExecutionEvidenceOperation
		notices        []ExecutionDiagnosticCode
		advisory       bool
		command        ExecutionEvidenceFact
	}{
		{name: "prelaunch pending"},
		{name: "prelaunch missing prep", operations: []ExecutionEvidenceOperation{EvidenceWorkspacePrepare}, expired: true, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvidenceMissing, operation: EvidenceWorkspacePrepare},
		{name: "consumed grant is not command start", launched: true},
		{name: "observed start without exit", launched: true, facts: []ExecutionEvidenceFact{started}},
		{name: "observation lost at cutoff", launched: true, expired: true, facts: []ExecutionEvidenceFact{started, observationLost}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvidenceMissing},
		{name: "deadline is infrastructure interruption", launched: true, expired: true, facts: []ExecutionEvidenceFact{interrupted}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindTimeout, code: DiagnosticExecutionDeadline},
		{name: "eviction", expired: true, facts: []ExecutionEvidenceFact{{Kind: EvidenceRuntimeInterrupted, ObservedAt: now, Interruption: EvidencePodEviction}}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvicted},
		{name: "node loss", expired: true, facts: []ExecutionEvidenceFact{{Kind: EvidenceRuntimeInterrupted, ObservedAt: now, Interruption: EvidenceNodeLoss}}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionInterrupted},
		{name: "confirmed workspace prep failure", operations: []ExecutionEvidenceOperation{EvidenceWorkspacePrepare}, facts: []ExecutionEvidenceFact{receipt(EvidenceWorkspacePrepare, EvidenceFailed)}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindWorkspace, code: DiagnosticWorkspacePrepare, operation: EvidenceWorkspacePrepare},
		{name: "timeout preparation failure", operations: []ExecutionEvidenceOperation{EvidenceTimeoutPrepare}, facts: []ExecutionEvidenceFact{receipt(EvidenceTimeoutPrepare, EvidenceFailed)}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticTimeoutTool, operation: EvidenceTimeoutPrepare},
		{name: "cache preparation failure", operations: []ExecutionEvidenceOperation{cacheRestore}, facts: []ExecutionEvidenceFact{receipt(cacheRestore, EvidenceFailed)}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticCacheRestore, operation: cacheRestore},
		{name: "unsupported descriptor", invalid: true, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvidenceInvalid},
		{name: "grant inconsistent with prep", launched: true, operations: []ExecutionEvidenceOperation{EvidenceWorkspacePrepare}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvidenceInvalid},
		{name: "exit without grant", facts: []ExecutionEvidenceFact{exitZero}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvidenceInvalid},
		{name: "malformed terminal", launched: true, facts: []ExecutionEvidenceFact{{Kind: EvidenceCommandTimedOut, ObservedAt: now}}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvidenceInvalid},
		{name: "all required receipts after loss", launched: true, operations: []ExecutionEvidenceOperation{EvidenceWorkspacePrepare, EvidenceTimeoutPrepare, EvidenceWorkspacePublish, EvidenceArtifactCollect, cacheRestore}, facts: []ExecutionEvidenceFact{started, exitZero, quiesced, receipt(EvidenceWorkspacePrepare, EvidenceSucceeded), receipt(EvidenceTimeoutPrepare, EvidenceSucceeded), workspace, artifact, cacheSkipped, observationLost}, status: ExecutionJobStatusSuccess, command: exitZero},
		{name: "literal 124 beats workload deadline", launched: true, expired: true, facts: []ExecutionEvidenceFact{exitNonzero, interrupted}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticCommandFailed, command: exitNonzero},
		{name: "signal is not an exit", launched: true, facts: []ExecutionEvidenceFact{signaled}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticCommandSignaled, command: signaled},
		{name: "enforced timeout is not an exit", launched: true, facts: []ExecutionEvidenceFact{timedOut}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindTimeout, code: DiagnosticCommandTimeout, command: timedOut},
		{name: "failure artifact drain", launched: true, operations: []ExecutionEvidenceOperation{EvidenceArtifactCollect}, facts: []ExecutionEvidenceFact{exitNonzero, quiesced}, command: exitNonzero},
		{name: "command failure beats artifact failure", launched: true, operations: []ExecutionEvidenceOperation{EvidenceArtifactCollect}, facts: []ExecutionEvidenceFact{exitNonzero, quiesced}, artifactFailed: true, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticCommandFailed, command: exitNonzero},
		{name: "supervisor failure during command", launched: true, facts: []ExecutionEvidenceFact{started, {Kind: EvidenceSupervisorFailed, Phase: EvidenceDuringCommand, ObservedAt: now}}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionSupervisor},
		{name: "supervisor failure after successful exit", launched: true, facts: []ExecutionEvidenceFact{exitZero, supervisor}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionSupervisor, command: exitZero},
		{name: "missing quiescence", launched: true, expired: true, facts: []ExecutionEvidenceFact{exitZero}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvidenceMissing, command: exitZero},
		{name: "workspace receipt pending", launched: true, operations: []ExecutionEvidenceOperation{EvidenceWorkspacePublish}, facts: []ExecutionEvidenceFact{exitZero, quiesced, interrupted}, command: exitZero},
		{name: "workspace receipt missing", launched: true, expired: true, operations: []ExecutionEvidenceOperation{EvidenceWorkspacePublish}, facts: []ExecutionEvidenceFact{exitZero, quiesced}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindWorkspace, code: DiagnosticExecutionEvidenceMissing, operation: EvidenceWorkspacePublish, command: exitZero},
		{name: "workspace publication explicitly failed", launched: true, operations: []ExecutionEvidenceOperation{EvidenceWorkspacePublish, EvidenceArtifactCollect}, facts: []ExecutionEvidenceFact{exitZero, quiesced, receipt(EvidenceWorkspacePublish, EvidenceFailed)}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindWorkspace, code: DiagnosticWorkspacePublish, operation: EvidenceWorkspacePublish, command: exitZero},
		{name: "artifact scope explicitly failed", launched: true, operations: []ExecutionEvidenceOperation{EvidenceArtifactCollect}, facts: []ExecutionEvidenceFact{exitZero, quiesced}, artifactFailed: true, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticArtifactCollect, operation: EvidenceArtifactCollect, command: exitZero},
		{name: "artifact aggregate missing", launched: true, expired: true, operations: []ExecutionEvidenceOperation{EvidenceArtifactCollect}, facts: []ExecutionEvidenceFact{exitZero, quiesced}, status: ExecutionJobStatusFailed, kind: ExecutionFailureKindExecution, code: DiagnosticExecutionEvidenceMissing, operation: EvidenceArtifactCollect, command: exitZero},
		{name: "empty artifact scan completed", launched: true, operations: []ExecutionEvidenceOperation{EvidenceArtifactCollect}, facts: []ExecutionEvidenceFact{exitZero, quiesced, artifactEmpty}, status: ExecutionJobStatusSuccess, command: exitZero},
		{name: "artifact scan not due", launched: true, operations: []ExecutionEvidenceOperation{EvidenceArtifactCollect}, facts: []ExecutionEvidenceFact{exitZero, quiesced, artifactSkipped}, status: ExecutionJobStatusSuccess, command: exitZero},
		{name: "advisory drain", launched: true, operations: []ExecutionEvidenceOperation{cacheSave}, facts: []ExecutionEvidenceFact{exitZero, quiesced}, advisory: true, command: exitZero},
		{name: "advisory absent after cutoff", launched: true, expired: true, operations: []ExecutionEvidenceOperation{cacheSave}, facts: []ExecutionEvidenceFact{exitZero, quiesced}, status: ExecutionJobStatusSuccess, command: exitZero},
		{name: "advisory absent after observation loss", launched: true, operations: []ExecutionEvidenceOperation{cacheSave}, facts: []ExecutionEvidenceFact{exitZero, quiesced, observationLost}, status: ExecutionJobStatusSuccess, command: exitZero},
		{name: "advisory failure and cache restore warning", launched: true, operations: []ExecutionEvidenceOperation{cacheRestore, cacheSave, EvidenceCacheSave.ForCacheComponent("go-build")}, facts: []ExecutionEvidenceFact{exitZero, quiesced, receipt(cacheRestore, EvidenceWarning), receipt(cacheSave, EvidenceFailed), receipt(EvidenceCacheSave.ForCacheComponent("go-build"), EvidenceWarning)}, status: ExecutionJobStatusSuccess, notices: []ExecutionDiagnosticCode{DiagnosticCacheRestoreWarning, DiagnosticCacheSaveWarning}, command: exitZero},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			evidence := ExecutionAttemptEvidence{Descriptor: ExecutionEvidenceDescriptor{ProtocolVersion: 1, Backend: EvidenceBackendKubernetes, LauncherArgsDigest: ExecutionLauncherArgsDigest([]string{"true"}), Operations: make(map[ExecutionEvidenceOperation]ExecutionEvidencePolicy)}, Facts: make(map[string]ExecutionEvidenceFact)}
			for _, operation := range test.operations {
				base, _ := operation.CacheComponent()
				switch base {
				case EvidenceWorkspacePrepare, EvidenceTimeoutPrepare:
					evidence.Descriptor.Operations[operation] = EvidenceRequired
				case EvidenceCacheSave:
					evidence.Descriptor.Operations[operation] = EvidenceAdvisory
				default:
					evidence.Descriptor.Operations[operation] = EvidenceConditional
				}
			}
			for _, fact := range test.facts {
				evidence.Facts[fact.Key()] = fact
			}
			if test.launched {
				evidence.Launch = &ExecutionLaunchGrant{AuthorizedAt: now}
			}
			if test.invalid {
				evidence.Descriptor.ProtocolVersion++
			}
			decision := EvaluateExecutionEvidence(evidence, test.artifactFailed, test.expired)
			if decision.Status != test.status || decision.FailureKind != test.kind || decision.Code != test.code || decision.Operation != test.operation ||
				!slices.Equal(decision.Notices, test.notices) || decision.AdvisoryOnly != test.advisory || decision.Command != test.command {
				t.Fatalf("decision = %+v, want %+v", decision, test)
			}
			if expected, present := evidence.Facts[string(EvidenceCommandStarted)]; present != (decision.StartedAt != nil) || (present && !decision.StartedAt.Equal(expected.ObservedAt)) {
				t.Fatalf("unexpected command start: %v", decision.StartedAt)
			}
		})
	}
}

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var _ repository.ExecutionEvidenceRepository = (*ExecutionJobRepository)(nil)
var _ repository.ExecutionEvidenceReconciliationRepository = (*ExecutionJobRepository)(nil)

var executionRuntimeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:/_.-]{0,255}$`)

const executionEvidenceColumns = `execution_job_id, protocol_version, backend, operation_policy, launcher_args_digest, kubernetes_trust,
	runtime_instance_id, launch_request_id, launch_authorized_at, facts`

const selectExecutionEvidence = `SELECT ` + executionEvidenceColumns + ` FROM execution_attempt_evidence WHERE execution_job_id=$1`

func (r *ExecutionJobRepository) ReadEvidence(ctx context.Context, jobID string) (domain.ExecutionAttemptEvidence, error) {
	return scanExecutionEvidence(r.db.QueryRowContext(ctx, selectExecutionEvidence, jobID))
}

func (r *ExecutionJobRepository) ReadEvidenceReconciliation(ctx context.Context, jobID string) (repository.ExecutionEvidenceReconciliation, error) {
	const query = `SELECT COALESCE(e.execution_job_id::text, ''), COALESCE(e.protocol_version, 0), COALESCE(e.backend, ''),
		COALESCE(e.operation_policy, '{}'::jsonb), COALESCE(e.launcher_args_digest, ''), COALESCE(e.kubernetes_trust, '{}'::jsonb),
		e.runtime_instance_id, e.launch_request_id, e.launch_authorized_at, COALESCE(e.facts, '{}'::jsonb),
		e.reconciliation_phase, e.reconciliation_deadline, e.reconciliation_interruption_deadline,
		j.status, j.claim_token, j.claim_expires_at,
		COALESCE(w.namespace, ''), COALESCE(w.job_uid, ''), COALESCE(w.pod_uid, ''),
		CASE WHEN e.operation_policy ? 'artifact_collect' THEN EXISTS (
			SELECT 1 FROM execution_artifact_scopes a WHERE a.execution_job_id=e.execution_job_id AND a.failed
		) ELSE false END
		FROM build_jobs j
		LEFT JOIN execution_attempt_evidence e ON e.execution_job_id=j.id
		LEFT JOIN execution_workload_bindings w ON w.execution_job_id=e.execution_job_id
		WHERE j.id=$1`
	var state repository.ExecutionEvidenceReconciliation
	var deadline executionReconciliationDeadline
	evidence, err := scanExecutionEvidenceWithDeadline(r.db.QueryRowContext(ctx, query, jobID), &deadline,
		&state.Status, &state.ClaimToken, &state.ClaimExpiresAt, &state.Binding.Namespace, &state.Binding.JobUID, &state.Binding.PodUID, &state.ArtifactFailed)
	if errors.Is(err, repository.ErrExecutionEvidenceNotFound) {
		return state, repository.ErrExecutionJobNotFound
	}
	state.Evidence, state.Deadline = evidence, deadline.effective()
	return state, err
}

func (r *ExecutionJobRepository) PrepareEvidence(ctx context.Context, claim repository.ExecutionEvidenceClaim, descriptor domain.ExecutionEvidenceDescriptor) error {
	if !descriptor.Valid() {
		return repository.ErrExecutionEvidenceInvalid
	}
	return r.withExecutionEvidenceTx(ctx, claim, func(tx *sql.Tx, _ domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, _ time.Time) error {
		if evidence != nil {
			prior := evidence.Descriptor
			if prior.ProtocolVersion != descriptor.ProtocolVersion || prior.Backend != descriptor.Backend ||
				prior.LauncherArgsDigest != descriptor.LauncherArgsDigest || prior.KubernetesTrust != descriptor.KubernetesTrust ||
				!maps.Equal(prior.Operations, descriptor.Operations) {
				return repository.ErrExecutionEvidenceConflict
			}
			return nil
		}
		binding, readErr := readWorkloadBinding(ctx, tx, claim.JobID)
		if readErr != nil {
			return readErr
		}
		if binding != (repository.WorkloadBinding{}) {
			return repository.ErrExecutionEvidenceConflict
		}
		if descriptor.Operations == nil {
			descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{}
		}
		policy, err := json.Marshal(descriptor.Operations)
		if err != nil {
			return err
		}
		trust, marshalErr := json.Marshal(descriptor.KubernetesTrust)
		if marshalErr != nil {
			return marshalErr
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO execution_attempt_evidence (execution_job_id, protocol_version, backend, operation_policy, launcher_args_digest, kubernetes_trust)
			VALUES ($1,$2,$3,$4,$5,$6)`, claim.JobID, descriptor.ProtocolVersion, descriptor.Backend, string(policy), descriptor.LauncherArgsDigest, string(trust))
		return err
	})
}

func (r *ExecutionJobRepository) GrantLaunch(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, requestID string) (domain.ExecutionLaunchGrant, error) {
	request, parseErr := uuid.Parse(requestID)
	if parseErr != nil || request == uuid.Nil || !executionRuntimeID.MatchString(workload.RuntimeInstanceID) {
		return domain.ExecutionLaunchGrant{}, repository.ErrExecutionEvidenceInvalid
	}
	var grant domain.ExecutionLaunchGrant
	err := r.withExecutionEvidenceTx(ctx, claim, func(tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, now time.Time) error {
		if evidence == nil {
			return repository.ErrExecutionEvidenceNotFound
		}
		if evidence.Descriptor.Backend == domain.EvidenceBackendKubernetes &&
			(evidence.Descriptor.LauncherArgsDigest == "" || evidence.Descriptor.LauncherArgsDigest != workload.LauncherArgsDigest) {
			return repository.ErrWorkloadDenied
		}
		if validateErr := verifyEvidenceWorkload(ctx, tx, job, claim.JobID, evidence.Descriptor.Backend, workload, now, true); validateErr != nil {
			return validateErr
		}
		if evidence.Launch != nil {
			if evidence.Launch.RequestID != request.String() || evidence.Launch.RuntimeInstanceID != workload.RuntimeInstanceID {
				return repository.ErrExecutionEvidenceConflict
			}
			grant = *evidence.Launch
			return nil
		}
		if evidence.Facts[string(domain.EvidenceRuntimeInterrupted)].Kind != "" || evidence.Facts[string(domain.EvidenceObservationLost)].Kind != "" {
			return repository.ErrExecutionEvidenceInactive
		}
		for operation := range evidence.Descriptor.Operations {
			if !operation.BeforeLaunch() {
				continue
			}
			base, component := operation.CacheComponent()
			fact := evidence.Facts[(domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: base, Component: component}).Key()]
			if fact.Outcome != domain.EvidenceSucceeded && (base != domain.EvidenceCacheRestore ||
				(fact.Outcome != domain.EvidenceSkipped && fact.Outcome != domain.EvidenceWarning)) {
				return repository.ErrExecutionEvidencePrerequisite
			}
		}
		grant = domain.ExecutionLaunchGrant{RequestID: request.String(), RuntimeInstanceID: workload.RuntimeInstanceID}
		return tx.QueryRowContext(ctx, `UPDATE execution_attempt_evidence
			SET runtime_instance_id=$2, launch_request_id=$3, launch_authorized_at=clock_timestamp()
			WHERE execution_job_id=$1 RETURNING launch_authorized_at`, claim.JobID, grant.RuntimeInstanceID, grant.RequestID).Scan(&grant.AuthorizedAt)
	})
	if err != nil {
		return domain.ExecutionLaunchGrant{}, err
	}
	return grant, nil
}

func (r *ExecutionJobRepository) RecordEvidence(ctx context.Context, report repository.ExecutionEvidenceReport) error {
	fact := report.Fact
	if fact.Kind == domain.EvidenceWorkspaceUploadAdmitted || fact.Kind == domain.EvidenceCacheUploadAdmitted || fact.Operation == domain.EvidenceArtifactCollect || !fact.Valid() {
		return repository.ErrExecutionEvidenceInvalid
	}
	fact.ObservedAt = fact.ObservedAt.UTC()
	return r.withExecutionEvidenceTx(ctx, report.Claim, func(tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, now time.Time) error {
		if evidence == nil {
			return repository.ErrExecutionEvidenceNotFound
		}
		if validateErr := validateEvidenceReport(report, *evidence); validateErr != nil {
			return validateErr
		}
		if fact.Kind != domain.EvidenceObservationLost || report.Workload != (repository.ExecutionEvidenceWorkload{}) {
			prelaunch := fact.Kind == domain.EvidenceOperationReceipt && fact.Operation.BeforeLaunch()
			if validateErr := verifyEvidenceWorkload(ctx, tx, job, report.Claim.JobID, evidence.Descriptor.Backend, report.Workload, now, prelaunch); validateErr != nil {
				return validateErr
			}
		}
		if accepted, exists := evidence.Facts[fact.Key()]; exists {
			if !reflect.DeepEqual(accepted, fact) {
				return repository.ErrExecutionEvidenceConflict
			}
			return nil
		}
		if prerequisiteErr := checkEvidencePrerequisites(ctx, tx, *evidence, fact); prerequisiteErr != nil {
			return prerequisiteErr
		}
		return insertExecutionEvidenceFact(ctx, tx, report.Claim.JobID, fact)
	})
}

func (r *ExecutionJobRepository) BeginExecutionPreparation(ctx context.Context, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload, operation domain.ExecutionEvidenceOperation) error {
	return r.withExecutionEvidenceTx(ctx, claim, func(tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, now time.Time) error {
		if evidence == nil || evidence.Descriptor.Backend != domain.EvidenceBackendKubernetes || !operation.BeforeLaunch() ||
			evidence.Descriptor.Operations[operation] == "" || workload.RuntimeInstanceID != "" || evidence.Descriptor.LauncherArgsDigest != workload.LauncherArgsDigest {
			return repository.ErrWorkloadDenied
		}
		if evidence.Launch != nil || evidence.Facts[string(domain.EvidenceRuntimeInterrupted)].Kind != "" || evidence.Facts[string(domain.EvidenceObservationLost)].Kind != "" {
			return repository.ErrExecutionEvidenceConflict
		}
		return verifyEvidenceWorkload(ctx, tx, job, claim.JobID, evidence.Descriptor.Backend, workload, now, true)
	})
}

func insertExecutionEvidenceFact(ctx context.Context, tx *sql.Tx, jobID string, fact domain.ExecutionEvidenceFact) error {
	encoded, err := json.Marshal(fact)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE execution_attempt_evidence SET facts=facts || jsonb_build_object($2::text,$3::jsonb) WHERE execution_job_id=$1`, jobID, fact.Key(), string(encoded))
	return err
}

func validateEvidenceReport(report repository.ExecutionEvidenceReport, evidence domain.ExecutionAttemptEvidence) error {
	fact := report.Fact
	switch fact.Kind {
	case domain.EvidenceOperationReceipt:
		if report.Producer != repository.ExecutionEvidenceProducer(fact.Operation) || evidence.Descriptor.Operations[fact.Operation.ForCacheComponent(fact.Component)] == "" {
			return repository.ErrExecutionEvidenceInvalid
		}
		if fact.Operation.BeforeLaunch() {
			if report.Workload.RuntimeInstanceID != "" {
				return repository.ErrWorkloadDenied
			}
			if evidence.Descriptor.Backend == domain.EvidenceBackendKubernetes && report.Workload.LauncherArgsDigest != evidence.Descriptor.LauncherArgsDigest {
				return repository.ErrWorkloadDenied
			}
			return nil
		}
	case domain.EvidenceCommandStarted, domain.EvidenceCommandExited, domain.EvidenceCommandSignaled, domain.EvidenceCommandTimedOut, domain.EvidenceWorkspaceQuiesced, domain.EvidenceSupervisorFailed:
		if report.Producer != repository.EvidenceRuntimeObserver {
			return repository.ErrExecutionEvidenceInvalid
		}
	case domain.EvidenceRuntimeInterrupted, domain.EvidenceObservationLost:
		if report.Producer != repository.EvidenceController {
			return repository.ErrExecutionEvidenceInvalid
		}
		if fact.Kind == domain.EvidenceObservationLost && report.Workload == (repository.ExecutionEvidenceWorkload{}) {
			return nil
		}
		if evidence.Launch == nil && report.Workload.RuntimeInstanceID == "" && report.Workload.Binding != (repository.WorkloadBinding{}) {
			return nil
		}
	}
	if evidence.Launch == nil {
		return repository.ErrExecutionEvidencePrerequisite
	}
	if evidence.Launch.RuntimeInstanceID != report.Workload.RuntimeInstanceID {
		return repository.ErrWorkloadDenied
	}
	if fact.Kind == domain.EvidenceOperationReceipt && evidence.Descriptor.Backend == domain.EvidenceBackendKubernetes && evidence.Descriptor.LauncherArgsDigest != report.Workload.LauncherArgsDigest {
		return repository.ErrWorkloadDenied
	}
	return nil
}

func checkEvidencePrerequisites(ctx context.Context, tx *sql.Tx, evidence domain.ExecutionAttemptEvidence, fact domain.ExecutionEvidenceFact) error {
	started := evidence.Facts[string(domain.EvidenceCommandStarted)]
	exited := evidence.CommandTerminal()
	supervisor := evidence.Facts[string(domain.EvidenceSupervisorFailed)]
	quiesced := evidence.Facts[string(domain.EvidenceWorkspaceQuiesced)]
	switch fact.Kind {
	case domain.EvidenceCommandStarted:
		if supervisor.Phase == domain.EvidenceBeforeCommand || (!exited.ObservedAt.IsZero() && fact.ObservedAt.After(exited.ObservedAt)) {
			return repository.ErrExecutionEvidenceConflict
		}
	case domain.EvidenceCommandExited, domain.EvidenceCommandSignaled, domain.EvidenceCommandTimedOut:
		if supervisor.Phase == domain.EvidenceBeforeCommand || supervisor.Phase == domain.EvidenceDuringCommand || (!started.ObservedAt.IsZero() && fact.ObservedAt.Before(started.ObservedAt)) ||
			(supervisor.Phase == domain.EvidenceAfterCommand && fact.ObservedAt.After(supervisor.ObservedAt)) {
			return repository.ErrExecutionEvidenceConflict
		}
	case domain.EvidenceWorkspaceQuiesced:
		if !exited.IsCommandTerminal() {
			return repository.ErrExecutionEvidencePrerequisite
		}
		if !supervisor.ObservedAt.IsZero() || fact.ObservedAt.Before(exited.ObservedAt) {
			return repository.ErrExecutionEvidenceConflict
		}
	case domain.EvidenceSupervisorFailed:
		if !quiesced.ObservedAt.IsZero() {
			return repository.ErrExecutionEvidenceConflict
		}
		if fact.Phase == domain.EvidenceDuringCommand {
			if started.ObservedAt.IsZero() {
				return repository.ErrExecutionEvidencePrerequisite
			}
			if !exited.ObservedAt.IsZero() || fact.ObservedAt.Before(started.ObservedAt) {
				return repository.ErrExecutionEvidenceConflict
			}
		}
		if fact.Phase == domain.EvidenceAfterCommand && exited.ObservedAt.IsZero() {
			return repository.ErrExecutionEvidencePrerequisite
		}
		if (fact.Phase == domain.EvidenceBeforeCommand && (!started.ObservedAt.IsZero() || !exited.ObservedAt.IsZero())) ||
			(fact.Phase == domain.EvidenceAfterCommand && fact.ObservedAt.Before(exited.ObservedAt)) {
			return repository.ErrExecutionEvidenceConflict
		}
	case domain.EvidenceOperationReceipt:
		if fact.Operation.BeforeLaunch() {
			if evidence.Launch != nil {
				return repository.ErrExecutionEvidenceConflict
			}
			return nil
		}
		if !exited.IsCommandTerminal() {
			return repository.ErrExecutionEvidencePrerequisite
		}
		if fact.Operation == domain.EvidenceWorkspacePublish || fact.Operation == domain.EvidenceCacheSave {
			if (fact.SkipReason == domain.EvidenceCommandFailed) == exited.CommandSucceeded() {
				return repository.ErrExecutionEvidenceInvalid
			}
		}
		if fact.SkipReason != domain.EvidenceCommandFailed && quiesced.Kind != domain.EvidenceWorkspaceQuiesced {
			return repository.ErrExecutionEvidencePrerequisite
		}
		if fact.Operation == domain.EvidenceWorkspacePublish && fact.Outcome == domain.EvidenceSucceeded {
			if evidence.Descriptor.Backend == domain.EvidenceBackendKubernetes {
				return repository.ErrExecutionEvidenceInvalid
			}
			var published bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM workspace_revisions WHERE producing_execution_job_id=$1 AND status='published')`, evidence.ExecutionJobID).Scan(&published)
			if err != nil {
				return err
			}
			if !published {
				return repository.ErrExecutionEvidencePrerequisite
			}
		}
		if fact.Operation == domain.EvidenceCacheSave && fact.Component != "" && (fact.Outcome == domain.EvidenceSucceeded || fact.CacheClaimDigest != "" ||
			fact.SkipReason == domain.EvidenceCacheContended || fact.SkipReason == domain.EvidenceCacheUnchanged) {
			return repository.ErrExecutionEvidenceInvalid
		}
	}
	return nil
}

func verifyEvidenceWorkload(ctx context.Context, tx *sql.Tx, job domain.ExecutionJob, jobID string, backend domain.ExecutionEvidenceBackend, workload repository.ExecutionEvidenceWorkload, now time.Time, allowBinding bool) error {
	if backend == domain.EvidenceBackendDocker {
		if workload.Binding != (repository.WorkloadBinding{}) || workload.LaunchDigest != "" {
			return repository.ErrWorkloadDenied
		}
		return nil
	}
	identity := workload.Binding
	if !executionRuntimeID.MatchString(identity.Namespace) || !executionRuntimeID.MatchString(identity.JobUID) || !executionRuntimeID.MatchString(identity.PodUID) {
		return repository.ErrWorkloadDenied
	}
	existing, err := readWorkloadBinding(ctx, tx, jobID)
	if err != nil {
		return err
	}
	if _, claimErr := repository.WorkloadClaim(job, existing, identity, workload.LaunchDigest, now); claimErr != nil {
		return claimErr
	}
	if existing != (repository.WorkloadBinding{}) {
		return nil
	}
	if !allowBinding {
		return repository.ErrWorkloadDenied
	}
	return insertWorkloadBinding(ctx, tx, jobID, identity)
}

func verifyReadyExecutionOperation(ctx context.Context, tx *sql.Tx, job domain.ExecutionJob, evidence *domain.ExecutionAttemptEvidence, workload repository.ExecutionEvidenceWorkload, operation domain.ExecutionEvidenceOperation, now time.Time) error {
	if evidence == nil || evidence.Descriptor.Backend != domain.EvidenceBackendKubernetes || evidence.Descriptor.Operations[operation] == "" ||
		evidence.Launch == nil || evidence.Launch.RuntimeInstanceID != workload.RuntimeInstanceID || evidence.Descriptor.LauncherArgsDigest != workload.LauncherArgsDigest {
		return repository.ErrWorkloadDenied
	}
	terminal := evidence.CommandTerminal()
	if !terminal.IsCommandTerminal() || (operation != domain.EvidenceArtifactCollect && !terminal.CommandSucceeded()) || evidence.Facts[string(domain.EvidenceWorkspaceQuiesced)].Kind != domain.EvidenceWorkspaceQuiesced {
		return repository.ErrExecutionEvidencePrerequisite
	}
	return verifyEvidenceWorkload(ctx, tx, job, evidence.ExecutionJobID, evidence.Descriptor.Backend, workload, now, false)
}

func (r *ExecutionJobRepository) withExecutionEvidenceTx(ctx context.Context, claim repository.ExecutionEvidenceClaim, write func(*sql.Tx, domain.ExecutionJob, *domain.ExecutionAttemptEvidence, time.Time) error) error {
	if uuid.Validate(claim.JobID) != nil || claim.ClaimDigest == "" {
		return repository.ErrExecutionEvidenceInvalid
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var buildStatus domain.BuildStatus
	err = tx.QueryRowContext(ctx, `SELECT b.status FROM builds b JOIN build_jobs j ON j.build_id=b.id WHERE j.id=$1 FOR NO KEY UPDATE OF b`, claim.JobID).Scan(&buildStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return repository.ErrExecutionJobNotFound
	}
	if err != nil {
		return err
	}
	var job domain.ExecutionJob
	err = tx.QueryRowContext(ctx, `SELECT status, claim_token, claim_expires_at, build_id, step_id, node_id, attempt_number FROM build_jobs WHERE id=$1 FOR UPDATE`, claim.JobID).
		Scan(&job.Status, &job.ClaimToken, &job.ClaimExpiresAt, &job.BuildID, &job.StepID, &job.NodeID, &job.AttemptNumber)
	if err != nil {
		return err
	}
	if buildStatus != domain.BuildStatusRunning || job.Status != domain.ExecutionJobStatusRunning {
		return repository.ErrExecutionEvidenceInactive
	}
	if job.ClaimToken == nil || job.ClaimExpiresAt == nil || domain.ExecutionJobClaimDigest(*job.ClaimToken) != claim.ClaimDigest {
		return repository.ErrExecutionLaunchStaleClaim
	}
	current, readErr := scanExecutionEvidence(tx.QueryRowContext(ctx, selectExecutionEvidence+` FOR UPDATE`, claim.JobID))
	var evidence *domain.ExecutionAttemptEvidence
	if readErr == nil {
		evidence = &current
	} else if !errors.Is(readErr, repository.ErrExecutionEvidenceNotFound) {
		return readErr
	}
	now, leaseErr := evidenceLeaseTime(ctx, tx, *job.ClaimExpiresAt)
	if leaseErr != nil {
		return leaseErr
	}
	if writeErr := write(tx, job, evidence, now); writeErr != nil {
		return writeErr
	}
	if _, leaseErr = evidenceLeaseTime(ctx, tx, *job.ClaimExpiresAt); leaseErr != nil {
		return leaseErr
	}
	return tx.Commit()
}

func evidenceLeaseTime(ctx context.Context, tx *sql.Tx, expires time.Time) (time.Time, error) {
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, err
	}
	if !expires.After(now) {
		return time.Time{}, repository.ErrExecutionLaunchStaleClaim
	}
	return now, nil
}

func scanExecutionEvidence(row *sql.Row) (domain.ExecutionAttemptEvidence, error) {
	return scanExecutionEvidenceWithDeadline(row, nil)
}

func scanExecutionEvidenceWithDeadline(row *sql.Row, deadline *executionReconciliationDeadline, additional ...any) (domain.ExecutionAttemptEvidence, error) {
	var evidence domain.ExecutionAttemptEvidence
	var policy, trust, facts []byte
	var runtimeID, requestID sql.NullString
	var authorizedAt sql.NullTime
	columns := []any{&evidence.ExecutionJobID, &evidence.Descriptor.ProtocolVersion, &evidence.Descriptor.Backend, &policy, &evidence.Descriptor.LauncherArgsDigest, &trust, &runtimeID, &requestID, &authorizedAt, &facts}
	if deadline != nil {
		columns = append(columns, &deadline.phase, &deadline.phaseAt, &deadline.interruptionAt)
	}
	err := row.Scan(append(columns, additional...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExecutionAttemptEvidence{}, repository.ErrExecutionEvidenceNotFound
	}
	if err != nil {
		return domain.ExecutionAttemptEvidence{}, err
	}
	if decodeErr := json.Unmarshal(policy, &evidence.Descriptor.Operations); decodeErr != nil {
		return domain.ExecutionAttemptEvidence{}, decodeErr
	}
	if decodeErr := json.Unmarshal(trust, &evidence.Descriptor.KubernetesTrust); decodeErr != nil {
		return domain.ExecutionAttemptEvidence{}, decodeErr
	}
	if decodeErr := json.Unmarshal(facts, &evidence.Facts); decodeErr != nil {
		return domain.ExecutionAttemptEvidence{}, decodeErr
	}
	if authorizedAt.Valid {
		evidence.Launch = &domain.ExecutionLaunchGrant{RuntimeInstanceID: runtimeID.String, RequestID: requestID.String, AuthorizedAt: authorizedAt.Time}
	}
	return evidence, nil
}

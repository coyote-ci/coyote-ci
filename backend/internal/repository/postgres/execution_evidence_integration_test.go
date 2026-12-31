package postgres

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestExecutionAttemptEvidenceMigration_Postgres(t *testing.T) {
	db, _, ctx := authCatalogTestDB(t, "00084")
	fixture := buildCompletionFixtureForDB(t, db, 1)
	before := fixture.snapshot(t)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	applyNotificationMigrationFile(t, ctx, conn, "00085_add_execution_attempt_evidence.sql")
	applyNotificationMigrationFile(t, ctx, conn, "00086_bind_execution_launcher_args.sql")
	if after := fixture.snapshot(t); before != after {
		t.Fatal("migration modified legacy execution state")
	}
	repo := NewExecutionJobRepository(db)
	claim, workload := evidenceAuthority(fixture)
	requireEvidenceError(t, readEvidenceError(repo, fixture, claim.JobID), repository.ErrExecutionEvidenceNotFound)
	fixture.makeUnrun(t, 0, `[]`)
	now := time.Now().UTC()
	legacyClaim := repository.StepClaim{WorkerID: "legacy-worker", ClaimToken: fixture.tokens[0], ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour)}
	job, claimed, claimErr := repo.ClaimNextRunnableJob(ctx, legacyClaim)
	if claimErr != nil || !claimed || job.ID != claim.JobID {
		t.Fatalf("legacy job not claimed: claimed=%t err=%v", claimed, claimErr)
	}
	_, stepClaimed, stepErr := NewBuildRepository(db).ClaimPendingStep(ctx, fixture.buildID, 0, legacyClaim)
	if stepErr != nil || !stepClaimed {
		t.Fatalf("legacy step not claimed: claimed=%t err=%v", stepClaimed, stepErr)
	}
	if _, bindErr := repo.BindWorkload(ctx, claim.JobID, workload.Binding, workload.LaunchDigest); bindErr != nil {
		t.Fatal(bindErr)
	}
	descriptor := evidenceDescriptor(workload)
	requireEvidenceError(t, repo.PrepareEvidence(ctx, claim, descriptor), repository.ErrExecutionEvidenceConflict)
	requireEvidenceError(t, readEvidenceError(repo, fixture, claim.JobID), repository.ErrExecutionEvidenceNotFound)
	completed := fixture.complete(0, domain.BuildStepStatusSuccess, true, legacyClaim.ClaimToken)
	if completed.err != nil || completed.outcome != repository.StepCompletionCompleted {
		t.Fatalf("legacy completion: %+v", completed)
	}
	requireEvidenceError(t, readEvidenceError(repo, fixture, claim.JobID), repository.ErrExecutionEvidenceNotFound)
}

func TestExecutionAttemptEvidencePrepareAndGrant_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	repo := NewExecutionJobRepository(fixture.db)
	claim, workload := evidenceAuthority(fixture)
	descriptor := evidenceDescriptor(workload)
	otherDescriptor := domain.ExecutionEvidenceDescriptor{ProtocolVersion: 1, Backend: domain.EvidenceBackendDocker}
	request := uuid.NewString()
	_, grantErr := repo.GrantLaunch(fixture.ctx, claim, workload, request)
	requireEvidenceError(t, grantErr, repository.ErrExecutionEvidenceNotFound)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, domain.ExecutionEvidenceDescriptor{}), repository.ErrExecutionEvidenceInvalid)
	unbound := descriptor
	unbound.LauncherArgsDigest = ""
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, unbound), repository.ErrExecutionEvidenceInvalid)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{}
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, otherDescriptor), repository.ErrExecutionEvidenceConflict)
	differentArgs := domain.ExecutionLauncherArgsDigest([]string{"90", "sh"})
	changedDescriptor := descriptor
	changedDescriptor.LauncherArgsDigest = differentArgs
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, changedDescriptor), repository.ErrExecutionEvidenceConflict)
	wrong := workload
	wrong.LauncherArgsDigest = differentArgs
	_, grantErr = repo.GrantLaunch(fixture.ctx, claim, wrong, request)
	requireEvidenceError(t, grantErr, repository.ErrWorkloadDenied)
	if evidence := readEvidence(t, repo, fixture, claim.JobID); evidence.Launch != nil || evidence.Descriptor.LauncherArgsDigest != descriptor.LauncherArgsDigest {
		t.Fatalf("mismatched arguments changed the prepared attempt: %+v", evidence)
	}
	wrong = workload
	wrong.LaunchDigest = strings.Repeat("d", 64)
	_, grantErr = repo.GrantLaunch(fixture.ctx, claim, wrong, request)
	requireEvidenceError(t, grantErr, repository.ErrWorkloadDenied)
	_, grantErr = repo.GrantLaunch(fixture.ctx, claim, workload, "not-a-uuid")
	requireEvidenceError(t, grantErr, repository.ErrExecutionEvidenceInvalid)
	gate, blocker := fixture.lockBuild(t)
	type result struct {
		grant domain.ExecutionLaunchGrant
		err   error
	}
	results := make(chan result, 2)
	for _, requestID := range []string{request, uuid.NewString()} {
		go func() {
			grant, err := repo.GrantLaunch(fixture.ctx, claim, workload, requestID)
			results <- result{grant, err}
		}()
	}
	fixture.waitBuildWaiters(t, blocker, 2)
	requireEvidenceError(t, gate.Commit(), nil)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	requireEvidenceError(t, first.err, nil)
	requireEvidenceError(t, second.err, repository.ErrExecutionEvidenceConflict)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, otherDescriptor), repository.ErrExecutionEvidenceConflict)
	repeated, repeatErr := repo.GrantLaunch(fixture.ctx, claim, workload, first.grant.RequestID)
	requireEvidenceError(t, repeatErr, nil)
	if repeated != first.grant || repeated.AuthorizedAt.IsZero() {
		t.Fatalf("ACK changed: got %+v want %+v", repeated, first.grant)
	}
	wrong = workload
	wrong.LauncherArgsDigest = differentArgs
	_, grantErr = repo.GrantLaunch(fixture.ctx, claim, wrong, repeated.RequestID)
	requireEvidenceError(t, grantErr, repository.ErrWorkloadDenied)
	wrong = workload
	wrong.Binding.PodUID = uuid.NewString()
	_, grantErr = repo.GrantLaunch(fixture.ctx, claim, wrong, repeated.RequestID)
	requireEvidenceError(t, grantErr, repository.ErrWorkloadDenied)
	wrong = workload
	wrong.RuntimeInstanceID = "containerd://replacement"
	_, grantErr = repo.GrantLaunch(fixture.ctx, claim, wrong, repeated.RequestID)
	requireEvidenceError(t, grantErr, repository.ErrExecutionEvidenceConflict)
	evidence := readEvidence(t, repo, fixture, claim.JobID)
	if evidence.Launch == nil || *evidence.Launch != repeated || len(evidence.Facts) != 0 {
		t.Fatalf("grant is not command commencement: %+v", evidence)
	}
	fixture.exec(t, `DELETE FROM builds WHERE id=$1`, fixture.buildID)
	requireEvidenceError(t, readEvidenceError(repo, fixture, claim.JobID), repository.ErrExecutionEvidenceNotFound)
}

func TestExecutionAttemptEvidenceLeaseAndRotation_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	repo := NewExecutionJobRepository(fixture.db)
	claim, workload := evidenceAuthority(fixture)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, evidenceDescriptor(workload)), nil)
	request := uuid.NewString()
	gate, blocker := fixture.lockBuild(t)
	result := make(chan error, 1)
	go func() {
		_, err := repo.GrantLaunch(fixture.ctx, claim, workload, request)
		result <- err
	}()
	fixture.waitBuildWaiters(t, blocker, 1)
	_, expireErr := gate.ExecContext(fixture.ctx, `UPDATE build_jobs SET claim_expires_at = clock_timestamp() WHERE id=$1`, claim.JobID)
	requireEvidenceError(t, expireErr, nil)
	requireEvidenceError(t, gate.Commit(), nil)
	requireEvidenceError(t, <-result, repository.ErrExecutionLaunchStaleClaim)
	fixture.exec(t, `UPDATE build_jobs SET claim_expires_at=clock_timestamp()+interval '1 hour' WHERE id=$1`, claim.JobID)
	grant, err := repo.GrantLaunch(fixture.ctx, claim, workload, request)
	requireEvidenceError(t, err, nil)
	started := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: time.Now().UTC()}
	report := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver, Fact: started}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), nil)
	fixture.exec(t, `UPDATE build_jobs SET claim_expires_at=clock_timestamp() WHERE id=$1`, claim.JobID)
	newToken := uuid.NewString()
	now := time.Now().UTC()
	job, claimed, claimErr := repo.ClaimNextRunnableJob(fixture.ctx, repository.StepClaim{WorkerID: "recovery", ClaimToken: newToken, ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour)})
	if claimErr != nil || !claimed || job.ID != claim.JobID {
		t.Fatalf("reclaim failed: claimed=%t job=%s error=%v", claimed, job.ID, claimErr)
	}
	if digest, verifyErr := repo.VerifyWorkload(fixture.ctx, claim.JobID, workload.Binding, workload.LaunchDigest); verifyErr != nil || digest != domain.ExecutionJobClaimDigest(newToken) {
		t.Fatalf("bound workload failed to reauthorize: digest=%q err=%v", digest, verifyErr)
	}
	code := 0
	report.Fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ObservedAt: now, ExitCode: &code}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), repository.ErrExecutionLaunchStaleClaim)
	report.Claim.ClaimDigest = domain.ExecutionJobClaimDigest(newToken)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), nil)
	repeated, repeatErr := repo.GrantLaunch(fixture.ctx, report.Claim, workload, request)
	requireEvidenceError(t, repeatErr, nil)
	evidence := readEvidence(t, repo, fixture, claim.JobID)
	if repeated != grant || evidence.Launch == nil || *evidence.Launch != grant || len(evidence.Facts) != 2 {
		t.Fatalf("ownership changed evidence or grant: %+v", evidence)
	}
}

func TestExecutionAttemptEvidenceReceipts_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	repo := NewExecutionJobRepository(fixture.db)
	claim, workload := evidenceAuthority(fixture)
	descriptor := evidenceDescriptor(workload)
	descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{
		domain.EvidenceWorkspacePrepare: domain.EvidenceRequired,
		domain.EvidenceTimeoutPrepare:   domain.EvidenceRequired,
		domain.EvidenceCacheRestore:     domain.EvidenceConditional,
		domain.EvidenceWorkspacePublish: domain.EvidenceConditional,
		domain.EvidenceArtifactCollect:  domain.EvidenceConditional,
		domain.EvidenceCacheSave:        domain.EvidenceAdvisory,
	}
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	request := uuid.NewString()
	_, err := repo.GrantLaunch(fixture.ctx, claim, workload, request)
	requireEvidenceError(t, err, repository.ErrExecutionEvidencePrerequisite)
	var bound bool
	requireEvidenceError(t, fixture.db.QueryRowContext(fixture.ctx, `SELECT EXISTS (SELECT FROM execution_workload_bindings WHERE execution_job_id=$1)`, claim.JobID).Scan(&bound), nil)
	if bound {
		t.Fatal("rejected grant committed a partial binding")
	}
	base := time.Now().UTC()
	prelaunch := workload
	prelaunch.RuntimeInstanceID = ""
	for _, operation := range []domain.ExecutionEvidenceOperation{domain.EvidenceWorkspacePrepare, domain.EvidenceTimeoutPrepare, domain.EvidenceCacheRestore} {
		fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: operation, Outcome: domain.EvidenceSucceeded, ObservedAt: base}
		if operation == domain.EvidenceCacheRestore {
			fact.Outcome, fact.SkipReason = domain.EvidenceSkipped, domain.EvidenceCacheMiss
		}
		report := repository.ExecutionEvidenceReport{Claim: claim, Workload: prelaunch, Producer: repository.ExecutionEvidenceProducer(operation), Fact: fact}
		requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), nil)
	}
	_, err = repo.GrantLaunch(fixture.ctx, claim, workload, request)
	requireEvidenceError(t, err, nil)
	publish := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.ExecutionEvidenceProducer(domain.EvidenceWorkspacePublish),
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceWorkspacePublish, Outcome: domain.EvidenceSucceeded, ObservedAt: base}}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, publish), repository.ErrExecutionEvidencePrerequisite)
	code := 0
	exit := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ObservedAt: base, ExitCode: &code}}
	wrong := exit
	wrong.Producer = repository.EvidenceController
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, wrong), repository.ErrExecutionEvidenceInvalid)
	wrong = exit
	wrong.Workload.RuntimeInstanceID = "containerd://replacement"
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, wrong), repository.ErrWorkloadDenied)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, exit), nil)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, exit), nil)
	wrong = exit
	wrong.Fact.ObservedAt = base.Add(time.Second)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, wrong), repository.ErrExecutionEvidenceConflict)
	start := exit
	start.Fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: base.Add(time.Second)}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, start), repository.ErrExecutionEvidenceConflict)
	start.Fact.ObservedAt = base.Add(-time.Second)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, start), nil)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, publish), repository.ErrExecutionEvidencePrerequisite)
	fixture.exec(t, `INSERT INTO workspace_revisions (id,producing_execution_job_id,build_id,node_id,attempt_number,status,content_digest,storage_key,storage_provider,size_bytes,created_at,published_at)
		VALUES ($1,$2,$3,'node-0',1,'published','digest','workspace-key','filesystem',1,now(),now())`, uuid.NewString(), claim.JobID, fixture.buildID)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, publish), nil)
	receipt := publish
	receipt.Producer = repository.ExecutionEvidenceProducer(domain.EvidenceArtifactCollect)
	receipt.Fact.Operation, receipt.Fact.Outcome = domain.EvidenceArtifactCollect, domain.EvidenceNoOutputs
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, receipt), nil)
	receipt.Producer = repository.ExecutionEvidenceProducer(domain.EvidenceCacheSave)
	receipt.Fact.Operation, receipt.Fact.Outcome = domain.EvidenceCacheSave, domain.EvidenceSkipped
	receipt.Fact.SkipReason = domain.EvidenceCommandFailed
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, receipt), repository.ErrExecutionEvidenceInvalid)
	receipt.Fact.SkipReason = domain.EvidencePolicySkip
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, receipt), nil)
	lost := repository.ExecutionEvidenceReport{Claim: claim, Producer: repository.EvidenceController,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceObservationLost, ObservedAt: base}}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, lost), nil)
	if evidence := readEvidence(t, repo, fixture, claim.JobID); len(evidence.Facts) != 9 {
		t.Fatalf("facts did not accumulate monotonically: %+v", evidence.Facts)
	}
}

func TestExecutionAttemptEvidenceTerminalRace_Postgres(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		name := "completion"
		if cancel {
			name = "cancellation"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newBuildCompletionFixture(t, 1)
			repo := NewExecutionJobRepository(fixture.db)
			claim, workload := evidenceAuthority(fixture)
			requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, evidenceDescriptor(workload)), nil)
			_, err := repo.GrantLaunch(fixture.ctx, claim, workload, uuid.NewString())
			requireEvidenceError(t, err, nil)
			now := time.Now().UTC()
			report := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver,
				Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: now}}
			requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), nil)
			gate, blocker := fixture.lockBuild(t)
			terminal := make(chan error, 1)
			go func() {
				if cancel {
					_, _, err := NewBuildRepository(fixture.db).CancelBuild(fixture.ctx, fixture.buildID, "test cancellation", now)
					terminal <- err
					return
				}
				terminal <- fixture.complete(0, domain.BuildStepStatusSuccess, true, fixture.tokens[0]).err
			}()
			fixture.waitBuildWaiters(t, blocker, 1)
			result := make(chan error, 1)
			go func() {
				report.Fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandSignaled, ObservedAt: now, Signal: 15}
				result <- repo.RecordEvidence(fixture.ctx, report)
			}()
			fixture.waitBuildWaiters(t, blocker, 2)
			requireEvidenceError(t, gate.Commit(), nil)
			requireEvidenceError(t, <-terminal, nil)
			requireEvidenceError(t, <-result, repository.ErrExecutionEvidenceInactive)
			if evidence := readEvidence(t, repo, fixture, claim.JobID); len(evidence.Facts) != 1 || evidence.Launch == nil {
				t.Fatalf("terminal race modified evidence: %+v", evidence)
			}
		})
	}
}

func TestExecutionAttemptEvidenceInvalidAndFailedCommand_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	repo := NewExecutionJobRepository(fixture.db)
	claim, workload := evidenceAuthority(fixture)
	descriptor := evidenceDescriptor(workload)
	for operation, policy := range map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{
		"unrecognized": domain.EvidenceRequired, domain.EvidenceCacheSave: domain.EvidenceRequired,
	} {
		descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{operation: policy}
		requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), repository.ErrExecutionEvidenceInvalid)
	}
	descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{
		domain.EvidenceWorkspacePublish: domain.EvidenceConditional, domain.EvidenceArtifactCollect: domain.EvidenceConditional,
	}
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	now := time.Now().UTC()
	unknownExit := -1
	for _, fact := range []domain.ExecutionEvidenceFact{
		{Kind: "unrecognized", ObservedAt: now},
		{Kind: domain.EvidenceCommandStarted, ObservedAt: time.Time{}},
		{Kind: domain.EvidenceCommandStarted, ObservedAt: now, Outcome: domain.EvidenceSucceeded},
		{Kind: domain.EvidenceCommandExited, ObservedAt: now},
		{Kind: domain.EvidenceCommandExited, ObservedAt: now, ExitCode: &unknownExit},
		{Kind: domain.EvidenceOperationReceipt, ObservedAt: now, Outcome: domain.EvidenceSucceeded},
		{Kind: domain.EvidenceOperationReceipt, ObservedAt: now, Operation: domain.EvidenceArtifactCollect, Outcome: "unrecognized"},
		{Kind: domain.EvidenceOperationReceipt, ObservedAt: now, Operation: domain.EvidenceArtifactCollect, Outcome: domain.EvidenceSkipped, SkipReason: "unrecognized"},
	} {
		report := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver, Fact: fact}
		requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), repository.ErrExecutionEvidenceInvalid)
	}
	code := 17
	report := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ObservedAt: now, ExitCode: &code}}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), repository.ErrExecutionEvidencePrerequisite)
	wrong := workload
	wrong.RuntimeInstanceID = strings.Repeat("a", 257)
	_, err := repo.GrantLaunch(fixture.ctx, claim, wrong, uuid.NewString())
	requireEvidenceError(t, err, repository.ErrExecutionEvidenceInvalid)
	_, err = repo.GrantLaunch(fixture.ctx, claim, workload, uuid.NewString())
	requireEvidenceError(t, err, nil)
	interrupted := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceController,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceRuntimeInterrupted, ObservedAt: now}}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, interrupted), nil)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), nil)
	report.Producer = repository.ExecutionEvidenceProducer(domain.EvidenceWorkspacePublish)
	report.Fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceWorkspacePublish,
		Outcome: domain.EvidenceSkipped, SkipReason: domain.EvidenceCommandFailed, ObservedAt: now}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), nil)
	report.Producer = repository.ExecutionEvidenceProducer(domain.EvidenceArtifactCollect)
	report.Fact.Operation, report.Fact.SkipReason = domain.EvidenceArtifactCollect, domain.EvidenceNotDue
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), nil)
	report.Fact.Outcome, report.Fact.SkipReason = domain.EvidenceFailed, ""
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), repository.ErrExecutionEvidenceConflict)
	if evidence := readEvidence(t, repo, fixture, claim.JobID); len(evidence.Facts) != 4 || *evidence.Facts[string(domain.EvidenceCommandExited)].ExitCode != 17 {
		t.Fatalf("operation reports rewrote command outcome: %+v", evidence)
	}
}

func TestExecutionAttemptEvidenceCommitRollback_Postgres(t *testing.T) {
	db, _, _ := authCatalogTestDB(t, "00086")
	fixture := buildCompletionFixtureForDB(t, db, 1)
	repo := NewExecutionJobRepository(db)
	claim, workload := evidenceAuthority(fixture)
	descriptor := evidenceDescriptor(workload)
	fixture.exec(t, `ALTER TABLE execution_workload_bindings RENAME TO unavailable_workload_bindings`)
	var lookupError interface{ SQLState() string }
	if prepareErr := repo.PrepareEvidence(fixture.ctx, claim, descriptor); !errors.As(prepareErr, &lookupError) || lookupError.SQLState() != "42P01" {
		t.Fatalf("expected the binding lookup failure, got %v", prepareErr)
	}
	requireEvidenceError(t, readEvidenceError(repo, fixture, claim.JobID), repository.ErrExecutionEvidenceNotFound)
	fixture.exec(t, `ALTER TABLE unavailable_workload_bindings RENAME TO execution_workload_bindings`)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	fixture.exec(t, `CREATE FUNCTION reject_evidence_update() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected commit failure'; END; $$`)
	fixture.exec(t, `CREATE CONSTRAINT TRIGGER reject_evidence_update AFTER UPDATE ON execution_attempt_evidence
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_evidence_update()`)
	request := uuid.NewString()
	grant, err := repo.GrantLaunch(fixture.ctx, claim, workload, request)
	if err == nil || !strings.Contains(err.Error(), "injected commit failure") || grant != (domain.ExecutionLaunchGrant{}) {
		t.Fatalf("failed commit returned launch permission: grant=%+v err=%v", grant, err)
	}
	var bound bool
	requireEvidenceError(t, db.QueryRowContext(fixture.ctx, `SELECT EXISTS (SELECT FROM execution_workload_bindings WHERE execution_job_id=$1)`, claim.JobID).Scan(&bound), nil)
	if evidence := readEvidence(t, repo, fixture, claim.JobID); bound || evidence.Launch != nil {
		t.Fatalf("failed commit leaked binding or grant: bound=%t evidence=%+v", bound, evidence)
	}
	fixture.exec(t, `DROP TRIGGER reject_evidence_update ON execution_attempt_evidence`)
	_, err = repo.GrantLaunch(fixture.ctx, claim, workload, request)
	requireEvidenceError(t, err, nil)
	fixture.exec(t, `CREATE CONSTRAINT TRIGGER reject_evidence_update AFTER UPDATE ON execution_attempt_evidence
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_evidence_update()`)
	report := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: time.Now().UTC()}}
	if reportErr := repo.RecordEvidence(fixture.ctx, report); reportErr == nil || !strings.Contains(reportErr.Error(), "injected commit failure") {
		t.Fatalf("failed commit acknowledged evidence: %v", reportErr)
	}
	if evidence := readEvidence(t, repo, fixture, claim.JobID); evidence.Launch == nil || len(evidence.Facts) != 0 {
		t.Fatalf("failed commit leaked a fact or changed the grant: %+v", evidence)
	}
}

func TestExecutionAttemptEvidenceTypedTerminalFacts_Postgres(t *testing.T) {
	db, _, _ := authCatalogTestDB(t, "00086")
	fixture := buildCompletionFixtureForDB(t, db, 1)
	repo := NewExecutionJobRepository(db)
	claim, workload := evidenceAuthority(fixture)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, evidenceDescriptor(workload)), nil)
	_, err := repo.GrantLaunch(fixture.ctx, claim, workload, uuid.NewString())
	requireEvidenceError(t, err, nil)
	now := time.Now().UTC()
	record := func(fact domain.ExecutionEvidenceFact, want error) {
		t.Helper()
		requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver, Fact: fact}), want)
	}
	cleanupFailure := domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: domain.EvidenceAfterCommand, ObservedAt: now.Add(2 * time.Second)}
	record(cleanupFailure, repository.ErrExecutionEvidencePrerequisite)
	record(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: now}, nil)
	record(cleanupFailure, repository.ErrExecutionEvidencePrerequisite)
	record(domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: domain.EvidenceBeforeCommand, ObservedAt: now}, repository.ErrExecutionEvidenceConflict)
	terminal := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandSignaled, Signal: 15, ObservedAt: now.Add(time.Second)}
	record(terminal, nil)
	record(terminal, nil)
	record(domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: domain.EvidenceDuringCommand, ObservedAt: terminal.ObservedAt}, repository.ErrExecutionEvidenceConflict)
	record(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandTimedOut, Signal: 15, ObservedAt: terminal.ObservedAt}, repository.ErrExecutionEvidenceInvalid)
	timeout := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandTimedOut, Signal: 9, ObservedAt: terminal.ObservedAt}
	record(timeout, repository.ErrExecutionEvidenceConflict)
	exitCode := 143
	record(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &exitCode, ObservedAt: terminal.ObservedAt}, repository.ErrExecutionEvidenceConflict)
	record(domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: domain.EvidenceAfterCommand, ObservedAt: now}, repository.ErrExecutionEvidenceConflict)
	record(cleanupFailure, nil)
	record(cleanupFailure, nil)
	facts := readEvidence(t, repo, fixture, claim.JobID).Facts
	if facts[terminal.Key()] != terminal || facts[cleanupFailure.Key()] != cleanupFailure || len(facts) != 3 {
		t.Fatalf("stored command result changed: %+v", facts)
	}
}

func TestExecutionAttemptEvidenceSupervisorFailureWithoutCommandResult_Postgres(t *testing.T) {
	db, _, _ := authCatalogTestDB(t, "00086")
	fixture := buildCompletionFixtureForDB(t, db, 1)
	repo := NewExecutionJobRepository(db)
	claim, workload := evidenceAuthority(fixture)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, evidenceDescriptor(workload)), nil)
	_, err := repo.GrantLaunch(fixture.ctx, claim, workload, uuid.NewString())
	requireEvidenceError(t, err, nil)
	record := func(fact domain.ExecutionEvidenceFact, want error) {
		t.Helper()
		requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver, Fact: fact}), want)
	}
	now := time.Now().UTC()
	started := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: now}
	failure := domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: domain.EvidenceDuringCommand, ObservedAt: now.Add(time.Second)}
	record(failure, repository.ErrExecutionEvidencePrerequisite)
	record(started, nil)
	tooEarly := failure
	tooEarly.ObservedAt = now.Add(-time.Second)
	record(tooEarly, repository.ErrExecutionEvidenceConflict)
	record(failure, nil)
	record(failure, nil)
	record(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandSignaled, Signal: 9, ObservedAt: failure.ObservedAt}, repository.ErrExecutionEvidenceConflict)
	facts := readEvidence(t, repo, fixture, claim.JobID).Facts
	if len(facts) != 2 || facts[started.Key()] != started || facts[failure.Key()] != failure {
		t.Fatalf("expected start and supervisor failure without a command result: %+v", facts)
	}
}

func TestExecutionAttemptEvidenceMigrationDoesNotAuthorizeUnboundArgs_Postgres(t *testing.T) {
	db, _, ctx := authCatalogTestDB(t, "00085")
	fixture := buildCompletionFixtureForDB(t, db, 1)
	claim, workload := evidenceAuthority(fixture)
	fixture.exec(t, `INSERT INTO execution_attempt_evidence (execution_job_id, protocol_version, backend, operation_policy) VALUES ($1,1,'kubernetes','{}')`, claim.JobID)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	applyNotificationMigrationFile(t, ctx, conn, "00086_bind_execution_launcher_args.sql")
	repo := NewExecutionJobRepository(db)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, evidenceDescriptor(workload)), repository.ErrExecutionEvidenceConflict)
	_, grantErr := repo.GrantLaunch(fixture.ctx, claim, workload, uuid.NewString())
	requireEvidenceError(t, grantErr, repository.ErrWorkloadDenied)
	evidence := readEvidence(t, repo, fixture, claim.JobID)
	if evidence.Launch != nil || evidence.Descriptor.LauncherArgsDigest != "" {
		t.Fatalf("migration authorized a launch without a trusted argument binding: %+v", evidence)
	}
}

func evidenceDescriptor(workload repository.ExecutionEvidenceWorkload) domain.ExecutionEvidenceDescriptor {
	return domain.ExecutionEvidenceDescriptor{ProtocolVersion: 1, Backend: domain.EvidenceBackendKubernetes, LauncherArgsDigest: workload.LauncherArgsDigest}
}

func evidenceAuthority(fixture *buildCompletionFixture) (repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload) {
	digest := domain.ExecutionJobClaimDigest(fixture.tokens[0])
	return repository.ExecutionEvidenceClaim{JobID: fixture.jobs[0], ClaimDigest: digest}, repository.ExecutionEvidenceWorkload{
		Binding:      repository.WorkloadBinding{Namespace: "ci", JobUID: uuid.NewString(), PodUID: uuid.NewString()},
		LaunchDigest: digest, RuntimeInstanceID: "containerd://" + uuid.NewString(),
		LauncherArgsDigest: domain.ExecutionLauncherArgsDigest([]string{"0", "sh"}),
	}
}

func requireEvidenceError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func readEvidence(t *testing.T, repo *ExecutionJobRepository, fixture *buildCompletionFixture, jobID string) domain.ExecutionAttemptEvidence {
	t.Helper()
	evidence, err := repo.ReadEvidence(fixture.ctx, jobID)
	requireEvidenceError(t, err, nil)
	return evidence
}

func readEvidenceError(repo *ExecutionJobRepository, fixture *buildCompletionFixture, jobID string) error {
	_, err := repo.ReadEvidence(fixture.ctx, jobID)
	return err
}

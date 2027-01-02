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
	applyNotificationMigrationFile(t, ctx, conn, "00089_bind_execution_workload_trust.sql")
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
	descriptor.KubernetesTrust = domain.ExecutionEvidenceKubernetesTrust{
		WorkerImage: "example.test/coyote/worker@sha256:" + strings.Repeat("a", 64),
		HTTPSOrigin: "https://evidence.example.test", CAConfigMap: "execution-ca",
	}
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
	changedDescriptor = descriptor
	changedDescriptor.KubernetesTrust.WorkerImage = "example.test/coyote/worker@sha256:" + strings.Repeat("b", 64)
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, changedDescriptor), repository.ErrExecutionEvidenceConflict)
	if stored := readEvidence(t, repo, fixture, claim.JobID); stored.Descriptor.KubernetesTrust != descriptor.KubernetesTrust {
		t.Fatalf("stored trust = %+v, want %+v", stored.Descriptor.KubernetesTrust, descriptor.KubernetesTrust)
	}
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

func TestExecutionAttemptEvidencePreparationFences_Postgres(t *testing.T) {
	for _, kind := range []domain.ExecutionEvidenceKind{domain.EvidenceObservationLost, domain.EvidenceRuntimeInterrupted} {
		t.Run(string(kind), func(t *testing.T) {
			fixture := newBuildCompletionFixture(t, 1)
			repo := NewExecutionJobRepository(fixture.db)
			claim, workload := evidenceAuthority(fixture)
			descriptor := evidenceDescriptor(workload)
			descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{
				domain.EvidenceWorkspacePrepare: domain.EvidenceRequired, domain.EvidenceTimeoutPrepare: domain.EvidenceRequired,
			}
			requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
			preparation := workload
			preparation.RuntimeInstanceID = ""
			wrong := preparation
			wrong.LauncherArgsDigest = domain.ExecutionLauncherArgsDigest([]string{"90", "sh"})
			for _, operation := range []domain.ExecutionEvidenceOperation{domain.EvidenceWorkspacePrepare, domain.EvidenceTimeoutPrepare} {
				requireEvidenceError(t, repo.BeginExecutionPreparation(fixture.ctx, claim, wrong, operation), repository.ErrWorkloadDenied)
				requireEvidenceError(t, repo.BeginExecutionPreparation(fixture.ctx, claim, preparation, operation), nil)
			}
			report := repository.ExecutionEvidenceReport{Claim: claim, Producer: repository.EvidenceController,
				Fact: domain.ExecutionEvidenceFact{Kind: kind, ObservedAt: time.Now().UTC()}}
			if kind == domain.EvidenceRuntimeInterrupted {
				report.Workload = preparation
				report.Fact.Interruption = domain.EvidencePodEviction
			}
			requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), nil)
			for _, operation := range []domain.ExecutionEvidenceOperation{domain.EvidenceWorkspacePrepare, domain.EvidenceTimeoutPrepare} {
				requireEvidenceError(t, repo.BeginExecutionPreparation(fixture.ctx, claim, preparation, operation), repository.ErrExecutionEvidenceConflict)
			}
			evidence := readEvidence(t, repo, fixture, claim.JobID)
			if evidence.Launch != nil || len(evidence.Facts) != 1 || evidence.Facts[string(kind)].Kind != kind {
				t.Fatalf("denied preparation changed attempt evidence: %+v", evidence)
			}
		})
	}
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
	job, claimed, claimErr := repo.ClaimNextRunnableJob(fixture.ctx, repository.StepClaim{WorkerID: "recovery", ClaimToken: newToken, ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour), KubernetesEvidenceV1: true})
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
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, publish), repository.ErrExecutionEvidencePrerequisite)
	ready := exit
	ready.Fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: base}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, ready), nil)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, publish), repository.ErrExecutionEvidenceInvalid)
	receipt := publish
	receipt.Producer = repository.ExecutionEvidenceProducer(domain.EvidenceArtifactCollect)
	receipt.Fact.Operation, receipt.Fact.Outcome = domain.EvidenceArtifactCollect, domain.EvidenceNoOutputs
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, receipt), repository.ErrExecutionEvidenceInvalid)
	receipt.Producer = repository.ExecutionEvidenceProducer(domain.EvidenceCacheSave)
	receipt.Fact.Operation, receipt.Fact.Outcome = domain.EvidenceCacheSave, domain.EvidenceSkipped
	receipt.Fact.SkipReason = domain.EvidenceCommandFailed
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, receipt), repository.ErrExecutionEvidenceInvalid)
	receipt.Fact.SkipReason = domain.EvidencePolicySkip
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, receipt), nil)
	lost := repository.ExecutionEvidenceReport{Claim: claim, Producer: repository.EvidenceController,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceObservationLost, ObservedAt: base}}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, lost), nil)
	if evidence := readEvidence(t, repo, fixture, claim.JobID); len(evidence.Facts) != 8 {
		t.Fatalf("facts did not accumulate monotonically: %+v", evidence.Facts)
	}
}

func TestExecutionAttemptEvidenceCacheFingerprintMissingAllowsLaunch_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	repo := NewExecutionJobRepository(fixture.db)
	claim, workload := evidenceAuthority(fixture)
	descriptor := evidenceDescriptor(workload)
	descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{
		domain.EvidenceCacheRestore.ForCacheComponent("go-module"): domain.EvidenceConditional,
		domain.EvidenceCacheRestore.ForCacheComponent("go-build"):  domain.EvidenceConditional,
	}
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	request := uuid.NewString()
	prelaunch := workload
	prelaunch.RuntimeInstanceID = ""
	for _, component := range []string{"go-module", "go-build"} {
		_, grantErr := repo.GrantLaunch(fixture.ctx, claim, workload, request)
		requireEvidenceError(t, grantErr, repository.ErrExecutionEvidencePrerequisite)
		fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheRestore,
			Component: component, Outcome: domain.EvidenceSkipped, SkipReason: domain.EvidenceCacheFingerprintMissing,
			InputDigest: strings.Repeat("a", 64), ObservedAt: time.Now().UTC()}
		requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: prelaunch,
			Producer: repository.ExecutionEvidenceProducer(fact.Operation), Fact: fact}), nil)
	}
	grant, grantErr := repo.GrantLaunch(fixture.ctx, claim, workload, request)
	requireEvidenceError(t, grantErr, nil)
	if grant.RequestID != request || grant.RuntimeInstanceID != workload.RuntimeInstanceID {
		t.Fatalf("launch grant does not match original request and runtime: %+v", grant)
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
			factCount := 1
			if !cancel {
				code := 1
				terminal := report
				terminal.Fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ObservedAt: now, ExitCode: &code}
				requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, terminal), nil)
				factCount++
			}
			gate, blocker := fixture.lockBuild(t)
			terminal := make(chan error, 1)
			go func() {
				if cancel {
					_, _, err := NewBuildRepository(fixture.db).CancelBuild(fixture.ctx, fixture.buildID, "test cancellation", now)
					terminal <- err
					return
				}
				_, finalizeErr := repo.FinalizeExecutionEvidence(fixture.ctx, finalizationRequest(fixture))
				terminal <- finalizeErr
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
			if evidence := readEvidence(t, repo, fixture, claim.JobID); len(evidence.Facts) != factCount || evidence.Launch == nil {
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
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), repository.ErrExecutionEvidenceInvalid)
	ready := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: now}}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, ready), nil)
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), repository.ErrExecutionEvidenceInvalid)
	report.Fact.Outcome, report.Fact.SkipReason = domain.EvidenceFailed, ""
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, report), repository.ErrExecutionEvidenceInvalid)
	if evidence := readEvidence(t, repo, fixture, claim.JobID); len(evidence.Facts) != 4 || *evidence.Facts[string(domain.EvidenceCommandExited)].ExitCode != 17 {
		t.Fatalf("operation reports rewrote command outcome: %+v", evidence)
	}
}

func TestExecutionAttemptEvidenceWorkspacePublication_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	jobs := NewExecutionJobRepository(fixture.db)
	revisions := NewWorkspaceRevisionRepository(fixture.db)
	claim, workload := evidenceAuthority(fixture)
	descriptor := evidenceDescriptor(workload)
	descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{domain.EvidenceWorkspacePublish: domain.EvidenceConditional}
	requireEvidenceError(t, jobs.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	_, err := jobs.GrantLaunch(fixture.ctx, claim, workload, uuid.NewString())
	requireEvidenceError(t, err, nil)
	now := time.Now().UTC()
	code := 0
	exit := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ObservedAt: now, ExitCode: &code}}
	requireEvidenceError(t, jobs.RecordEvidence(fixture.ctx, exit), nil)
	size := int64(1)
	uploadDigest := strings.Repeat("b", 64)
	publication := domain.WorkspaceRevisionPublication{ContentDigest: "sha256:" + strings.Repeat("a", 64), StorageKey: "workspace.tar.gz", StorageProvider: domain.StorageProviderFilesystem, SizeBytes: &size}
	_, err = revisions.PublishExecutionWorkspace(fixture.ctx, claim, workload, uploadDigest, publication)
	requireEvidenceError(t, err, repository.ErrExecutionEvidencePrerequisite)
	revisionID := domain.WorkspaceRevisionIDForExecutionJob(claim.JobID)
	_, err = revisions.CreatePublishing(fixture.ctx, domain.WorkspaceRevision{ID: revisionID, BuildID: fixture.buildID, ProducingExecutionJobID: claim.JobID, NodeID: "node-0", AttemptNumber: 1, Status: domain.WorkspaceRevisionStatusPublishing, CreatedAt: now})
	requireEvidenceError(t, err, nil)
	_, err = revisions.MarkPublishedIfClaimed(fixture.ctx, revisionID, fixture.tokens[0], publication, now)
	requireEvidenceError(t, err, repository.ErrWorkloadDenied)
	ready := exit
	ready.Fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: now}
	requireEvidenceError(t, jobs.RecordEvidence(fixture.ctx, ready), nil)
	_, err = revisions.ReadExecutionWorkspacePublication(fixture.ctx, claim, workload, uploadDigest)
	requireEvidenceError(t, err, repository.ErrWorkspaceRevisionNotFound)
	_, err = revisions.PublishExecutionWorkspace(fixture.ctx, claim, workload, uploadDigest, publication)
	requireEvidenceError(t, err, repository.ErrExecutionEvidencePrerequisite)
	_, err = revisions.BeginExecutionWorkspacePublication(fixture.ctx, claim, workload, uploadDigest)
	requireEvidenceError(t, err, nil)
	_, err = revisions.BeginExecutionWorkspacePublication(fixture.ctx, claim, workload, uploadDigest)
	requireEvidenceError(t, err, repository.ErrWorkspaceRevisionConflict)
	_, err = revisions.PublishExecutionWorkspace(fixture.ctx, claim, workload, strings.Repeat("c", 64), publication)
	requireEvidenceError(t, err, repository.ErrExecutionEvidencePrerequisite)
	requireEvidenceError(t, jobs.RecordEvidence(fixture.ctx, repository.ExecutionEvidenceReport{Claim: claim, Producer: repository.EvidenceController,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceObservationLost, ObservedAt: now}}), nil)
	_, err = revisions.BeginExecutionWorkspacePublication(fixture.ctx, claim, workload, uploadDigest)
	requireEvidenceError(t, err, repository.ErrExecutionEvidenceInactive)
	published, publishErr := revisions.PublishExecutionWorkspace(fixture.ctx, claim, workload, uploadDigest, publication)
	requireEvidenceError(t, publishErr, nil)
	replay, replayErr := revisions.ReadExecutionWorkspacePublication(fixture.ctx, claim, workload, uploadDigest)
	requireEvidenceError(t, replayErr, nil)
	if replay.ID != revisionID || replay.PublishedAt == nil || !replay.PublishedAt.Equal(*published.PublishedAt) {
		t.Fatalf("recovery changed the publication: %+v", replay)
	}
	_, err = revisions.ReadExecutionWorkspacePublication(fixture.ctx, claim, workload, strings.Repeat("c", 64))
	requireEvidenceError(t, err, repository.ErrWorkspaceRevisionConflict)
	newToken := uuid.NewString()
	fixture.exec(t, `UPDATE build_jobs SET claim_token=$2 WHERE id=$1`, claim.JobID, newToken)
	_, err = revisions.PublishExecutionWorkspace(fixture.ctx, claim, workload, uploadDigest, publication)
	requireEvidenceError(t, err, repository.ErrExecutionLaunchStaleClaim)
	_, err = revisions.ReadExecutionWorkspacePublication(fixture.ctx, claim, workload, uploadDigest)
	requireEvidenceError(t, err, repository.ErrExecutionLaunchStaleClaim)
	claim.ClaimDigest = domain.ExecutionJobClaimDigest(newToken)
	rotated, readErr := revisions.ReadExecutionWorkspacePublication(fixture.ctx, claim, workload, uploadDigest)
	requireEvidenceError(t, readErr, nil)
	if rotated.ID != replay.ID || rotated.PublishedAt == nil || !rotated.PublishedAt.Equal(*replay.PublishedAt) || rotated.ContentDigest == nil || *rotated.ContentDigest != publication.ContentDigest {
		t.Fatalf("rotation changed the receipt: %+v", rotated)
	}
	workload.RuntimeInstanceID = "containerd://replacement"
	_, err = revisions.ReadExecutionWorkspacePublication(fixture.ctx, claim, workload, uploadDigest)
	requireEvidenceError(t, err, repository.ErrWorkloadDenied)
}

func TestExecutionAttemptEvidenceCachePublication_Postgres(t *testing.T) {
	for _, disposition := range []string{"saved", "drained", "busy", "replaced", "expired", "unchanged"} {
		t.Run(disposition, func(t *testing.T) {
			fixture := newBuildCompletionFixture(t, 1)
			jobs, entries := NewExecutionJobRepository(fixture.db), NewCacheEntryRepository(fixture.db)
			claim, workload := evidenceAuthority(fixture)
			publication, ready := preparePublicationFixture(t, fixture, jobs, claim, workload)
			ctx := fixture.ctx
			cacheClaim := publication.CacheClaim
			input := repository.CacheEntryUpsertInput{JobID: cacheClaim.JobID, Preset: cacheClaim.Preset, CacheKey: cacheClaim.CacheKey,
				ObjectKey: "original.tar.gz", StorageProvider: domain.StorageProviderFilesystem, SizeBytes: 1, ContentDigest: "sha256:" + publication.UploadDigest,
				Checksum: publication.UploadDigest, Compression: "tar.gz", Status: domain.CacheEntryStatusReady, CreatedByBuildID: fixture.buildID}
			requireEvidenceError(t, fixture.db.QueryRowContext(ctx, `SELECT step_id FROM build_jobs WHERE id=$1`, claim.JobID).Scan(&input.CreatedByStepID), nil)
			begin := func(request repository.ExecutionCachePublication) (*domain.ExecutionEvidenceFact, error) {
				return entries.BeginExecutionCachePublication(ctx, claim, workload, request, time.Hour)
			}
			_, beginErr := begin(publication)
			requireEvidenceError(t, beginErr, repository.ErrExecutionEvidencePrerequisite)
			requireEvidenceError(t, jobs.RecordEvidence(ctx, ready), nil)
			_, completeErr := entries.CompleteExecutionCachePublication(ctx, claim, workload, publication, input, false)
			requireEvidenceError(t, completeErr, repository.ErrExecutionEvidencePrerequisite)
			wrong := publication
			wrong.CacheClaim.CacheKey = "node:" + strings.Repeat("c", 64)
			_, beginErr = begin(wrong)
			requireEvidenceError(t, beginErr, repository.ErrExecutionEvidencePrerequisite)
			acquireOther := func() {
				t.Helper()
				_, acquired, acquireErr := entries.TryAcquirePublishClaim(ctx, cacheClaim.JobID, cacheClaim.Preset, cacheClaim.CacheKey, "other", time.Now().UTC(), time.Hour)
				requireEvidenceError(t, acquireErr, nil)
				if !acquired {
					t.Fatal("other publisher could not acquire claim")
				}
			}
			if disposition == "busy" {
				acquireOther()
			}
			result, beginErr := begin(publication)
			requireEvidenceError(t, beginErr, nil)
			var receipt domain.ExecutionEvidenceFact
			if disposition == "busy" {
				if result == nil {
					t.Fatal("contention did not return a receipt")
				}
				receipt = *result
			} else {
				if result != nil {
					t.Fatalf("admission returned a final receipt: %+v", result)
				}
				_, readErr := entries.ReadExecutionCachePublication(ctx, claim, workload, publication)
				requireEvidenceError(t, readErr, repository.ErrCacheEntryNotFound)
				wrong = publication
				wrong.CacheClaim.ClaimToken = uuid.NewString()
				_, beginErr = begin(wrong)
				requireEvidenceError(t, beginErr, repository.ErrExecutionEvidenceConflict)
				wrong = publication
				wrong.UploadDigest = strings.Repeat("d", 64)
				_, completeErr = entries.CompleteExecutionCachePublication(ctx, claim, workload, wrong, input, false)
				requireEvidenceError(t, completeErr, repository.ErrExecutionEvidenceConflict)
				if disposition == "replaced" || disposition == "expired" {
					fixture.exec(t, `UPDATE cache_publish_claims SET claim_expires_at=clock_timestamp() WHERE job_id=$1`, cacheClaim.JobID)
					if disposition == "replaced" {
						acquireOther()
					}
				}
				if disposition == "unchanged" {
					_, completeErr = entries.CompleteExecutionCachePublication(ctx, claim, workload, publication, input, true)
					requireEvidenceError(t, completeErr, repository.ErrExecutionEvidenceConflict)
					_, upsertErr := entries.Upsert(ctx, input)
					requireEvidenceError(t, upsertErr, nil)
				}
				if disposition == "drained" {
					requireEvidenceError(t, jobs.RecordEvidence(ctx, repository.ExecutionEvidenceReport{Claim: claim, Producer: repository.EvidenceController,
						Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceObservationLost, ObservedAt: ready.Fact.ObservedAt}}), nil)
					_, beginErr = begin(publication)
					requireEvidenceError(t, beginErr, repository.ErrExecutionEvidenceInactive)
					_, readErr = entries.ReadExecutionCachePublication(ctx, claim, workload, publication)
					requireEvidenceError(t, readErr, repository.ErrCacheEntryNotFound)
				}
				receipt, completeErr = entries.CompleteExecutionCachePublication(ctx, claim, workload, publication, input, disposition == "unchanged")
				if disposition == "expired" {
					requireEvidenceError(t, completeErr, repository.ErrCachePublishClaimStale)
					_, readErr = entries.ReadExecutionCachePublication(ctx, claim, workload, publication)
					requireEvidenceError(t, readErr, repository.ErrCacheEntryNotFound)
					return
				}
				requireEvidenceError(t, completeErr, nil)
			}
			wantOutcome, wantReason := domain.EvidenceSucceeded, domain.ExecutionEvidenceSkipReason("")
			switch disposition {
			case "busy", "replaced":
				wantOutcome, wantReason = domain.EvidenceSkipped, domain.EvidenceCacheContended
			case "unchanged":
				wantOutcome, wantReason = domain.EvidenceSkipped, domain.EvidenceCacheUnchanged
			}
			if receipt.Outcome != wantOutcome || receipt.SkipReason != wantReason {
				t.Fatalf("wrong disposition: %+v", receipt)
			}
			_, exists, getErr := entries.FindReadyByKey(ctx, input.JobID, input.Preset, input.CacheKey)
			requireEvidenceError(t, getErr, nil)
			if exists != (disposition == "saved" || disposition == "drained" || disposition == "unchanged") {
				t.Fatalf("publication mutated entry unexpectedly: exists=%t", exists)
			}
			input.ObjectKey, input.ContentDigest = "replacement.tar.gz", "sha256:"+strings.Repeat("e", 64)
			_, upsertErr := entries.Upsert(ctx, input)
			requireEvidenceError(t, upsertErr, nil)
			prior, readErr := entries.ReadExecutionCachePublication(ctx, claim, workload, publication)
			requireEvidenceError(t, readErr, nil)
			if !prior.ObservedAt.Equal(receipt.ObservedAt) || prior.InputDigest != receipt.InputDigest || prior.CacheClaimDigest != receipt.CacheClaimDigest || prior.Outcome != receipt.Outcome || prior.SkipReason != receipt.SkipReason {
				t.Fatalf("entry replacement changed receipt: got %+v, want %+v", prior, receipt)
			}
			wrong = publication
			wrong.CacheClaim.ClaimToken = uuid.NewString()
			_, readErr = entries.ReadExecutionCachePublication(ctx, claim, workload, wrong)
			requireEvidenceError(t, readErr, repository.ErrExecutionEvidenceConflict)
			if disposition == "drained" {
				newToken := uuid.NewString()
				fixture.exec(t, `UPDATE build_jobs SET claim_token=$2 WHERE id=$1`, claim.JobID, newToken)
				_, readErr = entries.ReadExecutionCachePublication(ctx, claim, workload, publication)
				requireEvidenceError(t, readErr, repository.ErrExecutionLaunchStaleClaim)
				claim.ClaimDigest = domain.ExecutionJobClaimDigest(newToken)
				rotated, recoverErr := entries.ReadExecutionCachePublication(ctx, claim, workload, publication)
				requireEvidenceError(t, recoverErr, nil)
				if rotated != prior {
					t.Fatalf("rotation changed the cache receipt: got %+v, want %+v", rotated, prior)
				}
				workload.RuntimeInstanceID = "containerd://replacement"
				_, readErr = entries.ReadExecutionCachePublication(ctx, claim, workload, publication)
				requireEvidenceError(t, readErr, repository.ErrWorkloadDenied)
			}
		})
	}
}

func TestExecutionAttemptEvidencePublicationFences_Postgres(t *testing.T) {
	for _, transition := range []string{"cancel", "terminal", "rotate"} {
		t.Run(transition, func(t *testing.T) {
			fixture := newBuildCompletionFixture(t, 1)
			jobs := NewExecutionJobRepository(fixture.db)
			revisions, entries := NewWorkspaceRevisionRepository(fixture.db), NewCacheEntryRepository(fixture.db)
			claim, workload := evidenceAuthority(fixture)
			cache, ready := preparePublicationFixture(t, fixture, jobs, claim, workload)
			ctx := fixture.ctx
			requireEvidenceError(t, jobs.RecordEvidence(ctx, ready), nil)
			digest := strings.Repeat("a", 64)
			_, beginErr := revisions.BeginExecutionWorkspacePublication(ctx, claim, workload, digest)
			requireEvidenceError(t, beginErr, nil)
			_, beginErr = entries.BeginExecutionCachePublication(ctx, claim, workload, cache, time.Hour)
			requireEvidenceError(t, beginErr, nil)
			if transition == "terminal" {
				_, waitErr := jobs.FinalizeExecutionEvidence(ctx, finalizationRequest(fixture))
				requireEvidenceError(t, waitErr, nil)
				expireFinalizationDeadline(t, fixture)
			}
			gate, blocker := fixture.lockBuild(t)
			var transitionResult chan error
			want := repository.ErrExecutionEvidenceInactive
			if transition == "rotate" {
				_, rotateErr := gate.ExecContext(ctx, `UPDATE build_jobs SET claim_token=$2 WHERE id=$1`, claim.JobID, uuid.NewString())
				requireEvidenceError(t, rotateErr, nil)
				want = repository.ErrExecutionLaunchStaleClaim
			} else {
				transitionResult = make(chan error, 1)
				go func() {
					if transition == "cancel" {
						_, _, cancelErr := NewBuildRepository(fixture.db).CancelBuild(ctx, fixture.buildID, "test cancellation", ready.Fact.ObservedAt)
						transitionResult <- cancelErr
						return
					}
					_, finalizeErr := jobs.FinalizeExecutionEvidence(ctx, finalizationRequest(fixture))
					transitionResult <- finalizeErr
				}()
				fixture.waitBuildWaiters(t, blocker, 1)
			}
			result := make(chan error, 2)
			go func() {
				size := int64(1)
				_, publishErr := revisions.PublishExecutionWorkspace(ctx, claim, workload, digest, domain.WorkspaceRevisionPublication{
					ContentDigest: "sha256:" + digest, StorageKey: "workspace.tar.gz", StorageProvider: domain.StorageProviderFilesystem, SizeBytes: &size})
				result <- publishErr
			}()
			go func() {
				_, completeErr := entries.CompleteExecutionCachePublication(ctx, claim, workload, cache, repository.CacheEntryUpsertInput{}, false)
				result <- completeErr
			}()
			waiters := 2
			if transitionResult != nil {
				waiters++
			}
			fixture.waitBuildWaiters(t, blocker, waiters)
			requireEvidenceError(t, gate.Commit(), nil)
			if transitionResult != nil {
				requireEvidenceError(t, <-transitionResult, nil)
			}
			requireEvidenceError(t, <-result, want)
			requireEvidenceError(t, <-result, want)
			_, revisionErr := revisions.GetByProducingExecutionJob(ctx, claim.JobID)
			requireEvidenceError(t, revisionErr, repository.ErrWorkspaceRevisionNotFound)
			_, exists, cacheErr := entries.FindReadyByKey(ctx, cache.CacheClaim.JobID, cache.CacheClaim.Preset, cache.CacheClaim.CacheKey)
			requireEvidenceError(t, cacheErr, nil)
			if exists {
				t.Fatal("fenced publication wrote a ready cache entry")
			}
			for _, fact := range readEvidence(t, jobs, fixture, claim.JobID).Facts {
				if fact.Operation == domain.EvidenceWorkspacePublish || fact.Operation == domain.EvidenceCacheSave {
					t.Fatalf("fenced publication wrote a receipt: %+v", fact)
				}
			}
		})
	}
}

func preparePublicationFixture(t *testing.T, fixture *buildCompletionFixture, jobs *ExecutionJobRepository, claim repository.ExecutionEvidenceClaim, workload repository.ExecutionEvidenceWorkload) (repository.ExecutionCachePublication, repository.ExecutionEvidenceReport) {
	t.Helper()
	descriptor := evidenceDescriptor(workload)
	cache := repository.ExecutionCachePublication{CacheClaim: domain.CachePublishClaim{JobID: claim.JobID, Preset: "node", CacheKey: "node:" + strings.Repeat("a", 64), ClaimToken: uuid.NewString()}, UploadDigest: strings.Repeat("b", 64)}
	descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{
		domain.EvidenceWorkspacePublish:                       domain.EvidenceConditional,
		domain.EvidenceCacheRestore.ForCacheComponent("node"): domain.EvidenceConditional,
		domain.EvidenceCacheSave.ForCacheComponent("node"):    domain.EvidenceAdvisory,
	}
	requireEvidenceError(t, jobs.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	prelaunch := workload
	prelaunch.RuntimeInstanceID = ""
	now := time.Now().UTC()
	requireEvidenceError(t, jobs.RecordEvidence(fixture.ctx, repository.ExecutionEvidenceReport{Claim: claim, Workload: prelaunch, Producer: repository.ExecutionEvidenceProducer(domain.EvidenceCacheRestore),
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheRestore, Component: "node", CacheKey: cache.CacheClaim.CacheKey,
			InputDigest: strings.Repeat("a", 64), Outcome: domain.EvidenceSkipped, SkipReason: domain.EvidenceCacheMiss, ObservedAt: now}}), nil)
	_, grantErr := jobs.GrantLaunch(fixture.ctx, claim, workload, uuid.NewString())
	requireEvidenceError(t, grantErr, nil)
	code := 0
	report := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ObservedAt: now, ExitCode: &code}}
	requireEvidenceError(t, jobs.RecordEvidence(fixture.ctx, report), nil)
	report.Fact = domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: now}
	return cache, report
}

func TestExecutionAttemptEvidenceCommitRollback_Postgres(t *testing.T) {
	db, _, _ := authCatalogTestDB(t, "00089")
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
	db, _, _ := authCatalogTestDB(t, "00089")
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
	db, _, _ := authCatalogTestDB(t, "00089")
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
	applyNotificationMigrationFile(t, ctx, conn, "00089_bind_execution_workload_trust.sql")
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

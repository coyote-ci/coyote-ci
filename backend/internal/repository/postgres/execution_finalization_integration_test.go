package postgres

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type finalizationFixture struct {
	*buildCompletionFixture
	repo     *ExecutionJobRepository
	claim    repository.ExecutionEvidenceClaim
	workload repository.ExecutionEvidenceWorkload
	observed time.Time
}

func newFinalizationFixture(t *testing.T, steps int, operations map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy) *finalizationFixture {
	t.Helper()
	fixture := newBuildCompletionFixture(t, steps)
	repo := NewExecutionJobRepository(fixture.db)
	claim, workload := evidenceAuthority(fixture)
	descriptor := evidenceDescriptor(workload)
	descriptor.Operations = operations
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	return &finalizationFixture{buildCompletionFixture: fixture, repo: repo, claim: claim, workload: workload, observed: time.Now().UTC().Truncate(time.Microsecond)}
}

func finalizationRequest(fixture *buildCompletionFixture) repository.FinalizeExecutionEvidenceRequest {
	return repository.FinalizeExecutionEvidenceRequest{BuildID: fixture.buildID, JobID: fixture.jobs[0], ClaimToken: fixture.tokens[0],
		PrelaunchLimit: time.Minute, PostCommandLimit: time.Hour, InterruptionDrain: 20 * time.Second, AdvisoryDrain: time.Second}
}

func (fixture *finalizationFixture) launch(t *testing.T) {
	t.Helper()
	_, err := fixture.repo.GrantLaunch(fixture.ctx, fixture.claim, fixture.workload, uuid.NewString())
	requireEvidenceError(t, err, nil)
}

func (fixture *finalizationFixture) record(t *testing.T, producer repository.ExecutionEvidenceProducer, fact domain.ExecutionEvidenceFact) {
	t.Helper()
	if fact.ObservedAt.IsZero() {
		fact.ObservedAt = fixture.observed
	}
	requireEvidenceError(t, fixture.repo.RecordEvidence(fixture.ctx, repository.ExecutionEvidenceReport{Claim: fixture.claim, Workload: fixture.workload, Producer: producer, Fact: fact}), nil)
}

func (fixture *finalizationFixture) exit(t *testing.T, code int) {
	t.Helper()
	fixture.record(t, repository.EvidenceRuntimeObserver, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code})
	fixture.record(t, repository.EvidenceRuntimeObserver, domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced})
}

func (fixture *finalizationFixture) finalize(t *testing.T, request repository.FinalizeExecutionEvidenceRequest) repository.ExecutionEvidenceFinalization {
	t.Helper()
	result, err := fixture.repo.FinalizeExecutionEvidence(fixture.ctx, request)
	requireEvidenceError(t, err, nil)
	return result
}

func expireFinalizationDeadline(t *testing.T, fixture *buildCompletionFixture) {
	t.Helper()
	fixture.exec(t, `UPDATE execution_attempt_evidence SET reconciliation_deadline=clock_timestamp() WHERE execution_job_id=$1`, fixture.jobs[0])
}

func reclaimFinalizationClaim(t *testing.T, fixture *finalizationFixture, request repository.FinalizeExecutionEvidenceRequest) repository.FinalizeExecutionEvidenceRequest {
	t.Helper()
	fixture.exec(t, `UPDATE build_jobs SET claim_expires_at=clock_timestamp() - INTERVAL '1 second' WHERE id=$1`, request.JobID)
	fixture.exec(t, `UPDATE build_steps SET lease_expires_at=clock_timestamp() - INTERVAL '1 second' WHERE build_id=$1`, request.BuildID)
	if stale := fixture.finalize(t, request); stale.Step.Outcome != repository.StepCompletionStaleClaim {
		t.Fatalf("expired owner was accepted: %+v", stale)
	}
	now := time.Now().UTC()
	claim := repository.StepClaim{WorkerID: "reclaimer", ClaimToken: uuid.NewString(), ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour), KubernetesEvidenceV1: true}
	job, claimed, err := fixture.repo.ClaimNextRunnableJob(fixture.ctx, claim)
	requireEvidenceError(t, err, nil)
	if !claimed || job.ID != request.JobID || job.FreshClaim || !job.EvidenceBacked {
		t.Fatalf("reclaim returned %s, claimed=%t fresh=%t evidence=%t", job.ID, claimed, job.FreshClaim, job.EvidenceBacked)
	}
	_, claimed, err = NewBuildRepository(fixture.db).ReclaimExpiredStep(fixture.ctx, request.BuildID, job.StepIndex, now, claim)
	requireEvidenceError(t, err, nil)
	if !claimed {
		t.Fatal("step claim was not mirrored")
	}
	request.ClaimToken = claim.ClaimToken
	return request
}

func TestExecutionAttemptEvidenceReconciliationSnapshot_Postgres(t *testing.T) {
	fixture := newFinalizationFixture(t, 2, map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{domain.EvidenceArtifactCollect: domain.EvidenceConditional})
	legacy, legacyErr := fixture.repo.ReadEvidenceReconciliation(t.Context(), fixture.jobs[1])
	requireEvidenceError(t, legacyErr, nil)
	if legacy.Status == "" || legacy.Evidence.ExecutionJobID != "" {
		t.Fatalf("legacy attempt is not distinguishable: %+v", legacy)
	}
	_, missingErr := fixture.repo.ReadEvidenceReconciliation(t.Context(), uuid.NewString())
	requireEvidenceError(t, missingErr, repository.ErrExecutionJobNotFound)
	fixture.launch(t)
	fixture.exit(t, 0)
	request := finalizationRequest(fixture.buildCompletionFixture)
	first := fixture.finalize(t, request)
	state, err := fixture.repo.ReadEvidenceReconciliation(t.Context(), request.JobID)
	requireEvidenceError(t, err, nil)
	if state.Binding != fixture.workload.Binding || state.ClaimToken == nil || *state.ClaimToken != request.ClaimToken || state.ClaimExpiresAt == nil ||
		state.Evidence.Launch == nil || !state.Evidence.CommandTerminal().CommandSucceeded() || state.Deadline == nil || first.Deadline == nil || !state.Deadline.Equal(*first.Deadline) || state.ArtifactFailed {
		t.Fatalf("incomplete reconciliation snapshot: %+v", state)
	}
	fixture.exec(t, `INSERT INTO execution_artifact_plans (execution_job_id, digest, scope_count) VALUES ($1,$2,1)`, request.JobID, fixture.claim.ClaimDigest)
	fixture.exec(t, `INSERT INTO execution_artifact_scopes (execution_job_id, position, scope_key, definition, claim_digest, failed) VALUES ($1,0,'build','{}',$2,true)`, request.JobID, fixture.claim.ClaimDigest)
	state, err = fixture.repo.ReadEvidenceReconciliation(t.Context(), request.JobID)
	requireEvidenceError(t, err, nil)
	if !state.ArtifactFailed {
		t.Fatal("failed artifact scope did not invalidate the snapshot")
	}
	result := fixture.finalize(t, request)
	if result.Step.Outcome != repository.StepCompletionCompleted || result.Job.ExitCode == nil || *result.Job.ExitCode != 0 ||
		result.Job.Diagnostic == nil || !result.Job.Diagnostic.Authoritative || result.Job.Diagnostic.Code != domain.DiagnosticArtifactCollect {
		t.Fatalf("artifact failure replaced the authoritative command result: %+v", result)
	}
}

func TestExecutionAttemptEvidenceClaimAdmission_Postgres(t *testing.T) {
	fixture := newFinalizationFixture(t, 1, nil)
	jobID := fixture.jobs[0]
	job, err := fixture.repo.GetJobByID(t.Context(), jobID)
	requireEvidenceError(t, err, nil)
	now := time.Now().UTC()
	claim := repository.StepClaim{WorkerID: "recovery", ClaimToken: uuid.NewString(), ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour), KubernetesEvidenceV1: true}
	if _, claimed, claimErr := fixture.repo.ClaimJobByStepID(t.Context(), job.StepID, claim); claimed || claimErr != nil {
		t.Fatalf("step-targeted claim rotated a live evidence lease: %t %v", claimed, claimErr)
	}
	fixture.exec(t, `UPDATE build_jobs SET claim_expires_at=clock_timestamp() - INTERVAL '1 second' WHERE id=$1`, jobID)
	fixture.exec(t, `UPDATE build_steps SET lease_expires_at=clock_timestamp() - INTERVAL '1 second' WHERE id=$1`, job.StepID)
	now = time.Now().UTC()
	claim.ClaimedAt, claim.KubernetesEvidenceV1 = now, false
	steps := NewBuildRepository(fixture.db)
	fixture.exec(t, `UPDATE build_steps SET status='pending' WHERE id=$1`, job.StepID)
	if _, claimed, claimErr := steps.ClaimPendingStep(t.Context(), fixture.buildID, job.StepIndex, claim); claimed || claimErr != nil {
		t.Fatalf("legacy pending-step claim: claimed=%t err=%v", claimed, claimErr)
	}
	if _, claimed, claimErr := steps.ClaimStepIfPending(t.Context(), fixture.buildID, job.StepIndex, nil, now); claimed || claimErr != nil {
		t.Fatalf("unleased pending-step claim: claimed=%t err=%v", claimed, claimErr)
	}
	fixture.exec(t, `UPDATE build_steps SET status='running' WHERE id=$1`, job.StepID)
	assertRejected := func() {
		t.Helper()
		if _, claimed, claimErr := fixture.repo.ClaimNextRunnableJob(t.Context(), claim); claimed || claimErr != nil {
			t.Fatalf("queue claim: claimed=%t err=%v", claimed, claimErr)
		}
		if _, claimed, claimErr := fixture.repo.ClaimJobByStepID(t.Context(), job.StepID, claim); claimed || claimErr != nil {
			t.Fatalf("step-targeted job claim: claimed=%t err=%v", claimed, claimErr)
		}
		if _, claimed, claimErr := steps.ReclaimExpiredStep(t.Context(), fixture.buildID, job.StepIndex, now, claim); claimed || claimErr != nil {
			t.Fatalf("legacy step reclaim: claimed=%t err=%v", claimed, claimErr)
		}
		var jobClaim, stepClaim string
		readErr := fixture.db.QueryRowContext(t.Context(), `SELECT j.claim_token, s.claim_token FROM build_jobs j JOIN build_steps s ON s.id=j.step_id WHERE j.id=$1`, jobID).Scan(&jobClaim, &stepClaim)
		requireEvidenceError(t, readErr, nil)
		if jobClaim != fixture.tokens[0] || stepClaim != fixture.tokens[0] {
			t.Fatal("a rejected claim rotated a lease")
		}
	}
	assertRejected()
	claim.KubernetesEvidenceV1 = true
	fixture.exec(t, `UPDATE execution_attempt_evidence SET protocol_version=2 WHERE execution_job_id=$1`, jobID)
	assertRejected()
	fixture.exec(t, `UPDATE execution_attempt_evidence SET protocol_version=1, operation_policy='{"new-operation":"required"}' WHERE execution_job_id=$1`, jobID)
	assertRejected()
	fixture.exec(t, `UPDATE execution_attempt_evidence SET operation_policy='{}' WHERE execution_job_id=$1`, jobID)
	if recovered, claimed, claimErr := fixture.repo.ClaimNextRunnableJob(t.Context(), claim); !claimed || claimErr != nil || !recovered.EvidenceBacked || recovered.FreshClaim {
		t.Fatalf("v1 recovery: job=%+v claimed=%t err=%v", recovered, claimed, claimErr)
	}
	if _, claimed, mirrorErr := steps.ReclaimExpiredStep(t.Context(), fixture.buildID, job.StepIndex, now, claim); !claimed || mirrorErr != nil {
		t.Fatalf("matching job claim did not mirror to step: %t %v", claimed, mirrorErr)
	}
}

func TestExecutionAttemptEvidenceFinalizationStartup_Postgres(t *testing.T) {
	t.Run("consumed grant expires without command evidence", func(t *testing.T) {
		fixture := newFinalizationFixture(t, 1, nil)
		fixture.launch(t)
		request := finalizationRequest(fixture.buildCompletionFixture)
		startup := fixture.finalize(t, request)
		if startup.Phase != domain.ExecutionPrelaunch || startup.Deadline == nil || startup.Step.Outcome != "" {
			t.Fatalf("grant without a start must have a startup cutoff: %+v", startup)
		}
		_, grantErr := fixture.repo.GrantLaunch(fixture.ctx, fixture.claim, fixture.workload, uuid.NewString())
		requireEvidenceError(t, grantErr, repository.ErrExecutionEvidenceConflict)
		request = reclaimFinalizationClaim(t, fixture, request)
		if rotated := fixture.finalize(t, request); rotated.Phase != startup.Phase || !sameExecutionDeadline(rotated.Deadline, startup.Deadline) || rotated.Step.Outcome != "" {
			t.Fatalf("claim rotation changed the startup cutoff: %+v", rotated)
		}
		expireFinalizationDeadline(t, fixture.buildCompletionFixture)
		result := fixture.finalize(t, request)
		if result.Step.Outcome != repository.StepCompletionCompleted || result.Decision.Code != domain.DiagnosticExecutionEvidenceMissing || result.Job.ExitCode != nil || result.Decision.StartedAt != nil {
			t.Fatalf("startup cutoff did not fail with unknown command result: %+v", result)
		}
	})
	t.Run("observed untimed command clears expired startup cutoff", func(t *testing.T) {
		fixture := newFinalizationFixture(t, 1, nil)
		fixture.launch(t)
		request := finalizationRequest(fixture.buildCompletionFixture)
		fixture.finalize(t, request)
		expireFinalizationDeadline(t, fixture.buildCompletionFixture)
		fixture.record(t, repository.EvidenceRuntimeObserver, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted})
		for range 2 {
			if result := fixture.finalize(t, request); result.Phase != domain.ExecutionCommand || result.Deadline != nil || result.Step.Outcome != "" {
				t.Fatalf("running untimed command acquired a deadline: %+v", result)
			}
		}
	})
}

func TestExecutionAttemptEvidenceFinalizationDeadlines_Postgres(t *testing.T) {
	fixture := newFinalizationFixture(t, 1, map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{domain.EvidenceWorkspacePublish: domain.EvidenceConditional})
	request := finalizationRequest(fixture.buildCompletionFixture)
	first := fixture.finalize(t, request)
	if first.Phase != domain.ExecutionPrelaunch || first.Deadline == nil || first.Step.Outcome != "" {
		t.Fatalf("expected pending prelaunch: %+v", first)
	}
	request.PrelaunchLimit *= 2
	if again := fixture.finalize(t, request); !sameExecutionDeadline(first.Deadline, again.Deadline) {
		t.Fatalf("deadline changed from %v to %v", first.Deadline, again.Deadline)
	}
	fixture.launch(t)
	if granted := fixture.finalize(t, request); granted.Phase != domain.ExecutionPrelaunch || !sameExecutionDeadline(first.Deadline, granted.Deadline) || granted.Step.Outcome != "" {
		t.Fatalf("a grant changed the startup deadline: %+v", granted)
	}
	expireFinalizationDeadline(t, fixture.buildCompletionFixture)
	fixture.exit(t, 0)
	post := fixture.finalize(t, request)
	if post.Phase != domain.ExecutionPostCommand || post.Deadline == nil || post.Step.Outcome != "" {
		t.Fatalf("missing publication should enter post-command waiting: %+v", post)
	}
	fixture.record(t, repository.EvidenceController, domain.ExecutionEvidenceFact{Kind: domain.EvidenceRuntimeInterrupted, Interruption: domain.EvidenceNodeLoss})
	interrupted := fixture.finalize(t, request)
	if interrupted.Deadline == nil || !interrupted.Deadline.Before(*post.Deadline) {
		t.Fatalf("interruption did not shorten %v: %+v", post.Deadline, interrupted)
	}
	request = reclaimFinalizationClaim(t, fixture, request)
	if recovered := fixture.finalize(t, request); !sameExecutionDeadline(interrupted.Deadline, recovered.Deadline) {
		t.Fatalf("reclaim extended interruption deadline: %+v", recovered)
	}
	expireFinalizationDeadline(t, fixture.buildCompletionFixture)
	result := fixture.finalize(t, request)
	if result.Step.Outcome != repository.StepCompletionCompleted || result.Job.Status != domain.ExecutionJobStatusFailed || result.Decision.Code != domain.DiagnosticExecutionEvidenceMissing ||
		result.Job.ExitCode == nil || *result.Job.ExitCode != 0 || result.Step.Step.ExitCode == nil || *result.Step.Step.ExitCode != 0 {
		t.Fatalf("missing publication erased exit zero: %+v", result)
	}
	timing, timingErr := fixture.repo.GetJobTiming(fixture.ctx, request.JobID)
	requireEvidenceError(t, timingErr, nil)
	if timing == nil || len(timing.Phases) != 1 || timing.Phases[0].Name != "command" || timing.Phases[0].StartedAt != nil ||
		timing.Phases[0].FinishedAt == nil || !timing.Phases[0].FinishedAt.Equal(fixture.observed) || result.Job.FinishedAt == nil || !result.Job.FinishedAt.After(fixture.observed) {
		t.Fatalf("command and lifecycle timing were not separated: timing=%+v result=%+v", timing, result)
	}
}

func TestExecutionAttemptEvidenceFinalizationCommandTiming_Postgres(t *testing.T) {
	for _, test := range []struct {
		name     string
		observed bool
	}{
		{name: "replace provider command with observed finish", observed: true},
		{name: "remove provider command when neither boundary was observed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFinalizationFixture(t, 1, nil)
			request := finalizationRequest(fixture.buildCompletionFixture)
			providerStart := fixture.observed.Add(-2 * time.Second)
			providerFinish := fixture.observed.Add(-time.Second)
			provider := domain.ExecutionTiming{
				EvidenceUnavailableSince: &providerStart,
				ObservedAllocation:       &domain.ObservedExecutionAllocation{PodUID: "pod", CPUMillis: 250, ObservedAt: providerStart},
				Phases: []domain.ExecutionPhaseTiming{
					{Name: "setup", FinishedAt: &providerStart},
					{Name: "command", StartedAt: &providerStart, FinishedAt: &providerFinish},
					{Name: "cleanup", StartedAt: &providerFinish},
				},
			}
			_, outcome, err := fixture.repo.UpdateJobTiming(fixture.ctx, request.JobID, request.ClaimToken, provider)
			requireEvidenceError(t, err, nil)
			if outcome != repository.StepCompletionCompleted {
				t.Fatalf("provider timing was not saved: %s", outcome)
			}
			before, beforeErr := fixture.repo.GetJobTiming(fixture.ctx, request.JobID)
			requireEvidenceError(t, beforeErr, nil)
			if before == nil || len(before.Phases) != 3 {
				t.Fatalf("missing seeded provider timing: %+v", before)
			}
			fixture.launch(t)
			if test.observed {
				fixture.exit(t, 0)
			} else {
				fixture.finalize(t, request)
				expireFinalizationDeadline(t, fixture.buildCompletionFixture)
			}
			if result := fixture.finalize(t, request); result.Step.Outcome != repository.StepCompletionCompleted || result.Step.BuildBecameSuccessful != test.observed {
				t.Fatalf("unexpected finalization result: %+v", result)
			}
			after, afterErr := fixture.repo.GetJobTiming(fixture.ctx, request.JobID)
			requireEvidenceError(t, afterErr, nil)
			if after == nil {
				t.Fatal("provider timing metadata was lost")
			}
			var preserved []domain.ExecutionPhaseTiming
			commandCount := 0
			for _, phase := range after.Phases {
				if phase.Name != "command" {
					preserved = append(preserved, phase)
					continue
				}
				commandCount++
				if !test.observed || phase.StartedAt != nil || phase.FinishedAt == nil || !phase.FinishedAt.Equal(fixture.observed) {
					t.Fatalf("unexpected command phase: %+v", phase)
				}
			}
			if test.observed && commandCount != 1 {
				t.Fatalf("expected one authoritative command phase, got %d", commandCount)
			}
			after.Phases = preserved
			before.Phases = []domain.ExecutionPhaseTiming{before.Phases[0], before.Phases[2]}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("changed non-command timing: before %+v, after %+v", before, after)
			}
		})
	}
}

func TestExecutionAttemptEvidenceFinalizationOutcomes_Postgres(t *testing.T) {
	t.Run("missing command leaves no exit or command timing", func(t *testing.T) {
		fixture := newFinalizationFixture(t, 1, nil)
		request := finalizationRequest(fixture.buildCompletionFixture)
		fixture.exec(t, `UPDATE build_steps SET exit_code=99 WHERE build_id=$1`, request.BuildID)
		fixture.finalize(t, request)
		expireFinalizationDeadline(t, fixture.buildCompletionFixture)
		result := fixture.finalize(t, request)
		if result.Decision.Code != domain.DiagnosticExecutionEvidenceMissing || result.Step.Outcome != repository.StepCompletionCompleted || result.Job.ExitCode != nil || result.Step.Step.ExitCode != nil {
			t.Fatalf("missing command fabricated an exit: %+v", result)
		}
		timing, err := fixture.repo.GetJobTiming(fixture.ctx, request.JobID)
		requireEvidenceError(t, err, nil)
		if timing != nil {
			t.Fatalf("missing command fabricated timing: %+v", timing)
		}
	})
	t.Run("advisory failure is a notice", func(t *testing.T) {
		fixture := newFinalizationFixture(t, 1, map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{domain.EvidenceCacheSave: domain.EvidenceAdvisory})
		fixture.launch(t)
		fixture.record(t, repository.EvidenceRuntimeObserver, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: fixture.observed.Add(-time.Second)})
		fixture.exit(t, 0)
		request := finalizationRequest(fixture.buildCompletionFixture)
		pending := fixture.finalize(t, request)
		if !pending.Decision.AdvisoryOnly || pending.Deadline == nil || pending.Step.Outcome != "" {
			t.Fatalf("expected optional cache drain: %+v", pending)
		}
		fixture.record(t, repository.ExecutionEvidenceProducer(domain.EvidenceCacheSave), domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheSave, Outcome: domain.EvidenceWarning})
		result := fixture.finalize(t, request)
		if !result.Step.BuildBecameSuccessful || result.Job.Diagnostic == nil || len(result.Job.Diagnostic.Notices) != 1 || result.Job.Diagnostic.Notices[0] != domain.DiagnosticCacheSaveWarning {
			t.Fatalf("cache warning downgraded success or was lost: %+v", result)
		}
		timing, err := fixture.repo.GetJobTiming(fixture.ctx, request.JobID)
		requireEvidenceError(t, err, nil)
		if timing == nil || len(timing.Phases) != 1 || timing.Phases[0].StartedAt == nil || !timing.Phases[0].StartedAt.Equal(fixture.observed.Add(-time.Second)) {
			t.Fatalf("missing observed start: %+v", timing)
		}
	})
	t.Run("failed scope beats missing aggregate", func(t *testing.T) {
		fixture := newFinalizationFixture(t, 1, map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{domain.EvidenceArtifactCollect: domain.EvidenceConditional})
		fixture.launch(t)
		fixture.exit(t, 0)
		plan, err := fixture.repo.FreezeExecutionArtifactPlan(fixture.ctx, fixture.claim, fixture.workload,
			func(domain.Build, domain.ExecutionJob, []domain.BuildStep, bool) ([]domain.ExecutionArtifactDefinition, error) {
				return []domain.ExecutionArtifactDefinition{{Patterns: []string{"out"}}}, nil
			})
		requireEvidenceError(t, err, nil)
		scope, err := fixture.repo.BeginExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, domain.ExecutionArtifactScopeRequest{PlanDigest: plan.Digest})
		requireEvidenceError(t, err, nil)
		requireEvidenceError(t, fixture.repo.FailExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, domain.ExecutionArtifactScopeRef{PlanDigest: plan.Digest, ScopeKey: scope.Key()}), nil)
		result := fixture.finalize(t, finalizationRequest(fixture.buildCompletionFixture))
		if result.Step.Outcome != repository.StepCompletionCompleted || result.Decision.Code != domain.DiagnosticArtifactCollect || result.Job.ExitCode == nil || *result.Job.ExitCode != 0 {
			t.Fatalf("failed artifact scope was not decisive: %+v", result)
		}
	})
}

func TestExecutionAttemptEvidenceFinalizationReceiptRace_Postgres(t *testing.T) {
	for _, test := range []struct {
		name         string
		receiptFirst bool
		interrupted  bool
	}{
		{name: "receipt first", receiptFirst: true},
		{name: "finalization first"},
		{name: "interrupted receipt first", receiptFirst: true, interrupted: true},
		{name: "interrupted finalization first", interrupted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var operations map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy
			if !test.interrupted {
				operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{domain.EvidenceArtifactCollect: domain.EvidenceConditional}
			}
			fixture := newFinalizationFixture(t, 1, operations)
			fixture.launch(t)
			request := finalizationRequest(fixture.buildCompletionFixture)
			if test.interrupted {
				fixture.record(t, repository.EvidenceRuntimeObserver, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted})
				fixture.record(t, repository.EvidenceController, domain.ExecutionEvidenceFact{Kind: domain.EvidenceRuntimeInterrupted, Interruption: domain.EvidenceNodeLoss})
				drain := fixture.finalize(t, request)
				if drain.Phase != domain.ExecutionCommand || drain.Deadline == nil || drain.Step.Outcome != "" {
					t.Fatalf("interrupted command did not establish a drain cutoff: %+v", drain)
				}
				exitCode := 0
				fixture.record(t, repository.EvidenceRuntimeObserver, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &exitCode})
				fixture.repo = NewExecutionJobRepository(fixture.db)
				if post := fixture.finalize(t, request); post.Phase != domain.ExecutionPostCommand || !sameExecutionDeadline(drain.Deadline, post.Deadline) || post.Step.Outcome != "" {
					t.Fatalf("terminal evidence changed the original interruption cutoff %v: %+v", drain.Deadline, post)
				}
				fixture.exec(t, `UPDATE execution_attempt_evidence SET reconciliation_interruption_deadline=clock_timestamp() WHERE execution_job_id=$1`, request.JobID)
			} else {
				fixture.exit(t, 0)
				fixture.finalize(t, request)
				expireFinalizationDeadline(t, fixture.buildCompletionFixture)
			}
			gate, blocker := fixture.lockBuild(t)
			receipted, finalized := make(chan error, 1), make(chan error, 1)
			results := make(chan repository.ExecutionEvidenceFinalization, 1)
			receive := func() {
				if test.interrupted {
					receipted <- fixture.repo.RecordEvidence(fixture.ctx, repository.ExecutionEvidenceReport{
						Claim: fixture.claim, Workload: fixture.workload, Producer: repository.EvidenceRuntimeObserver,
						Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: fixture.observed},
					})
					return
				}
				_, err := fixture.repo.FreezeExecutionArtifactPlan(fixture.ctx, fixture.claim, fixture.workload,
					func(domain.Build, domain.ExecutionJob, []domain.BuildStep, bool) ([]domain.ExecutionArtifactDefinition, error) {
						return nil, nil
					})
				receipted <- err
			}
			finish := func() {
				result, err := fixture.repo.FinalizeExecutionEvidence(fixture.ctx, request)
				results <- result
				finalized <- err
			}
			if test.receiptFirst {
				go receive()
				fixture.waitBuildWaiters(t, blocker, 1)
				go finish()
			} else {
				go finish()
				fixture.waitBuildWaiters(t, blocker, 1)
				go receive()
			}
			fixture.waitBuildWaiters(t, blocker, 2)
			requireEvidenceError(t, gate.Commit(), nil)
			requireEvidenceError(t, <-finalized, nil)
			result := <-results
			if test.receiptFirst {
				requireEvidenceError(t, <-receipted, nil)
				if !result.Step.BuildBecameSuccessful {
					t.Fatalf("finalizer missed complete evidence: %+v", result)
				}
			} else {
				requireEvidenceError(t, <-receipted, repository.ErrExecutionEvidenceInactive)
				if result.Decision.Code != domain.DiagnosticExecutionEvidenceMissing || result.Job.Status != domain.ExecutionJobStatusFailed {
					t.Fatalf("finalizer did not persist incomplete evidence: %+v", result)
				}
			}
		})
	}
}

func TestExecutionAttemptEvidenceFinalizationClaimRaces_Postgres(t *testing.T) {
	for _, competing := range []string{"cancel", "rotate", "duplicate"} {
		t.Run(competing, func(t *testing.T) {
			fixture := newFinalizationFixture(t, 1, nil)
			fixture.launch(t)
			fixture.exit(t, 0)
			request := finalizationRequest(fixture.buildCompletionFixture)
			gate, blocker := fixture.lockBuild(t)
			first := make(chan error, 1)
			results := make(chan repository.ExecutionEvidenceFinalization, 2)
			finish := func() {
				result, err := fixture.repo.FinalizeExecutionEvidence(fixture.ctx, request)
				results <- result
				first <- err
			}
			want := repository.StepCompletionDuplicateTerminal
			waiters := 2
			switch competing {
			case "cancel":
				go func() {
					_, _, err := NewBuildRepository(fixture.db).CancelBuild(fixture.ctx, request.BuildID, "cancel", fixture.observed)
					first <- err
				}()
			case "rotate":
				token := uuid.NewString()
				_, err := gate.ExecContext(fixture.ctx, `UPDATE build_jobs SET claim_token=$2 WHERE id=$1`, request.JobID, token)
				requireEvidenceError(t, err, nil)
				_, err = gate.ExecContext(fixture.ctx, `UPDATE build_steps SET claim_token=$2 WHERE build_id=$1`, request.BuildID, token)
				requireEvidenceError(t, err, nil)
				want, waiters = repository.StepCompletionStaleClaim, 1
			case "duplicate":
				go finish()
			}
			if waiters == 2 {
				fixture.waitBuildWaiters(t, blocker, 1)
			}
			go finish()
			fixture.waitBuildWaiters(t, blocker, waiters)
			requireEvidenceError(t, gate.Commit(), nil)
			for range waiters {
				requireEvidenceError(t, <-first, nil)
			}
			result := <-results
			if competing == "duplicate" {
				other := <-results
				if other.Step.Outcome == repository.StepCompletionCompleted {
					result, other = other, result
				}
				if result.Step.Outcome != repository.StepCompletionCompleted || !result.Step.BuildBecameSuccessful {
					t.Fatalf("neither finalizer advanced the build: %+v, %+v", result, other)
				}
				result = other
			}
			if result.Step.Outcome != want || result.Step.BuildBecameSuccessful {
				t.Fatalf("losing finalizer advanced state: %+v", result)
			}
		})
	}
}

func TestExecutionAttemptEvidenceFinalizationRollbackAndLegacyGuard_Postgres(t *testing.T) {
	fixture := newFinalizationFixture(t, 1, nil)
	request := finalizationRequest(fixture.buildCompletionFixture)
	before := fixture.snapshot(t)
	for _, status := range []domain.BuildStepStatus{domain.BuildStepStatusSuccess, domain.BuildStepStatusFailed} {
		requireEvidenceError(t, fixture.complete(0, status, true, request.ClaimToken).err, repository.ErrExecutionEvidenceRequired)
		requireEvidenceError(t, fixture.complete(0, status, false, request.ClaimToken).err, repository.ErrExecutionEvidenceRequired)
	}
	_, _, err := fixture.repo.CompleteJobSuccess(fixture.ctx, request.JobID, request.ClaimToken, fixture.observed, 0, nil)
	requireEvidenceError(t, err, repository.ErrExecutionEvidenceRequired)
	if fixture.snapshot(t) != before {
		t.Fatal("legacy completion changed an evidence-backed attempt")
	}
	fixture.launch(t)
	fixture.exit(t, 0)
	clearFault := fixture.injectCommitFailure(t)
	if _, commitErr := fixture.repo.FinalizeExecutionEvidence(fixture.ctx, request); commitErr == nil {
		t.Fatal("expected a deferred commit failure")
	}
	if fixture.snapshot(t) != before {
		t.Fatal("commit failure changed the job, step, or build")
	}
	var phase *string
	requireEvidenceError(t, fixture.db.QueryRowContext(fixture.ctx, `SELECT reconciliation_phase FROM execution_attempt_evidence WHERE execution_job_id=$1`, request.JobID).Scan(&phase), nil)
	timing, err := fixture.repo.GetJobTiming(fixture.ctx, request.JobID)
	requireEvidenceError(t, err, nil)
	if phase != nil || timing != nil {
		t.Fatalf("commit failure left reconciliation phase or timing: %v, %+v", phase, timing)
	}
	clearFault()
	if result := fixture.finalize(t, request); !result.Step.BuildBecameSuccessful {
		t.Fatalf("same claim did not recover after rollback: %+v", result)
	}
}

func TestExecutionAttemptEvidenceFinalizationParallelDAG_Postgres(t *testing.T) {
	fixture := newFinalizationFixture(t, 3, nil)
	fixture.makeUnrun(t, 2, `["node-0"]`)
	fixture.launch(t)
	fixture.exit(t, 124)
	result := fixture.finalize(t, finalizationRequest(fixture.buildCompletionFixture))
	if result.Job.Status != domain.ExecutionJobStatusFailed || result.Job.ExitCode == nil || *result.Job.ExitCode != 124 || result.Decision.Code != domain.DiagnosticCommandFailed {
		t.Fatalf("literal 124 was not preserved: %+v", result)
	}
	fixture.assertStates(t, domain.BuildStatusRunning, []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusRunning, domain.BuildStepStatusPending})
	completed := fixture.complete(1, domain.BuildStepStatusSuccess, true, fixture.tokens[1])
	requireEvidenceError(t, completed.err, nil)
	fixture.assertStates(t, domain.BuildStatusFailed, []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusSuccess, domain.BuildStepStatusCanceled})
}

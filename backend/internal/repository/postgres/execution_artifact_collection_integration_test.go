package postgres

import (
	"database/sql"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

type artifactCollectionFixture struct {
	*buildCompletionFixture
	repo     *ExecutionJobRepository
	claim    repository.ExecutionEvidenceClaim
	workload repository.ExecutionEvidenceWorkload
	steps    []string
	ready    repository.ExecutionEvidenceReport
}

func newArtifactCollectionFixture(t *testing.T, exitCode int) *artifactCollectionFixture {
	t.Helper()
	db, _, _ := authCatalogTestDB(t, "00089")
	fixture := buildCompletionFixtureForDB(t, db, 2)
	repo := NewExecutionJobRepository(db)
	claim, workload := evidenceAuthority(fixture)
	descriptor := evidenceDescriptor(workload)
	descriptor.Operations = map[domain.ExecutionEvidenceOperation]domain.ExecutionEvidencePolicy{domain.EvidenceArtifactCollect: domain.EvidenceConditional}
	requireEvidenceError(t, repo.PrepareEvidence(fixture.ctx, claim, descriptor), nil)
	_, launchErr := repo.GrantLaunch(fixture.ctx, claim, workload, uuid.NewString())
	requireEvidenceError(t, launchErr, nil)
	ready := repository.ExecutionEvidenceReport{Claim: claim, Workload: workload, Producer: repository.EvidenceRuntimeObserver,
		Fact: domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &exitCode, ObservedAt: time.Now().UTC()}}
	requireEvidenceError(t, repo.RecordEvidence(fixture.ctx, ready), nil)
	ready.Fact.Kind, ready.Fact.ExitCode = domain.EvidenceWorkspaceQuiesced, nil
	steps := make([]string, len(fixture.jobs))
	for index, job := range fixture.jobs {
		requireEvidenceError(t, db.QueryRowContext(fixture.ctx, `SELECT step_id FROM build_jobs WHERE id=$1`, job).Scan(&steps[index]), nil)
	}
	return &artifactCollectionFixture{buildCompletionFixture: fixture, repo: repo, claim: claim, workload: workload, steps: steps, ready: ready}
}

func (fixture *artifactCollectionFixture) freeze(t *testing.T, definitions ...domain.ExecutionArtifactDefinition) domain.ExecutionArtifactPlan {
	t.Helper()
	requireEvidenceError(t, fixture.repo.RecordEvidence(fixture.ctx, fixture.ready), nil)
	plan, err := fixture.repo.FreezeExecutionArtifactPlan(fixture.ctx, fixture.claim, fixture.workload,
		func(domain.Build, domain.ExecutionJob, []domain.BuildStep, bool) ([]domain.ExecutionArtifactDefinition, error) {
			return definitions, nil
		})
	requireEvidenceError(t, err, nil)
	return plan
}

func (fixture *artifactCollectionFixture) begin(t *testing.T, plan domain.ExecutionArtifactPlan, position int) domain.ExecutionArtifactScopeRef {
	t.Helper()
	scope, err := fixture.repo.BeginExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, domain.ExecutionArtifactScopeRequest{PlanDigest: plan.Digest, Position: position})
	requireEvidenceError(t, err, nil)
	return domain.ExecutionArtifactScopeRef{PlanDigest: plan.Digest, ScopeKey: scope.Key()}
}

func (fixture *artifactCollectionFixture) receipt(t *testing.T) domain.ExecutionEvidenceFact {
	t.Helper()
	evidence := readEvidence(t, fixture.repo, fixture.buildCompletionFixture, fixture.claim.JobID)
	return evidence.Facts[(domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceArtifactCollect}).Key()]
}

func artifactSeal(ref domain.ExecutionArtifactScopeRef, entries ...domain.ExecutionArtifactEntry) domain.ExecutionArtifactSeal {
	digest := domain.NewExecutionArtifactDigest("entries")
	for _, entry := range entries {
		domain.AppendExecutionArtifactEntry(digest, entry)
	}
	return domain.ExecutionArtifactSeal{ExecutionArtifactScopeRef: ref, ExecutionArtifactSummary: domain.ExecutionArtifactSummary{
		Count: int64(len(entries)), Digest: domain.ExecutionArtifactDigestHex(digest)}}
}

func (fixture *artifactCollectionFixture) upload(ref domain.ExecutionArtifactScopeRef, ordinal int64, path string) (domain.ExecutionArtifactUpload, domain.BuildArtifact) {
	entry := domain.ExecutionArtifactEntry{Ordinal: ordinal, LogicalPath: path, Checksum: strings.Repeat("a", 64), Size: 5}
	return domain.ExecutionArtifactUpload{ExecutionArtifactScopeRef: ref, ExecutionArtifactEntry: entry}, domain.BuildArtifact{
		ID: uuid.NewString(), BuildID: fixture.buildID, LogicalPath: path, StorageKey: "verified-blob", SizeBytes: entry.Size, ChecksumSHA256: &entry.Checksum, CreatedAt: time.Now().UTC(),
	}
}

func TestExecutionAttemptEvidenceArtifactCollectionScopeLimit_Postgres(t *testing.T) {
	fixture := newArtifactCollectionFixture(t, 0)
	requireEvidenceError(t, fixture.repo.RecordEvidence(fixture.ctx, fixture.ready), nil)
	digest := strings.Repeat("a", 64)
	scope := domain.ExecutionArtifactScope{
		ExecutionArtifactScopeRequest: domain.ExecutionArtifactScopeRequest{PlanDigest: digest, Position: 1},
		ExecutionArtifactDefinition:   domain.ExecutionArtifactDefinition{Patterns: []string{"<"}},
		Seal:                          &domain.ExecutionArtifactSummary{Count: math.MaxInt64, Digest: digest},
	}
	encoded, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	pattern := "<" + strings.Repeat("a", domain.MaxExecutionArtifactScopeBytes-len(encoded)-1)
	planWithPattern := func(pattern string) repository.ExecutionArtifactPlanner {
		return func(domain.Build, domain.ExecutionJob, []domain.BuildStep, bool) ([]domain.ExecutionArtifactDefinition, error) {
			return []domain.ExecutionArtifactDefinition{{StepID: fixture.steps[0], Patterns: []string{"out"}}, {Patterns: []string{pattern}}}, nil
		}
	}
	_, freezeErr := fixture.repo.FreezeExecutionArtifactPlan(fixture.ctx, fixture.claim, fixture.workload, planWithPattern(pattern+"a"))
	requireEvidenceError(t, freezeErr, repository.ErrExecutionArtifactScopeTooLarge)
	assertLocalRecoveryCount(t, fixture.db, fixture.ctx, `SELECT (SELECT count(*) FROM execution_artifact_plans)+(SELECT count(*) FROM execution_artifact_scopes)`, 0)
	if fixture.receipt(t).Kind != "" {
		t.Fatal("oversized plan left a receipt")
	}
	plan, retryErr := fixture.repo.FreezeExecutionArtifactPlan(fixture.ctx, fixture.claim, fixture.workload, planWithPattern(pattern))
	requireEvidenceError(t, retryErr, nil)
	admitted, admitErr := fixture.repo.BeginExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, domain.ExecutionArtifactScopeRequest{PlanDigest: plan.Digest, Position: 1})
	requireEvidenceError(t, admitErr, nil)
	if len(admitted.Patterns) != 1 || admitted.Patterns[0] != pattern {
		t.Fatal("scope at the wire limit did not round-trip")
	}
}

func TestExecutionAttemptEvidenceArtifactCollectionPlanning_Postgres(t *testing.T) {
	t.Run("failed command snapshot and zero outputs", func(t *testing.T) {
		fixture := newArtifactCollectionFixture(t, 17)
		fixture.exec(t, `UPDATE builds SET pipeline_config_yaml='persisted plan' WHERE id=$1`, fixture.buildID)
		fixture.exec(t, `UPDATE build_steps SET artifact_paths='["out"]',working_dir='nested' WHERE id=$1`, fixture.steps[0])
		definition := domain.ExecutionArtifactDefinition{StepID: fixture.steps[0], Patterns: []string{"nested/out"}, Declarations: []domain.ArtifactDeclaration{{Path: "nested/out", Name: "output"}}}
		planner := func(build domain.Build, job domain.ExecutionJob, steps []domain.BuildStep, success bool) ([]domain.ExecutionArtifactDefinition, error) {
			if build.PipelineConfigYAML == nil || *build.PipelineConfigYAML != "persisted plan" || job.ID != fixture.claim.JobID || job.StepIndex != 0 || success ||
				len(steps) != 2 || steps[0].ID != fixture.steps[0] || steps[0].WorkingDir != "nested" || len(steps[0].ArtifactPaths) != 1 {
				t.Fatalf("unexpected planner inputs: %v %v %v %v", build.PipelineConfigYAML, job.ID, steps, success)
			}
			return []domain.ExecutionArtifactDefinition{definition, {Patterns: []string{"out"}}}, nil
		}
		_, earlyErr := fixture.repo.FreezeExecutionArtifactPlan(fixture.ctx, fixture.claim, fixture.workload, planner)
		requireEvidenceError(t, earlyErr, repository.ErrExecutionEvidencePrerequisite)
		requireEvidenceError(t, fixture.repo.RecordEvidence(fixture.ctx, fixture.ready), nil)
		plan, err := fixture.repo.FreezeExecutionArtifactPlan(fixture.ctx, fixture.claim, fixture.workload, planner)
		requireEvidenceError(t, err, nil)
		fixture.exec(t, `UPDATE build_steps SET artifact_paths='["different"]' WHERE id=$1`, fixture.steps[0])
		replay, replayErr := fixture.repo.FreezeExecutionArtifactPlan(fixture.ctx, fixture.claim, fixture.workload, nil)
		requireEvidenceError(t, replayErr, nil)
		if replay != plan || plan.ScopeCount != 2 {
			t.Fatalf("plan changed: %+v %+v", plan, replay)
		}
		scope, scopeErr := fixture.repo.BeginExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, domain.ExecutionArtifactScopeRequest{PlanDigest: plan.Digest, Position: 0})
		requireEvidenceError(t, scopeErr, nil)
		if scope.Patterns[0] != "nested/out" || scope.Declarations[0].Name != "output" {
			t.Fatalf("definition was not frozen: %+v", scope)
		}
		first := artifactSeal(fixture.begin(t, plan, 0))
		requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, first), nil)
		if fixture.receipt(t).Kind != "" {
			t.Fatal("partial seal produced an aggregate")
		}
		last := artifactSeal(fixture.begin(t, plan, 1))
		fixture.exec(t, `CREATE FUNCTION refuse_artifact_aggregate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			RAISE EXCEPTION 'forced aggregate failure'; END $$`)
		fixture.exec(t, `CREATE TRIGGER refuse_artifact_aggregate BEFORE UPDATE OF facts ON execution_attempt_evidence FOR EACH ROW EXECUTE FUNCTION refuse_artifact_aggregate()`)
		if sealErr := fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, last); sealErr == nil || !strings.Contains(sealErr.Error(), "forced aggregate failure") {
			t.Fatalf("aggregate fault was not exercised: %v", sealErr)
		}
		assertLocalRecoveryCount(t, fixture.db, fixture.ctx, `SELECT count(*) FROM execution_artifact_scopes WHERE sealed_count IS NOT NULL`, 1)
		if fixture.receipt(t).Kind != "" {
			t.Fatal("failed aggregate transaction left a receipt")
		}
		fixture.exec(t, `DROP TRIGGER refuse_artifact_aggregate ON execution_attempt_evidence`)
		requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, last), nil)
		receipt := fixture.receipt(t)
		if !receipt.Valid() || receipt.Outcome != domain.EvidenceNoOutputs || receipt.InputDigest != plan.Digest {
			t.Fatalf("invalid zero-output aggregate: %+v", receipt)
		}
		requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, last), nil)
		last.Count++
		requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, last), repository.ErrExecutionEvidenceConflict)
		forged := fixture.ready
		forged.Producer, forged.Fact = repository.ExecutionEvidenceProducer(domain.EvidenceArtifactCollect), receipt
		requireEvidenceError(t, fixture.repo.RecordEvidence(fixture.ctx, forged), repository.ErrExecutionEvidenceInvalid)
		if evidence := readEvidence(t, fixture.repo, fixture.buildCompletionFixture, fixture.claim.JobID); *evidence.CommandTerminal().ExitCode != 17 || fixture.receipt(t) != receipt {
			t.Fatal("collection changed the accepted command or aggregate")
		}
	})
	t.Run("empty plan", func(t *testing.T) {
		fixture := newArtifactCollectionFixture(t, 0)
		plan := fixture.freeze(t)
		receipt := fixture.receipt(t)
		if plan.ScopeCount != 0 || !receipt.Valid() || receipt.Outcome != domain.EvidenceSkipped || receipt.SkipReason != domain.EvidenceNotDue {
			t.Fatalf("empty plan and receipt: %+v %+v", plan, receipt)
		}
	})
	t.Run("failed scan", func(t *testing.T) {
		fixture := newArtifactCollectionFixture(t, 23)
		plan := fixture.freeze(t, domain.ExecutionArtifactDefinition{Patterns: []string{"out"}})
		ref := fixture.begin(t, plan, 0)
		requireEvidenceError(t, fixture.repo.FailExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, ref), nil)
		requireEvidenceError(t, fixture.repo.FailExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, ref), nil)
		requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, artifactSeal(ref)), repository.ErrExecutionEvidenceConflict)
		if evidence := readEvidence(t, fixture.repo, fixture.buildCompletionFixture, fixture.claim.JobID); *evidence.CommandTerminal().ExitCode != 23 || fixture.receipt(t).Kind != "" {
			t.Fatal("failed scan changed the command or established completeness")
		}
	})
}

func TestExecutionAttemptEvidenceArtifactCollectionPublication_Postgres(t *testing.T) {
	fixture := newArtifactCollectionFixture(t, 0)
	plan := fixture.freeze(t, domain.ExecutionArtifactDefinition{StepID: fixture.steps[0], Patterns: []string{"*"}}, domain.ExecutionArtifactDefinition{Patterns: []string{"*"}})
	ref := fixture.begin(t, plan, 0)
	upload, candidate := fixture.upload(ref, 0, "out")
	seal := artifactSeal(ref, upload.ExecutionArtifactEntry)
	requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, seal), repository.ErrExecutionEvidenceConflict)
	_, _, missing := fixture.repo.ReadExecutionArtifactAdmission(fixture.ctx, fixture.claim, fixture.workload, upload)
	requireEvidenceError(t, missing, repository.ErrExecutionEvidencePrerequisite)
	_, err := fixture.repo.AdmitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, upload)
	requireEvidenceError(t, err, nil)
	_, target, lookupErr := fixture.repo.ReadExecutionArtifactAdmission(fixture.ctx, fixture.claim, fixture.workload, upload)
	requireEvidenceError(t, lookupErr, nil)
	if target.BuildID != fixture.buildID || target.Definition.StepID != ref.ScopeKey {
		t.Fatalf("wrong upload target: %+v", target)
	}
	requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, artifactSeal(ref)), repository.ErrExecutionEvidencePrerequisite)
	for _, conflict := range []domain.ExecutionArtifactUpload{
		{ExecutionArtifactScopeRef: ref, ExecutionArtifactEntry: domain.ExecutionArtifactEntry{Ordinal: 1, LogicalPath: "out", Checksum: upload.Checksum, Size: upload.Size}},
		{ExecutionArtifactScopeRef: ref, ExecutionArtifactEntry: domain.ExecutionArtifactEntry{LogicalPath: "other", Checksum: upload.Checksum, Size: upload.Size}},
		{ExecutionArtifactScopeRef: ref, ExecutionArtifactEntry: domain.ExecutionArtifactEntry{LogicalPath: "out", Checksum: strings.Repeat("b", 64), Size: upload.Size}},
		{ExecutionArtifactScopeRef: domain.ExecutionArtifactScopeRef{ScopeKey: uuid.NewString(), PlanDigest: plan.Digest}, ExecutionArtifactEntry: upload.ExecutionArtifactEntry},
	} {
		_, conflictErr := fixture.repo.AdmitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, conflict)
		requireEvidenceError(t, conflictErr, repository.ErrExecutionEvidenceConflict)
	}
	fixture.exec(t, `INSERT INTO jobs (id,project_id,name,repository_url,enabled,created_at,updated_at,artifact_triggers)
		SELECT $2,project_id::uuid,'artifact-consumer','https://example.invalid',true,now(),now(),
		jsonb_build_array(jsonb_build_object('ProducerJobID',job_id::text,'Path','out')) FROM builds WHERE id=$1`, fixture.buildID, uuid.NewString())
	fixture.exec(t, `CREATE FUNCTION refuse_artifact_association() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NOT EXISTS (SELECT FROM artifact_trigger_deliveries WHERE artifact_id=NEW.artifact_id) THEN RAISE EXCEPTION 'missing test trigger delivery'; END IF;
		RAISE EXCEPTION 'forced association failure'; END $$`)
	fixture.exec(t, `CREATE TRIGGER refuse_artifact_association BEFORE UPDATE ON execution_artifact_uploads FOR EACH ROW EXECUTE FUNCTION refuse_artifact_association()`)
	_, rollbackErr := fixture.repo.CommitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, upload, candidate)
	if rollbackErr == nil || !strings.Contains(rollbackErr.Error(), "forced association failure") {
		t.Fatalf("association fault was not exercised: %v", rollbackErr)
	}
	fixture.exec(t, `DROP TRIGGER refuse_artifact_association ON execution_artifact_uploads`)
	assertLocalRecoveryCount(t, fixture.db, fixture.ctx, `SELECT (SELECT count(*) FROM build_artifacts)+(SELECT count(*) FROM artifact_trigger_deliveries)+(SELECT count(*) FROM artifact_packages)+(SELECT count(*) FROM execution_artifact_uploads WHERE artifact_id IS NOT NULL)`, 0)
	var acknowledgments [2]domain.ExecutionArtifactAck
	results := make(chan error, len(acknowledgments))
	for index := range acknowledgments {
		go func() {
			input := candidate
			input.ID = uuid.NewString()
			ack, publishErr := fixture.repo.CommitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, upload, input)
			acknowledgments[index] = ack
			results <- publishErr
		}()
	}
	for range acknowledgments {
		requireEvidenceError(t, <-results, nil)
	}
	ack, ackErr := fixture.repo.ReadExecutionArtifactAck(fixture.ctx, fixture.claim, fixture.workload, upload)
	requireEvidenceError(t, ackErr, nil)
	if ack != acknowledgments[0] || ack != acknowledgments[1] || ack.ArtifactID == "" {
		t.Fatalf("replayed acknowledgment differs: %+v %+v", ack, acknowledgments)
	}
	requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, seal), nil)
	buildRef := fixture.begin(t, plan, 1)
	buildUpload, reuse := fixture.upload(buildRef, 0, "out")
	_, admitErr := fixture.repo.AdmitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, buildUpload)
	requireEvidenceError(t, admitErr, nil)
	reuse.Name = "must not overwrite the step artifact"
	reused, reuseErr := fixture.repo.CommitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, buildUpload, reuse)
	requireEvidenceError(t, reuseErr, nil)
	if reused.ArtifactID != ack.ArtifactID {
		t.Fatalf("build scope did not reuse verified step artifact: %+v", reused)
	}
	requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, artifactSeal(buildRef, buildUpload.ExecutionArtifactEntry)), nil)
	assertLocalRecoveryCount(t, fixture.db, fixture.ctx, `SELECT count(*) FROM build_artifacts WHERE artifact_name IS NULL`, 1)
	assertLocalRecoveryCount(t, fixture.db, fixture.ctx, `SELECT count(*) FROM artifact_trigger_deliveries`, 1)
	receipt := fixture.receipt(t)
	if receipt.Outcome != domain.EvidenceSucceeded {
		t.Fatal("sealed uploads did not produce success")
	}
	fixture.exec(t, `DELETE FROM build_artifacts WHERE id=$1`, ack.ArtifactID)
	afterDelete, readErr := fixture.repo.ReadExecutionArtifactAck(fixture.ctx, fixture.claim, fixture.workload, upload)
	requireEvidenceError(t, readErr, nil)
	if afterDelete != ack || fixture.receipt(t) != receipt {
		t.Fatal("artifact deletion changed historical collection evidence")
	}
	requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, seal), nil)
	fixture.exec(t, `DELETE FROM builds WHERE id=$1`, fixture.buildID)
	assertLocalRecoveryCount(t, fixture.db, fixture.ctx, `SELECT (SELECT count(*) FROM execution_artifact_plans)+(SELECT count(*) FROM execution_artifact_scopes)+(SELECT count(*) FROM execution_artifact_uploads)`, 0)
}

func TestExecutionAttemptEvidenceArtifactCollectionFences_Postgres(t *testing.T) {
	for _, action := range []string{"interrupt", "cancel", "rotate"} {
		t.Run(action, func(t *testing.T) {
			fixture := newArtifactCollectionFixture(t, 0)
			plan := fixture.freeze(t, domain.ExecutionArtifactDefinition{Patterns: []string{"*"}}, domain.ExecutionArtifactDefinition{StepID: fixture.steps[0], Patterns: []string{"*"}})
			ref := fixture.begin(t, plan, 0)
			prior, priorArtifact := fixture.upload(ref, 0, "prior")
			upload, candidate := fixture.upload(ref, 1, "out")
			for _, input := range []domain.ExecutionArtifactUpload{prior, upload} {
				_, admitErr := fixture.repo.AdmitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, input)
				requireEvidenceError(t, admitErr, nil)
			}
			oldAck, oldErr := fixture.repo.CommitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, prior, priorArtifact)
			requireEvidenceError(t, oldErr, nil)
			gate, blocker := fixture.lockBuild(t)
			defer func() { _ = gate.Rollback() }()
			publication, sealing := make(chan error, 1), make(chan error, 1)
			seal := artifactSeal(ref, prior.ExecutionArtifactEntry, upload.ExecutionArtifactEntry)
			go func() {
				sealing <- fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, seal)
			}()
			fixture.waitBuildWaiters(t, blocker, 1)
			go func() {
				_, commitErr := fixture.repo.CommitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, upload, candidate)
				publication <- commitErr
			}()
			fixture.waitBuildWaiters(t, blocker, 2)
			current := fixture.claim
			var want error
			switch action {
			case "interrupt":
				requireEvidenceError(t, insertExecutionEvidenceFact(fixture.ctx, gate, fixture.claim.JobID, domain.ExecutionEvidenceFact{Kind: domain.EvidenceRuntimeInterrupted, ObservedAt: time.Now().UTC()}), nil)
			case "cancel":
				_, cancelErr := gate.ExecContext(fixture.ctx, `UPDATE builds SET status='canceled' WHERE id=$1`, fixture.buildID)
				requireEvidenceError(t, cancelErr, nil)
				want = repository.ErrExecutionEvidenceInactive
			case "rotate":
				token := uuid.NewString()
				_, rotateErr := gate.ExecContext(fixture.ctx, `UPDATE build_jobs SET claim_token=$2 WHERE id=$1`, fixture.claim.JobID, token)
				requireEvidenceError(t, rotateErr, nil)
				current.ClaimDigest, want = domain.ExecutionJobClaimDigest(token), repository.ErrExecutionLaunchStaleClaim
			}
			requireEvidenceError(t, gate.Commit(), nil)
			requireEvidenceError(t, <-publication, want)
			sealErr := <-sealing
			if action == "interrupt" {
				if sealErr != nil {
					requireEvidenceError(t, sealErr, repository.ErrExecutionEvidencePrerequisite)
				}
				requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, current, fixture.workload, seal), nil)
				_, beginErr := fixture.repo.BeginExecutionArtifactScope(fixture.ctx, current, fixture.workload, domain.ExecutionArtifactScopeRequest{PlanDigest: plan.Digest, Position: 1})
				requireEvidenceError(t, beginErr, repository.ErrExecutionEvidenceInactive)
			} else {
				requireEvidenceError(t, sealErr, want)
			}
			if action == "rotate" {
				ack, replayErr := fixture.repo.ReadExecutionArtifactAck(fixture.ctx, current, fixture.workload, prior)
				requireEvidenceError(t, replayErr, nil)
				if ack != oldAck {
					t.Fatalf("claim rotation changed committed acknowledgment: %+v %+v", ack, oldAck)
				}
				_, newClaimErr := fixture.repo.CommitExecutionArtifactUpload(fixture.ctx, current, fixture.workload, upload, candidate)
				requireEvidenceError(t, newClaimErr, repository.ErrExecutionEvidenceConflict)
				replacement := fixture.workload
				replacement.Binding.PodUID = uuid.NewString()
				_, replacementErr := fixture.repo.ReadExecutionArtifactAck(fixture.ctx, current, replacement, prior)
				requireEvidenceError(t, replacementErr, repository.ErrWorkloadDenied)
			}
			if fixture.receipt(t).Kind != "" {
				t.Fatal("interruption or lost authority manufactured an aggregate")
			}
		})
	}
}

func TestExecutionAttemptEvidenceArtifactCollectionConflicts_Postgres(t *testing.T) {
	fixture := newArtifactCollectionFixture(t, 0)
	plan := fixture.freeze(t, domain.ExecutionArtifactDefinition{Patterns: []string{"*"}})
	ref := fixture.begin(t, plan, 0)
	upload, candidate := fixture.upload(ref, 1, "out")
	_, notFound := fixture.repo.ReadExecutionArtifactAck(fixture.ctx, fixture.claim, fixture.workload, upload)
	requireEvidenceError(t, notFound, repository.ErrArtifactNotFound)
	_, admitErr := fixture.repo.AdmitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, upload)
	requireEvidenceError(t, admitErr, nil)
	existing := candidate
	existing.ID, existing.SizeBytes = uuid.NewString(), 99
	existing.StepID = &fixture.steps[1]
	_, createErr := NewArtifactRepository(fixture.db).Create(fixture.ctx, existing)
	requireEvidenceError(t, createErr, nil)
	_, conflict := fixture.repo.CommitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, upload, candidate)
	requireEvidenceError(t, conflict, repository.ErrExecutionEvidenceConflict)
	fixture.exec(t, `UPDATE build_artifacts SET size_bytes=$2 WHERE id=$1`, existing.ID, candidate.SizeBytes)
	_, publishErr := fixture.repo.CommitExecutionArtifactUpload(fixture.ctx, fixture.claim, fixture.workload, upload, candidate)
	requireEvidenceError(t, publishErr, nil)
	requireEvidenceError(t, fixture.repo.SealExecutionArtifactScope(fixture.ctx, fixture.claim, fixture.workload, artifactSeal(ref, upload.ExecutionArtifactEntry)), repository.ErrExecutionEvidencePrerequisite)
	var sealed sql.NullInt64
	requireEvidenceError(t, fixture.db.QueryRowContext(fixture.ctx, `SELECT sealed_count FROM execution_artifact_scopes WHERE execution_job_id=$1`, fixture.claim.JobID).Scan(&sealed), nil)
	if sealed.Valid {
		t.Fatal("ordinal gap was sealed")
	}
}

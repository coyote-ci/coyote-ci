package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/logs"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
)

type profilePodEvidence struct {
	identity service.VerifiedWorkloadIdentity
	err      error
}

func TestWorkspacePrepareDiagnosticReplayAndAttempts_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	sink := logs.NewPostgresSink(fixture.db)
	now := time.Now().UTC()
	jobID, token := fixture.jobs[0], fixture.tokens[0]
	const summary = "workspace revision prepare: helper terminated unexpectedly"
	if appendErr := sink.AppendWorkspacePrepareDiagnostic(fixture.ctx, uuid.NewString(), token, summary, now); appendErr != nil {
		t.Fatal(appendErr)
	}
	if appendErr := sink.AppendWorkspacePrepareDiagnostic(fixture.ctx, jobID, "stale-token", summary, now); appendErr != nil {
		t.Fatal(appendErr)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- sink.AppendWorkspacePrepareDiagnostic(fixture.ctx, jobID, token, summary, now) }()
	}
	for range 2 {
		if appendErr := <-results; appendErr != nil {
			t.Fatal(appendErr)
		}
	}
	fixture.exec(t, `UPDATE build_jobs SET status='failed', claim_token=NULL WHERE id=$1`, jobID)
	if appendErr := sink.AppendWorkspacePrepareDiagnostic(fixture.ctx, jobID, token, "late summary", now); appendErr != nil {
		t.Fatal(appendErr)
	}
	retryID, retryToken := uuid.NewString(), uuid.NewString()
	fixture.exec(t, `INSERT INTO build_jobs
		(id, build_id, step_id, step_index, node_id, attempt_number, name, image, working_dir, command_json, source_commit_sha,
		 resolved_spec_json, status, claim_token, claimed_by, claim_expires_at, created_at)
		SELECT $1, build_id, step_id, step_index, node_id, 2, name, image, working_dir, command_json, source_commit_sha,
		 resolved_spec_json, 'running', $2, 'worker', NOW() + INTERVAL '1 hour', NOW() FROM build_jobs WHERE id=$3`, retryID, retryToken, jobID)
	if appendErr := sink.AppendWorkspacePrepareDiagnostic(fixture.ctx, retryID, retryToken, summary, now); appendErr != nil {
		t.Fatal(appendErr)
	}
	chunks, readErr := sink.ListStepLogChunks(fixture.ctx, fixture.buildID, 0, 0, 10)
	if readErr != nil || len(chunks) != 2 {
		t.Fatalf("log history: %+v err=%v", chunks, readErr)
	}
	for index, expected := range []string{"[job=" + jobID + " attempt=1]", "[job=" + retryID + " attempt=2]"} {
		chunk := chunks[index]
		if chunk.Stream != logs.StepLogStreamSystem || chunk.StepID == "" || chunk.BuildID != fixture.buildID || chunk.ChunkText != "workspace-prepare "+expected+" "+summary {
			t.Fatalf("attempt %d: %+v", index+1, chunk)
		}
	}
	tail, _, tailErr := sink.ListStepLogChunksTail(fixture.ctx, fixture.buildID, nil, 10)
	replay, replayErr := sink.ListStepLogChunks(fixture.ctx, fixture.buildID, 0, chunks[0].SequenceNo, 10)
	if tailErr != nil || replayErr != nil || len(tail) != 2 || len(replay) != 1 || replay[0].SequenceNo != chunks[1].SequenceNo {
		t.Fatalf("snapshot=%+v err=%v replay=%+v err=%v", tail, tailErr, replay, replayErr)
	}
}

func (p *profilePodEvidence) VerifyWorkspaceHelper(context.Context, string, string, string, domain.WorkspaceHelperRole) (service.VerifiedWorkloadIdentity, error) {
	return p.identity, nil
}
func (p *profilePodEvidence) VerifyPodResources(context.Context, domain.WorkspaceHelperCapability, domain.ExecutionResources) error {
	return p.err
}

func TestProfileMismatchFencesSuccessAndCache_Postgres(t *testing.T) {
	f := newBuildCompletionFixture(t, 1)
	jobs := NewExecutionJobRepository(f.db)
	id := f.jobs[0]
	digest := domain.ExecutionJobClaimDigest(f.tokens[0])
	spec := domain.ExecutionJobSpec{Version: 2, ExecutionKind: domain.ExecutionKindShell, Resources: &domain.ExecutionResources{Profile: "large", CPUMillis: 4000, MemoryMiB: 8192}}
	encoded, err := spec.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE build_jobs SET spec_version=2, spec_digest=$1, resolved_spec_json=$2 WHERE id=$3`, *domain.BuildSpecDigest(encoded), encoded, id)
	identity := &profilePodEvidence{identity: service.VerifiedWorkloadIdentity{Namespace: "ci", PodName: "build", PodUID: "pod", JobUID: "job", ExecutionJobID: id, ClaimDigest: digest}}
	f.exec(t, `UPDATE builds SET pipeline_config_yaml=$1 WHERE id=$2`, "version: 1\nsteps: [{name: sibling, run: echo, resource_profile: large}]", f.buildID)
	f.exec(t, `UPDATE build_jobs SET node_id='node-000' WHERE id=$1`, id)
	caps, err := service.NewWorkspaceHelperCapabilityService(jobs, NewBuildRepository(f.db), identity, strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	request := domain.WorkspaceHelperCapability{ExecutionJobID: id, PodUID: "pod", Role: domain.WorkspaceHelperRoleCacheSave}
	if _, verifyErr := jobs.VerifyWorkload(f.ctx, id, repository.WorkloadBinding{Namespace: "ci", JobUID: "job", PodUID: "pod"}, digest); verifyErr != nil {
		t.Fatal(verifyErr)
	}
	var registered bool
	if lookupErr := f.db.QueryRowContext(f.ctx, `SELECT EXISTS(SELECT 1 FROM execution_workload_bindings WHERE execution_job_id=$1)`, id).Scan(&registered); lookupErr != nil || registered {
		t.Fatal("controller registered helper", registered, lookupErr)
	}
	token, _, err := caps.Exchange(f.ctx, "projected", request)
	if err != nil {
		t.Fatal(err)
	}
	cache := NewCacheEntryRepository(f.db)
	f.exec(t, `UPDATE build_jobs SET spec_version=1, resolved_spec_json='{}' WHERE id=$1`, id)
	if _, authErr := caps.Authorize(f.ctx, token, id, "pod", request.Role); !errors.Is(authErr, service.ErrWorkspaceHelperUnauthorized) {
		t.Fatal(authErr)
	}
	if _, _, issueErr := caps.Exchange(f.ctx, "projected", request); !errors.Is(issueErr, service.ErrWorkspaceHelperUnauthorized) {
		t.Fatal(issueErr)
	}
	f.exec(t, `UPDATE build_jobs SET spec_version=2, resolved_spec_json=$1 WHERE id=$2`, encoded, id)
	var parent, step string
	if lookupErr := f.db.QueryRowContext(f.ctx, `SELECT b.job_id, j.step_id FROM build_jobs j JOIN builds b ON b.id=j.build_id WHERE j.id=$1`, id).Scan(&parent, &step); lookupErr != nil {
		t.Fatal(lookupErr)
	}
	claim, acquired, err := cache.TryAcquirePublishClaim(f.ctx, parent, "go", "profile-test", id, time.Now(), time.Minute)
	if err != nil || !acquired {
		t.Fatal(acquired, err)
	}
	identity.err = service.ErrResourceEvidenceUnavailable
	if _, authErr := caps.Authorize(f.ctx, token, id, "pod", request.Role); !errors.Is(authErr, service.ErrResourceEvidenceUnavailable) {
		t.Fatal(authErr)
	}
	identity.err = service.ErrResourceMismatch
	if _, authErr := caps.Authorize(f.ctx, token, id, "pod", request.Role); !errors.Is(authErr, service.ErrResourceMismatch) {
		t.Fatal(authErr)
	}
	timing, readErr := jobs.GetJobTiming(f.ctx, id)
	if readErr != nil || timing == nil || timing.CleanupTarget == nil || timing.CleanupTarget.JobUID != "job" || timing.CleanupTarget.LaunchDigest != digest {
		t.Fatalf("missing durable helper cleanup target: %+v, %v", timing, readErr)
	}
	identity.err = nil
	if _, _, issueErr := caps.Exchange(f.ctx, "projected", request); !errors.Is(issueErr, service.ErrWorkspaceHelperUnauthorized) {
		t.Fatal(issueErr)
	}
	if _, authErr := caps.Authorize(f.ctx, token, id, "pod", request.Role); !errors.Is(authErr, service.ErrWorkspaceHelperUnauthorized) {
		t.Fatal(authErr)
	}
	if result := f.complete(0, domain.BuildStepStatusSuccess, true, f.tokens[0]); result.err != nil || result.outcome != repository.StepCompletionDuplicateTerminal {
		t.Fatal(result)
	}
	f.assertStates(t, domain.BuildStatusFailed, []domain.BuildStepStatus{domain.BuildStepStatusFailed})
	input := repository.CacheEntryUpsertInput{ExecutionID: id, ExecutionClaimDigest: digest, CreatedByBuildID: f.buildID, CreatedByStepID: step}
	if _, publishErr := cache.CompletePublishClaim(f.ctx, claim, input, time.Now()); !errors.Is(publishErr, repository.ErrWorkloadDenied) {
		t.Fatal(publishErr)
	}
	if _, ready, lookupErr := cache.FindReadyByKey(f.ctx, parent, "go", "profile-test"); ready || lookupErr != nil {
		t.Fatal(ready, lookupErr)
	}
}

func TestProfilePlanAdmission_Postgres(t *testing.T) {
	f := newBuildCompletionFixture(t, 0)
	var project, parent string
	if lookupErr := f.db.QueryRowContext(f.ctx, `SELECT project_id,job_id FROM builds WHERE id=$1`, f.buildID).Scan(&project, &parent); lookupErr != nil {
		t.Fatal(lookupErr)
	}
	f.exec(t, `UPDATE jobs SET next_build_number=2 WHERE id=$1`, parent)
	builds, jobs, outputs := NewBuildRepository(f.db), NewExecutionJobRepository(f.db), NewExecutionJobOutputRepository(f.db)
	catalog := config.ExecutionProfiles{"large": {CPUMillis: 4000, MemoryMiB: 8192, ProjectIDs: []string{project}}}
	svc := buildsvc.NewBuildServiceFromConfig(builds, nil, nil, buildsvc.BuildServiceConfig{ExecutionBackend: "kubernetes", ResourceProfiles: catalog, ExecutionJobRepo: jobs, ExecutionOutputRepo: outputs})
	input := buildsvc.CreatePipelineBuildInput{ProjectID: project, JobID: &parent, PipelineYAML: "version: 1\npipeline:\n  name: compile\nsteps:\n  - name: compile\n    resource_profile: large\n    run: make\n"}
	build, err := svc.CreateBuildFromPipeline(f.ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	createdID := build.ID
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM builds WHERE id=$1`, createdID) })
	planned, err := jobs.GetJobsByBuildID(f.ctx, build.ID)
	if err != nil || len(planned) != 1 {
		t.Fatal(len(planned), err)
	}
	allocation, err := planned[0].ResourceSnapshot()
	if err != nil || allocation == nil || allocation.CPUMillis != 4000 {
		t.Fatal(allocation, err)
	}
	steps, err := builds.GetStepsByBuildID(f.ctx, build.ID)
	if err != nil || len(steps) != 1 {
		t.Fatal(steps, err)
	}
	build.ID, build.BuildNumber = uuid.NewString(), 0
	steps[0].ID, steps[0].BuildID = uuid.NewString(), build.ID
	planned[0].ID, planned[0].StepID, planned[0].BuildID = uuid.NewString(), steps[0].ID, build.ID
	badOutput := domain.ExecutionJobOutput{ID: uuid.NewString(), BuildID: build.ID, JobID: uuid.NewString()}
	if _, failErr := builds.CreateQueuedPlan(f.ctx, build, steps, planned, []domain.ExecutionJobOutput{badOutput}); failErr == nil || !strings.Contains(failErr.Error(), "foreign key") {
		t.Fatalf("expected output parent failure, got %v", failErr)
	}
	var residual int
	if lookupErr := f.db.QueryRowContext(f.ctx, `SELECT (SELECT count(*) FROM builds WHERE id=$1)+(SELECT count(*) FROM build_steps WHERE build_id=$1)+(SELECT count(*) FROM build_jobs WHERE build_id=$1)`, build.ID).Scan(&residual); lookupErr != nil || residual != 0 {
		t.Fatal(residual, lookupErr)
	}
}

func TestBuildCompletionConcurrentSiblings_Postgres(t *testing.T) {
	for _, modes := range []struct {
		name   string
		atomic [2]bool
	}{
		{"atomic", [2]bool{true, true}},
		{"legacy", [2]bool{false, false}},
		{"mixed", [2]bool{true, false}},
	} {
		for _, statuses := range [][2]domain.BuildStepStatus{
			{domain.BuildStepStatusFailed, domain.BuildStepStatusFailed},
			{domain.BuildStepStatusSuccess, domain.BuildStepStatusFailed},
			{domain.BuildStepStatusSuccess, domain.BuildStepStatusSuccess},
		} {
			t.Run(fmt.Sprintf("%s/%s-%s", modes.name, statuses[0], statuses[1]), func(t *testing.T) {
				fixture := newBuildCompletionFixture(t, 2)
				for index, atomic := range modes.atomic {
					if !atomic {
						fixture.exec(t, `DELETE FROM build_jobs WHERE id = $1`, fixture.jobs[index])
					}
				}
				gate, blocker := fixture.lockBuild(t)
				results := make(chan buildCompletionCall, 2)
				for index := range statuses {
					go func() {
						results <- fixture.complete(index, statuses[index], modes.atomic[index], fixture.tokens[index])
					}()
				}
				fixture.waitBuildWaiters(t, blocker, 2)
				if releaseErr := gate.Commit(); releaseErr != nil {
					t.Fatal(releaseErr)
				}
				successOwners := 0
				for range statuses {
					result := <-results
					if result.err != nil || result.outcome != repository.StepCompletionCompleted {
						t.Fatalf("completion outcome=%s err=%v", result.outcome, result.err)
					}
					if result.step.BuildBecameSuccessful {
						successOwners++
					}
				}
				wantBuild := domain.BuildStatusFailed
				wantOwners := 0
				if statuses[0] == domain.BuildStepStatusSuccess && statuses[1] == domain.BuildStepStatusSuccess {
					wantBuild = domain.BuildStatusSuccess
					wantOwners = 1
				}
				fixture.assertStates(t, wantBuild, statuses[:])
				if successOwners != wantOwners {
					t.Fatalf("success transition owners=%d, want %d", successOwners, wantOwners)
				}
				for index, atomic := range modes.atomic {
					if atomic {
						job, lookupErr := NewExecutionJobRepository(fixture.db).GetJobByID(fixture.ctx, fixture.jobs[index])
						if lookupErr != nil || string(job.Status) != string(statuses[index]) || job.ClaimToken != nil {
							t.Fatalf("job %d status=%s token=%v err=%v", index, job.Status, job.ClaimToken, lookupErr)
						}
					}
				}
			})
		}
	}
}

func TestBuildCompletionCancellationRace_Postgres(t *testing.T) {
	for _, atomic := range []bool{true, false} {
		for _, status := range []domain.BuildStepStatus{domain.BuildStepStatusSuccess, domain.BuildStepStatusFailed} {
			for _, cancelFirst := range []bool{true, false} {
				for _, siblings := range []int{1, 2} {
					t.Run(fmt.Sprintf("atomic=%t/%s/cancel-first=%t/steps=%d", atomic, status, cancelFirst, siblings), func(t *testing.T) {
						fixture := newBuildCompletionFixture(t, siblings)
						if !atomic {
							fixture.exec(t, `DELETE FROM build_jobs WHERE id = $1`, fixture.jobs[0])
						}
						gate, blocker := fixture.lockBuild(t)
						completed := make(chan buildCompletionCall, 1)
						canceled := make(chan error, 1)
						complete := func() { completed <- fixture.complete(0, status, atomic, fixture.tokens[0]) }
						cancel := func() {
							_, _, cancelErr := NewBuildRepository(fixture.db).CancelBuild(fixture.ctx, fixture.buildID, "operator canceled", time.Now().UTC())
							canceled <- cancelErr
						}
						first, second := complete, cancel
						if cancelFirst {
							first, second = cancel, complete
						}
						go first()
						fixture.waitBuildWaiters(t, blocker, 1)
						go second()
						fixture.waitBuildWaiters(t, blocker, 2)
						if releaseErr := gate.Commit(); releaseErr != nil {
							t.Fatal(releaseErr)
						}
						result, cancelErr := <-completed, <-canceled
						wantOutcome := repository.StepCompletionCompleted
						wantBuild := domain.BuildStatusCanceled
						wantSteps := make([]domain.BuildStepStatus, siblings)
						for index := range wantSteps {
							wantSteps[index] = domain.BuildStepStatusCanceled
						}
						if cancelFirst {
							wantOutcome = repository.StepCompletionDuplicateTerminal
						} else {
							wantSteps[0] = status
							if siblings == 1 {
								wantBuild = domain.BuildStatus(status)
								if !errors.Is(cancelErr, repository.ErrInvalidBuildStatusTransition) {
									t.Fatalf("cancel terminal build: %v", cancelErr)
								}
								cancelErr = nil
							}
						}
						if result.err != nil || result.outcome != wantOutcome || cancelErr != nil {
							t.Fatalf("completion=%s err=%v cancellation=%v", result.outcome, result.err, cancelErr)
						}
						fixture.assertStates(t, wantBuild, wantSteps)
						if !atomic {
							return
						}
						job, getErr := NewExecutionJobRepository(fixture.db).GetJobByID(fixture.ctx, fixture.jobs[0])
						if getErr != nil {
							t.Fatal(getErr)
						}
						if atomic && !cancelFirst && status == domain.BuildStepStatusFailed {
							if job.Diagnostic == nil || job.Diagnostic.Code != domain.DiagnosticCommandFailed || job.Diagnostic.ExitCode == nil || *job.Diagnostic.ExitCode != 1 {
								t.Fatalf("unexpected persisted diagnostic: %+v", job.Diagnostic)
							}
						} else if job.Diagnostic != nil {
							t.Fatalf("unexpected diagnostic without completed failed attempt: %+v", job.Diagnostic)
						}
					})
				}
			}
		}
	}
}

func TestBuildCompletionClaimsAndDuplicates_Postgres(t *testing.T) {
	for _, atomic := range []bool{true, false} {
		for _, status := range []domain.BuildStepStatus{domain.BuildStepStatusSuccess, domain.BuildStepStatusFailed} {
			for _, claimCase := range []string{"wrong-token", "expired", "duplicate"} {
				t.Run(fmt.Sprintf("atomic=%t/%s/%s", atomic, status, claimCase), func(t *testing.T) {
					fixture := newBuildCompletionFixture(t, 1)
					if claimCase == "expired" {
						fixture.exec(t, `UPDATE build_jobs SET claim_expires_at = NOW() - INTERVAL '1 minute' WHERE build_id = $1`, fixture.buildID)
						fixture.exec(t, `UPDATE build_steps SET lease_expires_at = NOW() - INTERVAL '1 minute' WHERE build_id = $1`, fixture.buildID)
					}
					if claimCase == "duplicate" {
						first := fixture.complete(0, status, atomic, fixture.tokens[0])
						if first.err != nil || first.outcome != repository.StepCompletionCompleted {
							t.Fatalf("initial completion: %+v", first)
						}
					}
					before := fixture.snapshot(t)
					token := fixture.tokens[0]
					if claimCase != "expired" {
						token = "obsolete-token"
					}
					result := fixture.complete(0, status, atomic, token)
					wantOutcome := repository.StepCompletionStaleClaim
					if claimCase == "duplicate" {
						wantOutcome = repository.StepCompletionDuplicateTerminal
					} else if claimCase == "expired" && !atomic {
						wantOutcome = repository.StepCompletionCompleted
					}
					if result.err != nil || result.outcome != wantOutcome || result.step.BuildBecameSuccessful && wantOutcome != repository.StepCompletionCompleted {
						t.Fatalf("completion=%+v, want %s", result, wantOutcome)
					}
					if wantOutcome != repository.StepCompletionCompleted && fixture.snapshot(t) != before {
						t.Fatal("stale or duplicate completion mutated persisted state")
					}
				})
			}
		}
	}
}

func TestBuildCompletionConcurrentDuplicate_Postgres(t *testing.T) {
	for _, atomic := range []bool{true, false} {
		for _, status := range []domain.BuildStepStatus{domain.BuildStepStatusSuccess, domain.BuildStepStatusFailed} {
			t.Run(fmt.Sprintf("atomic=%t/%s", atomic, status), func(t *testing.T) {
				fixture := newBuildCompletionFixture(t, 1)
				if !atomic {
					fixture.exec(t, `DELETE FROM build_jobs WHERE build_id = $1`, fixture.buildID)
				}
				gate, blocker := fixture.lockBuild(t)
				results := make(chan buildCompletionCall, 2)
				for range 2 {
					go func() { results <- fixture.complete(0, status, atomic, fixture.tokens[0]) }()
				}
				fixture.waitBuildWaiters(t, blocker, 2)
				if releaseErr := gate.Commit(); releaseErr != nil {
					t.Fatal(releaseErr)
				}
				outcomes := map[repository.StepCompletionOutcome]int{}
				for range 2 {
					result := <-results
					if result.err != nil {
						t.Fatal(result.err)
					}
					outcomes[result.outcome]++
				}
				if outcomes[repository.StepCompletionCompleted] != 1 || outcomes[repository.StepCompletionDuplicateTerminal] != 1 {
					t.Fatalf("concurrent completion outcomes: %v", outcomes)
				}
				fixture.assertStates(t, domain.BuildStatus(status), []domain.BuildStepStatus{status})
			})
		}
	}
}

func TestBuildCompletionClaimChangesWhileWaiting_Postgres(t *testing.T) {
	for _, atomic := range []bool{true, false} {
		for _, status := range []domain.BuildStepStatus{domain.BuildStepStatusSuccess, domain.BuildStepStatusFailed} {
			t.Run(fmt.Sprintf("atomic=%t/%s", atomic, status), func(t *testing.T) {
				fixture := newBuildCompletionFixture(t, 1)
				gate, blocker := fixture.lockBuild(t)
				results := make(chan buildCompletionCall, 1)
				go func() { results <- fixture.complete(0, status, atomic, fixture.tokens[0]) }()
				fixture.waitBuildWaiters(t, blocker, 1)
				if atomic {
					fixture.exec(t, `UPDATE build_jobs SET claim_expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, fixture.jobs[0])
				} else {
					fixture.exec(t, `UPDATE build_steps SET claim_token = 'replacement' WHERE build_id = $1`, fixture.buildID)
				}
				before := fixture.snapshot(t)
				if releaseErr := gate.Commit(); releaseErr != nil {
					t.Fatal(releaseErr)
				}
				result := <-results
				if result.err != nil || result.outcome != repository.StepCompletionStaleClaim || fixture.snapshot(t) != before {
					t.Fatalf("completion did not revalidate claim after lock wait: %+v", result)
				}
			})
		}
	}
}

func TestBuildCompletionPreservesDAGProgress_Postgres(t *testing.T) {
	for _, atomic := range []bool{true, false} {
		for _, blocked := range []bool{true, false} {
			t.Run(fmt.Sprintf("atomic=%t/blocked=%t", atomic, blocked), func(t *testing.T) {
				fixture := newBuildCompletionFixture(t, 3)
				dependencies := "[]"
				if blocked {
					dependencies = `["node-0", "node-1"]`
				}
				fixture.exec(t, `UPDATE build_steps SET status = 'pending', depends_on_node_ids = $2::jsonb,
					claim_token = NULL, claimed_at = NULL, lease_expires_at = NULL, started_at = NULL WHERE build_id = $1 AND step_index = 2`, fixture.buildID, dependencies)
				fixture.exec(t, `UPDATE build_jobs SET status = 'queued', depends_on_node_ids = $2::jsonb,
					claim_token = NULL, claimed_by = NULL, claim_expires_at = NULL, started_at = NULL WHERE id = $1`, fixture.jobs[2], dependencies)
				if !atomic {
					fixture.exec(t, `DELETE FROM build_jobs WHERE build_id = $1`, fixture.buildID)
				}
				first := fixture.complete(0, domain.BuildStepStatusFailed, atomic, fixture.tokens[0])
				if first.err != nil || first.outcome != repository.StepCompletionCompleted {
					t.Fatalf("first completion: %+v", first)
				}
				fixture.assertStates(t, domain.BuildStatusRunning, []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusRunning, domain.BuildStepStatusPending})
				second := fixture.complete(1, domain.BuildStepStatusSuccess, atomic, fixture.tokens[1])
				if second.err != nil || second.outcome != repository.StepCompletionCompleted {
					t.Fatalf("sibling completion: %+v", second)
				}
				wantBuild := domain.BuildStatusRunning
				wantStep := domain.BuildStepStatusPending
				if blocked {
					wantBuild = domain.BuildStatusFailed
					if atomic {
						wantStep = domain.BuildStepStatusCanceled
					}
				}
				fixture.assertStates(t, wantBuild, []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusSuccess, wantStep})
				if atomic && blocked {
					job, getErr := NewExecutionJobRepository(fixture.db).GetJobByID(fixture.ctx, fixture.jobs[2])
					if getErr != nil || job.Status != domain.ExecutionJobStatusCanceled || job.FinishedAt == nil || job.StartedAt != nil || job.FailureKind != nil || job.ErrorMessage == nil {
						t.Fatalf("blocked job was not retired as unrun: status=%s, err=%v", job.Status, getErr)
					}
				}
			})
		}
	}
}

func TestBuildCompletionSerializesSplitAdmission_Postgres(t *testing.T) {
	for _, admitFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("admit-first=%t", admitFirst), func(t *testing.T) {
			fixture := newBuildCompletionFixture(t, 1)
			fixture.makeUnrun(t, 0, `[]`)
			fixture.exec(t, `UPDATE builds SET status = 'preparing' WHERE id = $1`, fixture.buildID)
			jobs := NewExecutionJobRepository(fixture.db)
			builds := NewBuildRepository(fixture.db)
			job, getErr := jobs.GetJobByID(fixture.ctx, fixture.jobs[0])
			if getErr != nil {
				t.Fatal(getErr)
			}
			job.ID, job.AttemptNumber = uuid.NewString(), 2
			gate, blocker := fixture.lockBuild(t)
			admission, terminal := make(chan error, 1), make(chan error, 1)
			admit := func() {
				go func() {
					_, createErr := jobs.CreateJobsForBuild(fixture.ctx, []domain.ExecutionJob{job})
					admission <- createErr
				}()
			}
			fail := func() {
				go func() {
					_, updateErr := builds.UpdateStatus(fixture.ctx, fixture.buildID, domain.BuildStatusFailed, nil)
					terminal <- updateErr
				}()
			}
			if admitFirst {
				admit()
				fixture.waitBuildWaiters(t, blocker, 1)
				fail()
			} else {
				fail()
				fixture.waitBuildWaiters(t, blocker, 1)
				admit()
			}
			fixture.waitBuildWaiters(t, blocker, 2)
			if commitErr := gate.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			if terminalErr := <-terminal; terminalErr != nil {
				t.Fatal(terminalErr)
			}
			admitErr := <-admission
			if (admitFirst && admitErr != nil) || (!admitFirst && !errors.Is(admitErr, repository.ErrInvalidBuildStatusTransition)) {
				t.Fatalf("admit-first=%t, admission error=%v", admitFirst, admitErr)
			}
			fixture.assertStates(t, domain.BuildStatusFailed, []domain.BuildStepStatus{domain.BuildStepStatusCanceled})
			stored, lookupErr := jobs.GetJobsByBuildID(fixture.ctx, fixture.buildID)
			wantCount := 1
			if admitFirst {
				wantCount = 2
			}
			if lookupErr != nil || len(stored) != wantCount {
				t.Fatalf("jobs=%d want %d, err=%v", len(stored), wantCount, lookupErr)
			}
			for _, retired := range stored {
				if retired.Status != domain.ExecutionJobStatusCanceled || retired.StartedAt != nil || retired.FinishedAt == nil || retired.FailureKind != nil {
					t.Fatalf("unexpected retired job: %+v", retired)
				}
			}
			before := fixture.snapshot(t)
			if _, queueErr := builds.QueueBuild(fixture.ctx, fixture.buildID, nil); !errors.Is(queueErr, repository.ErrInvalidBuildStatusTransition) || fixture.snapshot(t) != before {
				t.Fatalf("terminal build was not protected from requeue: %v", queueErr)
			}
		})
	}
}

func TestBuildCompletionRetirementRollbackPreservesHistory_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 3)
	fixture.makeUnrun(t, 2, `[]`)
	fixture.exec(t, `UPDATE build_steps SET node_id = NULL WHERE build_id = $1`, fixture.buildID)
	fixture.exec(t, `UPDATE build_jobs SET node_id = 'node-002' WHERE id = $1`, fixture.jobs[2])
	first := fixture.complete(0, domain.BuildStepStatusSuccess, true, fixture.tokens[0])
	if first.err != nil || first.outcome != repository.StepCompletionCompleted {
		t.Fatalf("initial success: %+v", first)
	}
	fixture.exec(t, `UPDATE build_jobs SET output_refs_json = '[{"Name":"retained","URI":"artifact://retained"}]' WHERE id = $1`, fixture.jobs[0])
	fixture.exec(t, `INSERT INTO build_step_logs (build_id, step_id, step_index, step_name, stream, chunk_text)
		SELECT build_id, id, step_index, name, 'stdout', 'retained' FROM build_steps WHERE build_id = $1 AND step_index = 0`, fixture.buildID)
	packageID := uuid.NewString()
	fixture.exec(t, `INSERT INTO artifact_packages (id, project_id, scope_build_id, logical_path)
		SELECT $2, project_id, id, 'retained' FROM builds WHERE id = $1`, fixture.buildID, packageID)
	fixture.exec(t, `INSERT INTO build_artifacts (id, build_id, step_id, logical_path, storage_key, size_bytes, package_id)
		SELECT $2, build_id, id, 'retained', 'retained', 8, $3 FROM build_steps WHERE build_id = $1 AND step_index = 0`, fixture.buildID, uuid.NewString(), packageID)
	history := func() string {
		var snapshot string
		if lookupErr := fixture.db.QueryRowContext(fixture.ctx, `SELECT jsonb_build_array(
			(SELECT to_jsonb(job) FROM build_jobs job WHERE id = $2),
			(SELECT to_jsonb(step) FROM build_steps step WHERE build_id = $1 AND step_index = 0),
			(SELECT jsonb_agg(log) FROM build_step_logs log WHERE build_id = $1),
			(SELECT jsonb_agg(artifact) FROM build_artifacts artifact WHERE build_id = $1))`, fixture.buildID, fixture.jobs[0]).Scan(&snapshot); lookupErr != nil {
			t.Fatal(lookupErr)
		}
		return snapshot
	}
	before, retained := fixture.snapshot(t), history()
	allowCommit := fixture.injectCommitFailure(t)
	failed := fixture.complete(1, domain.BuildStepStatusFailed, true, fixture.tokens[1])
	if failed.err == nil || !strings.Contains(failed.err.Error(), "injected completion commit failure") || fixture.snapshot(t) != before || history() != retained {
		t.Fatalf("retirement did not roll back cleanly: %+v", failed)
	}
	allowCommit()
	completed := fixture.complete(1, domain.BuildStepStatusFailed, true, fixture.tokens[1])
	if completed.err != nil || completed.outcome != repository.StepCompletionCompleted || history() != retained {
		t.Fatalf("retirement did not preserve existing history: %+v", completed)
	}
	fixture.assertStates(t, domain.BuildStatusFailed, []domain.BuildStepStatus{domain.BuildStepStatusSuccess, domain.BuildStepStatusFailed, domain.BuildStepStatusCanceled})
	after := fixture.snapshot(t)
	duplicate := fixture.complete(1, domain.BuildStepStatusFailed, true, fixture.tokens[1])
	if duplicate.err != nil || duplicate.outcome != repository.StepCompletionDuplicateTerminal || fixture.snapshot(t) != after || history() != retained {
		t.Fatalf("duplicate changed stored results: %+v", duplicate)
	}
}

func TestBuildCompletionAndSchedulerClaimSerialize_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 2)
	fixture.makeUnrun(t, 1, `[]`)
	gate, blocker := fixture.lockBuild(t)
	completed := make(chan buildCompletionCall, 1)
	go func() { completed <- fixture.complete(0, domain.BuildStepStatusFailed, true, fixture.tokens[0]) }()
	fixture.waitBuildWaiters(t, blocker, 1)
	jobs := NewExecutionJobRepository(fixture.db)
	now := time.Now().UTC()
	claim := repository.StepClaim{WorkerID: "worker", ClaimToken: uuid.NewString(), ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour)}
	if _, claimed, claimErr := jobs.ClaimNextRunnableJob(fixture.ctx, claim); claimErr != nil || claimed {
		t.Fatalf("scheduler should skip the locked parent: claimed=%t err=%v", claimed, claimErr)
	}
	if commitErr := gate.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if result := <-completed; result.err != nil || result.outcome != repository.StepCompletionCompleted {
		t.Fatalf("failing completion: %+v", result)
	}
	fixture.assertStates(t, domain.BuildStatusRunning, []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusPending})
	job, claimed, claimErr := jobs.ClaimNextRunnableJob(fixture.ctx, claim)
	if claimErr != nil || !claimed || job.ID != fixture.jobs[1] {
		t.Fatalf("independent job should remain claimable: job=%s claimed=%t err=%v", job.ID, claimed, claimErr)
	}
}

func TestBuildCompletionRetiresDescendantAfterBothSiblingOrders_Postgres(t *testing.T) {
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			fixture := newBuildCompletionFixture(t, 3)
			fixture.makeUnrun(t, 2, `["node-0","node-1"]`)
			statuses := []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusSuccess}
			for _, index := range order {
				result := fixture.complete(index, statuses[index], true, fixture.tokens[index])
				if result.err != nil || result.outcome != repository.StepCompletionCompleted {
					t.Fatalf("complete step %d: %+v", index, result)
				}
			}
			fixture.assertStates(t, domain.BuildStatusFailed, append(statuses, domain.BuildStepStatusCanceled))
		})
	}
}

func TestBuildCompletionReevaluatesAfterExpiredAttemptIsReclaimed_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 3)
	fixture.makeUnrun(t, 2, `["node-0"]`)
	fixture.exec(t, `UPDATE build_jobs SET claim_expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, fixture.jobs[1])
	fixture.exec(t, `UPDATE build_steps SET lease_expires_at = NOW() - INTERVAL '1 minute' WHERE build_id = $1 AND step_index = 1`, fixture.buildID)
	first := fixture.complete(0, domain.BuildStepStatusFailed, true, fixture.tokens[0])
	if first.err != nil || first.outcome != repository.StepCompletionCompleted {
		t.Fatalf("first failure: %+v", first)
	}
	fixture.assertStates(t, domain.BuildStatusRunning, []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusRunning, domain.BuildStepStatusPending})
	before := fixture.snapshot(t)
	stale := fixture.complete(1, domain.BuildStepStatusFailed, true, fixture.tokens[1])
	if stale.err != nil || stale.outcome != repository.StepCompletionStaleClaim || fixture.snapshot(t) != before {
		t.Fatalf("expired report should not change persisted state: %+v", stale)
	}
	now := time.Now().UTC()
	claim := repository.StepClaim{WorkerID: "replacement-worker", ClaimToken: uuid.NewString(), ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour)}
	job, claimed, claimErr := NewExecutionJobRepository(fixture.db).ClaimNextRunnableJob(fixture.ctx, claim)
	if claimErr != nil || !claimed || job.ID != fixture.jobs[1] {
		t.Fatalf("reclaimed job=%s claimed=%t err=%v", job.ID, claimed, claimErr)
	}
	_, mirrored, mirrorErr := NewBuildRepository(fixture.db).ReclaimExpiredStep(fixture.ctx, fixture.buildID, 1, now, claim)
	if mirrorErr != nil || !mirrored {
		t.Fatalf("mirrored=%t err=%v", mirrored, mirrorErr)
	}
	last := fixture.complete(1, domain.BuildStepStatusSuccess, true, claim.ClaimToken)
	if last.err != nil || last.outcome != repository.StepCompletionCompleted {
		t.Fatalf("resolved completion: %+v", last)
	}
	fixture.assertStates(t, domain.BuildStatusFailed, []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusSuccess, domain.BuildStepStatusCanceled})
}

func TestBuildCompletionPreservesAmbiguousExecutionEvidence_Postgres(t *testing.T) {
	for name, evidence := range map[string]string{
		"binding": `INSERT INTO execution_workload_bindings (execution_job_id, namespace, job_uid, pod_uid) VALUES ($1,'proof','job','pod')`,
		"timing":  `INSERT INTO execution_job_timings (execution_job_id, timing_json, updated_at) VALUES ($1,'{}',NOW())`,
		"intent":  `INSERT INTO external_image_builds (execution_job_id, provider, submission_state, target_image_reference, created_at, updated_at) VALUES ($1,'cloud_build','intent','example/image',NOW(),NOW())`,
		"claim":   `UPDATE build_jobs SET claim_token = 'old-claim', claim_expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`,
		"start":   `UPDATE build_jobs SET started_at = NOW() WHERE id = $1`,
		"output":  `UPDATE build_steps SET stdout = 'retained' WHERE id = (SELECT step_id FROM build_jobs WHERE id = $1)`,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newBuildCompletionFixture(t, 2)
			fixture.makeUnrun(t, 1, `["node-0"]`)
			fixture.exec(t, evidence, fixture.jobs[1])
			result := fixture.complete(0, domain.BuildStepStatusFailed, true, fixture.tokens[0])
			if result.err != nil || result.outcome != repository.StepCompletionCompleted {
				t.Fatalf("record failure: %+v", result)
			}
			fixture.assertStates(t, domain.BuildStatusRunning, []domain.BuildStepStatus{domain.BuildStepStatusFailed, domain.BuildStepStatusPending})
			before := fixture.snapshot(t)
			builds := NewBuildRepository(fixture.db)
			if _, failErr := builds.UpdateStatus(fixture.ctx, fixture.buildID, domain.BuildStatusFailed, nil); !errors.Is(failErr, repository.ErrInvalidBuildStatusTransition) || fixture.snapshot(t) != before {
				t.Fatalf("direct failure did not preserve ambiguous state: %v", failErr)
			}
			job, getErr := NewExecutionJobRepository(fixture.db).GetJobByID(fixture.ctx, fixture.jobs[1])
			if getErr != nil || job.Status != domain.ExecutionJobStatusQueued || job.FinishedAt != nil {
				t.Fatalf("ambiguous job was retired: %+v, err=%v", job, getErr)
			}
		})
	}
}

func TestExecutionEvidenceWritersRecheckTerminalJob_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	jobs := NewExecutionJobRepository(fixture.db)
	gate, blocker := fixture.lockBuild(t)
	if _, lockErr := gate.ExecContext(fixture.ctx, `SELECT id FROM build_jobs WHERE id = $1 FOR UPDATE`, fixture.jobs[0]); lockErr != nil {
		t.Fatal(lockErr)
	}
	binding, timing := make(chan error, 1), make(chan repository.StepCompletionOutcome, 1)
	go func() {
		_, bindErr := jobs.BindWorkload(fixture.ctx, fixture.jobs[0], repository.WorkloadBinding{Namespace: "proof", JobUID: "job", PodUID: "pod"}, domain.ExecutionJobClaimDigest(fixture.tokens[0]))
		binding <- bindErr
	}()
	go func() {
		_, outcome, timingErr := jobs.UpdateJobTiming(fixture.ctx, fixture.jobs[0], fixture.tokens[0], domain.ExecutionTiming{})
		if timingErr != nil {
			outcome = repository.StepCompletionInvalidTransition
		}
		timing <- outcome
	}()
	fixture.waitBuildWaiters(t, blocker, 2)
	if _, updateErr := gate.ExecContext(fixture.ctx, `UPDATE build_jobs SET status = 'canceled', claim_token = NULL, claimed_by = NULL, claim_expires_at = NULL, finished_at = NOW() WHERE id = $1`, fixture.jobs[0]); updateErr != nil {
		t.Fatal(updateErr)
	}
	if commitErr := gate.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if bindErr, outcome := <-binding, <-timing; !errors.Is(bindErr, repository.ErrWorkloadDenied) || outcome != repository.StepCompletionDuplicateTerminal {
		t.Fatalf("binding=%v timing=%s", bindErr, outcome)
	}
	var evidence bool
	if checkErr := fixture.db.QueryRowContext(fixture.ctx, `SELECT EXISTS (SELECT 1 FROM execution_workload_bindings WHERE execution_job_id = $1)
		OR EXISTS (SELECT 1 FROM execution_job_timings WHERE execution_job_id = $1)`, fixture.jobs[0]).Scan(&evidence); checkErr != nil || evidence {
		t.Fatalf("unexpected execution evidence=%t, err=%v", evidence, checkErr)
	}
}

func TestBuildCompletionRetirementRechecksConcurrentStepClaim_Postgres(t *testing.T) {
	fixture := newBuildCompletionFixture(t, 1)
	fixture.makeUnrun(t, 0, `[]`)
	fixture.exec(t, `UPDATE builds SET status = 'preparing' WHERE id = $1`, fixture.buildID)
	claimTx, beginErr := fixture.db.BeginTx(fixture.ctx, nil)
	if beginErr != nil {
		t.Fatal(beginErr)
	}
	defer func() { _ = claimTx.Rollback() }()
	var blocker int
	if claimErr := claimTx.QueryRowContext(fixture.ctx, `UPDATE build_steps SET status = 'running', claim_token = 'step-claim',
		claimed_at = NOW(), lease_expires_at = NOW() + INTERVAL '1 hour', started_at = NOW()
		WHERE build_id = $1 AND step_index = 0 AND status = 'pending' RETURNING pg_backend_pid()`, fixture.buildID).Scan(&blocker); claimErr != nil {
		t.Fatal(claimErr)
	}
	result := make(chan error, 1)
	go func() {
		_, statusErr := NewBuildRepository(fixture.db).UpdateStatus(fixture.ctx, fixture.buildID, domain.BuildStatusFailed, nil)
		result <- statusErr
	}()
	fixture.waitBuildWaiters(t, blocker, 1)
	if commitErr := claimTx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if statusErr := <-result; !errors.Is(statusErr, repository.ErrInvalidBuildStatusTransition) {
		t.Fatalf("expected conflicting step claim to prevent retirement, got %v", statusErr)
	}
	fixture.assertStates(t, domain.BuildStatusPreparing, []domain.BuildStepStatus{domain.BuildStepStatusRunning})
	job, getErr := NewExecutionJobRepository(fixture.db).GetJobByID(fixture.ctx, fixture.jobs[0])
	if getErr != nil || job.Status != domain.ExecutionJobStatusQueued || job.FinishedAt != nil {
		t.Fatalf("claimed step's job was modified: %+v, err=%v", job, getErr)
	}
}

func TestBuildCompletionRequiresSuccessfulLatestAttempts_Postgres(t *testing.T) {
	for _, test := range []struct {
		name, first, latest string
		wantSuccess         bool
	}{
		{"failed", "failed", "", false},
		{"canceled", "canceled", "", false},
		{"failed history", "failed", "success", true},
		{"canceled latest", "success", "canceled", false},
		{"unresolved history", "running", "success", false},
	} {
		for _, direct := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/direct=%t", test.name, direct), func(t *testing.T) {
				fixture := newBuildCompletionFixture(t, 2)
				fixture.exec(t, `UPDATE build_steps SET status = 'success', claim_token = NULL, lease_expires_at = NULL, finished_at = NOW()
					WHERE build_id = $1 AND step_index = 0`, fixture.buildID)
				if test.first != "running" {
					fixture.exec(t, `UPDATE build_jobs SET status = $2, finished_at = NOW(), claim_token = NULL, claimed_by = NULL, claim_expires_at = NULL WHERE id = $1`, fixture.jobs[0], test.first)
				}
				if test.latest != "" {
					fixture.exec(t, `INSERT INTO build_jobs
						(id, build_id, step_id, step_index, node_id, name, image, working_dir, command_json, source_commit_sha, resolved_spec_json, status, attempt_number, created_at, finished_at)
						SELECT $2, build_id, step_id, step_index, node_id, name, image, working_dir, command_json, source_commit_sha, resolved_spec_json, $3, 2, NOW(), NOW()
						FROM build_jobs WHERE id = $1`, fixture.jobs[0], uuid.NewString(), test.latest)
				}
				if direct {
					fixture.exec(t, `UPDATE build_steps SET status = 'success', claim_token = NULL, lease_expires_at = NULL, finished_at = NOW()
						WHERE build_id = $1 AND step_index = 1`, fixture.buildID)
					fixture.exec(t, `UPDATE build_jobs SET status = 'success', finished_at = NOW(), claim_token = NULL, claimed_by = NULL, claim_expires_at = NULL WHERE id = $1`, fixture.jobs[1])
					_, updateErr := NewBuildRepository(fixture.db).UpdateStatus(fixture.ctx, fixture.buildID, domain.BuildStatusSuccess, nil)
					if (test.wantSuccess && updateErr != nil) || (!test.wantSuccess && !errors.Is(updateErr, repository.ErrInvalidBuildStatusTransition)) {
						t.Fatalf("direct success=%t, err=%v", test.wantSuccess, updateErr)
					}
				} else {
					result := fixture.complete(1, domain.BuildStepStatusSuccess, true, fixture.tokens[1])
					if result.err != nil || result.outcome != repository.StepCompletionCompleted || result.step.BuildBecameSuccessful != test.wantSuccess {
						t.Fatalf("completion=%+v, want parent success=%t", result, test.wantSuccess)
					}
				}
				wantBuild := domain.BuildStatusRunning
				if test.wantSuccess {
					wantBuild = domain.BuildStatusSuccess
				}
				fixture.assertStates(t, wantBuild, []domain.BuildStepStatus{domain.BuildStepStatusSuccess, domain.BuildStepStatusSuccess})
				job, getErr := NewExecutionJobRepository(fixture.db).GetJobByID(fixture.ctx, fixture.jobs[0])
				if getErr != nil || string(job.Status) != test.first {
					t.Fatalf("historical job status=%s, want %s, err=%v", job.Status, test.first, getErr)
				}
			})
		}
	}
}

func TestExternalImageIntentSerializesWithJobTerminalization_Postgres(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			fixture := newBuildCompletionFixture(t, 1)
			records := NewExternalImageBuildRepository(fixture.db)
			intent := domain.ExternalImageBuild{ExecutionJobID: fixture.jobs[0], Provider: domain.ImageBuildProviderCloudBuild, TargetImageReference: "example/image"}
			if existing {
				if _, createErr := records.CreateIntent(fixture.ctx, intent); createErr != nil {
					t.Fatal(createErr)
				}
			}
			tx, blocker := fixture.lockBuild(t)
			if _, lockErr := tx.ExecContext(fixture.ctx, `SELECT id FROM build_jobs WHERE id = $1 FOR UPDATE`, intent.ExecutionJobID); lockErr != nil {
				t.Fatal(lockErr)
			}
			result := make(chan error, 1)
			go func() {
				_, createErr := records.CreateIntent(fixture.ctx, intent)
				result <- createErr
			}()
			fixture.waitBuildWaiters(t, blocker, 1)
			if _, updateErr := tx.ExecContext(fixture.ctx, `UPDATE build_jobs SET status = 'canceled', finished_at = NOW(), claim_token = NULL, claimed_by = NULL, claim_expires_at = NULL WHERE id = $1`, intent.ExecutionJobID); updateErr != nil {
				t.Fatal(updateErr)
			}
			if commitErr := tx.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			createErr := <-result
			stored, getErr := records.GetByExecutionJobID(fixture.ctx, intent.ExecutionJobID)
			if existing {
				if createErr != nil || getErr != nil || stored.TargetImageReference != intent.TargetImageReference {
					t.Fatalf("existing intent not recovered: %+v, create=%v, get=%v", stored, createErr, getErr)
				}
			} else if !errors.Is(createErr, repository.ErrExternalImageBuildNotFound) || !errors.Is(getErr, repository.ErrExternalImageBuildNotFound) {
				t.Fatalf("unexpected intent after terminalization: create=%v, get=%v", createErr, getErr)
			}
		})
	}
}

func TestBuildCompletionLockErrors_Postgres(t *testing.T) {
	for _, mode := range []string{"legacy", "success", "failure"} {
		for _, missing := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/missing=%t", mode, missing), func(t *testing.T) {
				fixture := newBuildCompletionFixture(t, 1)
				status := domain.BuildStepStatusSuccess
				if mode == "failure" {
					status = domain.BuildStepStatusFailed
				}
				before := fixture.snapshot(t)
				caller := *fixture
				var result buildCompletionCall
				wantErr := repository.ErrBuildNotFound
				if missing {
					caller.buildID = uuid.NewString()
					result = caller.complete(0, status, mode != "legacy", caller.tokens[0])
				} else {
					_, blocker := fixture.lockBuild(t)
					ctx, cancel := context.WithCancel(fixture.ctx)
					defer cancel()
					caller.ctx = ctx
					results := make(chan buildCompletionCall, 1)
					go func() { results <- caller.complete(0, status, mode != "legacy", caller.tokens[0]) }()
					fixture.waitBuildWaiters(t, blocker, 1)
					cancel()
					result = <-results
					wantErr = context.Canceled
				}
				if !errors.Is(result.err, wantErr) || fixture.snapshot(t) != before {
					t.Fatalf("lock failure result=%+v, want %v with no mutation", result, wantErr)
				}
			})
		}
	}
}

func TestBuildCompletionCommitRollback_Postgres(t *testing.T) {
	for _, atomic := range []bool{true, false} {
		for _, status := range []domain.BuildStepStatus{domain.BuildStepStatusSuccess, domain.BuildStepStatusFailed, domain.BuildStepStatusCanceled} {
			t.Run(fmt.Sprintf("atomic=%t/%s", atomic, status), func(t *testing.T) {
				fixture := newBuildCompletionFixture(t, 1)
				if !atomic {
					fixture.exec(t, `DELETE FROM build_jobs WHERE build_id = $1`, fixture.buildID)
				}
				allowCommit := fixture.injectCommitFailure(t)
				before := fixture.snapshot(t)
				var mutationErr error
				if status == domain.BuildStepStatusCanceled {
					_, _, mutationErr = NewBuildRepository(fixture.db).CancelBuild(fixture.ctx, fixture.buildID, "cancel", time.Now().UTC())
				} else {
					mutationErr = fixture.complete(0, status, atomic, fixture.tokens[0]).err
				}
				if mutationErr == nil || !strings.Contains(mutationErr.Error(), "injected completion commit failure") {
					t.Fatalf("expected deferred commit failure, got %v", mutationErr)
				}
				if fixture.snapshot(t) != before {
					t.Fatal("commit failure did not roll back all step/job/build mutations and claims")
				}
				allowCommit()
				result := fixture.complete(0, domain.BuildStepStatusSuccess, atomic, fixture.tokens[0])
				if result.err != nil || result.outcome != repository.StepCompletionCompleted {
					t.Fatalf("completion after rollback: %+v", result)
				}
			})
		}
	}
}

func TestBuildSynchronousCompletion_Postgres(t *testing.T) {
	for _, status := range []runner.RunStepStatus{runner.RunStepStatusSuccess, runner.RunStepStatusFailed} {
		for _, failCommit := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/rollback=%t", status, failCommit), func(t *testing.T) {
				fixture := newBuildCompletionFixture(t, 1)
				jobs := NewExecutionJobRepository(fixture.db)
				service := buildsvc.NewBuildServiceFromConfig(NewBuildRepository(fixture.db), nil, nil, buildsvc.BuildServiceConfig{ExecutionJobRepo: jobs})
				request := runner.RunStepRequest{BuildID: fixture.buildID, JobID: fixture.jobs[0], StepIndex: 0, StepName: "sibling", ClaimToken: fixture.tokens[0]}
				now := time.Now().UTC()
				result := runner.RunStepResult{Status: status, StartedAt: now, FinishedAt: now}
				if status == runner.RunStepStatusFailed {
					result.ExitCode = 1
				}
				if failCommit {
					allowCommit := fixture.injectCommitFailure(t)
					before := fixture.snapshot(t)
					report, completeErr := service.HandleStepResult(fixture.ctx, request, result)
					if completeErr == nil || !strings.Contains(completeErr.Error(), "injected completion commit failure") || report.CompletionOutcome != repository.StepCompletionInvalidTransition || report.SideEffectErr != nil {
						t.Fatalf("expected lifecycle persistence error, report=%+v err=%v", report, completeErr)
					}
					if fixture.snapshot(t) != before {
						t.Fatal("service completion partially persisted after commit failure")
					}
					allowCommit()
				}
				report, completeErr := service.HandleStepResult(fixture.ctx, request, result)
				if completeErr != nil || report.CompletionOutcome != repository.StepCompletionCompleted || report.BuildBecameSuccessful != (status == runner.RunStepStatusSuccess) {
					t.Fatalf("completion=%+v err=%v", report, completeErr)
				}
				fixture.assertStates(t, domain.BuildStatus(status), []domain.BuildStepStatus{domain.BuildStepStatus(status)})
				job, jobErr := jobs.GetJobByID(fixture.ctx, request.JobID)
				if jobErr != nil || job.Status != domain.ExecutionJobStatus(status) || job.ClaimToken != nil {
					t.Fatalf("job completion=%+v err=%v", job, jobErr)
				}
				before := fixture.snapshot(t)
				request.ClaimToken = "obsolete-token"
				duplicate, duplicateErr := service.HandleStepResult(fixture.ctx, request, result)
				if duplicateErr != nil || duplicate.CompletionOutcome != repository.StepCompletionDuplicateTerminal || duplicate.BuildBecameSuccessful || fixture.snapshot(t) != before {
					t.Fatalf("duplicate=%+v err=%v", duplicate, duplicateErr)
				}
			})
		}
	}
}

func (fixture *buildCompletionFixture) injectCommitFailure(t *testing.T) func() {
	t.Helper()
	trigger := "completion_failure_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	fixture.exec(t, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected completion commit failure'; END $$`, trigger))
	t.Cleanup(func() {
		_, _ = fixture.db.ExecContext(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON builds; DROP FUNCTION %s()`, trigger, trigger))
	})
	fixture.exec(t, fmt.Sprintf(`CREATE CONSTRAINT TRIGGER %s AFTER UPDATE ON builds
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
		WHEN (NEW.id = '%s'::uuid AND NEW.status IN ('success', 'failed', 'canceled'))
		EXECUTE FUNCTION %s()`, trigger, fixture.buildID, trigger))
	return func() { fixture.exec(t, fmt.Sprintf(`DROP TRIGGER %s ON builds`, trigger)) }
}

type buildCompletionCall struct {
	step    repository.CompleteStepResult
	outcome repository.StepCompletionOutcome
	err     error
}

type buildCompletionFixture struct {
	db      *sql.DB
	ctx     context.Context
	buildID string
	jobs    []string
	tokens  []string
}

func newBuildCompletionFixture(t *testing.T, count int) *buildCompletionFixture {
	t.Helper()
	db := openNotificationIntegrationDB(t)
	t.Cleanup(func() { closeNotificationIntegrationDB(t, db) })
	return buildCompletionFixtureForDB(t, db, count)
}

func buildCompletionFixtureForDB(t *testing.T, db *sql.DB, count int) *buildCompletionFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	fixture := &buildCompletionFixture{db: db, ctx: ctx, buildID: createNotificationIntegrationBuild(t, db, context.Background())}
	fixture.exec(t, `UPDATE builds SET status = 'running', started_at = NOW() WHERE id = $1`, fixture.buildID)
	for index := range count {
		stepID, jobID, token := uuid.NewString(), uuid.NewString(), uuid.NewString()
		fixture.exec(t, `INSERT INTO build_steps
			(id, build_id, step_index, node_id, name, command, status, claim_token, claimed_at, lease_expires_at, started_at)
			VALUES ($1, $2, $3, $4, 'sibling', 'true', 'running', $5, NOW(), NOW() + INTERVAL '1 hour', NOW())`,
			stepID, fixture.buildID, index, fmt.Sprintf("node-%d", index), token)
		fixture.exec(t, `INSERT INTO build_jobs
			(id, build_id, step_id, step_index, node_id, name, image, working_dir, command_json, source_commit_sha,
			 resolved_spec_json, status, claim_token, claimed_by, claim_expires_at, created_at, started_at)
			VALUES ($1, $2, $3, $4, $5, 'sibling', 'alpine', '.', '["true"]', 'test', '{}', 'running', $6, 'worker',
			 NOW() + INTERVAL '1 hour', NOW(), NOW())`, jobID, fixture.buildID, stepID, index, fmt.Sprintf("node-%d", index), token)
		fixture.jobs = append(fixture.jobs, jobID)
		fixture.tokens = append(fixture.tokens, token)
	}
	return fixture
}

func (fixture *buildCompletionFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, execErr := fixture.db.ExecContext(fixture.ctx, query, args...); execErr != nil {
		t.Fatal(execErr)
	}
}

func (fixture *buildCompletionFixture) makeUnrun(t *testing.T, index int, dependencies string) {
	t.Helper()
	fixture.exec(t, `UPDATE build_steps SET status = 'pending', depends_on_node_ids = $3::jsonb,
		claim_token = NULL, claimed_at = NULL, lease_expires_at = NULL, started_at = NULL WHERE build_id = $1 AND step_index = $2`, fixture.buildID, index, dependencies)
	fixture.exec(t, `UPDATE build_jobs SET status = 'queued', depends_on_node_ids = $2::jsonb,
		claim_token = NULL, claimed_by = NULL, claim_expires_at = NULL, started_at = NULL WHERE id = $1`, fixture.jobs[index], dependencies)
}

func (fixture *buildCompletionFixture) complete(index int, status domain.BuildStepStatus, atomic bool, token string) buildCompletionCall {
	now := time.Now().UTC()
	exitCode := 0
	if status == domain.BuildStepStatusFailed {
		exitCode = 1
	}
	request := repository.CompleteStepRequest{BuildID: fixture.buildID, StepIndex: index, RequireClaim: true, ClaimToken: token,
		Update: repository.StepUpdate{Status: status, FinishedAt: &now, ExitCode: &exitCode}}
	var result buildCompletionCall
	if !atomic {
		result.step, result.err = NewBuildRepository(fixture.db).CompleteStep(fixture.ctx, request)
		result.outcome = result.step.Outcome
	} else if status == domain.BuildStepStatusSuccess {
		result.step, _, result.outcome, result.err = NewExecutionJobRepository(fixture.db).CompleteSuccessfulStepAndJob(fixture.ctx,
			repository.CompleteSuccessfulStepAndJobRequest{JobID: fixture.jobs[index], ClaimToken: token, FinishedAt: now, ExitCode: exitCode, StepRequest: request})
	} else {
		result.step, _, result.outcome, result.err = NewExecutionJobRepository(fixture.db).CompleteFailedStepAndJob(fixture.ctx,
			repository.CompleteFailedStepAndJobRequest{JobID: fixture.jobs[index], ClaimToken: token, FinishedAt: now, ExitCode: &exitCode,
				ErrorMessage: "step failed", FailureKind: domain.ExecutionFailureKindExecution, StepRequest: request,
				Diagnostic: &domain.ExecutionDiagnostic{Code: domain.DiagnosticCommandFailed, ExitCode: &exitCode}})
	}
	return result
}

func (fixture *buildCompletionFixture) lockBuild(t *testing.T) (*sql.Tx, int) {
	t.Helper()
	tx, beginErr := fixture.db.BeginTx(fixture.ctx, nil)
	if beginErr != nil {
		t.Fatal(beginErr)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var blocker int
	if lockErr := tx.QueryRowContext(fixture.ctx, `SELECT pg_backend_pid() FROM builds WHERE id = $1 FOR NO KEY UPDATE`, fixture.buildID).Scan(&blocker); lockErr != nil {
		t.Fatal(lockErr)
	}
	return tx, blocker
}

// Observe PostgreSQL's lock wait graph, not elapsed time, before releasing a gate.
func (fixture *buildCompletionFixture) waitBuildWaiters(t *testing.T, blocker, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(fixture.ctx, 5*time.Second)
	defer cancel()
	for {
		var count int
		queryErr := fixture.db.QueryRowContext(ctx, `WITH RECURSIVE waiters(pid) AS (
			SELECT $1::int
			UNION
			SELECT activity.pid FROM pg_stat_activity activity
			JOIN waiters ON waiters.pid = ANY(pg_blocking_pids(activity.pid))
			WHERE activity.datname = current_database()
		) SELECT COUNT(*) FROM waiters JOIN pg_stat_activity USING (pid)
			WHERE pid <> $1 AND wait_event_type = 'Lock'`, blocker).Scan(&count)
		if queryErr != nil {
			t.Fatalf("waiting for %d build-lock waiters: %v", want, queryErr)
		}
		if count == want {
			return
		}
	}
}

func (fixture *buildCompletionFixture) assertStates(t *testing.T, buildStatus domain.BuildStatus, statuses []domain.BuildStepStatus) {
	t.Helper()
	buildRepo := NewBuildRepository(fixture.db)
	build, buildErr := buildRepo.GetByID(fixture.ctx, fixture.buildID)
	if buildErr != nil || build.Status != buildStatus {
		t.Fatalf("build status=%s, want %s, err=%v", build.Status, buildStatus, buildErr)
	}
	steps, stepsErr := buildRepo.GetStepsByBuildID(fixture.ctx, fixture.buildID)
	if stepsErr != nil || len(steps) != len(statuses) {
		t.Fatalf("steps=%d, want %d, err=%v", len(steps), len(statuses), stepsErr)
	}
	for index, step := range steps {
		if step.Status != statuses[index] || domain.IsTerminalStepStatus(step.Status) && step.ClaimToken != nil {
			t.Fatalf("step %d status=%s token=%v, want %s", index, step.Status, step.ClaimToken, statuses[index])
		}
	}
}

func (fixture *buildCompletionFixture) snapshot(t *testing.T) string {
	t.Helper()
	var snapshot string
	snapshotErr := fixture.db.QueryRowContext(fixture.ctx, `SELECT jsonb_build_object(
		'build', to_jsonb(builds),
		'steps', (SELECT jsonb_agg(to_jsonb(bs) ORDER BY step_index) FROM build_steps bs WHERE build_id = $1),
		'jobs', (SELECT jsonb_agg(to_jsonb(bj) ORDER BY step_index) FROM build_jobs bj WHERE build_id = $1)
	) FROM builds WHERE id = $1`, fixture.buildID).Scan(&snapshot)
	if snapshotErr != nil {
		t.Fatal(snapshotErr)
	}
	return snapshot
}

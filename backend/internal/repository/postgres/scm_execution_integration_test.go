package postgres

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type executionGrantFixture struct {
	db          *sql.DB
	ctx         context.Context
	project     string
	connection  string
	connections *SCMConnectionRepository
	builds      *BuildRepository
	jobs        *ExecutionJobRepository
}

func newExecutionGrantFixture(t *testing.T) executionGrantFixture {
	t.Helper()
	db, ctx := principalTestDB(t)
	fixture := executionGrantFixture{db: db, ctx: domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()}),
		project: uuid.NewString(), connection: uuid.NewString(), connections: NewAuditedSCMConnectionRepository(db), builds: NewBuildRepository(db), jobs: NewExecutionJobRepository(db)}
	fixture.exec(t, `INSERT INTO projects (id, name, slug, description, created_at, updated_at) VALUES ($1,'execution grant',$2,'',now(),now())`, fixture.project, fixture.project)
	fixture.exec(t, `INSERT INTO scm_connections (id,provider,display_name,deployment_kind,api_base_url,web_base_url,enabled)
		VALUES ($1,'github','execution grant','cloud','https://api.github.com','https://github.com',true)`, fixture.connection)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE project_id=$1`, fixture.project)
		_, _ = db.Exec(`DELETE FROM builds WHERE project_id=$1`, fixture.project)
		_, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, fixture.project)
		_, _ = db.Exec(`DELETE FROM scm_registered_repositories WHERE connection_id=$1`, fixture.connection)
		_, _ = db.Exec(`DELETE FROM scm_connections WHERE id=$1`, fixture.connection)
	})
	fixture.grant(t)
	return fixture
}

func (fixture executionGrantFixture) exec(t *testing.T, statement string, args ...any) {
	t.Helper()
	if _, err := fixture.db.ExecContext(fixture.ctx, statement, args...); err != nil {
		t.Fatal(err)
	}
}

func (fixture executionGrantFixture) grant(t *testing.T) {
	t.Helper()
	if _, _, err := fixture.connections.GrantProjectAudited(fixture.ctx, domain.SCMProjectConnectionGrant{ProjectID: fixture.project, ConnectionID: fixture.connection, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func (fixture executionGrantFixture) revoke() error {
	return fixture.connections.RevokeProjectAudited(fixture.ctx, fixture.project, fixture.connection, time.Now().UTC())
}

func TestSCMRuntimeAuthorizationIncarnationPostgres(t *testing.T) {
	fixture := newExecutionGrantFixture(t)
	build, _, _ := fixture.work(t, domain.BuildStatusQueued, domain.BuildSourceRegisteredSCM, 1)
	identity, _, err := repository.ExecutionSCMIdentity(build)
	if err != nil {
		t.Fatal(err)
	}
	incarnation, err := fixture.connections.AuthorizeSCMRuntime(fixture.ctx, build.ProjectID, identity, "")
	if err != nil || incarnation == "" {
		t.Fatalf("initial authorization: %q, %v", incarnation, err)
	}
	if revokeErr := fixture.revoke(); revokeErr != nil {
		t.Fatal(revokeErr)
	}
	if _, deniedErr := fixture.connections.AuthorizeSCMRuntime(fixture.ctx, build.ProjectID, identity, incarnation); !errors.Is(deniedErr, repository.ErrSCMProjectAccessDenied) {
		t.Fatalf("revoked authorization: %v", deniedErr)
	}
	fixture.grant(t)
	if _, deniedErr := fixture.connections.AuthorizeSCMRuntime(fixture.ctx, build.ProjectID, identity, incarnation); !errors.Is(deniedErr, repository.ErrSCMProjectAccessDenied) {
		t.Fatalf("replaced authorization: %v", deniedErr)
	}
	if current, currentErr := fixture.connections.AuthorizeSCMRuntime(fixture.ctx, build.ProjectID, identity, ""); currentErr != nil || current == "" || current == incarnation {
		t.Fatalf("replacement authorization: %q, %v", current, currentErr)
	}
	assertDenied := func(projectID string, snapshot domain.RepositoryIdentitySnapshot) {
		t.Helper()
		if _, deniedErr := fixture.connections.AuthorizeSCMRuntime(fixture.ctx, projectID, snapshot, ""); !errors.Is(deniedErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("expected denial, got %v", deniedErr)
		}
	}
	assertDenied(uuid.NewString(), identity)
	assertDenied(build.ProjectID, domain.RepositoryIdentitySnapshot{})
	mismatch := identity
	mismatch.ProviderRepositoryID = "other"
	assertDenied(build.ProjectID, mismatch)
	fixture.exec(t, `UPDATE scm_registered_repositories SET disabled=true WHERE id=$1`, identity.RegisteredRepositoryID)
	assertDenied(build.ProjectID, identity)
	fixture.exec(t, `UPDATE scm_registered_repositories SET disabled=false WHERE id=$1`, identity.RegisteredRepositoryID)
	fixture.exec(t, `UPDATE scm_connections SET enabled=false WHERE id=$1`, identity.SCMConnectionID)
	assertDenied(build.ProjectID, identity)
}

func (fixture executionGrantFixture) work(t *testing.T, status domain.BuildStatus, mode domain.BuildSourceMode, priority int) (domain.Build, string, string) {
	t.Helper()
	buildID, stepID, jobID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	var registeredID, connectionID, providerID *string
	if mode == domain.BuildSourceRegisteredSCM {
		registrationID := uuid.NewString()
		provider := uuid.NewString()
		registeredID, connectionID, providerID = &registrationID, &fixture.connection, &provider
		repoURL := "https://github.com/acme/" + provider
		registration := domain.SCMRepositoryRegistration{ID: registrationID, ConnectionID: fixture.connection, ProviderRepositoryID: provider,
			Owner: "acme", Name: provider, FullName: "acme/" + provider, CloneURL: repoURL, WebURL: repoURL, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
		if _, err := NewSCMRepositoryRegistrationRepository(fixture.db).Create(fixture.ctx, registration); err != nil {
			t.Fatal(err)
		}
	}
	fixture.exec(t, `INSERT INTO builds (id,project_id,status,created_at,queued_at,priority,source_mode,registered_repository_id,scm_connection_id,provider_repository_id,build_number)
		VALUES ($1,$2,$3,now(),now(),$4,$5,$6,$7,$8,$9)`, buildID, fixture.project, status, priority, mode, registeredID, connectionID, providerID, priority)
	fixture.exec(t, `INSERT INTO build_steps (id,build_id,name,step_index,command,status) VALUES ($1,$2,'test',0,'true','pending')`, stepID, buildID)
	fixture.exec(t, `INSERT INTO build_jobs (id,build_id,step_id,name,step_index,status,image,working_dir,command_json,source_commit_sha,resolved_spec_json,created_at)
		VALUES ($1,$2,$3,'test',0,'queued','alpine','.','["true"]','sha','{}',now())`, jobID, buildID, stepID)
	build, err := fixture.builds.GetByID(fixture.ctx, buildID)
	if err != nil {
		t.Fatal(err)
	}
	return build, stepID, jobID
}

func newExecutionGrantClaim() repository.StepClaim {
	now := time.Now().UTC()
	return repository.StepClaim{ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour), ClaimToken: uuid.NewString(), WorkerID: "worker"}
}

func TestSCMExecutionClaimAndLaunchPostgres(t *testing.T) {
	fixture := newExecutionGrantFixture(t)
	build, stepID, jobID := fixture.work(t, domain.BuildStatusRunning, domain.BuildSourceRegisteredSCM, 8)
	claim := newExecutionGrantClaim()
	job, claimed, err := fixture.jobs.ClaimNextRunnableJob(fixture.ctx, claim)
	if err != nil || !claimed || job.ID != jobID || job.SCMGrantIncarnation == "" || job.SCMStartDenied {
		t.Fatalf("initial claim: %v %t %v", job.ID, claimed, err)
	}
	authorize := func(token, incarnation string, want error) {
		t.Helper()
		if launchErr := fixture.jobs.AuthorizeExecutionLaunch(fixture.ctx, build.ID, jobID, token, incarnation, time.Now().UTC()); !errors.Is(launchErr, want) {
			t.Fatalf("launch error = %v, want %v", launchErr, want)
		}
	}
	authorize(claim.ClaimToken, job.SCMGrantIncarnation, nil)
	authorize("wrong-claim", job.SCMGrantIncarnation, repository.ErrExecutionLaunchStaleClaim)
	barrier, blocker := scmJobBindingBarrier(t, fixture.ctx, fixture.db, `SELECT id FROM scm_registered_repositories WHERE id=$1 FOR UPDATE`, *build.RegisteredRepositoryID)
	launch := make(chan error, 1)
	go func() {
		launch <- fixture.jobs.AuthorizeExecutionLaunch(fixture.ctx, build.ID, jobID, claim.ClaimToken, job.SCMGrantIncarnation, time.Now().UTC())
	}()
	waitForSCMJobBindingWaiter(t, fixture.ctx, fixture.db, blocker)
	if _, expireErr := barrier.ExecContext(fixture.ctx, `UPDATE build_jobs SET claim_expires_at=now()-interval '1 second' WHERE id=$1`, jobID); expireErr != nil {
		t.Fatal(expireErr)
	}
	if commitErr := barrier.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if launchErr := <-launch; !errors.Is(launchErr, repository.ErrExecutionLaunchStaleClaim) {
		t.Fatalf("claim expired while waiting for policy locks: %v", launchErr)
	}
	fixture.exec(t, `UPDATE build_jobs SET claim_expires_at=$2 WHERE id=$1`, jobID, claim.LeaseExpiresAt)
	if revokeErr := fixture.revoke(); revokeErr != nil {
		t.Fatal(revokeErr)
	}
	authorize(claim.ClaimToken, job.SCMGrantIncarnation, repository.ErrSCMProjectAccessDenied)
	fixture.grant(t)
	authorize(claim.ClaimToken, job.SCMGrantIncarnation, repository.ErrSCMProjectAccessDenied)
	if _, taken, claimErr := fixture.jobs.ClaimJobByStepID(fixture.ctx, stepID, newExecutionGrantClaim()); claimErr != nil || taken {
		t.Fatalf("live SCM lease replaced: %t %v", taken, claimErr)
	}
	if revokeErr := fixture.revoke(); revokeErr != nil {
		t.Fatal(revokeErr)
	}
	fixture.exec(t, `UPDATE build_jobs SET claim_expires_at=now()-interval '1 second' WHERE id=$1`, jobID)
	claim = newExecutionGrantClaim()
	recovered, claimed, err := fixture.jobs.ClaimJobByStepID(fixture.ctx, stepID, claim)
	if err != nil || !claimed || recovered.SCMStartDenied || recovered.SCMGrantIncarnation != "" {
		t.Fatalf("recovery-only claim: %t %t %q %v", claimed, recovered.SCMStartDenied, recovered.SCMGrantIncarnation, err)
	}
	authorize(claim.ClaimToken, recovered.SCMGrantIncarnation, repository.ErrSCMProjectAccessDenied)
	fixture.grant(t)
	authorize(claim.ClaimToken, recovered.SCMGrantIncarnation, repository.ErrSCMProjectAccessDenied)
	if _, outcome, renewErr := fixture.jobs.RenewJobLease(fixture.ctx, jobID, claim.ClaimToken, claim.LeaseExpiresAt); renewErr != nil || outcome != repository.StepCompletionCompleted {
		t.Fatalf("recovered lease renewal: %v %v", outcome, renewErr)
	}
}

func TestSCMExecutionRevocationOrderingPostgres(t *testing.T) {
	for _, prepare := range []bool{false, true} {
		for _, revokeWins := range []bool{false, true} {
			name := map[bool]string{true: "prepare", false: "claim"}[prepare] + "/" + map[bool]string{true: "revoke-first", false: "authorize-first"}[revokeWins]
			t.Run(name, func(t *testing.T) {
				fixture := newExecutionGrantFixture(t)
				status := domain.BuildStatusRunning
				if prepare {
					status = domain.BuildStatusQueued
				}
				build, _, jobID := fixture.work(t, status, domain.BuildSourceRegisteredSCM, 9)
				barrier, blocker := scmJobBindingBarrier(t, fixture.ctx, fixture.db, `SELECT id FROM scm_registered_repositories WHERE id=$1 FOR UPDATE`, *build.RegisteredRepositoryID)
				if revokeWins {
					if rollbackErr := barrier.Rollback(); rollbackErr != nil {
						t.Fatal(rollbackErr)
					}
					barrier, blocker = scmJobBindingBarrier(t, fixture.ctx, fixture.db, `SELECT id FROM scm_connections WHERE id=$1 FOR UPDATE`, fixture.connection)
					if _, deleteErr := barrier.ExecContext(fixture.ctx, `DELETE FROM scm_project_connection_grants WHERE project_id=$1 AND connection_id=$2`, fixture.project, fixture.connection); deleteErr != nil {
						t.Fatal(deleteErr)
					}
				}
				type outcome struct {
					build   domain.Build
					job     domain.ExecutionJob
					claimed bool
					err     error
				}
				finished := make(chan outcome, 1)
				go func() {
					if prepare {
						prepared, err := fixture.builds.PrepareQueuedBuild(fixture.ctx, build, time.Now().UTC())
						finished <- outcome{build: prepared, err: err}
						return
					}
					claimedJob, claimed, err := NewExecutionJobRepository(fixture.db).ClaimNextRunnableJob(fixture.ctx, newExecutionGrantClaim())
					finished <- outcome{job: claimedJob, claimed: claimed, err: err}
				}()
				authorizerPID := waitForSCMJobBindingWaiter(t, fixture.ctx, fixture.db, blocker)
				var revoked chan error
				if !revokeWins {
					revoked = make(chan error, 1)
					go func() { revoked <- fixture.revoke() }()
					waitForSCMJobBindingWaiter(t, fixture.ctx, fixture.db, authorizerPID)
				}
				if commitErr := barrier.Commit(); commitErr != nil {
					t.Fatal(commitErr)
				}
				result := <-finished
				if result.err != nil {
					t.Fatal(result.err)
				}
				if revoked != nil {
					if revokeErr := <-revoked; revokeErr != nil {
						t.Fatal(revokeErr)
					}
				}
				if prepare {
					wanted := domain.BuildStatusPreparing
					if revokeWins {
						wanted = domain.BuildStatusCanceled
						steps, stepErr := fixture.builds.GetStepsByBuildID(fixture.ctx, build.ID)
						job, jobErr := fixture.jobs.GetJobByID(fixture.ctx, jobID)
						if stepErr != nil || jobErr != nil || len(steps) != 1 || steps[0].Status != domain.BuildStepStatusCanceled || job.Status != domain.ExecutionJobStatusCanceled ||
							result.build.ErrorMessage == nil || *result.build.ErrorMessage != repository.ErrSCMProjectAccessDenied.Error() {
							t.Fatalf("queuing denial did not cancel atomically: %v %v %v %v", result.build.Status, job.Status, stepErr, jobErr)
						}
					}
					if result.build.Status != wanted {
						t.Fatalf("prepared status = %s, want %s", result.build.Status, wanted)
					}
				} else if !result.claimed || result.job.ID != jobID || result.job.SCMStartDenied != revokeWins || (result.job.SCMGrantIncarnation == "") != revokeWins {
					t.Fatalf("wrong claim authorization: %t %s %t %t", result.claimed, result.job.ID, result.job.SCMStartDenied, result.job.SCMGrantIncarnation == "")
				}
			})
		}
	}
}

func TestSCMExecutionSharedConnectionSkipLockedPostgres(t *testing.T) {
	fixture := newExecutionGrantFixture(t)
	firstBuild, firstStep, _ := fixture.work(t, domain.BuildStatusRunning, domain.BuildSourceRegisteredSCM, 10)
	_, _, secondJob := fixture.work(t, domain.BuildStatusRunning, domain.BuildSourceRegisteredSCM, 5)
	barrier, blocker := scmJobBindingBarrier(t, fixture.ctx, fixture.db, `SELECT id FROM scm_registered_repositories WHERE id=$1 FOR UPDATE`, *firstBuild.RegisteredRepositoryID)
	firstResult := make(chan error, 1)
	go func() {
		job, claimed, err := fixture.jobs.ClaimJobByStepID(fixture.ctx, firstStep, newExecutionGrantClaim())
		if err == nil && (!claimed || job.SCMGrantIncarnation == "") {
			err = errors.New("first job was not authorized")
		}
		firstResult <- err
	}()
	waitForSCMJobBindingWaiter(t, fixture.ctx, fixture.db, blocker)
	job, claimed, err := NewExecutionJobRepository(fixture.db).ClaimNextRunnableJob(fixture.ctx, newExecutionGrantClaim())
	if err != nil || !claimed || job.ID != secondJob || job.SCMGrantIncarnation == "" {
		t.Fatalf("second claim blocked or unauthorized: %s %t %v", job.ID, claimed, err)
	}
	if commitErr := barrier.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if firstErr := <-firstResult; firstErr != nil {
		t.Fatal(firstErr)
	}
}

func TestSCMExecutionPreparationCancellationAndStorageFailurePostgres(t *testing.T) {
	fixture := newExecutionGrantFixture(t)
	build, stepID, jobID := fixture.work(t, domain.BuildStatusQueued, domain.BuildSourceRegisteredSCM, 8)
	other, _, queuedJobID := fixture.work(t, domain.BuildStatusRunning, domain.BuildSourceRegisteredSCM, 7)
	barrier, blocker := scmJobBindingBarrier(t, fixture.ctx, fixture.db, `SELECT id FROM scm_connections WHERE id=$1 FOR UPDATE`, fixture.connection)
	ctx, cancel := context.WithCancel(fixture.ctx)
	defer cancel()
	claimResult, prepareResult := make(chan error, 1), make(chan error, 1)
	go func() {
		_, _, err := fixture.jobs.ClaimNextRunnableJob(ctx, newExecutionGrantClaim())
		claimResult <- err
	}()
	go func() {
		_, err := fixture.builds.PrepareQueuedBuild(ctx, build, time.Now().UTC())
		prepareResult <- err
	}()
	waitForSCMJobBindingWaiter(t, fixture.ctx, fixture.db, blocker)
	cancel()
	for _, operationErr := range []error{<-claimResult, <-prepareResult} {
		if !errors.Is(operationErr, context.Canceled) {
			t.Fatalf("storage interruption misclassified: %v", operationErr)
		}
	}
	if rollbackErr := barrier.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	unchanged, readErr := fixture.builds.GetByID(fixture.ctx, build.ID)
	job, jobErr := fixture.jobs.GetJobByID(fixture.ctx, queuedJobID)
	if readErr != nil || jobErr != nil || unchanged.Status != domain.BuildStatusQueued || job.BuildID != other.ID || job.Status != domain.ExecutionJobStatusQueued {
		t.Fatalf("interrupted operations changed state: %s %s %v %v", unchanged.Status, job.Status, readErr, jobErr)
	}
	barrier, blocker = scmJobBindingBarrier(t, fixture.ctx, fixture.db, `SELECT id FROM builds WHERE id=$1 FOR NO KEY UPDATE`, build.ID)
	go func() {
		_, err := fixture.builds.PrepareQueuedBuild(fixture.ctx, build, time.Now().UTC())
		prepareResult <- err
	}()
	waitForSCMJobBindingWaiter(t, fixture.ctx, fixture.db, blocker)
	if _, _, cancelErr := cancelLockedBuild(fixture.ctx, barrier, build.ID, "operator canceled", time.Now().UTC()); cancelErr != nil {
		t.Fatal(cancelErr)
	}
	if commitErr := barrier.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if prepareErr := <-prepareResult; !errors.Is(prepareErr, repository.ErrInvalidBuildStatusTransition) {
		t.Fatalf("preparation overwrote cancellation: %v", prepareErr)
	}
	if _, claimed, claimErr := fixture.jobs.ClaimJobByStepID(fixture.ctx, stepID, newExecutionGrantClaim()); claimed || claimErr != nil {
		t.Fatalf("canceled build job claimed: %t %v", claimed, claimErr)
	}
	if canceled, getErr := fixture.jobs.GetJobByID(fixture.ctx, jobID); getErr != nil || canceled.Status != domain.ExecutionJobStatusCanceled {
		t.Fatalf("canceled job status = %s, error = %v", canceled.Status, getErr)
	}
}

func TestSCMExecutionHistoricalIdentityPostgres(t *testing.T) {
	fixture := newExecutionGrantFixture(t)
	legacy, legacyStep, legacyJob := fixture.work(t, domain.BuildStatusRunning, domain.BuildSourceURLOnly, 5)
	fixture.exec(t, `UPDATE builds SET source_mode=NULL WHERE id=$1`, legacy.ID)
	malformed, malformedStep, _ := fixture.work(t, domain.BuildStatusRunning, domain.BuildSourceRegisteredSCM, 10)
	fixture.exec(t, `UPDATE builds SET provider_repository_id=$2 WHERE id=$1`, malformed.ID, "\t")
	claim := newExecutionGrantClaim()
	job, claimed, err := fixture.jobs.ClaimJobByStepID(fixture.ctx, malformedStep, claim)
	if err != nil || !claimed || !job.SCMStartDenied || job.SCMGrantIncarnation != "" {
		t.Fatalf("incomplete identity did not fail closed: %t %t %q %v", claimed, job.SCMStartDenied, job.SCMGrantIncarnation, err)
	}
	if _, claimed, claimErr := fixture.jobs.ClaimJobByStepID(fixture.ctx, legacyStep, claim); claimErr != nil || !claimed {
		t.Fatalf("historical URL-only job not claimable: %t %v", claimed, claimErr)
	}
	if launchErr := fixture.jobs.AuthorizeExecutionLaunch(fixture.ctx, legacy.ID, legacyJob, claim.ClaimToken, "", time.Now().UTC()); launchErr != nil {
		t.Fatalf("historical URL-only handoff changed: %v", launchErr)
	}
}

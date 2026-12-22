package postgres

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestSCMBuildReplayPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	audited := domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	now := time.Now().UTC()
	projectID, connectionID, registrationID, providerID := uuid.NewString(), uuid.NewString(), uuid.NewString(), "historical"
	cloneURL := "https://example.invalid/historical.git"
	builds, jobs, connections := NewBuildRepository(db), NewJobRepository(db), NewAuditedSCMConnectionRepository(db)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, statement, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	exec(`INSERT INTO projects (id, name, slug, description, created_at, updated_at) VALUES ($1,'replay',$1::uuid::text,'',now(),now())`, projectID)
	exec(`INSERT INTO scm_connections (id,provider,display_name,deployment_kind,api_base_url,web_base_url,enabled)
	      VALUES ($1,'github','replay','cloud','https://api.github.com','https://github.com',true)`, connectionID)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE project_id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM builds WHERE project_id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM jobs WHERE project_id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM scm_registered_repositories WHERE id=$1`, registrationID)
		_, _ = db.Exec(`DELETE FROM scm_connections WHERE id=$1`, connectionID)
	})
	registration := domain.SCMRepositoryRegistration{ID: registrationID, ConnectionID: connectionID, ProviderRepositoryID: providerID,
		Owner: "example", Name: providerID, FullName: "example/" + providerID, CloneURL: cloneURL, WebURL: cloneURL, CreatedAt: now, UpdatedAt: now}
	if _, registerErr := NewSCMRepositoryRegistrationRepository(db).Create(ctx, registration); registerErr != nil {
		t.Fatal(registerErr)
	}
	grant := func() {
		t.Helper()
		if _, _, grantErr := connections.GrantProjectAudited(audited, domain.SCMProjectConnectionGrant{ProjectID: projectID, ConnectionID: connectionID, CreatedAt: now}); grantErr != nil {
			t.Fatal(grantErr)
		}
	}
	grant()
	identity := domain.RepositoryIdentitySnapshot{RegisteredRepositoryID: registrationID, SCMConnectionID: connectionID, ProviderRepositoryID: providerID}
	seed := func(name string) domain.Build {
		t.Helper()
		job := domain.Job{ID: uuid.NewString(), ProjectID: projectID, Name: name, RepositoryID: &registrationID, RepositoryURL: cloneURL, DefaultRef: "main", TriggerMode: "branches", Enabled: true, CreatedAt: now, UpdatedAt: now}
		plan := repository.InitialJobBuildPlan{Build: domain.Build{ID: uuid.NewString(), JobID: &job.ID, ProjectID: projectID, RepoURL: &cloneURL,
			RegisteredRepositoryID: &registrationID, SCMConnectionID: &connectionID, ProviderRepositoryID: &providerID, CreatedAt: now}}
		_, created, createErr := jobs.CreateAuthorizedSCMJob(audited, job, &plan, identity)
		if createErr != nil || created.SourceMode != domain.BuildSourceRegisteredSCM {
			t.Fatalf("seed registered build mode %q: %v", created.SourceMode, createErr)
		}
		return created
	}
	first, second := seed("first"), seed("second")
	exec(`UPDATE builds SET source_mode=NULL WHERE id=$1`, first.ID)
	if _, modeErr := db.ExecContext(ctx, `UPDATE builds SET source_mode='url_only' WHERE id=$1`, second.ID); modeErr == nil {
		t.Fatal("schema allowed a registered build with URL-only mode")
	}
	first, readErr := builds.GetByID(ctx, first.ID)
	if readErr != nil || first.SourceMode != domain.BuildSourceUnknown || first.ReplaySourceMode() != domain.BuildSourceRegisteredSCM {
		t.Fatalf("legacy complete snapshot unreadable: %+v, %v", first, readErr)
	}
	exec(`UPDATE jobs SET repository_id=NULL, repository_url='https://example.invalid/relinked' WHERE id=$1`, *first.JobID)
	admission := func(source domain.Build) repository.BuildReplayAdmission {
		t.Helper()
		result, admissionErr := repository.NewBuildReplayAdmission(source)
		if admissionErr != nil {
			t.Fatal(admissionErr)
		}
		return result
	}
	firstAdmission, secondAdmission := admission(first), admission(second)
	planFor := func(source domain.Build) repository.InitialJobBuildPlan {
		build := source
		build.ID, build.BuildNumber, build.RerunOfBuildID = uuid.NewString(), 0, &source.ID
		step := domain.BuildStep{ID: uuid.NewString(), BuildID: build.ID, Name: "compile", NodeID: "compile", Command: "true", Status: domain.BuildStepStatusPending}
		job := domain.ExecutionJob{ID: uuid.NewString(), BuildID: build.ID, StepID: step.ID, Name: step.Name, NodeID: step.NodeID, Command: []string{"true"}, Status: domain.ExecutionJobStatusQueued, CreatedAt: now}
		output := domain.ExecutionJobOutput{ID: uuid.NewString(), JobID: job.ID, BuildID: build.ID, Name: "out", Kind: "artifact", DeclaredPath: "out", Status: domain.ExecutionJobOutputStatusDeclared, CreatedAt: now}
		return repository.InitialJobBuildPlan{Build: build, Steps: []domain.BuildStep{step}, Jobs: []domain.ExecutionJob{job}, Outputs: []domain.ExecutionJobOutput{output}}
	}
	counts := func() [5]int {
		t.Helper()
		var result [5]int
		err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM builds WHERE job_id=$1),
		     (SELECT count(*) FROM build_steps s JOIN builds b ON b.id=s.build_id WHERE b.job_id=$1),
		     (SELECT count(*) FROM build_jobs j JOIN builds b ON b.id=j.build_id WHERE b.job_id=$1),
		     (SELECT count(*) FROM build_job_outputs o JOIN builds b ON b.id=o.build_id WHERE b.job_id=$1),next_build_number
		     FROM jobs WHERE id=$1`, *first.JobID).Scan(&result[0], &result[1], &result[2], &result[3], &result[4])
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := counts()
	t.Run("generic writers cannot bypass", func(t *testing.T) {
		plan := planFor(first)
		for _, strip := range []bool{false, true} {
			if strip {
				plan.Build.RegisteredRepositoryID, plan.Build.SCMConnectionID, plan.Build.ProviderRepositoryID = nil, nil, nil
				plan.Build.SourceMode = domain.BuildSourceURLOnly
			}
			if _, createErr := builds.Create(ctx, plan.Build); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
				t.Fatalf("raw replay: %v", createErr)
			}
			if _, createErr := builds.CreateQueuedBuild(ctx, plan.Build, plan.Steps); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
				t.Fatalf("split replay: %v", createErr)
			}
			if _, createErr := builds.CreateQueuedPlan(ctx, plan.Build, plan.Steps, plan.Jobs, plan.Outputs); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
				t.Fatalf("generic plan: %v", createErr)
			}
		}
	})
	t.Run("stale and disabled sources", func(t *testing.T) {
		stale := planFor(first)
		wrong := "unrelated"
		stale.Build.ProviderRepositoryID = &wrong
		if _, createErr := builds.CreateBuildReplay(audited, firstAdmission, stale); !errors.Is(createErr, repository.ErrSCMBindingChanged) {
			t.Fatalf("mismatched plan: %v", createErr)
		}
		exec(`UPDATE builds SET provider_repository_id='wrong' WHERE id=$1`, first.ID)
		if _, createErr := builds.CreateBuildReplay(audited, firstAdmission, planFor(first)); !errors.Is(createErr, repository.ErrSCMBindingChanged) {
			t.Fatalf("stale persisted tuple: %v", createErr)
		}
		changed, getErr := builds.GetByID(ctx, first.ID)
		if getErr != nil || !errors.Is(builds.CheckBuildReplayAccess(ctx, admission(changed)), repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("inconsistent registered tuple: %v", getErr)
		}
		exec(`UPDATE builds SET provider_repository_id=$2 WHERE id=$1`, first.ID, providerID)
		for _, toggle := range []struct{ disable, enable, id string }{
			{`UPDATE scm_registered_repositories SET disabled=true WHERE id=$1`, `UPDATE scm_registered_repositories SET disabled=false WHERE id=$1`, registrationID},
			{`UPDATE scm_connections SET enabled=false WHERE id=$1`, `UPDATE scm_connections SET enabled=true WHERE id=$1`, connectionID},
		} {
			exec(toggle.disable, toggle.id)
			if !errors.Is(builds.CheckBuildReplayAccess(ctx, firstAdmission), repository.ErrSCMProjectAccessDenied) {
				t.Fatal("precheck accepted disabled SCM source")
			}
			if _, createErr := builds.CreateBuildReplay(audited, firstAdmission, planFor(first)); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
				t.Fatalf("writer accepted disabled SCM source: %v", createErr)
			}
			exec(toggle.enable, toggle.id)
		}
	})
	t.Run("revocation wins", func(t *testing.T) {
		barrier, pid := scmJobBindingBarrier(t, ctx, db, `SELECT id FROM scm_connections WHERE id=$1 FOR UPDATE`, connectionID)
		if _, deleteErr := barrier.ExecContext(ctx, `DELETE FROM scm_project_connection_grants WHERE project_id=$1 AND connection_id=$2`, projectID, connectionID); deleteErr != nil {
			t.Fatal(deleteErr)
		}
		results := make(chan error, 1)
		plan := planFor(first)
		go func() { _, replayErr := builds.CreateBuildReplay(audited, firstAdmission, plan); results <- replayErr }()
		waitForSCMJobBindingWaiter(t, ctx, db, pid)
		if commitErr := barrier.Commit(); commitErr != nil {
			t.Fatal(commitErr)
		}
		if replayErr := <-results; !errors.Is(replayErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("waiting replay missed revocation: %v", replayErr)
		}
		grant()
	})
	t.Run("rollback and commit outcome", func(t *testing.T) {
		plan := planFor(first)
		plan.Outputs[0].JobID = uuid.NewString()
		if _, replayErr := builds.CreateBuildReplay(audited, firstAdmission, plan); replayErr == nil || errors.Is(replayErr, repository.ErrBuildReplayCommitUnknown) {
			t.Fatalf("expected insert failure, got %v", replayErr)
		}
		commitFailure := errors.New("commit transport failed")
		if _, replayErr := builds.createBuildReplay(audited, firstAdmission, planFor(first), func(*sql.Tx) error { return commitFailure }); !errors.Is(replayErr, repository.ErrBuildReplayCommitUnknown) || !errors.Is(replayErr, commitFailure) {
			t.Fatalf("expected uncertain commit, got %v", replayErr)
		}
		if got := counts(); got != before {
			t.Fatalf("failed admissions left rows or advanced the build counter: %v, want %v", got, before)
		}
		assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), first.ID, projectID)
	})
	t.Run("admissions share connection and win before revocation", func(t *testing.T) {
		firstPlan, secondPlan := planFor(first), planFor(second)
		ready, release := make(chan int, 1), make(chan struct{}, 1)
		defer close(release)
		results := make(chan error, 2)
		go func() {
			_, replayErr := builds.createBuildReplay(audited, firstAdmission, firstPlan, func(tx *sql.Tx) error {
				var pid int
				if readErr := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); readErr != nil {
					return readErr
				}
				ready <- pid
				select {
				case <-release:
					return tx.Commit()
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			results <- replayErr
		}()
		var pid int
		select {
		case pid = <-ready:
		case replayErr := <-results:
			t.Fatalf("first replay did not reach commit: %v", replayErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if _, replayErr := builds.CreateBuildReplay(audited, secondAdmission, secondPlan); replayErr != nil {
			t.Fatalf("second admission could not share the connection lock: %v", replayErr)
		}
		go func() { results <- connections.RevokeProjectAudited(audited, projectID, connectionID, now) }()
		waitForSCMJobBindingWaiter(t, ctx, db, pid)
		release <- struct{}{}
		for range 2 {
			if resultErr := <-results; resultErr != nil {
				t.Fatal(resultErr)
			}
		}
		created, getErr := builds.GetByID(ctx, firstPlan.Build.ID)
		if getErr != nil || created.SourceMode != domain.BuildSourceRegisteredSCM || *created.RegisteredRepositoryID != registrationID || created.BuildNumber != first.BuildNumber+1 {
			t.Fatalf("successful replay lost historical identity or build number: %+v, %v", created, getErr)
		}
		assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), first.ID, projectID, domain.AuditBuildReplay)
	})
	urlSource, createErr := builds.Create(ctx, domain.Build{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: now, Status: domain.BuildStatusFailed, RepoURL: &cloneURL})
	if createErr != nil || urlSource.SourceMode != domain.BuildSourceURLOnly {
		t.Fatalf("new URL build: %+v, %v", urlSource, createErr)
	}
	if _, replayErr := builds.CreateBuildReplay(ctx, admission(urlSource), planFor(urlSource)); replayErr != nil {
		t.Fatal(replayErr)
	}
	exec(`UPDATE builds SET source_mode=NULL WHERE id=$1`, urlSource.ID)
	legacy, getErr := builds.GetByID(ctx, urlSource.ID)
	if _, legacyErr := repository.NewBuildReplayAdmission(legacy); getErr != nil || !errors.Is(legacyErr, repository.ErrBuildReplaySourceUnknown) {
		t.Fatalf("legacy all-null SCM identity was not treated as unknown: %v, %v", getErr, legacyErr)
	}
}

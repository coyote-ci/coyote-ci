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

func TestSCMJobBindingPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	audited := domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	now := time.Now().UTC()
	projectID := uuid.NewString()
	connectionID := uuid.NewString()
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO scm_connections (id, provider, display_name, deployment_kind, api_base_url, web_base_url, enabled)
		VALUES ($1, 'github', 'binding test', 'cloud', 'https://api.github.com', 'https://github.com', true)`, connectionID); seedErr != nil {
		t.Fatal(seedErr)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE project_id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM builds WHERE project_id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM jobs WHERE project_id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM scm_registered_repositories WHERE connection_id=$1`, connectionID)
		_, _ = db.Exec(`DELETE FROM scm_connections WHERE id=$1`, connectionID)
	})
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO projects (id, name, slug, description, created_at, updated_at) VALUES ($1, 'binding test', $2, '', now(), now())`, projectID, projectID); seedErr != nil {
		t.Fatal(seedErr)
	}
	connections := NewAuditedSCMConnectionRepository(db)
	registrations := NewSCMRepositoryRegistrationRepository(db)
	jobs := NewJobRepository(db)
	builds := NewBuildRepository(db)
	grant := func() {
		t.Helper()
		if _, _, grantErr := connections.GrantProjectAudited(audited, domain.SCMProjectConnectionGrant{ProjectID: projectID, ConnectionID: connectionID, CreatedAt: now}); grantErr != nil {
			t.Fatal(grantErr)
		}
	}
	register := func(providerID string, disabled bool) (domain.Job, repository.InitialJobBuildPlan, domain.RepositoryIdentitySnapshot) {
		t.Helper()
		registration := domain.SCMRepositoryRegistration{ID: uuid.NewString(), ConnectionID: connectionID, ProviderRepositoryID: providerID,
			Owner: "example", Name: providerID, FullName: "example/" + providerID, CloneURL: "https://github.com/example/" + providerID + ".git",
			WebURL: "https://github.com/example/" + providerID, Disabled: disabled, CreatedAt: now, UpdatedAt: now}
		if _, registerErr := registrations.Create(ctx, registration); registerErr != nil {
			t.Fatal(registerErr)
		}
		identity := domain.RepositoryIdentitySnapshot{RegisteredRepositoryID: registration.ID, SCMConnectionID: connectionID, ProviderRepositoryID: providerID}
		pipelinePath := "coyote.yaml"
		job := domain.Job{ID: uuid.NewString(), ProjectID: projectID, Name: providerID, RepositoryID: &registration.ID, RepositoryURL: registration.CloneURL,
			DefaultRef: "main", TriggerMode: "branches", PipelinePath: &pipelinePath, Enabled: true, CreatedAt: now, UpdatedAt: now}
		plan := repository.InitialJobBuildPlan{Build: domain.Build{ID: uuid.NewString(), JobID: &job.ID, ProjectID: projectID, RepoURL: &job.RepositoryURL,
			RegisteredRepositoryID: &registration.ID, SCMConnectionID: &connectionID, ProviderRepositoryID: &providerID, CreatedAt: now}}
		return job, plan, identity
	}
	assertAbsent := func(jobID, buildID string) {
		t.Helper()
		if _, readErr := jobs.GetByID(ctx, jobID); !errors.Is(readErr, repository.ErrJobNotFound) {
			t.Fatalf("failed admission left a job: %v", readErr)
		}
		if _, readErr := builds.GetByID(ctx, buildID); !errors.Is(readErr, repository.ErrBuildNotFound) {
			t.Fatalf("failed admission left a build: %v", readErr)
		}
		assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), jobID, projectID)
	}
	job, plan, identity := register("100", false)
	grant()
	barrier, barrierPID := scmJobBindingBarrier(t, ctx, db, `SELECT id FROM scm_connections WHERE id=$1 FOR UPDATE`, connectionID)
	if _, deleteErr := barrier.ExecContext(ctx, `DELETE FROM scm_project_connection_grants WHERE project_id=$1 AND connection_id=$2`, projectID, connectionID); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	created := make(chan error, 1)
	go func() {
		_, _, createErr := jobs.CreateAuthorizedSCMJob(audited, job, &plan, identity)
		created <- createErr
	}()
	waitForSCMJobBindingWaiter(t, ctx, db, barrierPID)
	if commitErr := barrier.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if createErr := <-created; !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
		t.Fatalf("waiting job did not see committed revocation: %v", createErr)
	}
	assertAbsent(job.ID, plan.Build.ID)

	grant()
	if _, _, createErr := jobs.CreateAudited(audited, job, &plan); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
		t.Fatalf("unguarded writer accepted a registered job: %v", createErr)
	}
	wrongURL := "https://example.invalid/unrelated.git"
	wrongPlan := plan
	wrongPlan.Build.RepoURL = &wrongURL
	if _, _, createErr := jobs.CreateAuthorizedSCMJob(audited, job, &wrongPlan, identity); !errors.Is(createErr, repository.ErrSCMBindingChanged) {
		t.Fatalf("initial plan used a different clone URL: %v", createErr)
	}
	wrongPlan.Build = plan.Build
	wrongPlan.Build.ProviderRepositoryID = &wrongURL
	if _, _, createErr := jobs.CreateAuthorizedSCMJob(audited, job, &wrongPlan, identity); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
		t.Fatalf("initial plan used a different provider repository: %v", createErr)
	}
	staleURLJob, staleURLPlan := job, plan
	staleURLJob.RepositoryURL, staleURLPlan.Build.RepoURL = wrongURL, &wrongURL
	if _, _, createErr := jobs.CreateAuthorizedSCMJob(audited, staleURLJob, &staleURLPlan, identity); !errors.Is(createErr, repository.ErrSCMBindingChanged) {
		t.Fatalf("job and initial plan used a stale registration URL: %v", createErr)
	}
	if _, _, createErr := jobs.CreateAuthorizedSCMJob(ctx, job, &plan, identity); !errors.Is(createErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("expected the missing actor to abort the write: %v", createErr)
	}
	assertAbsent(job.ID, plan.Build.ID)
	secondJob, secondPlan, secondIdentity := register("200", false)
	barrier, barrierPID = scmJobBindingBarrier(t, ctx, db, `SELECT id FROM scm_registered_repositories WHERE id=$1 FOR UPDATE`, identity.RegisteredRepositoryID)
	go func() {
		_, _, createErr := jobs.CreateAuthorizedSCMJob(audited, job, &plan, identity)
		created <- createErr
	}()
	writerPID := waitForSCMJobBindingWaiter(t, ctx, db, barrierPID)
	if _, _, createErr := jobs.CreateAuthorizedSCMJob(audited, secondJob, &secondPlan, secondIdentity); createErr != nil {
		t.Fatalf("shared connection lock blocked an independent registration: %v", createErr)
	}
	revoked := make(chan error, 1)
	go func() { revoked <- connections.RevokeProjectAudited(audited, projectID, connectionID, now) }()
	waitForSCMJobBindingWaiter(t, ctx, db, writerPID)
	if commitErr := barrier.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if createErr, revokeErr := <-created, <-revoked; createErr != nil || revokeErr != nil {
		t.Fatalf("binding that locked first and subsequent revocation: %v, %v", createErr, revokeErr)
	}
	stored, readErr := builds.GetByID(ctx, plan.Build.ID)
	if readErr != nil || stored.BuildNumber != 1 || stored.RegisteredRepositoryID == nil || *stored.RegisteredRepositoryID != identity.RegisteredRepositoryID ||
		stored.SCMConnectionID == nil || *stored.SCMConnectionID != connectionID || stored.ProviderRepositoryID == nil || *stored.ProviderRepositoryID != identity.ProviderRepositoryID {
		t.Fatalf("initial plan snapshot or number not persisted: %+v, %v", stored, readErr)
	}
	assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), job.ID, projectID, domain.AuditJobCreate)
	patch := func(current domain.Job) (domain.Job, error) {
		current.RepositoryID, current.RepositoryURL = secondJob.RepositoryID, secondJob.RepositoryURL
		return current, nil
	}
	change := repository.SCMJobBindingChange{ProjectID: projectID, PreviousRepositoryID: identity.RegisteredRepositoryID, Target: &secondIdentity}
	if _, updateErr := jobs.UpdateAudited(audited, job.ID, &change, patch); !errors.Is(updateErr, repository.ErrSCMProjectAccessDenied) {
		t.Fatalf("relink after revoke: %v", updateErr)
	}
	grant()
	if _, updateErr := jobs.UpdateAudited(audited, job.ID, &change, func(current domain.Job) (domain.Job, error) {
		current.RepositoryID, current.RepositoryURL = secondJob.RepositoryID, wrongURL
		return current, nil
	}); !errors.Is(updateErr, repository.ErrSCMBindingChanged) {
		t.Fatalf("relink used a stale registration URL: %v", updateErr)
	}
	if _, updateErr := jobs.UpdateAudited(audited, job.ID, &change, patch); updateErr != nil {
		t.Fatalf("relink after regrant: %v", updateErr)
	}
	if _, updateErr := jobs.UpdateAudited(audited, job.ID, &change, patch); !errors.Is(updateErr, repository.ErrSCMBindingChanged) {
		t.Fatalf("relink using stale prior binding: %v", updateErr)
	}
	if _, updateErr := jobs.UpdateAudited(audited, job.ID, nil, func(current domain.Job) (domain.Job, error) {
		current.RepositoryURL = wrongURL
		return current, nil
	}); !errors.Is(updateErr, repository.ErrSCMBindingChanged) {
		t.Fatalf("registered job URL changed without relinking: %v", updateErr)
	}
	assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), job.ID, projectID, domain.AuditJobCreate, domain.AuditJobUpdate)
	disabledJob, disabledPlan, disabledIdentity := register("300", true)
	if _, _, createErr := jobs.CreateAuthorizedSCMJob(audited, disabledJob, &disabledPlan, disabledIdentity); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
		t.Fatalf("disabled registration was accepted: %v", createErr)
	}
	assertAbsent(disabledJob.ID, disabledPlan.Build.ID)
	newJob, newPlan, newIdentity := register("400", false)
	if _, disableErr := db.ExecContext(ctx, `UPDATE scm_connections SET enabled=false WHERE id=$1`, connectionID); disableErr != nil {
		t.Fatal(disableErr)
	}
	if _, _, createErr := jobs.CreateAuthorizedSCMJob(audited, newJob, &newPlan, newIdentity); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
		t.Fatalf("disabled connection was accepted: %v", createErr)
	}
	assertAbsent(newJob.ID, newPlan.Build.ID)
}

func scmJobBindingBarrier(t *testing.T, ctx context.Context, db *sql.DB, query, id string) (*sql.Tx, int) {
	t.Helper()
	tx, beginErr := db.BeginTx(ctx, nil)
	if beginErr != nil {
		t.Fatal(beginErr)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, lockErr := tx.ExecContext(ctx, query, id); lockErr != nil {
		t.Fatal(lockErr)
	}
	var pid int
	if readErr := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); readErr != nil {
		t.Fatal(readErr)
	}
	return tx, pid
}

func waitForSCMJobBindingWaiter(t *testing.T, ctx context.Context, db *sql.DB, blocker int) int {
	t.Helper()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var pid int
		readErr := db.QueryRowContext(ctx, `SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, blocker).Scan(&pid)
		if readErr == nil {
			return pid
		}
		if !errors.Is(readErr, sql.ErrNoRows) {
			t.Fatal(readErr)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no writer waited for backend %d: %v", blocker, ctx.Err())
		case <-poll.C:
		}
	}
}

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
	t.Run("project discovery registration", func(t *testing.T) {
		grant()
		firstIncarnation, authErr := connections.AuthorizeProjectConnection(ctx, projectID, connectionID, "")
		if authErr != nil || firstIncarnation == "" {
			t.Fatalf("initial grant: %q %v", firstIncarnation, authErr)
		}
		if revokeErr := connections.RevokeProjectAudited(audited, projectID, connectionID, now); revokeErr != nil {
			t.Fatal(revokeErr)
		}
		grant()
		currentIncarnation, authErr := connections.AuthorizeProjectConnection(ctx, projectID, connectionID, "")
		if authErr != nil || currentIncarnation == firstIncarnation {
			t.Fatalf("regrant did not rotate: %q %v", currentIncarnation, authErr)
		}
		if _, checkErr := connections.AuthorizeProjectConnection(ctx, projectID, connectionID, firstIncarnation); !errors.Is(checkErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("accepted stale discovery: %v", checkErr)
		}
		if list, listErr := connections.ListProjectConnections(ctx, projectID, 2, 0); listErr != nil || len(list) != 1 || list[0].ID != connectionID {
			t.Fatalf("project connections: %+v %v", list, listErr)
		}
		writer := NewAuditedSCMRepositoryRegistrationRepository(db)
		candidate := domain.SCMRepositoryRegistration{ID: uuid.NewString(), ConnectionID: connectionID, ProviderRepositoryID: "843",
			Owner: "example", Name: "discovered", FullName: "example/discovered", CloneURL: "https://github.com/example/discovered.git",
			WebURL: "https://github.com/example/discovered", MetadataRefreshedAt: now, CreatedAt: now, UpdatedAt: now}
		if _, createErr := writer.CreateProjectRegistration(audited, candidate, projectID, firstIncarnation); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("stale grant registered repository: %v", createErr)
		}
		if _, readErr := writer.GetByID(ctx, candidate.ID); !errors.Is(readErr, repository.ErrSCMRepositoryRegistrationNotFound) {
			t.Fatalf("stale registration left a row: %v", readErr)
		}
		second := candidate
		second.ID = uuid.NewString()
		t.Cleanup(func() {
			_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id IN ($1, $2)`, candidate.ID, second.ID)
		})
		start := make(chan struct{})
		type outcome struct {
			item    domain.SCMRepositoryRegistration
			created bool
			err     error
		}
		results := make(chan outcome, 2)
		for _, input := range []domain.SCMRepositoryRegistration{candidate, second} {
			go func() {
				<-start
				item, createErr := writer.CreateProjectRegistration(audited, input, projectID, currentIncarnation)
				created := createErr == nil
				if errors.Is(createErr, repository.ErrSCMRepositoryRegistrationDuplicate) {
					item, createErr = writer.GetByConnectionIDAndProviderRepositoryID(ctx, input.ConnectionID, input.ProviderRepositoryID)
				}
				results <- outcome{item, created, createErr}
			}()
		}
		close(start)
		left, right := <-results, <-results
		if left.err != nil || right.err != nil || left.item.ID == "" || left.item.ID != right.item.ID || left.created == right.created {
			t.Fatalf("registration attempts did not converge: %+v %+v", left, right)
		}
		var count int
		if countErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE target_id IN ($1, $2)`, candidate.ID, second.ID).Scan(&count); countErr != nil || count != 1 {
			t.Fatalf("want one create audit event, got %d: %v", count, countErr)
		}
		winner := left.item
		identity := domain.RepositoryIdentitySnapshot{RegisteredRepositoryID: winner.ID, SCMConnectionID: connectionID, ProviderRepositoryID: winner.ProviderRepositoryID}
		path := "coyote.yaml"
		job := domain.Job{ID: uuid.NewString(), ProjectID: projectID, RepositoryID: &winner.ID, RepositoryURL: winner.CloneURL,
			Name: "discovered", TriggerMode: "branches", DefaultRef: "main", PipelinePath: &path, CreatedAt: now, UpdatedAt: now}
		if _, _, createErr := jobs.CreateFencedSCMJob(audited, job, nil, identity, firstIncarnation); !errors.Is(createErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("stale grant wrote a job against the registry winner: %v", createErr)
		}
		if stored, _, createErr := jobs.CreateFencedSCMJob(audited, job, nil, identity, currentIncarnation); createErr != nil || stored.ID != job.ID {
			t.Fatalf("current grant did not bind canonical registration: %+v %v", stored, createErr)
		}
	})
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
	t.Run("fresh admission", func(t *testing.T) {
		freshPlan := func(saved domain.Job, template repository.InitialJobBuildPlan, snapshot domain.RepositoryIdentitySnapshot) (repository.SCMJobBuildAdmission, repository.InitialJobBuildPlan) {
			template.Build.ID = uuid.NewString()
			return repository.SCMJobBuildAdmission{JobID: saved.ID, ProjectID: saved.ProjectID, RepositoryURL: saved.RepositoryURL, UpdatedAt: saved.UpdatedAt, Identity: snapshot}, template
		}
		current, currentErr := jobs.GetByID(ctx, job.ID)
		other, otherErr := jobs.GetByID(ctx, secondJob.ID)
		if currentErr != nil || otherErr != nil {
			t.Fatalf("read job definition versions: %v, %v", currentErr, otherErr)
		}
		admission, candidate := freshPlan(current, plan, identity)
		otherAdmission, otherCandidate := freshPlan(other, secondPlan, secondIdentity)
		assertNotAdmitted := func(candidate repository.InitialJobBuildPlan, nextNumber int64) {
			t.Helper()
			var remaining, storedNext int64
			if readErr := db.QueryRowContext(ctx, `SELECT
				(SELECT count(*) FROM builds WHERE id=$1) + (SELECT count(*) FROM build_steps WHERE build_id=$1) +
				(SELECT count(*) FROM build_jobs WHERE build_id=$1) + (SELECT count(*) FROM build_job_outputs WHERE build_id=$1) +
				(SELECT count(*) FROM audit_events WHERE target_id=$1),
				(SELECT next_build_number FROM jobs WHERE id=$2)`, candidate.Build.ID, *candidate.Build.JobID).Scan(&remaining, &storedNext); readErr != nil || remaining != 0 || storedNext != nextNumber {
				t.Fatalf("residual rows=%d next=%d want=%d err=%v", remaining, storedNext, nextNumber, readErr)
			}
		}
		grant()
		barrier, blocker := scmJobBindingBarrier(t, ctx, db, `SELECT id FROM scm_connections WHERE id=$1 FOR UPDATE`, connectionID)
		if _, deleteErr := barrier.ExecContext(ctx, `DELETE FROM scm_project_connection_grants WHERE project_id=$1 AND connection_id=$2`, projectID, connectionID); deleteErr != nil {
			t.Fatal(deleteErr)
		}
		finished := make(chan error, 1)
		go func() {
			_, admitErr := jobs.CreateAuthorizedSCMJobBuild(ctx, admission, candidate)
			finished <- admitErr
		}()
		waitForSCMJobBindingWaiter(t, ctx, db, blocker)
		if commitErr := barrier.Commit(); commitErr != nil {
			t.Fatal(commitErr)
		}
		if admitErr := <-finished; !errors.Is(admitErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("admission after revocation: %v", admitErr)
		}
		assertNotAdmitted(candidate, 2)

		grant()
		barrier, blocker = scmJobBindingBarrier(t, ctx, db, `SELECT id FROM scm_registered_repositories WHERE id=$1 FOR UPDATE`, identity.RegisteredRepositoryID)
		go func() {
			_, admitErr := jobs.CreateAuthorizedSCMJobBuild(ctx, admission, candidate)
			finished <- admitErr
		}()
		writerPID := waitForSCMJobBindingWaiter(t, ctx, db, blocker)
		if simultaneous, admitErr := jobs.CreateAuthorizedSCMJobBuild(ctx, otherAdmission, otherCandidate); admitErr != nil || simultaneous.BuildNumber != 2 {
			t.Fatalf("independent job sharing the connection could not proceed: %+v %v", simultaneous, admitErr)
		}
		revokeDone := make(chan error, 1)
		go func() { revokeDone <- connections.RevokeProjectAudited(audited, projectID, connectionID, now) }()
		waitForSCMJobBindingWaiter(t, ctx, db, writerPID)
		if commitErr := barrier.Commit(); commitErr != nil {
			t.Fatal(commitErr)
		}
		if admitErr, revokeErr := <-finished, <-revokeDone; admitErr != nil || revokeErr != nil {
			t.Fatalf("admission holding the shared connection lock must precede revocation: %v, %v", admitErr, revokeErr)
		}
		if admitted, getErr := builds.GetByID(ctx, candidate.Build.ID); getErr != nil || admitted.BuildNumber != 2 {
			t.Fatalf("authorized admission did not commit: %+v %v", admitted, getErr)
		}

		grant()
		admission, candidate = freshPlan(current, plan, identity)
		barrier, blocker = scmJobBindingBarrier(t, ctx, db, `SELECT id FROM jobs WHERE id=$1 FOR NO KEY UPDATE`, current.ID)
		if _, editErr := barrier.ExecContext(ctx, `UPDATE jobs SET updated_at=updated_at+interval '1 second', pipeline_yaml='changed' WHERE id=$1`, current.ID); editErr != nil {
			t.Fatal(editErr)
		}
		go func() {
			_, admitErr := jobs.CreateAuthorizedSCMJobBuild(ctx, admission, candidate)
			finished <- admitErr
		}()
		waitForSCMJobBindingWaiter(t, ctx, db, blocker)
		if commitErr := barrier.Commit(); commitErr != nil {
			t.Fatal(commitErr)
		}
		if admitErr := <-finished; !errors.Is(admitErr, repository.ErrSCMBindingChanged) {
			t.Fatalf("changed definition was accepted: %v", admitErr)
		}
		assertNotAdmitted(candidate, 3)
		if _, editErr := db.ExecContext(ctx, `UPDATE jobs SET updated_at=$2, pipeline_yaml=NULL WHERE id=$1`, current.ID, current.UpdatedAt); editErr != nil {
			t.Fatal(editErr)
		}

		partial := candidate
		partial.Build.SCMConnectionID = nil
		if _, admitErr := jobs.CreateAuthorizedSCMJobBuild(ctx, admission, partial); !errors.Is(admitErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("partial tuple was accepted: %v", admitErr)
		}
		for _, status := range []domain.BuildStatus{domain.BuildStatusPending, domain.BuildStatusQueued, domain.BuildStatusRunning} {
			raw := candidate.Build
			raw.Status = status
			if _, rawErr := builds.Create(ctx, raw); !errors.Is(rawErr, repository.ErrSCMProjectAccessDenied) {
				t.Fatalf("raw registered build in status %s: %v", status, rawErr)
			}
		}
		if _, planErr := builds.CreateQueuedPlan(ctx, partial.Build, nil, nil, nil); !errors.Is(planErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("partial tuple used the generic queued writer: %v", planErr)
		}
		legacy := candidate.Build
		legacy.RegisteredRepositoryID, legacy.SCMConnectionID, legacy.ProviderRepositoryID = nil, nil, nil
		if _, legacyErr := builds.CreateQueuedBuild(ctx, legacy, nil); !errors.Is(legacyErr, repository.ErrSCMBindingChanged) {
			t.Fatalf("stale URL-only plan for registered job: %v", legacyErr)
		}
		candidate.Jobs = []domain.ExecutionJob{{ID: uuid.NewString(), BuildID: candidate.Build.ID, StepID: uuid.NewString()}}
		if _, admitErr := jobs.CreateAuthorizedSCMJobBuild(ctx, admission, candidate); admitErr == nil || errors.Is(admitErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("expected plan storage failure after authorization, got: %v", admitErr)
		}
		assertNotAdmitted(candidate, 3)
		if revokeErr := connections.RevokeProjectAudited(audited, projectID, connectionID, now); revokeErr != nil {
			t.Fatal(revokeErr)
		}
		artifactID := uuid.NewString()
		producerID := secondPlan.Build.ID
		if _, seedErr := NewArtifactRepository(db).Create(ctx, domain.BuildArtifact{ID: artifactID, BuildID: producerID, LogicalPath: "out", StorageKey: "out", SizeBytes: 1, CreatedAt: now}); seedErr != nil {
			t.Fatal(seedErr)
		}
		deliveries := NewArtifactTriggerDeliveryRepository(db)
		delivery, seedErr := deliveries.Create(ctx, domain.ArtifactTriggerDelivery{ID: uuid.NewString(), ArtifactID: artifactID, ConsumerJobID: job.ID,
			ProducerBuildID: producerID, ProducerProjectID: projectID, ProducerJobID: secondJob.ID, ArtifactPath: "out", Status: domain.ArtifactTriggerDeliveryStatusPending})
		if seedErr != nil {
			t.Fatal(seedErr)
		}
		candidate.Build.Trigger = domain.BuildTrigger{Kind: domain.BuildTriggerKindArtifact, ArtifactID: &artifactID, ArtifactPath: &delivery.ArtifactPath,
			ProducerBuildID: &producerID, ProducerProjectID: &projectID, ProducerJobID: &secondJob.ID}
		stepID, executionID := uuid.NewString(), uuid.NewString()
		artifactPlan := repository.ArtifactBuildPlan{Build: candidate.Build, ConsumerUpdatedAt: admission.UpdatedAt, SCMAdmission: &admission,
			Steps:   []domain.BuildStep{{ID: stepID, BuildID: candidate.Build.ID, Name: "consume", NodeID: "consume", Command: "true", Status: domain.BuildStepStatusPending}},
			Jobs:    []domain.ExecutionJob{{ID: executionID, BuildID: candidate.Build.ID, StepID: stepID, Name: "consume", NodeID: "consume", Command: []string{"true"}, Status: domain.ExecutionJobStatusQueued, CreatedAt: now}},
			Outputs: []domain.ExecutionJobOutput{{ID: uuid.NewString(), BuildID: candidate.Build.ID, JobID: executionID, Name: "out", Kind: "artifact", DeclaredPath: "out", Status: domain.ExecutionJobOutputStatusDeclared, CreatedAt: now}},
		}
		if _, admitErr := deliveries.CreateArtifactBuild(ctx, delivery.ID, delivery.UpdatedAt, artifactPlan); !errors.Is(admitErr, repository.ErrSCMProjectAccessDenied) {
			t.Fatalf("ungranted artifact admitted: %v", admitErr)
		}
		assertNotAdmitted(candidate, 3)
		if unlinked, readErr := deliveries.GetByID(ctx, delivery.ID); readErr != nil || unlinked.QueuedBuildID != nil || unlinked.Status != domain.ArtifactTriggerDeliveryStatusPending {
			t.Fatalf("denial mutated the delivery: %+v %v", unlinked, readErr)
		}
		grant()
		if linked, admitErr := deliveries.CreateArtifactBuild(ctx, delivery.ID, delivery.UpdatedAt, artifactPlan); admitErr != nil || linked.BuildNumber != 3 {
			t.Fatalf("authorized artifact build: %+v %v", linked, admitErr)
		}
		if revokeErr := connections.RevokeProjectAudited(audited, projectID, connectionID, now); revokeErr != nil {
			t.Fatal(revokeErr)
		}
		artifactPlan.Build.ID = uuid.NewString()
		if linked, admitErr := deliveries.CreateArtifactBuild(ctx, delivery.ID, delivery.UpdatedAt, artifactPlan); admitErr != nil || linked.ID != candidate.Build.ID {
			t.Fatalf("linked idempotency checked the revoked grant: %+v %v", linked, admitErr)
		}
	})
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

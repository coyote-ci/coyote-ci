package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
)

func TestAuditMembershipAndPaginationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	project, otherProject := uuid.NewString(), uuid.NewString()
	for _, id := range []string{project, otherProject} {
		if _, createErr := db.ExecContext(ctx, `INSERT INTO projects(id,name,slug,created_at,updated_at)
			VALUES($1,$2,$2,now(),now())`, id, "audit-"+id); createErr != nil {
			t.Fatal(createErr)
		}
		t.Cleanup(func() {
			_, _ = db.Exec(`DELETE FROM audit_events WHERE project_id=$1`, id)
			_, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, id)
		})
	}
	target := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	actor := domain.HumanAuditActor(owner.ID, domain.AuditOriginTrustedHeader, uuid.NewString())
	memberships := NewProjectMembershipRepository(db)
	now := time.Now().UTC()
	if _, ownerErr := memberships.Upsert(ctx, domain.ProjectMembership{ProjectID: project, PrincipalID: owner.ID,
		Role: domain.ProjectMemberRoleOwner, CreatedAt: now, UpdatedAt: now}); ownerErr != nil {
		t.Fatal(ownerErr)
	}
	member := domain.ProjectMembership{ProjectID: project, PrincipalID: target.ID, Role: domain.ProjectMemberRoleViewer, CreatedAt: now, UpdatedAt: now}
	badActor := actor
	badActor.RequestID = "secret"
	_, grantErr := memberships.Upsert(ctx, member, badActor)
	requireInvalidAuditEvent(t, grantErr)
	if _, lookupErr := memberships.Get(ctx, project, target.ID); !errors.Is(lookupErr, repository.ErrProjectMembershipNotFound) {
		t.Fatalf("failed audit left a grant: %v", lookupErr)
	}
	for _, role := range []domain.ProjectMemberRole{domain.ProjectMemberRoleViewer, domain.ProjectMemberRoleMaintainer} {
		member.Role = role
		result := make(chan error, 2)
		for range 2 {
			go func(membership domain.ProjectMembership) {
				_, upsertErr := memberships.Upsert(ctx, membership, actor)
				result <- upsertErr
			}(member)
		}
		for range 2 {
			if upsertErr := <-result; upsertErr != nil {
				t.Fatal(upsertErr)
			}
		}
	}
	requireInvalidAuditEvent(t, memberships.Delete(ctx, project, target.ID, badActor))
	if _, lookupErr := memberships.Get(ctx, project, target.ID); lookupErr != nil {
		t.Fatalf("failed audit removed the grant: %v", lookupErr)
	}
	if removeErr := memberships.Delete(ctx, project, target.ID, actor); removeErr != nil {
		t.Fatal(removeErr)
	}
	if removeErr := memberships.Delete(ctx, project, target.ID, actor); !errors.Is(removeErr, repository.ErrProjectMembershipNotFound) {
		t.Fatalf("repeated removal: %v", removeErr)
	}
	member.ProjectID = otherProject
	if _, upsertErr := memberships.Upsert(ctx, member, actor); upsertErr != nil {
		t.Fatal(upsertErr)
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE audit_events SET occurred_at=$1 WHERE project_id IN ($2,$3)`, now, project, otherProject); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO audit_events(id,operation,outcome,occurred_at,request_id,project_id,
		actor_principal_id,actor_origin,target_principal_id,target_kind,target_id,audience)
		VALUES(gen_random_uuid(),'human_user.profile_update','success',$1,'legacy-system',$2,$3,'legacy',$4,'principal',$4,'system')`, now, project, actor.PrincipalID, target.ID); seedErr != nil {
		t.Fatal(seedErr)
	}

	reader := NewAuditEventRepository(db)
	roles := service.NewProjectMembershipService(nil, memberships)
	svc, err := service.NewAuditService(reader, authorization.NewAuthorizer(false, roles), bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	principal := authorization.NewHumanPrincipal(owner.ID, domain.GlobalRoleUser)
	options := service.AuditListOptions{Limit: 1}
	seen := make(map[domain.AuditOperation]domain.MembershipAuditMetadata)
	var lastID string
	for index := range 3 {
		page, listErr := svc.ListProject(ctx, principal, domain.AuditOriginTrustedHeader, project, options)
		if listErr != nil || len(page.Records) != 1 {
			t.Fatalf("page %d: %+v %v", index, page, listErr)
		}
		record := page.Records[0]
		if record.ProjectID != project || record.Target.ID != target.ID || record.ActorPrincipalID != actor.PrincipalID ||
			(index != 0 && record.ID >= lastID) || (index == 2) != (page.NextCursor == "") {
			t.Fatalf("unexpected project row or cursor on page %d: %+v", index, page)
		}
		seen[record.Operation], lastID, options.Cursor = record.Membership, record.ID, page.NextCursor
	}
	if seen[domain.AuditProjectMembershipGrant] != (domain.MembershipAuditMetadata{After: domain.ProjectMemberRoleViewer}) ||
		seen[domain.AuditProjectMembershipChangeRole] != (domain.MembershipAuditMetadata{Before: domain.ProjectMemberRoleViewer, After: domain.ProjectMemberRoleMaintainer}) ||
		seen[domain.AuditProjectMembershipRemove] != (domain.MembershipAuditMetadata{Before: domain.ProjectMemberRoleMaintainer}) {
		t.Fatalf("wrong membership roles: %+v", seen)
	}
	filtered, err := reader.ListProject(ctx, project, repository.AuditQuery{Limit: 10, Filters: repository.AuditFilters{
		From: now.Add(-time.Second), Until: now.Add(time.Second), Operation: domain.AuditProjectMembershipRemove, TargetID: target.ID, ActorID: actor.PrincipalID, Outcome: "success"}})
	if err != nil || len(filtered) != 1 {
		t.Fatalf("filtered read: %+v %v", filtered, err)
	}
	system, err := reader.ListSystem(ctx, repository.AuditQuery{Limit: 10, Filters: repository.AuditFilters{TargetID: target.ID}})
	if err != nil || len(system) != 5 {
		t.Fatalf("system read: %+v %v", system, err)
	}
}

func TestAuditProjectMutationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	projects, reader := NewProjectRepository(db), NewAuditEventRepository(db)
	owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	actor := domain.HumanAuditActor(owner.ID, domain.AuditOriginTrustedHeader, uuid.NewString())
	now := time.Now().UTC()
	projectID := uuid.NewString()
	project := domain.Project{ID: projectID, Name: "Test", Slug: "audit-" + projectID, CreatedAt: now, UpdatedAt: now}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE project_id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, projectID)
	})
	_, createErr := projects.CreateAudited(ctx, project, domain.AuditActor{})
	requireInvalidAuditEvent(t, createErr)
	if _, lookupErr := projects.GetByID(ctx, projectID); !errors.Is(lookupErr, repository.ErrProjectNotFound) {
		t.Fatalf("audit error left a project: %v", lookupErr)
	}
	if _, createErr = projects.CreateAudited(ctx, project, actor); createErr != nil {
		t.Fatal(createErr)
	}
	ownerGrant, err := NewProjectMembershipRepository(db).Get(ctx, projectID, owner.ID)
	if err != nil || ownerGrant.Role != domain.ProjectMemberRoleOwner {
		t.Fatalf("initial owner: %+v %v", ownerGrant, err)
	}
	privateDescription := "private-configuration-value"
	patch := repository.ProjectAuditPatch{Description: &privateDescription, SetDescription: true, UpdatedAt: now.Add(time.Second)}
	_, updateErr := projects.UpdateAudited(ctx, projectID, patch, domain.AuditActor{})
	requireInvalidAuditEvent(t, updateErr)
	current, err := projects.GetByID(ctx, projectID)
	if err != nil || current.Description != nil {
		t.Fatalf("audit error modified project: %+v %v", current, err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, changeErr := projects.UpdateAudited(ctx, projectID, patch, actor)
			results <- changeErr
		}()
	}
	for range 2 {
		if changeErr := <-results; changeErr != nil {
			t.Fatal(changeErr)
		}
	}
	query := repository.AuditQuery{Limit: 10, Filters: repository.AuditFilters{TargetID: projectID}}
	rows, err := reader.ListProject(ctx, projectID, query)
	if err != nil || len(rows) != 2 || rows[0].Target.PrincipalID != "" || rows[0].Target.Kind != domain.AuditTargetProject ||
		rows[0].ProjectUpdate != (domain.ProjectUpdateAuditMetadata{DescriptionChanged: true}) || rows[1].Operation != domain.AuditProjectCreate {
		t.Fatalf("project projection: %+v %v", rows, err)
	}
	_, sqlErr := db.ExecContext(ctx, `INSERT INTO audit_events(id,operation,outcome,occurred_at,request_id,project_id,
		actor_origin,target_kind,target_id,audience,metadata)
		VALUES($1,'project.update','success',now(),$2,$3,'auth_disabled','project',$3,'project','{"description":"private"}')`,
		uuid.NewString(), uuid.NewString(), projectID)
	requirePrincipalSQLState(t, sqlErr, "23514")
	requireInvalidAuditEvent(t, projects.DeleteAudited(ctx, projectID, domain.AuditActor{}, now))
	if _, lookupErr := projects.GetByID(ctx, projectID); lookupErr != nil {
		t.Fatalf("audit error removed project: %v", lookupErr)
	}
	if deleteErr := projects.DeleteAudited(ctx, projectID, actor, now.Add(2*time.Second)); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if _, lookupErr := reader.ListProject(ctx, projectID, query); !errors.Is(lookupErr, repository.ErrProjectNotFound) {
		t.Fatalf("deleted project remained visible: %v", lookupErr)
	}
	history, err := reader.ListSystem(ctx, query)
	if err != nil || len(history) != 3 || history[0].Operation != domain.AuditProjectDelete || history[0].ProjectID != projectID ||
		bytes.Contains(history[1].Metadata, []byte(privateDescription)) {
		t.Fatalf("deleted project system history: %+v %v", history, err)
	}
}

func TestAuditSourceCredentialMutationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	repo := NewAuditedSourceCredentialRepository(db)
	actor := domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()}
	audited := domain.WithAuditActor(ctx, actor)
	now := time.Now().UTC()
	id := uuid.NewString()
	credential := domain.SourceCredential{ID: id, Name: "private-name", Kind: domain.SourceCredentialKindHTTPSToken, SecretRef: "env:PRIVATE_SECRET", CreatedAt: now, UpdatedAt: now}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id=$1`, id)
		_, _ = db.Exec(`DELETE FROM source_credentials WHERE id=$1`, id)
	})
	_, createErr := repo.Create(ctx, credential)
	requireInvalidAuditEvent(t, createErr)
	if _, createErr = repo.Create(audited, credential); createErr != nil {
		t.Fatal(createErr)
	}
	for range 2 {
		credential.Name = "other-private-name"
		if _, changeErr := repo.Update(audited, credential); changeErr != nil {
			t.Fatal(changeErr)
		}
	}
	requireInvalidAuditEvent(t, repo.Delete(ctx, id))
	if deleteErr := repo.Delete(audited, id); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	history, err := NewAuditEventRepository(db).ListSystem(ctx, repository.AuditQuery{Limit: 10, Filters: repository.AuditFilters{TargetID: id}})
	if err != nil || len(history) != 3 {
		t.Fatalf("credential history: %+v %v", history, err)
	}
	for _, event := range history {
		if event.Actor.Origin != domain.AuditOriginAuthDisabled || event.Target.Kind != domain.AuditTargetSourceCredential || event.ProjectID != "" ||
			event.Target.PrincipalID != "" || event.Actor.CredentialID != "" || string(event.Metadata) != "{}" || event.Audience != domain.AuditAudienceSystem {
			t.Fatalf("unsafe credential event: %+v", event)
		}
	}
}

func TestAuditArtifactAndReleasePromotionPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	release := createApplicationReleaseIntegrationFixture(t, db, "latest")
	first := addReleaseArtifactFixture(t, db, release, false, "bundle", "dist/bundle.tgz")
	second := addReleaseArtifactFixture(t, db, release, true, "bundle", "dist/bundle.tgz")
	imageID, imageVersionID := uuid.NewString(), uuid.NewString()
	tags, labels, releases := NewVersionTagRepository(db), NewArtifactLabelRepository(db), NewApplicationReleaseRepository(db)
	reader := NewAuditEventRepository(db)
	audited := domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	invalid := domain.WithAuditActor(ctx, domain.AuditActor{})
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id IN ($1,$2,$3,$4)`, first.ID, second.ID, imageVersionID, release.ID)
		_, _ = db.Exec(`DELETE FROM managed_images WHERE id=$1`, imageID)
	})
	if _, imageErr := db.ExecContext(ctx, `INSERT INTO managed_images (id,project_id,name) VALUES ($1,$2,'builder')`, imageID, release.ProjectID); imageErr != nil {
		t.Fatal(imageErr)
	}
	if _, versionErr := db.ExecContext(ctx, `INSERT INTO managed_image_versions (id,managed_image_id,version_label,image_ref,image_digest)
		VALUES ($1,$2,'base','registry.example/builder:base','sha256:test')`, imageVersionID, imageID); versionErr != nil {
		t.Fatal(versionErr)
	}
	version := repository.CreateArtifactLabelsParams{JobID: *release.JobID, Value: "1.2.3", Kind: domain.VersionTagKindVersion, ArtifactIDs: []string{first.ID}}
	_, assignmentErr := tags.CreateAuditedLabels(invalid, version, []string{imageVersionID})
	requireInvalidAuditEvent(t, assignmentErr)
	if _, assignmentErr = tags.CreateAuditedLabels(audited, version, []string{uuid.NewString()}); !errors.Is(assignmentErr, repository.ErrVersionTagTargetNotFound) {
		t.Fatalf("expected missing managed image after staging artifact assignment: %v", assignmentErr)
	}
	if residual, lookupErr := labels.ListByArtifactID(ctx, first.ID); lookupErr != nil || len(residual) != 0 {
		t.Fatalf("failed batch left artifact labels: %+v %v", residual, lookupErr)
	}
	assertResourceAuditHistory(t, ctx, reader, first.ID, release.ProjectID)
	if assigned, createErr := tags.CreateAuditedLabels(audited, version, []string{imageVersionID}); createErr != nil || len(assigned) != 2 {
		t.Fatalf("mixed version assignment failed: %+v %v", assigned, createErr)
	}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := tags.CreateAuditedLabels(audited, version, nil)
		return changeErr
	})
	channel := version
	channel.Kind, channel.Value = domain.VersionTagKindChannel, "production"
	_, channelErr := tags.CreateAuditedLabels(invalid, channel, nil)
	requireInvalidAuditEvent(t, channelErr)
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := tags.CreateAuditedLabels(audited, channel, nil)
		return changeErr
	})
	channel.ArtifactIDs = []string{second.ID}
	if _, channelErr = tags.CreateAuditedLabels(audited, channel, nil); channelErr != nil {
		t.Fatal(channelErr)
	}
	automatic := version
	automatic.ArtifactIDs, automatic.Value = []string{second.ID}, "2.0.0"
	if _, autoErr := labels.CreateForArtifacts(audited, automatic); autoErr != nil {
		t.Fatal(autoErr)
	}
	if _, reconcileErr := releases.Reconcile(audited, release.ID); reconcileErr != nil {
		t.Fatal(reconcileErr)
	}
	assertApplicationChannelState(t, db, release, "latest", 1)
	_, promoteErr := releases.PromoteStable(invalid, release.ID, nil)
	requireInvalidAuditEvent(t, promoteErr)
	assertApplicationChannelState(t, db, release, "stable", 0)
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := releases.PromoteStable(audited, release.ID, nil)
		return changeErr
	})
	assertApplicationChannelState(t, db, release, "stable", 1)
	assertResourceAuditHistory(t, ctx, reader, first.ID, release.ProjectID, domain.AuditArtifactAssignVersion, domain.AuditArtifactPromoteChannel)
	assertResourceAuditHistory(t, ctx, reader, second.ID, release.ProjectID, domain.AuditArtifactPromoteChannel)
	assertResourceAuditHistory(t, ctx, reader, imageVersionID, release.ProjectID, domain.AuditManagedImageAssignVersion)
	assertResourceAuditHistory(t, ctx, reader, release.ID, release.ProjectID, domain.AuditApplicationReleasePromote)
}

func TestAuditExplicitExecutionPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	release := createApplicationReleaseIntegrationFixture(t, db, "")
	builds := NewBuildRepository(db)
	reader := NewAuditEventRepository(db)
	operator := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	actor := domain.HumanAuditActor(operator.ID, domain.AuditOriginHumanPAT, uuid.NewString())
	actor.CredentialID = uuid.NewString()
	audited := domain.WithAuditActor(ctx, actor)
	invalid := domain.WithAuditActor(ctx, domain.AuditActor{})
	now := time.Now().UTC()
	newPlan := func(source, retry *string) repository.InitialJobBuildPlan {
		build := domain.Build{ID: uuid.NewString(), BuildNumber: 0, ProjectID: release.ProjectID, JobID: release.JobID,
			CreatedAt: now, RerunOfBuildID: source}
		step := domain.BuildStep{ID: uuid.NewString(), BuildID: build.ID, Name: "compile", Status: domain.BuildStepStatusPending}
		job := domain.ExecutionJob{ID: uuid.NewString(), BuildID: build.ID, StepID: step.ID, Name: step.Name,
			Status: domain.ExecutionJobStatusQueued, Image: "builder", WorkingDir: ".", CreatedAt: now, RetryOfJobID: retry}
		return repository.InitialJobBuildPlan{Build: build, Steps: []domain.BuildStep{step}, Jobs: []domain.ExecutionJob{job}}
	}
	// The fixture inserted build number 1 directly, bypassing the job counter.
	if _, seedErr := db.ExecContext(ctx, `UPDATE jobs SET next_build_number=2 WHERE id=$1`, *release.JobID); seedErr != nil {
		t.Fatal(seedErr)
	}
	source := newPlan(nil, nil)
	replay := newPlan(&source.Build.ID, nil)
	retry := newPlan(&source.Build.ID, &source.Jobs[0].ID)
	routine := newPlan(&source.Build.ID, nil)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id IN ($1,$2)`, source.Build.ID, source.Jobs[0].ID)
		_, _ = db.Exec(`DELETE FROM builds WHERE id IN ($1,$2,$3)`, replay.Build.ID, retry.Build.ID, routine.Build.ID)
		_, _ = db.Exec(`DELETE FROM builds WHERE id=$1`, source.Build.ID)
	})
	if _, createErr := builds.CreateQueuedPlan(ctx, source.Build, source.Steps, source.Jobs, nil); createErr != nil {
		t.Fatal(createErr)
	}
	_, _, cancelErr := builds.CancelBuild(invalid, source.Build.ID, "private operator reason", now)
	requireInvalidAuditEvent(t, cancelErr)
	var buildState, stepState, jobState string
	if lookupErr := db.QueryRowContext(ctx, `SELECT b.status, s.status, j.status FROM builds b
		JOIN build_steps s ON s.build_id=b.id JOIN build_jobs j ON j.step_id=s.id WHERE b.id=$1`, source.Build.ID).
		Scan(&buildState, &stepState, &jobState); lookupErr != nil || buildState != "queued" || stepState != "pending" || jobState != "queued" {
		t.Fatalf("failed audit canceled execution: %s %s %s %v", buildState, stepState, jobState, lookupErr)
	}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, _, changeErr := builds.CancelBuild(audited, source.Build.ID, "private operator reason", now)
		if errors.Is(changeErr, repository.ErrInvalidBuildStatusTransition) {
			return nil
		}
		return changeErr
	})
	for _, plan := range []repository.InitialJobBuildPlan{replay, retry} {
		_, createErr := builds.CreateQueuedPlan(invalid, plan.Build, plan.Steps, plan.Jobs, nil)
		requireInvalidAuditEvent(t, createErr)
		var remaining int
		if lookupErr := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM builds WHERE id=$1) +
			(SELECT count(*) FROM build_steps WHERE build_id=$1) + (SELECT count(*) FROM build_jobs WHERE build_id=$1)`,
			plan.Build.ID).Scan(&remaining); lookupErr != nil || remaining != 0 {
			t.Fatalf("failed audit left replay plan: %d %v", remaining, lookupErr)
		}
		if _, createErr = builds.CreateQueuedPlan(audited, plan.Build, plan.Steps, plan.Jobs, nil); createErr != nil {
			t.Fatal(createErr)
		}
	}
	if _, createErr := builds.CreateQueuedPlan(ctx, routine.Build, routine.Steps, routine.Jobs, nil); createErr != nil {
		t.Fatal(createErr)
	}
	assertResourceAuditHistory(t, ctx, reader, source.Build.ID, release.ProjectID, domain.AuditBuildCancel, domain.AuditBuildReplay)
	assertResourceAuditHistory(t, ctx, reader, source.Jobs[0].ID, release.ProjectID, domain.AuditExecutionJobRetry)
	var attributed int
	if lookupErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE request_id=$1 AND project_id=$2
		AND actor_principal_id=$3 AND actor_origin='human_pat' AND actor_credential_id=$4 AND audience='project'`,
		actor.RequestID, release.ProjectID, operator.ID, actor.CredentialID).Scan(&attributed); lookupErr != nil || attributed != 3 {
		t.Fatalf("explicit execution lost verified actor identity: %d %v", attributed, lookupErr)
	}
}

func TestAuditJobAdmissionAndUpdatePostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	release := createApplicationReleaseIntegrationFixture(t, db, "")
	jobs := NewJobRepository(db)
	builds := NewBuildRepository(db)
	configs := NewJobManagedImageConfigRepository(db)
	credentials := NewSourceCredentialRepository(db)
	registrations := NewSCMRepositoryRegistrationRepository(db)
	connections := NewSCMConnectionRepository(db)
	jobService := service.NewJobService(jobs, nil).WithSCMRepositoryRegistrationRepository(registrations).
		WithSCMProjectAccess(connections).
		WithManagedImageConfigRepository(configs, credentials)
	audited := domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	now := time.Now().UTC()
	detail, registration := auditSCMFixture(t, db, now)
	detail.Connection.Enabled = true
	if _, appErr := connections.CreateGitHubAppRegistration(ctx, *detail.GitHubAppRegistration); appErr != nil {
		t.Fatal(appErr)
	}
	if _, connectionErr := connections.CreateGitHubAppInstallationConnection(ctx, detail); connectionErr != nil {
		t.Fatal(connectionErr)
	}
	if _, registrationErr := registrations.Create(ctx, registration); registrationErr != nil {
		t.Fatal(registrationErr)
	}
	if _, _, grantErr := connections.GrantProjectAudited(audited, domain.SCMProjectConnectionGrant{ProjectID: release.ProjectID, ConnectionID: detail.Connection.ID, CreatedAt: now}); grantErr != nil {
		t.Fatal(grantErr)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM scm_project_connection_grants WHERE project_id=$1 AND connection_id=$2`, release.ProjectID, detail.Connection.ID)
	})
	credential := domain.SourceCredential{ID: uuid.NewString(), Name: uuid.NewString(), Kind: domain.SourceCredentialKindHTTPSToken,
		SecretRef: "env:TEST_SECRET", CreatedAt: now, UpdatedAt: now}
	imageName, pipelinePath := "image", "coyote.yaml"
	job := domain.Job{ID: uuid.NewString(), ProjectID: release.ProjectID, Name: "audited admission", Priority: 5,
		RepositoryURL: "https://example.invalid/source.git", DefaultRef: "main", PipelinePath: &pipelinePath,
		TriggerMode: "branches", Enabled: true, CreatedAt: now, UpdatedAt: now}
	plan := repository.InitialJobBuildPlan{Build: domain.Build{ID: uuid.NewString(), ProjectID: job.ProjectID, JobID: &job.ID, CreatedAt: now}}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id=$1`, job.ID)
		_, _ = db.Exec(`DELETE FROM builds WHERE id=$1`, plan.Build.ID)
		_, _ = db.Exec(`DELETE FROM jobs WHERE id=$1`, job.ID)
		_, _ = db.Exec(`DELETE FROM source_credentials WHERE id=$1`, credential.ID)
	})
	if _, credentialErr := credentials.Create(ctx, credential); credentialErr != nil {
		t.Fatal(credentialErr)
	}
	_, _, createErr := jobs.CreateAudited(ctx, job, &plan)
	requireInvalidAuditEvent(t, createErr)
	if _, lookupErr := jobs.GetByID(ctx, job.ID); !errors.Is(lookupErr, repository.ErrJobNotFound) {
		t.Fatalf("failed audit left job: %v", lookupErr)
	}
	if _, lookupErr := builds.GetByID(ctx, plan.Build.ID); !errors.Is(lookupErr, repository.ErrBuildNotFound) {
		t.Fatalf("failed audit left initial plan: %v", lookupErr)
	}
	if _, build, admittedErr := jobs.CreateAudited(audited, job, &plan); admittedErr != nil || build.ID != plan.Build.ID {
		t.Fatalf("job and initial plan not admitted: %q %v", build.ID, admittedErr)
	}
	patch := service.UpdateJobInput{RepositoryID: &registration.ID, RepositoryIDSet: true, ManagedImageSet: true,
		ManagedImage: &service.ManagedImageConfigPatch{ManagedImageName: &imageName, PipelinePath: &pipelinePath, WriteCredentialID: &credential.ID}}
	db.SetMaxOpenConns(1)
	_, patchErr := jobService.UpdateJob(ctx, job.ID, patch)
	requireInvalidAuditEvent(t, patchErr)
	if stored, lookupErr := jobs.GetByID(ctx, job.ID); lookupErr != nil || stored.RepositoryID != nil || stored.RepositoryURL != job.RepositoryURL {
		t.Fatalf("failed audit changed stored job: %+v %v", stored, lookupErr)
	}
	if _, lookupErr := configs.GetByJobID(ctx, job.ID); !errors.Is(lookupErr, repository.ErrJobManagedImageConfigNotFound) {
		t.Fatalf("failed audit left managed-image config: %v", lookupErr)
	}
	if updated, updateErr := jobService.UpdateJob(audited, job.ID, patch); updateErr != nil || updated.RepositoryID == nil ||
		*updated.RepositoryID != registration.ID || updated.ManagedImageConfig == nil || updated.ManagedImageConfig.WriteCredentialID != credential.ID {
		t.Fatalf("single-connection update failed: %+v %v", updated, updateErr)
	}
	if _, conflictErr := jobService.UpdateJob(audited, job.ID, service.UpdateJobInput{RepositoryURL: &job.RepositoryURL}); !errors.Is(conflictErr, service.ErrJobRepositoryAssignmentConflict) {
		t.Fatalf("URL-only patch ignored current repository assignment: %v", conflictErr)
	}
	db.SetMaxOpenConns(4)
	clear := service.UpdateJobInput{RepositoryIDSet: true, RepositoryURL: &job.RepositoryURL, ManagedImageSet: true}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := jobService.UpdateJob(audited, job.ID, clear)
		if errors.Is(changeErr, repository.ErrSCMBindingChanged) {
			return nil
		}
		return changeErr
	})
	if stored, lookupErr := jobs.GetByID(ctx, job.ID); lookupErr != nil || stored.RepositoryID != nil || stored.RepositoryURL != job.RepositoryURL {
		t.Fatalf("explicit repository clear failed: %+v %v", stored, lookupErr)
	}
	assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), job.ID, job.ProjectID, domain.AuditJobCreate, domain.AuditJobUpdate, domain.AuditJobUpdate)
}

func TestAuditNotificationConfigurationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	release := createApplicationReleaseIntegrationFixture(t, db, "")
	notifications := NewAuditedNotificationSubscriptionRepository(db)
	reader := NewAuditEventRepository(db)
	audited := domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	now := time.Now().UTC()
	target := domain.NotificationTarget{ID: uuid.NewString(), Type: domain.NotificationTargetTypeEmail, Origin: domain.NotificationTargetOriginManual,
		Name: "Private destination", Recipient: uuid.NewString() + "@example.invalid", Enabled: true, CreatedAt: now, UpdatedAt: now}
	subscription := domain.NotificationSubscription{ID: uuid.NewString(), TargetID: target.ID, JobID: release.JobID,
		EventType: domain.NotificationEventTypeBuildFailed, Enabled: true, CreatedAt: now, UpdatedAt: now}
	owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	personal := target
	personal.ID, personal.Recipient, personal.OwnerUserID = uuid.NewString(), owner.Email, &owner.ID
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id IN ($1,$2,$3)`, target.ID, subscription.ID, personal.ID)
		_, _ = db.Exec(`DELETE FROM notification_subscriptions WHERE id=$1`, subscription.ID)
		_, _ = db.Exec(`DELETE FROM notification_targets WHERE id IN ($1,$2)`, target.ID, personal.ID)
	})
	_, targetErr := notifications.CreateTarget(ctx, target)
	requireInvalidAuditEvent(t, targetErr)
	if _, targetErr = notifications.CreateTarget(audited, target); targetErr != nil {
		t.Fatal(targetErr)
	}
	_, subscriptionErr := notifications.CreateSubscription(ctx, subscription)
	requireInvalidAuditEvent(t, subscriptionErr)
	if _, subscriptionErr = notifications.CreateSubscription(audited, subscription); subscriptionErr != nil {
		t.Fatal(subscriptionErr)
	}
	target.Name = "Updated private destination"
	target.UpdatedAt = now.Add(time.Second)
	_, targetErr = notifications.UpdateTarget(ctx, target)
	requireInvalidAuditEvent(t, targetErr)
	if current, lookupErr := notifications.GetTargetByID(ctx, target.ID); lookupErr != nil || current.Name == target.Name {
		t.Fatalf("failed audit changed shared target: %v", lookupErr)
	}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := notifications.UpdateTarget(audited, target)
		return changeErr
	})
	subscription.Enabled, subscription.UpdatedAt = false, now.Add(time.Second)
	_, subscriptionErr = notifications.UpdateSubscription(ctx, subscription)
	requireInvalidAuditEvent(t, subscriptionErr)
	if current, lookupErr := notifications.GetSubscriptionByID(ctx, subscription.ID); lookupErr != nil || !current.Enabled {
		t.Fatalf("failed audit changed subscription: %v", lookupErr)
	}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := notifications.UpdateSubscription(audited, subscription)
		return changeErr
	})
	requireInvalidAuditEvent(t, notifications.DeleteSubscription(ctx, subscription.ID))
	if deleteErr := notifications.DeleteSubscription(audited, subscription.ID); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	requireInvalidAuditEvent(t, notifications.DeleteTarget(ctx, target.ID))
	if deleteErr := notifications.DeleteTarget(audited, target.ID); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if _, personalErr := notifications.CreateTarget(audited, personal); personalErr != nil {
		t.Fatal(personalErr)
	}
	assertResourceAuditHistory(t, ctx, reader, personal.ID, "")
	assertResourceAuditHistory(t, ctx, reader, target.ID, "", domain.AuditNotificationTargetCreate, domain.AuditNotificationTargetUpdate, domain.AuditNotificationTargetDelete)
	assertResourceAuditHistory(t, ctx, reader, subscription.ID, release.ProjectID, domain.AuditNotificationSubscriptionCreate, domain.AuditNotificationSubscriptionUpdate, domain.AuditNotificationSubscriptionDelete)
	query := repository.AuditQuery{Limit: 10, Filters: repository.AuditFilters{TargetID: subscription.ID}}
	if rows, listErr := reader.ListProject(ctx, release.ProjectID, query); listErr != nil || len(rows) != 3 {
		t.Fatalf("deleted job-scoped subscription project history: %+v %v", rows, listErr)
	}
}

func TestAuditNotificationInstanceSettingsPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	defaults := NewNotificationInstanceSettingsRepository(db)
	slack := NewAuditedSlackWorkspaceIntegrationRepository(db)
	reader := NewAuditEventRepository(db)
	actor := domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()}
	audited := domain.WithAuditActor(ctx, actor)
	now := time.Now().UTC()
	initial, getErr := defaults.Get(ctx)
	if getErr != nil && !errors.Is(getErr, repository.ErrNotificationInstanceSettingsNotFound) {
		t.Fatal(getErr)
	}
	if _, slackErr := slack.Get(ctx); !errors.Is(slackErr, repository.ErrSlackWorkspaceIntegrationNotFound) {
		t.Fatalf("expected unused Slack singleton in integration database: %v", slackErr)
	}
	workspace := domain.SlackWorkspaceIntegration{ID: uuid.NewString(), WorkspaceID: "TTEST", BotTokenSecret: "test-secret",
		Enabled: true, ConnectedAt: now, CreatedAt: now, UpdatedAt: now}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE request_id=$1`, actor.RequestID)
		_, _ = db.Exec(`DELETE FROM slack_workspace_integrations WHERE id=$1`, workspace.ID)
		if getErr == nil {
			_, _ = defaults.Upsert(context.Background(), initial)
		} else {
			_, _ = db.Exec(`DELETE FROM notification_instance_settings WHERE singleton`)
		}
	})
	success := !initial.DefaultCommitAuthorSuccessEmailEnabled
	_, patchErr := defaults.PatchAudited(ctx, nil, &success, now)
	requireInvalidAuditEvent(t, patchErr)
	if current, lookupErr := defaults.Get(ctx); !errors.Is(lookupErr, getErr) || current.DefaultCommitAuthorSuccessEmailEnabled != initial.DefaultCommitAuthorSuccessEmailEnabled {
		t.Fatalf("failed audit changed singleton settings: %+v %v", current, lookupErr)
	}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := defaults.PatchAudited(audited, nil, &success, now)
		return changeErr
	})
	var events int
	if countErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE request_id=$1 AND operation=$2`, actor.RequestID, domain.AuditNotificationDefaultsUpdate).Scan(&events); countErr != nil || events != 1 {
		t.Fatalf("default patch audit count = %d: %v", events, countErr)
	}
	_, connectErr := slack.ConnectOrReplace(ctx, workspace, false)
	requireInvalidAuditEvent(t, connectErr)
	if _, connectErr = slack.ConnectOrReplace(audited, workspace, false); connectErr != nil {
		t.Fatal(connectErr)
	}
	replacement := workspace
	replacement.WorkspaceID = "TREPLACEMENT"
	_, replaceErr := slack.ConnectOrReplace(ctx, replacement, true)
	requireInvalidAuditEvent(t, replaceErr)
	if current, lookupErr := slack.Get(ctx); lookupErr != nil || current.WorkspaceID != workspace.WorkspaceID {
		t.Fatalf("failed audit replaced Slack workspace: %v", lookupErr)
	}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := slack.ConnectOrReplace(audited, replacement, true)
		return changeErr
	})
	_, toggleErr := slack.SetEnabled(ctx, false, now)
	requireInvalidAuditEvent(t, toggleErr)
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := slack.SetEnabled(audited, false, now)
		return changeErr
	})
	if _, healthErr := slack.UpdateLastTestResult(audited, now, true); healthErr != nil {
		t.Fatal(healthErr)
	}
	requireInvalidAuditEvent(t, slack.Delete(ctx))
	if deleteErr := slack.Delete(audited); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	assertResourceAuditHistory(t, ctx, reader, workspace.ID, "", domain.AuditSlackWorkspaceConnect, domain.AuditSlackWorkspaceConnect, domain.AuditSlackWorkspaceUpdate, domain.AuditSlackWorkspaceDisconnect)
}

func TestAuditSCMAdministrationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	connections := NewAuditedSCMConnectionRepository(db)
	repositories := NewAuditedSCMRepositoryRegistrationRepository(db)
	actor := domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()}
	audited := domain.WithAuditActor(ctx, actor)
	now := time.Now().UTC()
	detail, registered := auditSCMFixture(t, db, now)
	app := detail.GitHubAppRegistration
	_, appErr := connections.CreateGitHubAppRegistration(ctx, *app)
	requireInvalidAuditEvent(t, appErr)
	if _, appErr = connections.CreateGitHubAppRegistration(audited, *app); appErr != nil {
		t.Fatal(appErr)
	}
	_, connectionErr := connections.CreateGitHubAppInstallationConnection(ctx, detail)
	requireInvalidAuditEvent(t, connectionErr)
	if _, connectionErr = connections.CreateGitHubAppInstallationConnection(audited, detail); connectionErr != nil {
		t.Fatal(connectionErr)
	}
	_, disableErr := connections.SetEnabled(ctx, detail.Connection.ID, false, now)
	requireInvalidAuditEvent(t, disableErr)
	if current, lookupErr := connections.GetByID(ctx, detail.Connection.ID); lookupErr != nil || !current.Connection.Enabled {
		t.Fatalf("failed audit disabled connection: %+v %v", current.Connection, lookupErr)
	}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := connections.SetEnabled(audited, detail.Connection.ID, false, now)
		return changeErr
	})
	if _, healthErr := connections.UpdateHealth(ctx, detail.Connection.ID, domain.SCMConnectionHealthStatusUnknown, nil, now, now); healthErr != nil {
		t.Fatal(healthErr)
	}
	_, createErr := repositories.Create(ctx, registered)
	requireInvalidAuditEvent(t, createErr)
	if _, createErr = repositories.Create(audited, registered); createErr != nil {
		t.Fatal(createErr)
	}
	refreshed := registered
	refreshed.Archived = true
	refreshed.UpdatedAt = now.Add(time.Second)
	_, refreshErr := repositories.RefreshAudited(ctx, refreshed)
	requireInvalidAuditEvent(t, refreshErr)
	if current, lookupErr := repositories.GetByID(ctx, registered.ID); lookupErr != nil || current.Archived {
		t.Fatalf("failed audit changed repository: %+v %v", current, lookupErr)
	}
	runConcurrentReleaseOperation(t, 2, func() error {
		_, changeErr := repositories.RefreshAudited(audited, refreshed)
		return changeErr
	})
	refreshed.UpdatedAt = now.Add(2 * time.Second)
	if _, refreshErr = repositories.RefreshAudited(ctx, refreshed); refreshErr != nil {
		t.Fatalf("timestamp-only refresh required attribution: %v", refreshErr)
	}
	refreshed.Archived = false
	if _, syncErr := repositories.Update(audited, refreshed); syncErr != nil {
		t.Fatal(syncErr)
	}
	assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), app.ID, "", domain.AuditSCMAppCreate)
	assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), detail.Connection.ID, "", domain.AuditSCMConnectionCreate, domain.AuditSCMConnectionChange)
	assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), registered.ID, "", domain.AuditSCMRepositoryCreate, domain.AuditSCMRepositoryRefresh)
}

func auditSCMFixture(t *testing.T, db *sql.DB, now time.Time) (domain.SCMConnectionDetail, domain.SCMRepositoryRegistration) {
	t.Helper()
	detail := testPostgresGitHubConnectionDetail(now)
	app := detail.GitHubAppRegistration
	app.ID, app.AppID = uuid.NewString(), uuid.NewString()
	detail.Connection.ID = uuid.NewString()
	detail.GitHubAppInstallation.ConnectionID = detail.Connection.ID
	detail.GitHubAppInstallation.AppRegistrationID = app.ID
	registered := domain.SCMRepositoryRegistration{ID: uuid.NewString(), ConnectionID: detail.Connection.ID,
		ProviderRepositoryID: "100", Owner: "example", Name: "repo", FullName: "example/repo",
		CloneURL: "https://github.com/example/repo.git", WebURL: "https://github.com/example/repo",
		CreatedAt: now, UpdatedAt: now}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id IN ($1,$2,$3)`, registered.ID, detail.Connection.ID, app.ID)
		_, _ = db.Exec(`DELETE FROM scm_registered_repositories WHERE id=$1`, registered.ID)
		_, _ = db.Exec(`DELETE FROM scm_connections WHERE id=$1`, detail.Connection.ID)
		_, _ = db.Exec(`DELETE FROM github_app_registrations WHERE id=$1`, app.ID)
	})
	return detail, registered
}

func assertResourceAuditHistory(t *testing.T, ctx context.Context, reader *AuditEventRepository, targetID, projectID string, operations ...domain.AuditOperation) {
	t.Helper()
	query := repository.AuditQuery{Limit: len(operations) + 1, Filters: repository.AuditFilters{TargetID: targetID}}
	history, err := reader.ListSystem(ctx, query)
	if err != nil || len(history) != len(operations) {
		t.Fatalf("audit history for %s: %+v, %v; want %v", targetID, history, err, operations)
	}
	want := make(map[domain.AuditOperation]int)
	for _, operation := range operations {
		want[operation]++
	}
	for _, event := range history {
		if want[event.Operation] == 0 || event.ProjectID != projectID || string(event.Metadata) != "{}" {
			t.Fatalf("unexpected resource audit event: %+v", event)
		}
		want[event.Operation]--
	}
}

func TestAuditHumanOriginsAndDenialsPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	users := NewUserRepository(db)
	svc := service.NewUserService(users)
	adminEmail := uuid.NewString() + "@example.test"
	t.Cleanup(func() { clearAuditHumanFixture(t, db, adminEmail) })
	for range 2 {
		if bootstrapErr := svc.BootstrapAdmins(ctx, map[string]struct{}{adminEmail: {}}); bootstrapErr != nil {
			t.Fatal(bootstrapErr)
		}
	}
	admin, err := users.GetByEmail(ctx, adminEmail)
	if err != nil {
		t.Fatal(err)
	}
	actor := domain.HumanAuditActor(admin.ID, domain.AuditOriginOIDC, uuid.NewString())
	regular := domain.GlobalRoleUser
	for range 2 {
		if _, demoteErr := users.Update(ctx, admin.ID, repository.UserPatch{GlobalRole: &regular, AuditActor: &actor, UpdatedAt: time.Now()}); !errors.Is(demoteErr, repository.ErrLastActiveHumanAdministrator) {
			t.Fatalf("last admin demotion: %v", demoteErr)
		}
	}
	if _, disableErr := users.SetHumanStatus(ctx, admin.ID, domain.PrincipalStatusInactive, actor, time.Now()); !errors.Is(disableErr, repository.ErrLastActiveHumanAdministrator) {
		t.Fatalf("last admin disable: %v", disableErr)
	}
	const issuer = "https://private-provider.example"
	bindRequestID := uuid.NewString()
	bindCtx := domain.WithAuditRequestID(ctx, bindRequestID)
	admission := approveOIDCFixture(t, ctx, users, admin.ID, issuer)
	for range 2 {
		if _, bindErr := svc.ResolveOIDCUser(bindCtx, issuer, "private-subject", adminEmail, nil, admission); bindErr != nil {
			t.Fatal(bindErr)
		}
		if _, conflictErr := svc.ResolveOIDCUser(bindCtx, issuer, "different-private-subject", adminEmail, nil, admission); !errors.Is(conflictErr, service.ErrUserNotPreauthorized) {
			t.Fatalf("binding conflict: %v", conflictErr)
		}
	}
	current, err := users.GetByID(ctx, admin.ID)
	if err != nil || current.GlobalRole != domain.GlobalRoleAdmin || current.PrincipalStatus != domain.PrincipalStatusActive || current.AuthGeneration != admin.AuthGeneration {
		t.Fatalf("denials changed administrator state: %+v %v", current, err)
	}
	assertAuditCount(t, db, ctx, admin.ID, `operation='human_user.provision' AND actor_origin='bootstrap' AND actor_principal_id IS NULL`, 1)
	assertAuditCount(t, db, ctx, admin.ID, `operation='human_user.oidc_bind' AND outcome='success' AND actor_origin='oidc' AND actor_principal_id=target_principal_id AND metadata='{}'`, 1)
	assertAuditCount(t, db, ctx, admin.ID, `operation='human_user.oidc_bind' AND outcome='denied'`, 0)
	assertAuditCount(t, db, ctx, admin.ID, `operation IN ('human_user.disable','human_user.demote') AND outcome='denied' AND metadata='{"reason":"last_active_administrator"}'`, 2)
	assertAuditCount(t, db, ctx, admin.ID, `outcome='denied' AND audience='system' AND project_id IS NULL`, 2)
	var correlated int
	if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND request_id=$2`, admin.ID, bindRequestID).Scan(&correlated); readErr != nil || correlated != 1 {
		t.Fatalf("binding correlation: %d %v", correlated, readErr)
	}

	provisionEmail := uuid.NewString() + "@example.test"
	t.Cleanup(func() { clearAuditHumanFixture(t, db, provisionEmail) })
	disabledActor := domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()}
	provisioned, err := svc.CreateUser(ctx, service.CreateUserInput{Email: provisionEmail, AuditActor: &disabledActor})
	if err != nil {
		t.Fatal(err)
	}
	name := "private profile value"
	if _, updateErr := users.Update(ctx, provisioned.ID, repository.UserPatch{AuditActor: &disabledActor, SetDisplayName: true, DisplayName: &name, UpdatedAt: time.Now()}); updateErr != nil {
		t.Fatal(updateErr)
	}
	if bootstrapErr := svc.BootstrapAdmins(ctx, map[string]struct{}{provisionEmail: {}}); bootstrapErr != nil {
		t.Fatal(bootstrapErr)
	}
	assertAuditCount(t, db, ctx, provisioned.ID, `actor_origin='auth_disabled' AND actor_principal_id IS NULL AND metadata='{}'`, 2)
	assertAuditCount(t, db, ctx, provisioned.ID, `actor_origin='bootstrap' AND actor_principal_id IS NULL AND operation='human_user.promote'`, 1)
	if _, demoteErr := users.Update(ctx, provisioned.ID, repository.UserPatch{GlobalRole: &regular, AuditActor: &disabledActor, UpdatedAt: time.Now()}); demoteErr != nil {
		t.Fatal(demoteErr)
	}
	assertAuditCount(t, db, ctx, provisioned.ID, `actor_origin='auth_disabled' AND actor_principal_id IS NULL AND operation='human_user.demote' AND outcome='success'`, 1)
}

func assertAuditCount(t *testing.T, db *sql.DB, ctx context.Context, principalID, predicate string, want int) {
	t.Helper()
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND (`+predicate+`)`, principalID).Scan(&count); err != nil || count != want {
		t.Fatalf("audit count for %s: got %d want %d: %v", predicate, count, want, err)
	}
}

func clearAuditHumanFixture(t *testing.T, db *sql.DB, email string) {
	t.Helper()
	if _, removeErr := db.Exec(`DELETE FROM audit_events WHERE target_principal_id=(SELECT id FROM users WHERE email=$1)`, email); removeErr != nil {
		t.Error(removeErr)
	}
	if _, removeErr := db.Exec(`DELETE FROM principals WHERE id=(SELECT id FROM users WHERE email=$1)`, email); removeErr != nil {
		t.Error(removeErr)
	}
}

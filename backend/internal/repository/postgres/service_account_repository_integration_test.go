package postgres

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestServiceAccountConstraintsPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	const insertPrincipal = `INSERT INTO principals(id,kind,global_role,status,created_at,updated_at) VALUES ($1,$2,$3,$4,now(),now())`
	const insertProfile = `INSERT INTO service_accounts(id,slug,display_name,created_by_principal_id,created_at,updated_at) VALUES ($1,$2,'Example',$3,now(),now())`
	for _, test := range []struct {
		name, kind, role, status, sqlState string
	}{
		{"unknown kind", "robot", "user", "active", "23514"},
		{"unknown role", "service_account", "root", "active", "23514"},
		{"unknown status", "service_account", "user", "new", "23514"},
		{"machine admin", "service_account", "admin", "active", "23514"},
		{"missing machine profile", "service_account", "user", "active", "23503"},
		{"missing human profile", "human", "user", "active", "23503"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, insertPrincipal, uuid.NewString(), test.kind, test.role, test.status)
			requirePrincipalSQLState(t, err, test.sqlState)
		})
	}
	actorID := uuid.NewString()
	_, err := db.ExecContext(ctx, insertProfile, uuid.NewString(), uuid.NewString(), actorID)
	requirePrincipalSQLState(t, err, "23503")
	users := NewUserRepository(db)
	actor, err := users.Create(ctx, domain.User{ID: actorID, Email: actorID + "@example.test", GlobalRole: domain.GlobalRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM principals WHERE id=$1`, actorID) })
	_, err = db.ExecContext(ctx, insertProfile, actor.ID, uuid.NewString(), actor.ID)
	requirePrincipalSQLState(t, err, "23503")

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	accountID := uuid.NewString()
	if _, insertErr := tx.ExecContext(ctx, insertPrincipal, accountID, "service_account", "user", "active"); insertErr != nil {
		t.Fatal(insertErr)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO users (id,email,created_at,updated_at) VALUES ($1,'wrong@example.test',now(),now())`, accountID)
	requirePrincipalSQLState(t, err, "23503")
}

func TestServiceAccountAuditedManagementPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	accounts := NewServiceAccountRepository(db)
	users := NewUserRepository(db)
	memberships := NewProjectMembershipRepository(db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	actorID, accountID, projectID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	actor := domain.HumanAuditActor(actorID, domain.AuditOriginOIDC, uuid.NewString())
	brokenAudit := domain.AuditActor{PrincipalID: actorID}
	if _, err := users.Create(ctx, domain.User{ID: actorID, Email: actorID + "@example.test", GlobalRole: domain.GlobalRoleAdmin, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects (id,name,slug,created_at,updated_at) VALUES ($1,'Account test',$1::uuid::text,now(),now())`, projectID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tx, err := db.Begin()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = tx.Rollback() }()
		for _, statement := range []struct{ query, id string }{
			{`DELETE FROM projects WHERE id=$1`, projectID}, {`DELETE FROM audit_events WHERE target_principal_id=$1`, accountID},
			{`DELETE FROM service_accounts WHERE id=$1`, accountID}, {`DELETE FROM principals WHERE id IN ($1)`, accountID},
			{`DELETE FROM principals WHERE id=$1`, actorID},
		} {
			if _, execErr := tx.Exec(statement.query, statement.id); execErr != nil {
				t.Error(execErr)
				return
			}
		}
		if commitErr := tx.Commit(); commitErr != nil {
			t.Error(commitErr)
		}
	})

	assertCount := func(want int, query string, args ...any) {
		t.Helper()
		var actual int
		if err := db.QueryRowContext(ctx, query, args...).Scan(&actual); err != nil || actual != want {
			t.Fatalf("count %d, want %d: %v (%s)", actual, want, err, query)
		}
	}
	account := domain.ServiceAccount{ID: accountID, Slug: "website-" + accountID, DisplayName: "Website", CreatedAt: now}
	_, createErr := accounts.Create(ctx, account, brokenAudit)
	requireInvalidAuditEvent(t, createErr)
	assertCount(0, `SELECT count(*) FROM principals WHERE id=$1`, accountID)
	assertCount(0, `SELECT count(*) FROM service_accounts WHERE id=$1`, accountID)
	created, err := accounts.Create(ctx, account, actor)
	if err != nil || created.ID != accountID || created.Status != domain.PrincipalStatusActive || created.CreatedByPrincipalID != actorID {
		t.Fatalf("create: %+v %v", created, err)
	}
	assertCount(1, `SELECT count(*) FROM principals WHERE id=$1 AND kind='service_account' AND global_role='user'
		AND human_profile_id IS NULL AND service_account_profile_id=id`, accountID)
	assertCount(0, `SELECT count(*) FROM users WHERE id=$1`, accountID)
	assertCount(1, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND actor_principal_id=$2
		AND request_id=$3 AND operation='service_account.create' AND outcome='success' AND occurred_at=$4 AND metadata='{}'`, accountID, actorID, actor.RequestID, now)
	for _, invalid := range []struct {
		operation domain.AuditOperation
		metadata  domain.AuditMetadata
	}{
		{domain.AuditServiceAccountCreate, domain.ServiceAccountUpdateAuditMetadata{DescriptionChanged: true}},
		{domain.AuditServiceAccountUpdate, (*domain.ServiceAccountUpdateAuditMetadata)(nil)},
	} {
		event := serviceAccountEvent(actor, accountID, invalid.operation, now)
		event.Metadata = invalid.metadata
		if _, mismatchErr := serviceAccountTransaction(ctx, db, func(tx *sql.Tx) (bool, error) {
			return false, appendAuditEvent(ctx, tx, event)
		}); !errors.Is(mismatchErr, domain.ErrInvalidAuditEvent) {
			t.Fatalf("writer did not reject mismatched metadata before SQL: %v", mismatchErr)
		}
	}
	assertCount(1, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1`, accountID)
	duplicate := account
	duplicate.ID = uuid.NewString()
	if _, duplicateErr := accounts.Create(ctx, duplicate, actor); !errors.Is(duplicateErr, repository.ErrServiceAccountSlugConflict) {
		t.Fatalf("duplicate slug: %v", duplicateErr)
	}
	assertCount(0, `SELECT count(*) FROM principals WHERE id=$1`, duplicate.ID)
	badProfile := account
	badProfile.ID, badProfile.Slug = uuid.NewString(), "Invalid"
	_, createErr = accounts.Create(ctx, badProfile, actor)
	requirePrincipalSQLState(t, createErr, "23514")
	assertCount(0, `SELECT count(*) FROM principals WHERE id=$1`, badProfile.ID)
	if list, listErr := accounts.List(ctx); listErr != nil || len(list) == 0 {
		t.Fatalf("list: %+v %v", list, listErr)
	}

	name, description := "Updated", "private-not-for-audit"
	patch := domain.ServiceAccountPatch{DisplayName: &name, DescriptionSet: true, Description: &description}
	_, updateErr := accounts.Update(ctx, accountID, patch, brokenAudit, now)
	requireInvalidAuditEvent(t, updateErr)
	if current, getErr := accounts.Get(ctx, accountID); getErr != nil || current.DisplayName != account.DisplayName || current.Description != nil {
		t.Fatalf("update did not roll back: %+v %v", current, getErr)
	}
	for range 2 {
		updated, patchErr := accounts.Update(ctx, accountID, patch, actor, now)
		if patchErr != nil || updated.DisplayName != name || updated.Description == nil || *updated.Description != description || updated.Slug != account.Slug {
			t.Fatalf("metadata update: %+v %v", updated, patchErr)
		}
	}
	assertCount(1, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND operation='service_account.update'
		AND metadata='{"display_name_changed":true,"description_changed":true}'::jsonb`, accountID)
	assertCount(0, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND metadata::text LIKE '%' || $2 || '%'`, accountID, description)
	for _, unsafe := range []string{`{"description":"secret"}`, `{"description_changed":"secret"}`} {
		_, metadataErr := db.ExecContext(ctx, `INSERT INTO audit_events(id,actor_principal_id,target_principal_id,operation,outcome,occurred_at,request_id,metadata,
			actor_kind,actor_origin,target_kind,target_id,audience)
			VALUES ($1,$2,$3,'service_account.update','success',now(),'request',$4,'human','oidc','principal',$3,'system')`, uuid.NewString(), actorID, accountID, unsafe)
		requirePrincipalSQLState(t, metadataErr, "23514")
	}

	if _, grantErr := accounts.GrantViewer(ctx, accountID, uuid.NewString(), actor, now); !errors.Is(grantErr, repository.ErrProjectNotFound) {
		t.Fatalf("missing project: %v", grantErr)
	}
	_, grantErr := accounts.GrantViewer(ctx, accountID, projectID, brokenAudit, now)
	requireInvalidAuditEvent(t, grantErr)
	rejectHumanUpserts := func() {
		t.Helper()
		for _, role := range []domain.ProjectMemberRole{domain.ProjectMemberRoleOwner, domain.ProjectMemberRoleMaintainer} {
			grant := domain.ProjectMembership{ProjectID: projectID, PrincipalID: accountID, Role: role, CreatedAt: now, UpdatedAt: now.Add(time.Minute)}
			if _, upsertErr := memberships.Upsert(ctx, grant); !errors.Is(upsertErr, repository.ErrUserNotFound) {
				t.Fatalf("human upsert could assign %s to a service account: %v", role, upsertErr)
			}
		}
	}
	rejectHumanUpserts()
	assertCount(0, `SELECT count(*) FROM project_memberships WHERE principal_id=$1`, accountID)
	for range 2 {
		grant, putErr := accounts.GrantViewer(ctx, accountID, projectID, actor, now)
		if putErr != nil || grant.ProjectID != projectID || grant.Role != domain.ProjectMemberRoleViewer {
			t.Fatalf("grant: %+v %v", grant, putErr)
		}
	}
	assertCount(1, `SELECT count(*) FROM project_memberships WHERE principal_id=$1`, accountID)
	assertCount(1, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND project_id=$2 AND operation='service_account.grant'`, accountID, projectID)
	if humanMembers, listErr := memberships.ListByProjectID(ctx, projectID); listErr != nil || len(humanMembers) != 0 {
		t.Fatalf("machine grant leaked to human API: %+v %v", humanMembers, listErr)
	}
	if removeErr := memberships.Delete(ctx, projectID, accountID); !errors.Is(removeErr, repository.ErrProjectMembershipNotFound) {
		t.Fatalf("human route could remove machine grant: %v", removeErr)
	}
	rejectHumanUpserts()
	assertCount(1, `SELECT count(*) FROM project_memberships WHERE project_id=$1 AND principal_id=$2
		AND role='viewer' AND created_at=$3 AND updated_at=$3`, projectID, accountID, now)

	_, disableErr := accounts.SetActive(ctx, accountID, false, brokenAudit, now)
	requireInvalidAuditEvent(t, disableErr)
	if current, getErr := accounts.Get(ctx, accountID); getErr != nil || current.Status != domain.PrincipalStatusActive {
		t.Fatalf("disable did not roll back: %+v %v", current, getErr)
	}
	for _, active := range []bool{false, true} {
		want := domain.PrincipalStatusInactive
		if active {
			want = domain.PrincipalStatusActive
		}
		var workers sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			workers.Go(func() {
				<-start
				result, statusErr := accounts.SetActive(ctx, accountID, active, actor, now)
				if statusErr != nil || result.Status != want {
					t.Errorf("concurrent transition: %+v %v", result, statusErr)
				}
			})
		}
		close(start)
		workers.Wait()
		if grants, listErr := accounts.ListGrants(ctx, accountID); listErr != nil || len(grants) != 1 {
			t.Fatalf("transition did not retain grant: %+v %v", grants, listErr)
		}
	}
	assertCount(2, `SELECT count(DISTINCT operation) FROM audit_events WHERE target_principal_id=$1 AND operation IN ('service_account.disable','service_account.reactivate')`, accountID)
	assertCount(2, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND operation IN ('service_account.disable','service_account.reactivate')`, accountID)
	if removeErr := accounts.RemoveGrant(ctx, accountID, projectID, brokenAudit, now); removeErr == nil {
		t.Fatal("expected audit failure on removal")
	}
	assertCount(1, `SELECT count(*) FROM project_memberships WHERE principal_id=$1`, accountID)
	for range 2 {
		if removeErr := accounts.RemoveGrant(ctx, accountID, projectID, actor, now); removeErr != nil {
			t.Fatal(removeErr)
		}
	}
	assertCount(1, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND project_id=$2 AND operation='service_account.remove_grant'`, accountID, projectID)
	if _, err = accounts.GrantViewer(ctx, accountID, projectID, actor, now); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `DELETE FROM projects WHERE id=$1`, projectID); err != nil {
		t.Fatal(err)
	}
	backupID := uuid.NewString()
	if _, createErr := users.Create(ctx, domain.User{ID: backupID, Email: backupID + "@example.test", GlobalRole: domain.GlobalRoleAdmin, CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM principals WHERE id=$1`, backupID) })
	if _, err = db.ExecContext(ctx, `DELETE FROM principals WHERE id=$1`, actorID); err != nil {
		t.Fatal(err)
	}
	assertCount(0, `SELECT count(*) FROM project_memberships WHERE principal_id=$1`, accountID)
	assertCount(7, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND actor_principal_id=$2`, accountID, actorID)
	assertCount(3, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND project_id=$2`, accountID, projectID)
	if current, getErr := accounts.Get(ctx, accountID); getErr != nil || current.CreatedByPrincipalID != actorID {
		t.Fatalf("creator deletion affected the profile: %+v %v", current, getErr)
	}
	if _, err = accounts.Get(ctx, actorID); !errors.Is(err, repository.ErrServiceAccountNotFound) {
		t.Fatalf("unexpected service account lookup: %v", err)
	}
	_, err = db.ExecContext(ctx, `DELETE FROM principals WHERE id=$1`, accountID)
	requirePrincipalSQLState(t, err, "23503")
	_, err = db.ExecContext(ctx, `UPDATE principals SET global_role='admin' WHERE id=$1`, accountID)
	requirePrincipalSQLState(t, err, "23514")
	_, err = db.ExecContext(ctx, `DELETE FROM service_accounts WHERE id=$1`, accountID)
	requirePrincipalSQLState(t, err, "23503")
}

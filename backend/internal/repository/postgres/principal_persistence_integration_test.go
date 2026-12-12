package postgres

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestPrincipalPersistenceLifecyclePostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	users := NewUserRepository(db)
	userService := service.NewUserService(users)
	created, err := userService.CreateUser(ctx, service.CreateUserInput{Email: uuid.NewString() + "@example.test", GlobalRole: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM principals WHERE id=$1`, created.ID) })
	if _, identityErr := users.GetByID(ctx, created.ID); identityErr != nil || !created.HasValidHumanPrincipal() || created.PrincipalStatus != domain.PrincipalStatusActive {
		t.Fatalf("missing active paired identity: %+v %v", created, identityErr)
	}
	createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	duplicateID := uuid.NewString()
	if _, createErr := users.Create(ctx, domain.User{ID: duplicateID, Email: created.Email, GlobalRole: domain.GlobalRoleUser}); !errors.Is(createErr, repository.ErrUserEmailConflict) {
		t.Fatalf("expected duplicate email conflict, got %v", createErr)
	}
	var orphan bool
	if queryErr := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM principals WHERE id=$1)`, duplicateID).Scan(&orphan); queryErr != nil || orphan {
		t.Fatalf("duplicate email left a principal: %v %v", orphan, queryErr)
	}
	other, createErr := userService.CreateUser(ctx, service.CreateUserInput{Email: uuid.NewString() + "@example.test"})
	if createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM principals WHERE id=$1`, other.ID) })
	role, name := "user", "Renamed"
	if _, updateErr := userService.UpdateUser(ctx, created.ID, service.UpdateUserInput{Email: &other.Email, GlobalRole: &role}); !errors.Is(updateErr, repository.ErrUserEmailConflict) {
		t.Fatalf("expected profile conflict, got %v", updateErr)
	}
	current, readErr := users.GetByID(ctx, created.ID)
	if readErr != nil || current.GlobalRole != domain.GlobalRoleAdmin || current.Email != created.Email || !current.UpdatedAt.Equal(created.UpdatedAt) {
		t.Fatalf("profile conflict did not roll back role write: %+v %v", current, readErr)
	}
	updated, updateErr := userService.UpdateUser(ctx, created.ID, service.UpdateUserInput{GlobalRole: &role, DisplayName: service.OptionalStringPatch{Set: true, Value: &name}})
	if updateErr != nil || updated.GlobalRole != domain.GlobalRoleUser || updated.DisplayName == nil || *updated.DisplayName != name {
		t.Fatalf("combined profile and role patch failed: %+v %v", updated, updateErr)
	}
	if all, listErr := userService.ListUsers(ctx); listErr != nil || len(all) < 2 {
		t.Fatalf("list projected human users: %v, count=%d", listErr, len(all))
	}
	if deleteErr := userService.DeleteUser(ctx, created.ID, nil); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if deleteErr := userService.DeleteUser(ctx, created.ID, nil); !errors.Is(deleteErr, repository.ErrUserNotFound) {
		t.Fatalf("second delete: %v", deleteErr)
	}
}

func TestPrincipalPersistenceConstraintsPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	userID, missingID, projectID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const insertPrincipal = `INSERT INTO principals(id,kind,global_role,status,created_at,updated_at) VALUES ($1,$2,$3,$4,now(),now())`
	const insertProfile = `INSERT INTO users (id,email,created_at,updated_at) VALUES ($1,$2,now(),now())`
	exec(`INSERT INTO projects (id,name,slug,created_at,updated_at) VALUES ($1::uuid,'Principal tests',$1::uuid::text,now(),now())`, projectID)
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, projectID) })
	users := NewUserRepository(db)
	if _, createErr := users.Create(ctx, domain.User{ID: userID, Email: userID + "@example.test", GlobalRole: domain.GlobalRoleUser}); createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM principals WHERE id=$1`, userID) })
	for _, test := range []struct {
		name string
		code string
		sql  string
		args []any
	}{
		{"unsupported kind", "23514", insertPrincipal, []any{missingID, "unsupported", "user", "active"}},
		{"invalid role", "23514", insertPrincipal, []any{missingID, "human", "owner", "active"}},
		{"invalid status", "23514", insertPrincipal, []any{missingID, "human", "admin", "deleted"}},
		{"orphan principal cannot commit", "23503", insertPrincipal, []any{missingID, "human", "user", "active"}},
		{"orphan or mismatched profile", "23503", insertProfile, []any{missingID, "unpaired@example.test"}},
		{"direct profile deletion cannot commit", "23503", `DELETE FROM users WHERE id=$1`, []any{userID}},
		{"unknown grant principal", "23503", `INSERT INTO project_memberships VALUES ($1,$2,'viewer',now(),now())`, []any{projectID, missingID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, test.sql, test.args...)
			requirePrincipalSQLState(t, err, test.code)
		})
	}
	grantRepo := NewProjectMembershipRepository(db)
	grant := domain.ProjectMembership{ProjectID: projectID, PrincipalID: userID, Role: domain.ProjectMemberRoleViewer, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	first, err := grantRepo.Upsert(ctx, grant)
	if err != nil {
		t.Fatal(err)
	}
	grant.Role, grant.CreatedAt = domain.ProjectMemberRoleMaintainer, time.Now().Add(time.Minute)
	updated, err := grantRepo.Upsert(ctx, grant)
	if err != nil || !first.CreatedAt.Equal(updated.CreatedAt) || updated.Role != grant.Role {
		t.Fatalf("membership upsert failed: %+v %v", updated, err)
	}
	_, duplicateErr := db.ExecContext(ctx, `INSERT INTO project_memberships VALUES ($1,$2,'viewer',now(),now())`, projectID, userID)
	requirePrincipalSQLState(t, duplicateErr, "23505")
	byPrincipal, err := grantRepo.ListByPrincipalID(ctx, userID)
	if err != nil || len(byPrincipal) != 1 || byPrincipal[0].PrincipalID != userID {
		t.Fatalf("batch grants: %+v %v", byPrincipal, err)
	}
	byProject, err := grantRepo.ListByProjectID(ctx, projectID)
	if err != nil || len(byProject) != 1 || byProject[0].Email != userID+"@example.test" {
		t.Fatalf("human member projection: %+v %v", byProject, err)
	}
	grant.ProjectID = missingID
	if _, grantErr := grantRepo.Upsert(ctx, grant); !errors.Is(grantErr, repository.ErrProjectNotFound) {
		t.Fatalf("expected project not found, got %v", grantErr)
	}
	grant.ProjectID, grant.PrincipalID = projectID, missingID
	if _, grantErr := grantRepo.Upsert(ctx, grant); !errors.Is(grantErr, repository.ErrUserNotFound) {
		t.Fatalf("expected human user not found, got %v", grantErr)
	}
	if deleteErr := grantRepo.Delete(ctx, projectID, userID); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if deleteErr := grantRepo.Delete(ctx, projectID, userID); !errors.Is(deleteErr, repository.ErrProjectMembershipNotFound) {
		t.Fatalf("expected grant not found, got %v", deleteErr)
	}
	grant.PrincipalID = userID
	if _, grantErr := grantRepo.Upsert(ctx, grant); grantErr != nil {
		t.Fatal(grantErr)
	}
	exec(`DELETE FROM projects WHERE id=$1`, projectID)
	if _, getErr := grantRepo.Get(ctx, projectID, userID); !errors.Is(getErr, repository.ErrProjectMembershipNotFound) {
		t.Fatalf("project deletion did not remove membership: %v", getErr)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, insertErr := tx.ExecContext(ctx, insertPrincipal, missingID, "service_account", "user", "active"); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO service_accounts (id,slug,display_name,created_by_principal_id,created_at,updated_at)
		VALUES ($1,$1::uuid::text,'Machine',$2,now(),now())`, missingID, userID); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, immediateErr := tx.ExecContext(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); immediateErr != nil {
		t.Fatalf("service account should not require a human profile: %v", immediateErr)
	}
	_, mismatchErr := tx.ExecContext(ctx, insertProfile, missingID, "machine@example.test")
	requirePrincipalSQLState(t, mismatchErr, "23503")
}

func TestPrincipalPersistenceRefreshAndBootstrapPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	users := NewUserRepository(db)
	userService := service.NewUserService(users)
	email := uuid.NewString() + "@example.test"
	ready := make(chan struct{}, 2)
	gate := make(chan struct{})
	bootstrap := service.NewUserService(gatedPrincipalCreate{UserRepository: users, ready: ready, release: gate})
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- bootstrap.BootstrapAdmins(ctx, map[string]struct{}{email: {}}) }()
	}
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(gate)
	for range 2 {
		select {
		case bootstrapErr := <-results:
			if bootstrapErr != nil {
				t.Fatal(bootstrapErr)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	user, err := users.GetByEmail(ctx, email)
	if err != nil || user.GlobalRole != domain.GlobalRoleAdmin {
		t.Fatalf("bootstrap did not create one admin: %+v %v", user, err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM principals WHERE id=$1`, user.ID) })
	loaded, release := make(chan struct{}), make(chan struct{})
	oidc := service.NewUserService(gatedPrincipalLookup{UserRepository: users, loaded: loaded, release: release})
	refresh := make(chan error, 1)
	go func() {
		displayName := "OIDC refresh"
		updated, refreshErr := oidc.ResolveOIDCUser(ctx, email, &displayName)
		if refreshErr == nil && (updated.GlobalRole != domain.GlobalRoleUser || updated.DisplayName == nil || *updated.DisplayName != displayName) {
			refreshErr = errors.New("OIDC refresh replayed stale administrator role or lost profile patch")
		}
		refresh <- refreshErr
	}()
	select {
	case <-loaded:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	role := "user"
	if _, demoteErr := userService.UpdateUser(ctx, user.ID, service.UpdateUserInput{GlobalRole: &role}); demoteErr != nil {
		t.Fatal(demoteErr)
	}
	close(release)
	if refreshErr := <-refresh; refreshErr != nil {
		t.Fatal(refreshErr)
	}
	if bootstrapErr := userService.BootstrapAdmins(ctx, map[string]struct{}{email: {}}); bootstrapErr != nil {
		t.Fatal(bootstrapErr)
	}
	promoted, err := users.GetByID(ctx, user.ID)
	if err != nil || promoted.GlobalRole != domain.GlobalRoleAdmin {
		t.Fatalf("active bootstrap promotion failed: %+v %v", promoted, err)
	}
	staleLookup, staleRelease := make(chan struct{}), make(chan struct{})
	staleOIDC := service.NewUserService(gatedPrincipalLookup{UserRepository: users, loaded: staleLookup, release: staleRelease})
	go func() {
		staleName := "Stale OIDC name"
		_, resolveErr := staleOIDC.ResolveOIDCUser(ctx, email, &staleName)
		refresh <- resolveErr
	}()
	select {
	case <-staleLookup:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	newEmail := uuid.NewString() + "@example.test"
	if _, renameErr := userService.UpdateUser(ctx, user.ID, service.UpdateUserInput{Email: &newEmail}); renameErr != nil {
		t.Fatal(renameErr)
	}
	close(staleRelease)
	if refreshErr := <-refresh; !errors.Is(refreshErr, repository.ErrInvalidHumanIdentity) {
		t.Fatalf("stale OIDC refresh accepted renamed identity: %v", refreshErr)
	}
	renamed, err := users.GetByID(ctx, user.ID)
	if err != nil || renamed.Email != newEmail || renamed.DisplayName == nil || *renamed.DisplayName != "OIDC refresh" {
		t.Fatalf("stale refresh modified renamed profile: %+v %v", renamed, err)
	}
	email = newEmail
	tokens := NewAPITokenRepository(db)
	patService := service.NewAPITokenService(tokens, users)
	pat, err := patService.CreateAPIToken(ctx, service.CreateAPITokenInput{UserID: user.ID, Name: "CLI", Scopes: []string{"build:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE principals SET status='inactive', global_role='user' WHERE id=$1`, user.ID); updateErr != nil {
		t.Fatal(updateErr)
	}
	if bootstrapErr := userService.BootstrapAdmins(ctx, map[string]struct{}{email: {}}); bootstrapErr != nil {
		t.Fatal(bootstrapErr)
	}
	inactive, err := users.GetByID(ctx, user.ID)
	if err != nil || inactive.PrincipalStatus != domain.PrincipalStatusInactive || inactive.GlobalRole != domain.GlobalRoleUser {
		t.Fatalf("bootstrap modified inactive principal: %+v %v", inactive, err)
	}
	if _, resolveErr := userService.ResolveHeaderUser(ctx, email, nil); !errors.Is(resolveErr, repository.ErrInactiveHumanIdentity) {
		t.Fatalf("header accepted inactive identity: %v", resolveErr)
	}
	if _, authErr := patService.AuthenticateAPIToken(ctx, pat.PlaintextToken); !errors.Is(authErr, service.ErrAPITokenOwnerInvalid) {
		t.Fatalf("PAT accepted inactive identity: %v", authErr)
	}
	stored, err := tokens.GetByHash(ctx, pat.Token.TokenHash)
	if err != nil || stored.LastUsedAt != nil {
		t.Fatalf("denied PAT touched last-used timestamp: %+v %v", stored.LastUsedAt, err)
	}
}

func TestPrincipalPersistenceAdministratorProtectionPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	users := NewUserRepository(db)
	userService := service.NewUserService(users)
	assertAdministratorPopulation(t, ctx, db, 0)
	ordinary := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	if deleteErr := users.Delete(ctx, ordinary.ID, nil); deleteErr != nil {
		t.Fatalf("unrelated deletion on an empty installation: %v", deleteErr)
	}
	email := uuid.NewString() + "@example.test"
	if bootstrapErr := userService.BootstrapAdmins(ctx, map[string]struct{}{email: {}}); bootstrapErr != nil {
		t.Fatal(bootstrapErr)
	}
	first, err := users.GetByEmail(ctx, email)
	if err != nil || first.GlobalRole != domain.GlobalRoleAdmin || first.PrincipalStatus != domain.PrincipalStatusActive {
		t.Fatalf("first administrator: %+v, %v", first, err)
	}
	cleanupAdministratorTestUser(t, db, first.ID)
	inactive := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	if _, statusErr := db.ExecContext(ctx, `UPDATE principals SET status='inactive' WHERE id=$1`, inactive.ID); statusErr != nil {
		t.Fatal(statusErr)
	}
	if bootstrapErr := userService.BootstrapAdmins(ctx, map[string]struct{}{email: {}, inactive.Email: {}}); bootstrapErr != nil {
		t.Fatal(bootstrapErr)
	}
	if current, getErr := users.GetByEmail(ctx, email); getErr != nil || current.ID != first.ID {
		t.Fatalf("repeat bootstrap replaced the identity: %+v, %v", current, getErr)
	}
	if current, getErr := users.GetByID(ctx, inactive.ID); getErr != nil || current.PrincipalStatus != domain.PrincipalStatusInactive || current.GlobalRole != domain.GlobalRoleAdmin {
		t.Fatalf("repeat bootstrap modified inactive admin: %+v, %v", current, getErr)
	}
	machineID := uuid.NewString()
	if _, createErr := db.ExecContext(ctx, `WITH machine AS (
		INSERT INTO principals(id,kind,global_role,status,created_at,updated_at)
		VALUES ($1,'service_account','user','active',now(),now()) RETURNING id)
		INSERT INTO service_accounts(id,slug,display_name,created_by_principal_id,created_at,updated_at)
		SELECT id,id::text,'Machine',$2,now(),now() FROM machine`, machineID, first.ID); createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() {
		_, cleanupErr := db.Exec(`WITH removed AS (DELETE FROM service_accounts WHERE id=$1) DELETE FROM principals WHERE id=$1`, machineID)
		if cleanupErr != nil {
			t.Error(cleanupErr)
		}
	})
	assertAdministratorPopulation(t, ctx, db, 1)

	second := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	actor := domain.AuditActor{PrincipalID: first.ID, RequestID: uuid.NewString()}
	otherActor := domain.AuditActor{PrincipalID: second.ID, RequestID: uuid.NewString()}
	brokenActor := domain.AuditActor{PrincipalID: first.ID}
	admin, user := domain.GlobalRoleAdmin, domain.GlobalRoleUser
	name := "Must roll back"
	patch := repository.UserPatch{GlobalRole: &user, SetDisplayName: true, DisplayName: &name, AuditActor: &actor, UpdatedAt: time.Now()}
	if _, updateErr := users.Update(ctx, first.ID, patch); !errors.Is(updateErr, repository.ErrLastActiveHumanAdministrator) {
		t.Fatalf("last admin demotion: %v", updateErr)
	}
	projectID := uuid.NewString()
	if _, createErr := db.ExecContext(ctx, `INSERT INTO projects (id,name,slug,created_at,updated_at) VALUES ($1,'Cascade test',$1::uuid::text,now(),now())`, projectID); createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, projectID) })
	if _, createErr := db.ExecContext(ctx, `INSERT INTO project_memberships VALUES ($1,$2,'viewer',now(),now())`, projectID, first.ID); createErr != nil {
		t.Fatal(createErr)
	}
	tokenService := service.NewAPITokenService(NewAPITokenRepository(db), users)
	token, err := tokenService.CreateAPIToken(ctx, service.CreateAPITokenInput{UserID: first.ID, Name: "Cascade test", Scopes: []string{"build:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if deleteErr := users.Delete(ctx, first.ID, &actor); !errors.Is(deleteErr, repository.ErrLastActiveHumanAdministrator) {
		t.Fatalf("last admin deletion: %v", deleteErr)
	}
	assertUnchanged := func() {
		t.Helper()
		if current, getErr := users.GetByID(ctx, first.ID); getErr != nil || current.GlobalRole != admin || current.DisplayName != nil || !current.UpdatedAt.Equal(first.UpdatedAt) {
			t.Fatalf("rollback did not preserve profile and role: %+v, %v", current, getErr)
		}
		if _, grantErr := NewProjectMembershipRepository(db).Get(ctx, projectID, first.ID); grantErr != nil {
			t.Fatalf("rollback lost membership: %v", grantErr)
		}
		if _, tokenErr := tokenService.AuthenticateAPIToken(ctx, token.PlaintextToken); tokenErr != nil {
			t.Fatalf("rollback lost PAT: %v", tokenErr)
		}
	}
	assertUnchanged()
	if _, updateErr := users.Update(ctx, second.ID, repository.UserPatch{GlobalRole: &admin, AuditActor: &actor, UpdatedAt: time.Now()}); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, updateErr := users.Update(ctx, second.ID, repository.UserPatch{GlobalRole: &admin, AuditActor: &actor, UpdatedAt: time.Now()}); updateErr != nil {
		t.Fatal(updateErr)
	}
	patch.AuditActor = &brokenActor
	_, auditUpdateErr := users.Update(ctx, first.ID, patch)
	requirePrincipalSQLState(t, auditUpdateErr, "23514")
	requirePrincipalSQLState(t, users.Delete(ctx, first.ID, &brokenActor), "23514")
	assertUnchanged()
	assertAdministratorPopulation(t, ctx, db, 2)

	otherDB, _ := administratorTestConnection(t, ctx)
	if _, updateErr := NewUserRepository(otherDB).Update(ctx, first.ID, repository.UserPatch{GlobalRole: &user, AuditActor: &actor, UpdatedAt: time.Now()}); updateErr != nil {
		t.Fatal(updateErr)
	}
	assertAdministratorPopulation(t, ctx, db, 1)
	if _, updateErr := users.Update(ctx, first.ID, repository.UserPatch{GlobalRole: &admin, AuditActor: &otherActor, UpdatedAt: time.Now()}); updateErr != nil {
		t.Fatal(updateErr)
	}
	if deleteErr := users.Delete(ctx, first.ID, &actor); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if _, getErr := users.GetByID(ctx, first.ID); !errors.Is(getErr, repository.ErrUserNotFound) {
		t.Fatalf("successful self-delete did not remove profile: %v", getErr)
	}
	assertAdministratorPopulation(t, ctx, db, 1)
	rows, err := db.QueryContext(ctx, `SELECT actor_principal_id,target_principal_id,operation,request_id,outcome,
		metadata='{}'::jsonb AND project_id IS NULL AND credential_id IS NULL
		FROM audit_events WHERE target_principal_id IN ($1,$2) ORDER BY occurred_at`, first.ID, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for _, want := range []struct {
		actor     domain.AuditActor
		target    string
		operation domain.AuditOperation
	}{
		{actor, second.ID, domain.AuditHumanUserPromote},
		{actor, first.ID, domain.AuditHumanUserDemote},
		{otherActor, first.ID, domain.AuditHumanUserPromote},
		{actor, first.ID, domain.AuditHumanUserDeleteAdmin},
	} {
		var actualActor, target, requestID, outcome string
		var operation domain.AuditOperation
		var emptyMetadata bool
		if !rows.Next() {
			t.Fatalf("missing %s event: %v", want.operation, rows.Err())
		}
		if scanErr := rows.Scan(&actualActor, &target, &operation, &requestID, &outcome, &emptyMetadata); scanErr != nil {
			t.Fatal(scanErr)
		}
		if actualActor != want.actor.PrincipalID || requestID != want.actor.RequestID || target != want.target || operation != want.operation || outcome != "success" || !emptyMetadata {
			t.Fatalf("unexpected audit event: actor=%s target=%s operation=%s request=%s outcome=%s empty=%v", actualActor, target, operation, requestID, outcome, emptyMetadata)
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("unexpected additional audit event or error: %v", rows.Err())
	}
}

func TestPrincipalPersistenceAdministratorConcurrencyPostgres(t *testing.T) {
	for _, test := range []struct {
		first, second string
		firstRejects  bool
		secondRejects bool
		remaining     int
	}{
		{"demote", "demote", false, true, 1},
		{"delete", "delete", false, true, 1},
		{"demote", "delete", false, true, 1},
		{"promote", "delete", false, false, 1},
		{"delete", "promote", true, false, 2},
		{"bootstrap-create", "delete", false, false, 1},
		{"delete", "bootstrap-create", true, false, 2},
		{"bootstrap-promote", "demote", false, false, 1},
		{"demote", "bootstrap-promote", true, false, 2},
	} {
		t.Run(test.first+"_before_"+test.second, func(t *testing.T) {
			db, ctx := principalTestDB(t)
			assertAdministratorPopulation(t, ctx, db, 0)
			firstDB, firstPID := administratorTestConnection(t, ctx)
			secondDB, secondPID := administratorTestConnection(t, ctx)
			target := func(operation string) domain.User {
				if operation == "bootstrap-create" {
					return domain.User{Email: uuid.NewString() + "@example.test"}
				}
				role := domain.GlobalRoleAdmin
				if operation == "promote" || operation == "bootstrap-promote" {
					role = domain.GlobalRoleUser
				}
				return createAdministratorTestUser(t, ctx, db, role)
			}
			first, second := target(test.first), target(test.second)
			for _, candidate := range []domain.User{first, second} {
				if candidate.ID == "" {
					t.Cleanup(func() {
						if _, cleanupErr := db.Exec(`DELETE FROM principals WHERE human_profile_id=(SELECT id FROM users WHERE email=$1)`, candidate.Email); cleanupErr != nil {
							t.Error(cleanupErr)
						}
					})
				}
			}
			coordinator, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = coordinator.Rollback() }()
			var coordinatorPID int
			if scanErr := coordinator.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&coordinatorPID); scanErr != nil {
				t.Fatal(scanErr)
			}
			if test.first == "bootstrap-create" {
				if _, lockErr := coordinator.ExecContext(ctx, `LOCK TABLE users IN SHARE MODE`); lockErr != nil {
					t.Fatal(lockErr)
				}
			} else if _, lockErr := coordinator.ExecContext(ctx, `SELECT id FROM principals WHERE id=$1 FOR UPDATE`, first.ID); lockErr != nil {
				t.Fatal(lockErr)
			}
			firstResult, secondResult := make(chan error, 1), make(chan error, 1)
			go func() { firstResult <- runAdministratorMutation(ctx, firstDB, first, test.first) }()
			waitForAdministratorLock(t, ctx, db, firstPID, coordinatorPID, true)
			go func() { secondResult <- runAdministratorMutation(ctx, secondDB, second, test.second) }()
			waitForAdministratorLock(t, ctx, db, secondPID, firstPID, false)
			if commitErr := coordinator.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			assertAdministratorMutation(t, ctx, firstResult, test.firstRejects)
			assertAdministratorMutation(t, ctx, secondResult, test.secondRejects)
			assertAdministratorPopulation(t, ctx, db, test.remaining)
		})
	}

	t.Run("cancelled_waiter_releases_transaction", func(t *testing.T) {
		db, ctx := principalTestDB(t)
		admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
		candidate := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
		waitingDB, waitingPID := administratorTestConnection(t, ctx)
		nextDB, _ := administratorTestConnection(t, ctx)
		coordinator, err := NewUserRepository(db).beginUserMutation(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = coordinator.Rollback() }()
		var coordinatorPID int
		if scanErr := coordinator.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&coordinatorPID); scanErr != nil {
			t.Fatal(scanErr)
		}
		operationContext, cancel := context.WithCancel(ctx)
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- runAdministratorMutation(operationContext, waitingDB, admin, "delete") }()
		waitForAdministratorLock(t, ctx, db, waitingPID, coordinatorPID, false)
		cancel()
		select {
		case waitErr := <-result:
			if !errors.Is(waitErr, context.Canceled) {
				t.Fatalf("lock wait cancellation: %v", waitErr)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if rollbackErr := coordinator.Rollback(); rollbackErr != nil {
			t.Fatal(rollbackErr)
		}
		if promoteErr := runAdministratorMutation(ctx, nextDB, candidate, "promote"); promoteErr != nil {
			t.Fatalf("another writer could not acquire the lock: %v", promoteErr)
		}
		assertAdministratorPopulation(t, ctx, db, 2)
	})
}

func administratorTestConnection(t *testing.T, ctx context.Context) (*sql.DB, int) {
	t.Helper()
	db := openNotificationIntegrationDB(t)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { closeNotificationIntegrationDB(t, db) })
	if _, err := db.ExecContext(ctx, `SET default_transaction_isolation TO 'repeatable read'`); err != nil {
		t.Fatal(err)
	}
	var pid int
	if err := db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return db, pid
}

func waitForAdministratorLock(t *testing.T, ctx context.Context, observer *sql.DB, waitingPID, blockingPID int, granted bool) {
	t.Helper()
	for {
		var blocked bool
		err := observer.QueryRowContext(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1)) AND EXISTS (
			SELECT 1 FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND classid=$3::oid AND objid=$4::oid AND objsubid=2 AND granted=$5)`,
			waitingPID, blockingPID, humanAdministratorLockClass, humanAdministratorLockObject, granted).Scan(&blocked)
		if err != nil {
			t.Fatalf("waiting for backend %d to block on %d (advisory granted=%v): %v", waitingPID, blockingPID, granted, err)
		}
		if blocked {
			return
		}
	}
}

func runAdministratorMutation(ctx context.Context, db *sql.DB, target domain.User, operation string) error {
	users := NewUserRepository(db)
	role := domain.GlobalRoleAdmin
	switch operation {
	case "bootstrap-create", "bootstrap-promote":
		return service.NewUserService(users).BootstrapAdmins(ctx, map[string]struct{}{target.Email: {}})
	case "delete":
		return users.Delete(ctx, target.ID, nil)
	case "demote":
		role = domain.GlobalRoleUser
	}
	_, err := users.Update(ctx, target.ID, repository.UserPatch{GlobalRole: &role, UpdatedAt: time.Now()})
	return err
}

func assertAdministratorMutation(t *testing.T, ctx context.Context, result <-chan error, rejects bool) {
	t.Helper()
	select {
	case err := <-result:
		if (rejects && !errors.Is(err, repository.ErrLastActiveHumanAdministrator)) || (!rejects && err != nil) {
			t.Fatalf("administrator mutation rejected=%v: %v", rejects, err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func createAdministratorTestUser(t *testing.T, ctx context.Context, db *sql.DB, role domain.GlobalRole) domain.User {
	t.Helper()
	user, err := service.NewUserService(NewUserRepository(db)).CreateUser(ctx, service.CreateUserInput{
		Email: uuid.NewString() + "@example.test", GlobalRole: string(role),
	})
	if err != nil {
		t.Fatal(err)
	}
	cleanupAdministratorTestUser(t, db, user.ID)
	return user
}

func cleanupAdministratorTestUser(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM audit_events WHERE target_principal_id=$1`, id); err != nil {
			t.Error(err)
		}
		if _, err := db.Exec(`DELETE FROM principals WHERE id=$1`, id); err != nil {
			t.Error(err)
		}
	})
}

func assertAdministratorPopulation(t *testing.T, ctx context.Context, db *sql.DB, want int) {
	t.Helper()
	var count int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM principals p JOIN users u ON u.id = p.id
		WHERE p.kind='human' AND p.global_role='admin' AND p.status='active'`).Scan(&count)
	if err != nil || count != want {
		t.Fatalf("eligible human administrators: got %d, want %d: %v", count, want, err)
	}
}

type gatedPrincipalCreate struct {
	repository.UserRepository
	ready   chan<- struct{}
	release <-chan struct{}
}

func (gate gatedPrincipalCreate) Create(ctx context.Context, user domain.User) (domain.User, error) {
	gate.ready <- struct{}{}
	select {
	case <-gate.release:
		return gate.UserRepository.Create(ctx, user)
	case <-ctx.Done():
		return domain.User{}, ctx.Err()
	}
}

type gatedPrincipalLookup struct {
	repository.UserRepository
	loaded  chan<- struct{}
	release <-chan struct{}
}

func (gate gatedPrincipalLookup) GetByEmail(ctx context.Context, email string) (domain.User, error) {
	user, err := gate.UserRepository.GetByEmail(ctx, email)
	close(gate.loaded)
	select {
	case <-gate.release:
		return user, err
	case <-ctx.Done():
		return domain.User{}, ctx.Err()
	}
}

func principalTestDB(t *testing.T) (*sql.DB, context.Context) {
	t.Helper()
	db := openNotificationIntegrationDB(t)
	t.Cleanup(func() { closeNotificationIntegrationDB(t, db) })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return db, ctx
}

func requirePrincipalSQLState(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("expected SQLSTATE %s, got %v", code, err)
	}
}

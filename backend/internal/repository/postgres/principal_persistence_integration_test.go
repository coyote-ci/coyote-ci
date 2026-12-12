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
	if deleteErr := userService.DeleteUser(ctx, created.ID); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if deleteErr := userService.DeleteUser(ctx, created.ID); !errors.Is(deleteErr, repository.ErrUserNotFound) {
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

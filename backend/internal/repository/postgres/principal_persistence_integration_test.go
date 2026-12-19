package postgres

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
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
	brokenEmail := uuid.NewString() + "@example.test"
	brokenActor := domain.AuditActor{PrincipalID: created.ID}
	_, failedProvision := userService.CreateUser(ctx, service.CreateUserInput{Email: brokenEmail, AuditActor: &brokenActor})
	requireInvalidAuditEvent(t, failedProvision)
	if _, readErr := users.GetByEmail(ctx, brokenEmail); !errors.Is(readErr, repository.ErrUserNotFound) {
		t.Fatalf("failed audit did not roll back provisioning: %v", readErr)
	}
	actor := domain.HumanAuditActor(created.ID, domain.AuditOriginOIDC, uuid.NewString())
	other, createErr := userService.CreateUser(ctx, service.CreateUserInput{Email: uuid.NewString() + "@example.test", AuditActor: &actor})
	if createErr != nil {
		t.Fatal(createErr)
	}
	cleanupAdministratorTestUser(t, db, other.ID)
	profileName := "Updated profile"
	profilePatch := service.UpdateUserInput{DisplayName: service.OptionalStringPatch{Set: true, Value: &profileName}, AuditActor: &actor}
	for range 2 {
		if _, profileErr := userService.UpdateUser(ctx, other.ID, profilePatch); profileErr != nil {
			t.Fatal(profileErr)
		}
	}
	var auditCount, distinctOperations int
	if readErr := db.QueryRowContext(ctx, `SELECT count(*), count(DISTINCT operation) FROM audit_events WHERE target_principal_id=$1
		AND actor_principal_id=$2 AND request_id=$3 AND metadata='{}' AND operation IN ('human_user.provision','human_user.profile_update')`,
		other.ID, created.ID, actor.RequestID).Scan(&auditCount, &distinctOperations); readErr != nil || auditCount != 2 || distinctOperations != 2 {
		t.Fatalf("provision/profile events=%d: %v", auditCount, readErr)
	}
	role, name := "user", "Renamed"
	rolePatch := domain.GlobalRoleUser
	if _, updateErr := users.Update(ctx, created.ID, repository.UserPatch{ExpectedEmail: &other.Email, GlobalRole: &rolePatch}); !errors.Is(updateErr, repository.ErrInvalidHumanIdentity) {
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
	disabled, disableErr := userService.SetHumanStatus(ctx, created.ID, domain.PrincipalStatusInactive, actor)
	if disableErr != nil || disabled.AuthGeneration != created.AuthGeneration+1 {
		t.Fatalf("disable: %+v, %v", disabled, disableErr)
	}
	if repeated, repeatErr := userService.SetHumanStatus(ctx, created.ID, domain.PrincipalStatusInactive, actor); repeatErr != nil || repeated.AuthGeneration != disabled.AuthGeneration {
		t.Fatalf("repeat disable: %+v, %v", repeated, repeatErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM audit_events WHERE target_principal_id=$1`, created.ID) })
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
	t.Cleanup(func() { clearAuditHumanFixture(t, db, email) })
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
	loaded, release := make(chan struct{}), make(chan struct{})
	approveOIDCFixture(t, ctx, users, user.ID, "https://issuer.example")
	oidc := service.NewUserService(gatedPrincipalLookup{UserRepository: users, loaded: loaded, release: release})
	refresh := make(chan error, 1)
	go func() {
		displayName := "OIDC refresh"
		updated, refreshErr := oidc.ResolveOIDCUser(ctx, "https://issuer.example", user.ID, email, &displayName, oidcFixtureAdmission("https://issuer.example"))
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
	staleName := "Stale OIDC name"
	if _, resolveErr := userService.ResolveOIDCUser(ctx, "https://issuer.example", "different-subject", email, &staleName, oidcFixtureAdmission("https://issuer.example")); !errors.Is(resolveErr, service.ErrUserNotPreauthorized) {
		t.Fatalf("different subject was accepted for bound profile: %v", resolveErr)
	}
	bound, resolveErr := userService.ResolveOIDCUser(ctx, "https://issuer.example", user.ID, "changed@example.test", nil, domain.OIDCAdmission{})
	if resolveErr != nil || bound.ID != user.ID || bound.AuthGeneration != 1 || bound.Email != email || bound.DisplayName == nil || *bound.DisplayName != "OIDC refresh" {
		t.Fatalf("bound subject did not retain the original profile: %+v %v", bound, resolveErr)
	}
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
	if _, resolveErr := userService.ResolveOIDCUser(ctx, "https://issuer.example", user.ID, email, nil, domain.OIDCAdmission{}); !errors.Is(resolveErr, repository.ErrInactiveHumanIdentity) {
		t.Fatalf("OIDC accepted inactive identity: %v", resolveErr)
	}
	if _, issueErr := patService.CreateAPIToken(ctx, service.CreateAPITokenInput{UserID: user.ID, Name: "Inactive", Scopes: []string{"build:read"}}); !errors.Is(issueErr, repository.ErrInactiveHumanIdentity) {
		t.Fatalf("PAT issuance accepted inactive identity: %v", issueErr)
	}
	if _, authErr := patService.AuthenticateAPIToken(ctx, pat.PlaintextToken); !errors.Is(authErr, service.ErrAPITokenOwnerInvalid) {
		t.Fatalf("PAT accepted inactive identity: %v", authErr)
	}
	stored, err := tokens.GetByHash(ctx, pat.Token.TokenHash)
	if err != nil || stored.LastUsedAt != nil {
		t.Fatalf("denied PAT touched last-used timestamp: %+v %v", stored.LastUsedAt, err)
	}
}

func TestPrincipalPersistenceCookieGenerationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	other := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	profiles := NewUserRepository(db)
	users := service.NewUserService(profiles)
	const issuer = "https://issuer.example"
	subject := uuid.NewString()
	admission := approveOIDCFixture(t, ctx, profiles, owner.ID, issuer)
	if _, resolveErr := users.ResolveOIDCUser(ctx, issuer, subject, "unprovisioned@example.test", nil, admission); !errors.Is(resolveErr, service.ErrUserNotPreauthorized) {
		t.Fatalf("unknown identity was not rejected: %v", resolveErr)
	}
	badName := "invalid\x00display name"
	_, failedBind := profiles.ResolveOIDC(ctx, issuer, subject, owner.Email, &badName, time.Now(), admission)
	requirePrincipalSQLState(t, failedBind, "22021")
	var unbound bool
	if readErr := db.QueryRowContext(ctx, `SELECT oidc_issuer IS NULL AND oidc_subject IS NULL AND display_name IS NULL FROM users WHERE id=$1`, owner.ID).Scan(&unbound); readErr != nil || !unbound {
		t.Fatalf("failed display-name synchronization was not rolled back: %v", readErr)
	}
	bound, err := users.ResolveOIDCUser(ctx, issuer, subject, owner.Email, nil, admission)
	if err != nil || bound.ID != owner.ID || bound.AuthGeneration != 1 {
		t.Fatalf("first binding returned generation %d: %v", bound.AuthGeneration, err)
	}
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "postgres test fixture"})
	if err != nil {
		t.Fatal(err)
	}
	mint := func(snapshot domain.User) *http.Cookie {
		t.Helper()
		writer := httptest.NewRecorder()
		if createErr := sessions.CreateSession(writer, snapshot.ID, snapshot.AuthGeneration); createErr != nil {
			t.Fatal(createErr)
		}
		return writer.Result().Cookies()[0]
	}
	handler := auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions}, users)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	assertCookie := func(cookie *http.Cookie, want int) {
		t.Helper()
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
		request.AddCookie(cookie)
		writer := httptest.NewRecorder()
		handler.ServeHTTP(writer, request)
		if writer.Code != want {
			t.Fatalf("cookie status=%d, want %d", writer.Code, want)
		}
	}
	old := mint(bound)
	assertCookie(old, http.StatusNoContent)
	var oldHeaderRequest *http.Request
	headerHandler := auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeHeader}, users)(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		oldHeaderRequest = request
	}))
	headerRequest := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	headerRequest.Header.Set("X-Coyote-User-Email", owner.Email)
	headerHandler.ServeHTTP(httptest.NewRecorder(), headerRequest)
	if oldHeaderRequest == nil {
		t.Fatal("active trusted-header identity did not authenticate")
	}
	if _, recheckErr := auth.RecheckHumanSession(ctx, oldHeaderRequest); recheckErr != nil {
		t.Fatal(recheckErr)
	}
	actor := domain.HumanAuditActor(other.ID, domain.AuditOriginOIDC, uuid.NewString())
	if _, mutationErr := profiles.SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusInactive, actor, time.Now()); mutationErr != nil {
		t.Fatal(mutationErr)
	}
	if snapshot, repeatErr := profiles.SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusInactive, actor, time.Now()); repeatErr != nil || snapshot.AuthGeneration != 2 {
		t.Fatalf("repeated disable changed generation: %+v, %v", snapshot, repeatErr)
	}
	assertCookie(old, http.StatusUnauthorized)
	if _, recheckErr := auth.RecheckHumanSession(ctx, oldHeaderRequest); recheckErr == nil {
		t.Fatal("disabled human retained trusted-header stream authorization")
	}
	if _, resolveErr := users.ResolveOIDCUser(ctx, issuer, subject, owner.Email, nil, admission); !errors.Is(resolveErr, repository.ErrInactiveHumanIdentity) {
		t.Fatalf("disabled bound OIDC identity: %v", resolveErr)
	}
	if _, resolveErr := users.ResolveHeaderUser(ctx, owner.Email, nil); !errors.Is(resolveErr, repository.ErrInactiveHumanIdentity) {
		t.Fatalf("disabled trusted-header identity: %v", resolveErr)
	}
	if bootstrapErr := users.BootstrapAdmins(ctx, map[string]struct{}{owner.Email: {}}); bootstrapErr != nil {
		t.Fatal(bootstrapErr)
	}
	if inactive, readErr := profiles.GetByID(ctx, owner.ID); readErr != nil || inactive.PrincipalStatus != domain.PrincipalStatusInactive || inactive.GlobalRole != owner.GlobalRole {
		t.Fatalf("bootstrap changed disabled identity: %+v, %v", inactive, readErr)
	}
	if _, mutationErr := profiles.SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusActive, actor, time.Now()); mutationErr != nil {
		t.Fatal(mutationErr)
	}
	if _, repeatErr := profiles.SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusActive, actor, time.Now()); repeatErr != nil {
		t.Fatal(repeatErr)
	}
	var events int
	if countErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND operation IN ('human_user.disable','human_user.reactivate')`, owner.ID).Scan(&events); countErr != nil || events != 2 {
		t.Fatalf("lifecycle event count: %d, %v", events, countErr)
	}
	assertCookie(old, http.StatusUnauthorized)
	if _, recheckErr := auth.RecheckHumanSession(ctx, oldHeaderRequest); recheckErr == nil {
		t.Fatal("reactivation restored old trusted-header stream authorization")
	}
	reactivated, resolveErr := users.ResolveOIDCUser(ctx, issuer, subject, other.Email, nil, admission)
	if resolveErr != nil || reactivated.ID != owner.ID || reactivated.AuthGeneration != 2 {
		t.Fatalf("reactivated binding returned generation %d: %v", reactivated.AuthGeneration, resolveErr)
	}
	assertCookie(mint(reactivated), http.StatusNoContent)
}

func TestPrincipalPersistenceOIDCTenantAdmissionPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	profiles := NewUserRepository(db)
	users := service.NewUserService(profiles)
	user := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	const issuer = "https://admission-fixture.example"
	subject := uuid.NewString()
	if _, resolveErr := users.ResolveOIDCUser(ctx, issuer, subject, user.Email, nil, oidcFixtureAdmission(issuer)); !errors.Is(resolveErr, service.ErrUserNotPreauthorized) {
		t.Fatalf("unexpected first-bind denial: %v", resolveErr)
	}
	var unbound bool
	if readErr := db.QueryRowContext(ctx, `SELECT oidc_issuer IS NULL AND oidc_subject IS NULL FROM users WHERE id = $1`, user.ID).Scan(&unbound); readErr != nil || !unbound {
		t.Fatalf("denied first bind modified the profile: %v", readErr)
	}
	admission := approveOIDCFixture(t, ctx, profiles, user.ID, issuer)
	for _, wrong := range []domain.OIDCAdmission{
		{OIDCAuthority: domain.OIDCAuthority{RegistrationID: "wrong", Tenant: admission.Tenant}, TenantVerified: true, EmailVerified: true},
		{OIDCAuthority: domain.OIDCAuthority{RegistrationID: admission.RegistrationID, Tenant: "wrong"}, TenantVerified: true, EmailVerified: true},
		{OIDCAuthority: admission.OIDCAuthority, EmailVerified: true},
		{OIDCAuthority: admission.OIDCAuthority, TenantVerified: true},
	} {
		if _, denyErr := users.ResolveOIDCUser(ctx, issuer, subject, user.Email, nil, wrong); !errors.Is(denyErr, service.ErrUserNotPreauthorized) {
			t.Fatalf("unexpected first-bind result for mismatched evidence: %v", denyErr)
		}
	}
	if _, bindErr := users.ResolveOIDCUser(ctx, issuer, subject, user.Email, nil, admission); bindErr != nil {
		t.Fatalf("eligible first bind failed: %v", bindErr)
	}
	if _, conflictErr := users.ResolveOIDCUser(ctx, issuer, uuid.NewString(), user.Email, nil, admission); !errors.Is(conflictErr, service.ErrUserNotPreauthorized) {
		t.Fatalf("unexpected conflicting bind result: %v", conflictErr)
	}
	if _, conflictErr := users.ResolveOIDCUser(ctx, "https://other.example", subject, user.Email, nil, admission); !errors.Is(conflictErr, service.ErrUserNotPreauthorized) {
		t.Fatalf("unexpected cross-issuer bind result: %v", conflictErr)
	}
	bound, resolveErr := users.ResolveOIDCUser(ctx, issuer, subject, "", nil, domain.OIDCAdmission{})
	if resolveErr != nil || bound.ID != user.ID || bound.AuthGeneration != user.AuthGeneration || bound.Email != user.Email {
		t.Fatalf("established binding did not preserve the human: %+v, %v", bound, resolveErr)
	}
	var binds int
	if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events
		WHERE target_principal_id = $1 AND operation = $2 AND outcome = 'success'`, user.ID, domain.AuditHumanOIDCBind).Scan(&binds); readErr != nil || binds != 1 {
		t.Fatalf("expected exactly one first-bind audit event, got %d: %v", binds, readErr)
	}

	rejected := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	approveOIDCFixture(t, ctx, profiles, rejected.ID, issuer)
	rejectedID := uuid.MustParse(rejected.ID).String()
	if _, fixtureErr := db.ExecContext(ctx, `ALTER TABLE audit_events ADD CONSTRAINT test_oidc_bind_audit_rejection
		CHECK (target_principal_id IS DISTINCT FROM '`+rejectedID+`' OR operation <> '`+string(domain.AuditHumanOIDCBind)+`') NOT VALID`); fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	t.Cleanup(func() {
		if _, cleanupErr := db.Exec(`ALTER TABLE audit_events DROP CONSTRAINT test_oidc_bind_audit_rejection`); cleanupErr != nil {
			t.Error(cleanupErr)
		}
	})
	_, auditErr := users.ResolveOIDCUser(ctx, issuer, uuid.NewString(), rejected.Email, nil, admission)
	requirePrincipalSQLState(t, auditErr, "23514")
	if readErr := db.QueryRowContext(ctx, `SELECT oidc_issuer IS NULL AND oidc_subject IS NULL FROM users WHERE id = $1`, rejected.ID).Scan(&unbound); readErr != nil || !unbound {
		t.Fatalf("failed audit did not roll back the first binding: %v", readErr)
	}
	if approval, getErr := profiles.GetOIDCApproval(ctx, rejected.ID); getErr != nil || approval == nil {
		t.Fatalf("failed audit consumed approval: %v", getErr)
	}
}

func TestPrincipalPersistenceGitHubAdmissionPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	profiles := NewUserRepository(db)
	const origin = "https://ci.example"
	const namespace = "urn:coyote:identity:github.com"
	const projectID = "00000000-0000-0000-0000-000000000001"
	registrationID := uuid.NewString()
	registrations, err := auth.ValidateOIDCProviders([]auth.OIDCProviderConfig{{Kind: auth.ProviderKindGitHub, Label: "GitHub", OIDCConfig: auth.OIDCConfig{
		Registration: auth.OIDCRegistrationConfig{ID: registrationID}, ClientID: "test-client", ClientSecret: "test-secret", RedirectURL: origin + "/auth/callback/" + registrationID,
	}}}, origin)
	if err != nil {
		t.Fatal(err)
	}
	registration := registrations[0]
	pin := registration.Pin()
	if pinErr := profiles.PinOIDCRegistration(ctx, pin); pinErr != nil {
		t.Fatal(pinErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM oidc_registrations WHERE id=$1`, registrationID) })
	users := service.NewUserService(profiles)
	users.WithCatalogOIDCAdmission(profiles, func(ctx context.Context, id string, approval domain.OIDCApproval, actor domain.AuditActor, now time.Time) error {
		if !registration.ValidateApproval(approval) {
			return service.ErrInvalidOIDCApproval
		}
		return profiles.SetOIDCApproval(ctx, id, &approval, actor, now)
	}, nil)
	admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	human := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	other := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	actor := domain.HumanAuditActor(admin.ID, domain.AuditOriginOIDC, uuid.NewString())
	admission := domain.OIDCAdmission{OIDCAuthority: pin.OIDCAuthority, TenantVerified: true}
	const subject = "9223372036854775807"
	deny := func(issuer, candidate, email string) {
		t.Helper()
		if _, denyErr := users.ResolveOIDCUser(ctx, issuer, candidate, email, nil, admission); !errors.Is(denyErr, service.ErrUserNotPreauthorized) {
			t.Fatalf("expected invite-only denial, got %v", denyErr)
		}
	}
	deny(namespace, subject, human.Email)
	const otherIssuer = "https://github-collision.example"
	otherAdmission := approveOIDCFixture(t, ctx, profiles, other.ID, otherIssuer)
	if _, bindErr := users.ResolveOIDCUser(ctx, otherIssuer, subject, other.Email, nil, otherAdmission); bindErr != nil {
		t.Fatal(bindErr)
	}
	approval := domain.OIDCApproval{OIDCAuthority: pin.OIDCAuthority, Method: domain.OIDCExactSubject, Issuer: namespace, Subject: subject}
	if approveErr := users.SetOIDCApproval(ctx, other.ID, &approval, actor); !errors.Is(approveErr, repository.ErrOIDCAlreadyBound) {
		t.Fatalf("could not enforce one binding per human: %v", approveErr)
	}
	if approveErr := users.SetOIDCApproval(ctx, human.ID, &approval, actor); approveErr != nil {
		t.Fatal(approveErr)
	}
	deny(namespace, "123", human.Email)
	deny("https://accounts.google.com", subject, human.Email)
	if revokeErr := users.SetOIDCApproval(ctx, human.ID, nil, actor); revokeErr != nil {
		t.Fatal(revokeErr)
	}
	deny(namespace, subject, human.Email)
	if approveErr := users.SetOIDCApproval(ctx, human.ID, &approval, actor); approveErr != nil {
		t.Fatal(approveErr)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			bound, bindErr := users.ResolveOIDCUser(ctx, namespace, subject, "", nil, admission)
			if bindErr == nil && (bound.ID != human.ID || bound.Email != human.Email || bound.AuthGeneration != human.AuthGeneration) {
				bindErr = errors.New("GitHub login did not resolve the approved profile")
			}
			results <- bindErr
		}()
	}
	for range 2 {
		if bindErr := <-results; bindErr != nil {
			t.Error(bindErr)
		}
	}
	var bindCount, approvalCount int
	if auditErr := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE operation=$2 AND metadata='{}'),
		count(*) FILTER (WHERE operation=$3 AND metadata=jsonb_build_object('registration_id',$4::text,'method','exact_subject'))
		FROM audit_events WHERE target_principal_id=$1`, human.ID, domain.AuditHumanOIDCBind, domain.AuditHumanOIDCApprove, registrationID).
		Scan(&bindCount, &approvalCount); auditErr != nil || bindCount != 1 || approvalCount != 2 {
		t.Fatalf("unexpected first-bind or approval audit record: %d %d %v", bindCount, approvalCount, auditErr)
	}
	if _, grantErr := db.ExecContext(ctx, `INSERT INTO project_memberships VALUES ($1,$2,'viewer',now(),now())`, projectID, human.ID); grantErr != nil {
		t.Fatal(grantErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM project_memberships WHERE principal_id=$1`, human.ID) })
	principal := authorization.NewOIDCSessionPrincipal(human.ID, human.GlobalRole, human.AuthGeneration)
	memberships := service.NewProjectMembershipService(NewProjectRepository(db), NewProjectMembershipRepository(db))
	authorizer := authorization.NewAuthorizer(false, memberships)
	for role, want := range map[domain.ProjectMemberRole]bool{domain.ProjectMemberRoleViewer: true, domain.ProjectMemberRoleMaintainer: false} {
		if allowed, accessErr := authorizer.CanAccessProject(ctx, principal, projectID, role); accessErr != nil || allowed != want {
			t.Fatalf("project role %s: got %t, %v", role, allowed, accessErr)
		}
	}
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test-session-secret"})
	if err != nil {
		t.Fatal(err)
	}
	issued := httptest.NewRecorder()
	if sessionErr := sessions.CreateSession(issued, human.ID, human.AuthGeneration); sessionErr != nil {
		t.Fatal(sessionErr)
	}
	if _, disableErr := profiles.SetHumanStatus(ctx, human.ID, domain.PrincipalStatusInactive, actor, time.Now()); disableErr != nil {
		t.Fatal(disableErr)
	}
	if _, resolveErr := users.ResolveOIDCUser(ctx, namespace, subject, "", nil, admission); !service.IsHumanIdentityRejection(resolveErr) {
		t.Fatalf("disabled GitHub login was not rejected: %v", resolveErr)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	request.AddCookie(issued.Result().Cookies()[0])
	check := auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions}, users)(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		if _, principalErr := auth.PrincipalFromContext(request.Context()); principalErr == nil {
			t.Error("disabled human retained its existing authenticated session")
		}
	}))
	check.ServeHTTP(httptest.NewRecorder(), request)
}

func TestPrincipalPersistenceConcurrentOIDCBindingPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	users := NewUserRepository(db)
	const issuer = "https://issuer.example"
	type resolution struct {
		user domain.User
		err  error
	}
	for _, scenario := range []string{"competing subjects", "competing profiles", "established binding"} {
		t.Run(scenario, func(t *testing.T) {
			first := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
			admission := approveOIDCFixture(t, ctx, users, first.ID, issuer)
			second := first
			firstSubject, secondSubject := uuid.NewString(), uuid.NewString()
			if scenario == "competing profiles" {
				second = createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
				approveOIDCFixture(t, ctx, users, second.ID, issuer)
				secondSubject = firstSubject
			}
			if scenario == "established binding" {
				secondSubject = firstSubject
				if bound, bindErr := users.ResolveOIDC(ctx, issuer, firstSubject, first.Email, nil, time.Now(), admission); bindErr != nil || bound.ID != first.ID {
					t.Fatalf("first binding: %+v, %v", bound, bindErr)
				}
				second.Email = "changed@example.test"
			}
			firstDB, firstPID := humanAuthTestConnection(t, ctx)
			secondDB, secondPID := humanAuthTestConnection(t, ctx)
			blocker, blockerPID := holdHumanAuthPrincipal(t, ctx, db, first.ID)
			defer func() { _ = blocker.Rollback() }()
			resolve := func(connection *sql.DB, subject, email string) <-chan resolution {
				result := make(chan resolution, 1)
				go func() {
					name := "OIDC display name"
					user, resolveErr := NewUserRepository(connection).ResolveOIDC(ctx, issuer, subject, email, &name, time.Now(), admission)
					result <- resolution{user, resolveErr}
				}()
				return result
			}
			firstResult := resolve(firstDB, firstSubject, first.Email)
			waitForHumanAuthBlock(t, ctx, db, firstPID, blockerPID)
			secondResult := resolve(secondDB, secondSubject, second.Email)
			var results []resolution
			if scenario == "competing profiles" {
				winner := <-secondResult
				if winner.err != nil || winner.user.ID != second.ID {
					t.Fatalf("unblocked profile failed to bind: %+v", winner)
				}
				results = append(results, winner)
			} else {
				waitForHumanAuthBlock(t, ctx, db, secondPID, blockerPID)
			}
			if scenario == "established binding" {
				if _, fixtureErr := blocker.ExecContext(ctx, `UPDATE users SET auth_generation=2 WHERE id=$1`, first.ID); fixtureErr != nil {
					t.Fatal(fixtureErr)
				}
				if _, fixtureErr := blocker.ExecContext(ctx, `UPDATE principals SET global_role='admin' WHERE id=$1`, first.ID); fixtureErr != nil {
					t.Fatal(fixtureErr)
				}
			}
			if commitErr := blocker.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			firstResolved := <-firstResult
			results = append(results, firstResolved)
			if scenario != "competing profiles" {
				results = append(results, <-secondResult)
			}
			if scenario == "competing profiles" {
				if !errors.Is(firstResolved.err, repository.ErrInvalidHumanIdentity) {
					t.Fatalf("losing bind error: %v", firstResolved.err)
				}
				var unchanged bool
				if readErr := db.QueryRowContext(ctx, `SELECT oidc_subject IS NULL AND display_name IS NULL FROM users WHERE id=$1`, first.ID).Scan(&unchanged); readErr != nil || !unchanged {
					t.Fatalf("losing profile changed: %v", readErr)
				}
			}
			accepted := 0
			for _, result := range results {
				if errors.Is(result.err, repository.ErrInvalidHumanIdentity) {
					continue
				}
				wantID, wantRole, wantGeneration := second.ID, domain.GlobalRoleUser, int64(1)
				if scenario == "established binding" {
					wantRole, wantGeneration = domain.GlobalRoleAdmin, 2
				}
				if result.err != nil || result.user.ID != wantID || result.user.AuthGeneration != wantGeneration || result.user.GlobalRole != wantRole || result.user.DisplayName == nil || *result.user.DisplayName != "OIDC display name" {
					t.Fatalf("unexpected identity snapshot: %+v", result)
				}
				accepted++
			}
			if (scenario == "established binding" && accepted != 2) || (scenario != "established binding" && accepted != 1) {
				t.Fatalf("accepted %d competing resolutions", accepted)
			}
		})
	}
}

func TestPrincipalPersistenceOIDCPinAndApprovalRevocationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	users := NewUserRepository(db)
	registrationID := uuid.NewString()
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM oidc_registrations WHERE id=$1`, registrationID) })
	user := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	actor := domain.HumanAuditActor(admin.ID, domain.AuditOriginOIDC, uuid.NewString())
	const issuer = "https://accounts.google.com"
	scope := domain.DirectoryScope{RegistrationID: registrationID, Provider: "google_workspace", TenantID: "Cexpected"}
	if pinErr := NewDirectoryRepository(db).PinScope(ctx, scope); pinErr != nil {
		t.Fatal(pinErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM directory_registrations WHERE registration_id=$1`, registrationID) })
	authority := domain.OIDCAuthority{RegistrationID: registrationID, Tenant: scope.TenantID}
	pin := domain.OIDCRegistrationPin{OIDCAuthority: authority, Issuer: issuer, HostedDomain: "example.test", DirectoryTenant: scope.TenantID}
	wrong := pin
	wrong.DirectoryTenant = "Cother"
	if pinErr := users.PinOIDCRegistration(ctx, wrong); !errors.Is(pinErr, repository.ErrOIDCRegistrationConflict) {
		t.Fatalf("schema-70 pin conflict: %v", pinErr)
	}
	for range 2 {
		if pinErr := users.PinOIDCRegistration(ctx, pin); pinErr != nil {
			t.Fatal(pinErr)
		}
	}
	for _, changed := range []domain.OIDCRegistrationPin{
		{OIDCAuthority: authority, Issuer: "https://other.example", DirectoryTenant: scope.TenantID},
		{OIDCAuthority: domain.OIDCAuthority{RegistrationID: registrationID, Tenant: "different"}, Issuer: issuer, DirectoryTenant: scope.TenantID},
	} {
		if pinErr := users.PinOIDCRegistration(ctx, changed); !errors.Is(pinErr, repository.ErrOIDCRegistrationConflict) {
			t.Fatalf("changed pin: %v", pinErr)
		}
	}
	var events int
	if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE operation='oidc_registration.pin'
		AND metadata = jsonb_build_object('registration_id',$1::text)`, registrationID).Scan(&events); readErr != nil || events != 1 {
		t.Fatalf("pin audit events: %d, %v", events, readErr)
	}
	approval := domain.OIDCApproval{OIDCAuthority: authority, Method: domain.OIDCExactSubject, Issuer: "accounts.google.com", Subject: uuid.NewString()}
	admission := domain.OIDCAdmission{OIDCAuthority: authority, TenantVerified: true}
	bootstrap := domain.AuditActor{Origin: domain.AuditOriginBootstrap, RequestID: uuid.NewString()}
	nonAdmin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	if approveErr := users.SetOIDCApproval(ctx, nonAdmin.ID, &approval, bootstrap, time.Now()); !errors.Is(approveErr, repository.ErrOIDCApprovalConflict) {
		t.Fatalf("bootstrap approved a non-administrator: %v", approveErr)
	}
	if approveErr := users.SetOIDCApproval(ctx, user.ID, &approval, domain.AuditActor{}, time.Now()); !errors.Is(approveErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("invalid audit did not fail approval: %v", approveErr)
	}
	if pending, readErr := users.GetOIDCApproval(ctx, user.ID); readErr != nil || pending != nil {
		t.Fatalf("invalid audit persisted approval: %+v, %v", pending, readErr)
	}
	for range 2 {
		if approveErr := users.SetOIDCApproval(ctx, user.ID, &approval, actor, time.Now()); approveErr != nil {
			t.Fatal(approveErr)
		}
	}
	if _, bindErr := users.ResolveOIDC(ctx, issuer, approval.Subject, user.Email, nil, time.Now(), admission); !errors.Is(bindErr, repository.ErrUserNotFound) {
		t.Fatalf("exact approval accepted a different issuer spelling: %v", bindErr)
	}
	revokeDB, revokePID := humanAuthTestConnection(t, ctx)
	bindDB, bindPID := humanAuthTestConnection(t, ctx)
	blocker, blockerPID := holdHumanAuthPrincipal(t, ctx, db, user.ID)
	defer func() { _ = blocker.Rollback() }()
	revoked, bound := make(chan error, 1), make(chan error, 1)
	go func() { revoked <- NewUserRepository(revokeDB).SetOIDCApproval(ctx, user.ID, nil, actor, time.Now()) }()
	waitForHumanAuthBlock(t, ctx, db, revokePID, blockerPID)
	go func() {
		_, bindErr := NewUserRepository(bindDB).ResolveOIDC(ctx, approval.Issuer, approval.Subject, "", nil, time.Now(), admission)
		bound <- bindErr
	}()
	waitForHumanAuthBlock(t, ctx, db, bindPID, blockerPID)
	if commitErr := blocker.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if revokeErr := <-revoked; revokeErr != nil {
		t.Fatal(revokeErr)
	}
	if bindErr := <-bound; !errors.Is(bindErr, repository.ErrUserNotFound) {
		t.Fatalf("callback bypassed committed revocation: %v", bindErr)
	}
	if approveErr := users.SetOIDCApproval(ctx, user.ID, &approval, bootstrap, time.Now()); !errors.Is(approveErr, repository.ErrOIDCApprovalRevoked) {
		t.Fatalf("bootstrap replaced a revoked approval: %v", approveErr)
	}
	assertAuditCount(t, db, ctx, user.ID, `operation='human_user.oidc_approve' AND metadata ? 'method'`, 1)
	assertAuditCount(t, db, ctx, user.ID, `operation='human_user.oidc_revoke' AND metadata->>'method'='exact_subject'`, 1)
	if approveErr := users.SetOIDCApproval(ctx, user.ID, &approval, actor, time.Now()); approveErr != nil {
		t.Fatal(approveErr)
	}
	resolved, bindErr := users.ResolveOIDC(ctx, approval.Issuer, approval.Subject, "", nil, time.Now(), admission)
	if bindErr != nil || resolved.ID != user.ID || resolved.AuthGeneration != user.AuthGeneration {
		t.Fatalf("exact-subject bind: %+v, %v", resolved, bindErr)
	}
	if pending, readErr := users.GetOIDCApproval(ctx, user.ID); readErr != nil || pending != nil {
		t.Fatalf("bind did not consume approval: %+v, %v", pending, readErr)
	}
}

func TestPrincipalPersistenceDisableVersusPrincipalWritersPostgres(t *testing.T) {
	for _, operation := range []string{"oidc", "assign", "change_role"} {
		for _, disableFirst := range []bool{false, true} {
			order := "writer_first"
			if disableFirst {
				order = "disable_first"
			}
			t.Run(operation+"/"+order, func(t *testing.T) {
				db, ctx := principalTestDB(t)
				target := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
				actor := domain.HumanAuditActor(target.ID, domain.AuditOriginOIDC, uuid.NewString())
				const issuer = "https://issuer.example"
				subject := uuid.NewString()
				var admission domain.OIDCAdmission
				if operation == "oidc" {
					admission = approveOIDCFixture(t, ctx, NewUserRepository(db), target.ID, issuer)
				}
				projectID := uuid.NewString()
				grant := domain.ProjectMembership{ProjectID: projectID, PrincipalID: target.ID, Role: domain.ProjectMemberRoleMaintainer}
				if operation != "oidc" {
					if _, projectErr := db.ExecContext(ctx, `INSERT INTO projects (id,name,slug,created_at,updated_at) VALUES ($1,'Lock order',$1::uuid::text,now(),now())`, projectID); projectErr != nil {
						t.Fatal(projectErr)
					}
					t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, projectID) })
					if operation == "change_role" {
						initial := grant
						initial.Role = domain.ProjectMemberRoleViewer
						if _, grantErr := NewProjectMembershipRepository(db).Upsert(ctx, initial); grantErr != nil {
							t.Fatal(grantErr)
						}
					}
				}

				writerDB, writerPID := humanAuthTestConnection(t, ctx)
				disableDB, disablePID := humanAuthTestConnection(t, ctx)
				blocker, blockerPID := holdHumanAuthPrincipal(t, ctx, db, target.ID)
				writeDone, disableDone := make(chan error, 1), make(chan error, 1)
				write := func() {
					if operation == "oidc" {
						_, resolveErr := NewUserRepository(writerDB).ResolveOIDC(ctx, issuer, subject, target.Email, nil, time.Now(), admission)
						writeDone <- resolveErr
						return
					}
					_, grantErr := NewProjectMembershipRepository(writerDB).Upsert(ctx, grant)
					writeDone <- grantErr
				}
				disable := func() {
					_, disableErr := NewUserRepository(disableDB).SetHumanStatus(ctx, target.ID, domain.PrincipalStatusInactive, actor, time.Now())
					disableDone <- disableErr
				}
				if disableFirst {
					go disable()
					waitForAdministratorLock(t, ctx, db, disablePID, blockerPID, true)
					go write()
					waitForHumanAuthBlock(t, ctx, db, writerPID, disablePID)
				} else {
					go write()
					waitForHumanAuthBlock(t, ctx, db, writerPID, blockerPID)
					go disable()
					waitForAdministratorLock(t, ctx, db, disablePID, writerPID, true)
				}
				if commitErr := blocker.Commit(); commitErr != nil {
					t.Fatal(commitErr)
				}
				if disableErr := <-disableDone; disableErr != nil {
					t.Fatal(disableErr)
				}
				writeErr := <-writeDone
				if (disableFirst && !errors.Is(writeErr, repository.ErrInactiveHumanIdentity)) || (!disableFirst && writeErr != nil) {
					t.Fatalf("unexpected %s result after %s: %v", operation, order, writeErr)
				}
				if operation == "oidc" {
					var actual sql.NullString
					if readErr := db.QueryRowContext(ctx, `SELECT oidc_subject FROM users WHERE id=$1`, target.ID).Scan(&actual); readErr != nil {
						t.Fatal(readErr)
					}
					if (disableFirst && actual.Valid) || (!disableFirst && actual.String != subject) {
						t.Fatalf("unexpected persisted OIDC subject after %s: %+v", order, actual)
					}
					return
				}
				members, listErr := NewProjectMembershipRepository(db).ListByProjectID(ctx, projectID)
				if listErr != nil {
					t.Fatal(listErr)
				}
				if disableFirst && operation == "assign" {
					if len(members) != 0 {
						t.Fatalf("disabled human received a grant: %+v", members)
					}
					return
				}
				wantRole := domain.ProjectMemberRoleMaintainer
				if disableFirst {
					wantRole = domain.ProjectMemberRoleViewer
				}
				if len(members) != 1 || members[0].Role != wantRole || members[0].PrincipalStatus != domain.PrincipalStatusInactive {
					t.Fatalf("unexpected retained membership after %s: %+v", order, members)
				}
			})
		}
	}
}

func humanAuthTestConnection(t *testing.T, ctx context.Context) (*sql.DB, int) {
	t.Helper()
	db, pid := administratorTestConnection(t, ctx)
	if _, isolationErr := db.ExecContext(ctx, `SET default_transaction_isolation TO 'read committed'`); isolationErr != nil {
		t.Fatal(isolationErr)
	}
	return db, pid
}

func holdHumanAuthPrincipal(t *testing.T, ctx context.Context, db *sql.DB, id string) (*sql.Tx, int) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var pid int
	if readErr := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); readErr != nil {
		t.Fatal(readErr)
	}
	if _, lockErr := lockHumanPrincipal(ctx, tx, id); lockErr != nil {
		t.Fatal(lockErr)
	}
	return tx, pid
}

func waitForHumanAuthBlock(t *testing.T, ctx context.Context, db *sql.DB, waitingPID, blockingPID int) {
	t.Helper()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var blocked bool
		if readErr := db.QueryRowContext(ctx, `WITH RECURSIVE blockers(pid) AS (
			SELECT unnest(pg_blocking_pids($1)) UNION SELECT unnest(pg_blocking_pids(pid)) FROM blockers
		) SELECT EXISTS (SELECT 1 FROM blockers WHERE pid=$2)`, waitingPID, blockingPID).Scan(&blocked); readErr != nil {
			t.Fatal(readErr)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("backend %d did not block on %d: %v", waitingPID, blockingPID, ctx.Err())
		case <-poll.C:
		}
	}
}

func TestPrincipalPersistenceAdministratorProtectionPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	users := NewUserRepository(db)
	userService := service.NewUserService(users)
	assertAdministratorPopulation(t, ctx, db, 0)
	createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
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
	actor := domain.HumanAuditActor(first.ID, domain.AuditOriginOIDC, uuid.NewString())
	otherActor := domain.HumanAuditActor(second.ID, domain.AuditOriginOIDC, uuid.NewString())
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
	expired, expiredErr := tokenService.CreateAPIToken(ctx, service.CreateAPITokenInput{UserID: first.ID, Name: "Expired", Scopes: []string{"build:read"}})
	if expiredErr != nil {
		t.Fatal(expiredErr)
	}
	previouslyRevoked, priorErr := tokenService.CreateAPIToken(ctx, service.CreateAPITokenInput{UserID: first.ID, Name: "Previously revoked", Scopes: []string{"build:read"}})
	if priorErr != nil {
		t.Fatal(priorErr)
	}
	past := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	if _, fixtureErr := db.ExecContext(ctx, `UPDATE api_tokens SET expires_at=$2, created_at=$2::timestamptz-interval '1 hour' WHERE id=$1`, expired.Token.ID, past); fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	if _, fixtureErr := db.ExecContext(ctx, `UPDATE api_tokens SET revoked_at=$2, updated_at=$2, created_at=$2::timestamptz-interval '1 hour' WHERE id=$1`, previouslyRevoked.Token.ID, past); fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	assertPATRevocations := func(revoked bool) {
		t.Helper()
		var matches bool
		if readErr := db.QueryRowContext(ctx, `SELECT count(*)=3
			AND count(*) FILTER (WHERE id IN ($1,$2) AND (revoked_at IS NOT NULL)=$4)=2
			AND count(*) FILTER (WHERE id=$3 AND revoked_at=$5 AND updated_at=$5)=1
			FROM api_tokens WHERE id IN ($1,$2,$3)`, token.Token.ID, expired.Token.ID, previouslyRevoked.Token.ID, revoked, past).Scan(&matches); readErr != nil || !matches {
			t.Fatalf("PAT revocation state did not match %v or prior revocation was changed: %v", revoked, readErr)
		}
	}
	if _, disableErr := users.SetHumanStatus(ctx, first.ID, domain.PrincipalStatusInactive, actor, time.Now()); !errors.Is(disableErr, repository.ErrLastActiveHumanAdministrator) {
		t.Fatalf("last admin disable: %v", disableErr)
	}
	assertUnchanged := func() {
		t.Helper()
		if current, getErr := users.GetByID(ctx, first.ID); getErr != nil || current.PrincipalStatus != domain.PrincipalStatusActive || current.AuthGeneration != first.AuthGeneration || current.GlobalRole != admin || current.DisplayName != nil || !current.UpdatedAt.Equal(first.UpdatedAt) {
			t.Fatalf("rollback did not preserve profile and role: %+v, %v", current, getErr)
		}
		if _, grantErr := NewProjectMembershipRepository(db).Get(ctx, projectID, first.ID); grantErr != nil {
			t.Fatalf("rollback lost membership: %v", grantErr)
		}
		if _, tokenErr := tokenService.AuthenticateAPIToken(ctx, token.PlaintextToken); tokenErr != nil {
			t.Fatalf("rollback lost PAT: %v", tokenErr)
		}
		assertPATRevocations(false)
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
	requireInvalidAuditEvent(t, auditUpdateErr)
	_, auditDisableErr := users.SetHumanStatus(ctx, first.ID, domain.PrincipalStatusInactive, brokenActor, time.Now())
	requireInvalidAuditEvent(t, auditDisableErr)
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
	if current, disableErr := users.SetHumanStatus(ctx, first.ID, domain.PrincipalStatusInactive, actor, time.Now()); disableErr != nil || current.PrincipalStatus != domain.PrincipalStatusInactive || current.AuthGeneration != first.AuthGeneration+1 {
		t.Fatalf("self-disable: %+v, %v", current, disableErr)
	}
	assertPATRevocations(true)
	grants := NewProjectMembershipRepository(db)
	retained, grantErr := grants.Get(ctx, projectID, first.ID)
	if grantErr != nil {
		t.Fatalf("disable lost membership: %v", grantErr)
	}
	listed, listErr := grants.ListByProjectID(ctx, projectID)
	if listErr != nil || len(listed) != 1 || listed[0].PrincipalID != first.ID || listed[0].PrincipalStatus != domain.PrincipalStatusInactive {
		t.Fatalf("project membership list did not retain inactive status: %+v, %v", listed, listErr)
	}
	retained.Role = domain.ProjectMemberRoleOwner
	if _, updateErr := grants.Upsert(ctx, retained); !errors.Is(updateErr, repository.ErrInactiveHumanIdentity) {
		t.Fatalf("inactive grant update: %v", updateErr)
	}
	if removeErr := grants.Delete(ctx, projectID, first.ID); removeErr != nil {
		t.Fatalf("inactive grant removal: %v", removeErr)
	}
	if _, assignErr := grants.Upsert(ctx, retained); !errors.Is(assignErr, repository.ErrInactiveHumanIdentity) {
		t.Fatalf("inactive grant assignment: %v", assignErr)
	}
	assertAdministratorPopulation(t, ctx, db, 1)
	for range 2 {
		if current, reactivateErr := users.SetHumanStatus(ctx, first.ID, domain.PrincipalStatusActive, otherActor, time.Now()); reactivateErr != nil || current.PrincipalStatus != domain.PrincipalStatusActive || current.AuthGeneration != first.AuthGeneration+1 || current.Email != first.Email || current.ID != first.ID || current.GlobalRole != admin {
			t.Fatalf("reactivate retained identity: %+v, %v", current, reactivateErr)
		}
	}
	assertPATRevocations(true)
	if _, tokenErr := tokenService.AuthenticateAPIToken(ctx, token.PlaintextToken); tokenErr == nil {
		t.Fatal("reactivation restored the revoked PAT")
	}
	rows, err := db.QueryContext(ctx, `SELECT actor_principal_id,target_principal_id,operation,request_id,outcome,
		metadata=CASE WHEN operation='human_user.disable' THEN '{"revoked_credential_count":2}'::jsonb ELSE '{}'::jsonb END
		AND project_id IS NULL AND credential_id IS NULL
		FROM audit_events WHERE target_principal_id IN ($1,$2) AND request_id IN ($3,$4) AND outcome='success'
		ORDER BY occurred_at`, first.ID, second.ID, actor.RequestID, otherActor.RequestID)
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
		{actor, first.ID, domain.AuditHumanUserDisable},
		{otherActor, first.ID, domain.AuditHumanUserReactivate},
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
		{"disable", "disable", false, true, 1},
		{"demote", "disable", false, true, 1},
		{"disable", "demote", false, true, 1},
		{"promote", "disable", false, false, 1},
		{"disable", "promote", true, false, 2},
		{"bootstrap-create", "disable", false, false, 1},
		{"disable", "bootstrap-create", true, false, 2},
		{"provision", "disable", false, false, 1},
		{"disable", "provision", true, false, 2},
		{"reactivate", "disable", false, false, 1},
		{"disable", "reactivate", true, false, 2},
		{"bootstrap-promote", "demote", false, false, 1},
		{"demote", "bootstrap-promote", true, false, 2},
	} {
		t.Run(test.first+"_before_"+test.second, func(t *testing.T) {
			db, ctx := principalTestDB(t)
			assertAdministratorPopulation(t, ctx, db, 0)
			firstDB, firstPID := administratorTestConnection(t, ctx)
			secondDB, secondPID := administratorTestConnection(t, ctx)
			target := func(operation string) domain.User {
				if operation == "bootstrap-create" || operation == "provision" {
					return domain.User{Email: uuid.NewString() + "@example.test"}
				}
				if operation == "reactivate" {
					candidate := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
					actor := domain.HumanAuditActor(candidate.ID, domain.AuditOriginOIDC, uuid.NewString())
					users := NewUserRepository(db)
					if _, disableErr := users.SetHumanStatus(ctx, candidate.ID, domain.PrincipalStatusInactive, actor, time.Now()); disableErr != nil {
						t.Fatal(disableErr)
					}
					admin := domain.GlobalRoleAdmin
					if _, promoteErr := users.Update(ctx, candidate.ID, repository.UserPatch{GlobalRole: &admin, UpdatedAt: time.Now()}); promoteErr != nil {
						t.Fatal(promoteErr)
					}
					return candidate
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
						if _, cleanupErr := db.Exec(`DELETE FROM audit_events WHERE target_principal_id=(SELECT id FROM users WHERE email=$1)`, candidate.Email); cleanupErr != nil {
							t.Error(cleanupErr)
						}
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
			if first.ID == "" {
				if _, lockErr := coordinator.ExecContext(ctx, `LOCK TABLE users IN SHARE MODE`); lockErr != nil {
					t.Fatal(lockErr)
				}
			} else if _, lockErr := coordinator.ExecContext(ctx, `SELECT id FROM principals WHERE id=$1 FOR UPDATE`, first.ID); lockErr != nil {
				t.Fatal(lockErr)
			}
			firstResult, secondResult := make(chan error, 1), make(chan error, 1)
			go func() { firstResult <- runAdministratorMutation(ctx, firstDB, first, test.first, second.ID) }()
			waitForAdministratorLock(t, ctx, db, firstPID, coordinatorPID, true)
			go func() { secondResult <- runAdministratorMutation(ctx, secondDB, second, test.second, first.ID) }()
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
		go func() { result <- runAdministratorMutation(operationContext, waitingDB, admin, "disable", "") }()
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
		if promoteErr := runAdministratorMutation(ctx, nextDB, candidate, "promote", ""); promoteErr != nil {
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

func runAdministratorMutation(ctx context.Context, db *sql.DB, target domain.User, operation, provisionActorID string) error {
	users := NewUserRepository(db)
	role := domain.GlobalRoleAdmin
	switch operation {
	case "bootstrap-create", "bootstrap-promote":
		return service.NewUserService(users).BootstrapAdmins(ctx, map[string]struct{}{target.Email: {}})
	case "provision":
		actor := domain.HumanAuditActor(provisionActorID, domain.AuditOriginOIDC, uuid.NewString())
		_, err := service.NewUserService(users).CreateUser(ctx, service.CreateUserInput{Email: target.Email, GlobalRole: string(role), AuditActor: &actor})
		return err
	case "disable", "reactivate":
		status := domain.PrincipalStatusInactive
		if operation == "reactivate" {
			status = domain.PrincipalStatusActive
		}
		_, err := users.SetHumanStatus(ctx, target.ID, status, domain.HumanAuditActor(target.ID, domain.AuditOriginOIDC, uuid.NewString()), time.Now())
		return err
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

func (gate gatedPrincipalCreate) CreateAudited(ctx context.Context, user domain.User, actor domain.AuditActor) (domain.User, error) {
	gate.ready <- struct{}{}
	select {
	case <-gate.release:
		return gate.UserRepository.CreateAudited(ctx, user, actor)
	case <-ctx.Done():
		return domain.User{}, ctx.Err()
	}
}

type gatedPrincipalLookup struct {
	repository.UserRepository
	loaded  chan<- struct{}
	release <-chan struct{}
}

func (gate gatedPrincipalLookup) ResolveOIDC(ctx context.Context, issuer, subject, email string, name *string, now time.Time, admission domain.OIDCAdmission) (domain.User, error) {
	close(gate.loaded)
	select {
	case <-gate.release:
		return gate.UserRepository.ResolveOIDC(ctx, issuer, subject, email, name, now, admission)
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

func oidcFixtureAdmission(issuer string) domain.OIDCAdmission {
	return domain.OIDCAdmission{OIDCAuthority: domain.OIDCAuthority{
		RegistrationID: uuid.NewSHA1(uuid.NameSpaceURL, []byte(issuer)).String(), Tenant: issuer}, TenantVerified: true, EmailVerified: true}
}

func approveOIDCFixture(t *testing.T, ctx context.Context, repo *UserRepository, userID, issuer string) domain.OIDCAdmission {
	t.Helper()
	admission := oidcFixtureAdmission(issuer)
	if pinErr := repo.PinOIDCRegistration(ctx, domain.OIDCRegistrationPin{OIDCAuthority: admission.OIDCAuthority, Issuer: issuer}); pinErr != nil {
		t.Fatal(pinErr)
	}
	approval := domain.OIDCApproval{OIDCAuthority: admission.OIDCAuthority, Method: domain.OIDCVerifiedEmail}
	actor := domain.HumanAuditActor(userID, domain.AuditOriginOIDC, uuid.NewString())
	if approveErr := repo.SetOIDCApproval(ctx, userID, &approval, actor, time.Now()); approveErr != nil {
		t.Fatal(approveErr)
	}
	return admission
}

func requirePrincipalSQLState(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("expected SQLSTATE %s, got %v", code, err)
	}
}

func requireInvalidAuditEvent(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, domain.ErrInvalidAuditEvent) {
		t.Fatalf("expected invalid audit event, got %v", err)
	}
}

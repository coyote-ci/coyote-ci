package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

func TestOIDCRecoveryRuntimePostgres(t *testing.T) {
	ctx := t.Context()
	connection := os.Getenv("COYOTE_MIGRATION_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("COYOTE_MIGRATION_TEST_DATABASE_URL is required for an isolated runtime database")
	}
	adminDB, err := sql.Open("pgx", connection)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	name := "auth_runtime_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, createErr := adminDB.ExecContext(ctx, "CREATE DATABASE "+name); createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() {
		if _, dropErr := adminDB.Exec("DROP DATABASE " + name); dropErr != nil {
			t.Error(dropErr)
		}
	})
	dsn, err := url.Parse(connection)
	if err != nil {
		t.Fatal(err)
	}
	dsn.Path = "/" + name
	db, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	migrations, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("../../db/migrations"))
	if err != nil {
		t.Fatal(err)
	}
	if _, migrationErr := migrations.UpTo(ctx, 74); migrationErr != nil {
		t.Fatal(migrationErr)
	}
	repo := postgres.NewUserRepository(db)
	users := service.NewUserService(repo)
	attempts := postgres.NewOIDCLoginRepository(db)
	store := postgres.NewAuthProviderCatalogRepository(db, repo)
	settings := config.Config{PublicURL: "https://ci.example"}
	t.Setenv("COYOTE_AUTH_PROVIDER_RECOVERY_FILE", "")
	t.Setenv("OIDC_PROVIDERS", `[{"kind":"github","id":"github","label":"GitHub","client_id":"client","client_secret_env":"RUNTIME_TEST_SECRET","callback_uri":"https://ci.example/auth/callback/github"}]`)
	t.Setenv("RUNTIME_TEST_SECRET", "legacy-fixture")
	legacy, enabled, err := configureAuthProviderRuntime(ctx, settings, auth.ModeOIDC, repo, users, attempts, store)
	if err != nil || enabled || legacy == nil || legacy.IsDynamic() || len(legacy.Providers()) != 1 {
		t.Fatalf("no opt-in must keep the legacy provider runtime, got enabled=%v err=%v", enabled, err)
	}
	principal := uuid.NewString()
	now := time.Now()
	if _, createErr := repo.Create(ctx, domain.User{ID: principal, Email: "recovery@example.test", GlobalRole: domain.GlobalRoleAdmin, CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	if _, bindErr := db.ExecContext(ctx, `UPDATE users SET oidc_issuer='urn:coyote:identity:github.com', oidc_subject='42' WHERE id=$1`, principal); bindErr != nil {
		t.Fatal(bindErr)
	}
	directory := t.TempDir()
	secretPath := filepath.Join(directory, "secret")
	recoveryPath := filepath.Join(directory, "recovery.json")
	if writeErr := os.WriteFile(secretPath, []byte("recovery-fixture"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	data, err := json.Marshal(config.AuthProviderRecovery{Provider: domain.AuthProviderSettings{ID: "github", Label: "Recovery", Kind: "github", ClientID: "client"},
		Administrator: principal, Generation: "mount-2", ClientSecret: secretPath})
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(recoveryPath, data, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	t.Setenv("COYOTE_AUTH_PROVIDER_RECOVERY_FILE", recoveryPath)
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "recovery")
	t.Setenv("COYOTE_APPLICATION_CONFIG_EPOCH", "2")
	t.Setenv("COYOTE_APPLICATION_CONFIG_KEYRING_FILE", filepath.Join(directory, "unavailable-keyring"))
	flow, enabled, err := configureAuthProviderRuntime(ctx, settings, auth.ModeOIDC, repo, users, attempts, store)
	if err != nil || !enabled || flow == nil || !flow.IsDynamic() || !flow.SecureCookies() {
		t.Fatalf("secure recovery startup failed: enabled=%v err=%v", enabled, err)
	}
	snapshot, err := flow.Snapshot(ctx)
	if err != nil || len(snapshot.Providers()) != 1 || snapshot.Providers()[0].Label != "Recovery" || snapshot.CatalogRevision() == [32]byte{} {
		t.Fatalf("recovery must resolve without keyring or upstream discovery: %v", err)
	}
	var designated string
	if readErr := db.QueryRowContext(ctx, `SELECT user_id FROM auth_provider_recovery`).Scan(&designated); readErr != nil || designated != principal {
		t.Fatalf("runtime did not designate the bound admin: %v", readErr)
	}
	if _, _, startupErr := configureAuthProviderRuntime(ctx, config.Config{PublicURL: "http://localhost"}, auth.ModeOIDC, repo, users, attempts, store); startupErr == nil {
		t.Fatal("dynamic runtime accepted an insecure public origin")
	}
	registration, found := snapshot.Registration("github")
	if !found {
		t.Fatal("missing recovery registration")
	}
	registrationPin := registration.Pin()
	approval := domain.OIDCApproval{OIDCAuthority: registrationPin.OIDCAuthority, Method: domain.OIDCExactSubject, Issuer: registrationPin.Issuer, Subject: "1337"}
	actor := domain.HumanAuditActor(principal, domain.AuditOriginOIDC, uuid.NewString())
	if approvalErr := users.SetOIDCApproval(ctx, principal, &approval, actor); !errors.Is(approvalErr, repository.ErrOIDCApprovalConflict) {
		t.Fatalf("runtime permitted creating approvals in recovery: %v", approvalErr)
	}
	approval.RegistrationID = "other"
	if approvalErr := users.SetOIDCApproval(ctx, principal, &approval, actor); !errors.Is(approvalErr, service.ErrInvalidOIDCApproval) {
		t.Fatalf("runtime did not check effective registration: %v", approvalErr)
	}
	directoryRepo := postgres.NewDirectoryRepository(db)
	googlePin := domain.OIDCRegistrationPin{OIDCAuthority: domain.OIDCAuthority{RegistrationID: "google", Tenant: "Cworkspace"},
		Issuer: "https://accounts.google.com", HostedDomain: "example.test", DirectoryTenant: "Cworkspace"}
	if pinErr := repo.PinOIDCRegistration(ctx, googlePin); pinErr != nil {
		t.Fatal(pinErr)
	}
	if pinned, pinErr := directoryRepo.PinnedGoogleRegistration(ctx, "google"); pinErr != nil || pinned != googlePin {
		t.Fatalf("retired Google directory pin was not preserved: %v", pinErr)
	}
	if _, pinErr := directoryRepo.PinnedGoogleRegistration(ctx, "github"); !errors.Is(pinErr, sql.ErrNoRows) {
		t.Fatalf("non-Google provider could configure Google directory: %v", pinErr)
	}
	wrongScope := domain.DirectoryScope{RegistrationID: "google", Provider: "google_workspace", TenantID: "Cdifferent"}
	if pinErr := directoryRepo.PinScope(ctx, wrongScope); !errors.Is(pinErr, postgres.ErrDirectoryScopeConflict) {
		t.Fatalf("directory configuration changed the pinned tenant: %v", pinErr)
	}
	if _, pinErr := directoryRepo.PinnedGoogleRegistration(ctx, ""); !errors.Is(pinErr, sql.ErrNoRows) {
		t.Fatalf("implicit selection must require an existing directory scope: %v", pinErr)
	}
	legacyScope := domain.DirectoryScope{RegistrationID: googlePin.RegistrationID, Provider: "google_workspace", TenantID: googlePin.DirectoryTenant}
	if pinErr := directoryRepo.PinScope(ctx, legacyScope); pinErr != nil {
		t.Fatal(pinErr)
	}
	if pinned, pinErr := directoryRepo.PinnedGoogleRegistration(ctx, ""); pinErr != nil || pinned != googlePin {
		t.Fatalf("implicit selection did not preserve the legacy ID and tenant: %v", pinErr)
	}
	otherScope := domain.DirectoryScope{RegistrationID: "old-google", Provider: "google_workspace", TenantID: "Coldworkspace"}
	if pinErr := directoryRepo.PinScope(ctx, otherScope); pinErr != nil {
		t.Fatal(pinErr)
	}
	if _, pinErr := directoryRepo.PinnedGoogleRegistration(ctx, ""); !errors.Is(pinErr, sql.ErrNoRows) {
		t.Fatalf("implicit selection must not guess among directory scopes: %v", pinErr)
	}
	if pinned, pinErr := directoryRepo.PinnedGoogleRegistration(ctx, googlePin.RegistrationID); pinErr != nil || pinned != googlePin {
		t.Fatalf("explicit selection must still work with multiple scopes: %v", pinErr)
	}
	t.Run("provenance follows the effective registration", func(t *testing.T) {
		googleUserID, projectID := uuid.NewString(), uuid.NewString()
		if _, createErr := repo.Create(ctx, domain.User{ID: googleUserID, Email: "directory@example.test", GlobalRole: domain.GlobalRoleUser, CreatedAt: now, UpdatedAt: now}); createErr != nil {
			t.Fatal(createErr)
		}
		execSQL := func(query string, args ...any) {
			t.Helper()
			if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
				t.Fatal(execErr)
			}
		}
		execSQL(`UPDATE users SET oidc_issuer=$2, oidc_subject='directory-user' WHERE id=$1`, googleUserID, googlePin.Issuer)
		execSQL(`INSERT INTO projects (id, name, slug, created_at, updated_at) VALUES ($1,'Directory project','directory-project',now(),now())`, projectID)
		execSQL(`INSERT INTO project_memberships VALUES ($1,$2,'viewer',now(),now())`, projectID, googleUserID)
		mapping, createErr := directoryRepo.CreateMapping(ctx, domain.DirectoryMapping{DirectoryScope: legacyScope,
			GroupID: "directory-group", ProjectID: projectID, Role: domain.ProjectMemberRoleMaintainer}, actor, now)
		if createErr != nil {
			t.Fatal(createErr)
		}
		execSQL(`INSERT INTO directory_membership_evidence (mapping_id,principal_id,next_attempt_at,mapping_revision,auth_generation,observed_at,expires_at)
			SELECT $1,id,now(),$3,auth_generation,now(),now()+interval '1 hour' FROM users WHERE id=$2`, mapping.ID, googleUserID, mapping.Revision)
		googleCatalog := domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{{ID: googlePin.RegistrationID, Kind: "oidc", Issuer: googlePin.Issuer,
			Label: "Google", ClientID: "fixture-client", GoogleHostedDomain: googlePin.HostedDomain, DirectoryTenantID: googlePin.DirectoryTenant}}}
		outbound := auth.OIDCOutboundPolicy{}
		configs, registrations, providerErr := auth.CatalogOIDCProviders(googleCatalog,
			map[string][]byte{domain.AuthProviderCredentialSlot(googlePin.RegistrationID): []byte("fixture-credential")}, settings.PublicURL, outbound)
		if providerErr != nil {
			t.Fatal(providerErr)
		}
		current := auth.NewCatalogOIDCLoginFlow(configs, registrations, [32]byte{1}, attempts, outbound)
		login := auth.NewDynamicOIDCLoginFlow(settings.PublicURL, func(context.Context) (*auth.OIDCLoginFlow, error) { return current, nil })
		store := effectiveDirectoryStore{DirectoryRepository: directoryRepo, login: login}
		memberships := service.NewProjectMembershipService(postgres.NewProjectRepository(db), postgres.NewProjectMembershipRepository(db))
		admin := service.NewDirectoryAdministration(memberships, store, legacyScope, []string{googlePin.Issuer}, time.Minute)
		endpoint := handler.NewDirectoryHandler(admin, settings.PublicURL)
		for _, want := range []domain.ProjectMemberRole{domain.ProjectMemberRoleMaintainer, ""} {
			response := httptest.NewRecorder()
			endpoint.Provenance(response, httptest.NewRequest(http.MethodGet, "/api/admin/directory/provenance?project_id="+projectID+"&principal_id="+googleUserID, nil).WithContext(ctx))
			var provenance handler.DirectoryProvenanceResponse
			if decodeErr := json.NewDecoder(response.Body).Decode(&provenance); decodeErr != nil || response.Code != http.StatusOK || !provenance.Enabled ||
				provenance.ManualRole != domain.ProjectMemberRoleViewer || provenance.DirectoryRole != want {
				t.Fatalf("expected manual viewer and directory %q, got status %d and %+v: %v", want, response.Code, provenance, decodeErr)
			}
			current = snapshot
		}
		if cached, readErr := directoryRepo.DirectoryRoleProvenance(ctx, legacyScope, []string{googlePin.Issuer}, projectID, googleUserID); readErr != nil || cached != domain.ProjectMemberRoleMaintainer {
			t.Fatalf("fixture grant should remain cached after the provider switch: %q, %v", cached, readErr)
		}
	})
}

func TestOIDCDirectoryRolesRequireEffectiveRegistration(t *testing.T) {
	for _, resolutionErr := range []error{nil, errors.New("catalog unavailable")} {
		flow := auth.NewDynamicOIDCLoginFlow("https://ci.example", func(context.Context) (*auth.OIDCLoginFlow, error) {
			if resolutionErr != nil {
				return nil, resolutionErr
			}
			return &auth.OIDCLoginFlow{}, nil
		})
		store := effectiveDirectoryStore{login: flow}
		scope := domain.DirectoryScope{RegistrationID: "google", TenantID: "Coverscope"}
		roles := directoryProjectRoles{store: store, scope: scope}
		principalID, projectID := uuid.NewString(), uuid.NewString()
		if effective, err := roles.DirectoryProjectRoles(t.Context(), principalID, 1, []string{projectID}); err != nil || len(effective) != 0 {
			t.Fatalf("missing or unreadable Google registration must not reach cached grants: %v", err)
		}
		if role, err := store.DirectoryRoleProvenance(t.Context(), scope, nil, projectID, principalID); err != nil || role != "" {
			t.Fatalf("missing or unreadable Google registration must not report cached grants: %v", err)
		}
	}
}

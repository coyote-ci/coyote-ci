package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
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
}

func TestOIDCDirectoryRolesRequireEffectiveRegistration(t *testing.T) {
	for _, resolutionErr := range []error{nil, errors.New("catalog unavailable")} {
		flow := auth.NewDynamicOIDCLoginFlow("https://ci.example", func(context.Context) (*auth.OIDCLoginFlow, error) {
			if resolutionErr != nil {
				return nil, resolutionErr
			}
			return &auth.OIDCLoginFlow{}, nil
		})
		roles := directoryProjectRoles{login: flow, scope: domain.DirectoryScope{RegistrationID: "google", TenantID: "Coverscope"}}
		if effective, err := roles.DirectoryProjectRoles(t.Context(), uuid.NewString(), 1, []string{uuid.NewString()}); err != nil || len(effective) != 0 {
			t.Fatalf("missing or unreadable Google registration must not reach cached grants: %v", err)
		}
	}
}

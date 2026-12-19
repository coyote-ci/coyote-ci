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
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

func TestOIDCDirectoryRuntimePostgres(t *testing.T) {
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
	if _, migrationErr := migrations.UpTo(ctx, 76); migrationErr != nil {
		t.Fatal(migrationErr)
	}
	repo := postgres.NewUserRepository(db)
	attempts := postgres.NewOIDCLoginRepository(db)
	const publicURL = "https://ci.example"
	principal := uuid.NewString()
	now := time.Now()
	if _, createErr := repo.Create(ctx, domain.User{ID: principal, Email: "admin@example.test", GlobalRole: domain.GlobalRoleAdmin, CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	actor := domain.HumanAuditActor(principal, domain.AuditOriginOIDC, uuid.NewString())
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
			map[string][]byte{domain.AuthProviderCredentialSlot(googlePin.RegistrationID): []byte("fixture-credential")}, publicURL, outbound)
		if providerErr != nil {
			t.Fatal(providerErr)
		}
		current := auth.NewCatalogOIDCLoginFlow(configs, registrations, [32]byte{1}, attempts, outbound)
		login := auth.NewDynamicOIDCLoginFlow(publicURL, func(context.Context) (*auth.OIDCLoginFlow, error) { return current, nil })
		store := effectiveDirectoryStore{DirectoryRepository: directoryRepo, login: login}
		memberships := service.NewProjectMembershipService(postgres.NewProjectRepository(db), postgres.NewProjectMembershipRepository(db))
		admin := service.NewDirectoryAdministration(memberships, store, legacyScope, []string{googlePin.Issuer}, time.Minute)
		endpoint := handler.NewDirectoryHandler(admin, publicURL)
		for _, want := range []domain.ProjectMemberRole{domain.ProjectMemberRoleMaintainer, ""} {
			response := httptest.NewRecorder()
			endpoint.Provenance(response, httptest.NewRequest(http.MethodGet, "/api/admin/directory/provenance?project_id="+projectID+"&principal_id="+googleUserID, nil).WithContext(ctx))
			var provenance handler.DirectoryProvenanceResponse
			if decodeErr := json.NewDecoder(response.Body).Decode(&provenance); decodeErr != nil || response.Code != http.StatusOK || !provenance.Enabled ||
				provenance.ManualRole != domain.ProjectMemberRoleViewer || provenance.DirectoryRole != want {
				t.Fatalf("expected manual viewer and directory %q, got status %d and %+v: %v", want, response.Code, provenance, decodeErr)
			}
			current = &auth.OIDCLoginFlow{}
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
		if attempts, err := store.ClaimDirectoryAttempts(t.Context(), scope, nil, 1, time.Minute); err != nil || len(attempts) != 0 {
			t.Fatalf("missing or unreadable Google registration must not reconcile grants: %v", err)
		}
	}
}

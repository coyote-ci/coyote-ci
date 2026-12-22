package postgres

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestSCMGrantIncarnationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	repo := NewAuditedSCMConnectionRepository(db)
	ctx = domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	grant := domain.SCMProjectConnectionGrant{ProjectID: uuid.NewString(), ConnectionID: uuid.NewString(), CreatedAt: time.Now().UTC()}
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO projects (id, name, slug, description, created_at, updated_at) VALUES ($1, 'incarnation test', $2, '', now(), now())`, grant.ProjectID, grant.ProjectID); seedErr != nil {
		t.Fatal(seedErr)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, grant.ProjectID) })
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO scm_connections (id, provider, display_name, deployment_kind, api_base_url, web_base_url, enabled) VALUES ($1, 'github', 'incarnation test', 'cloud', 'https://api.github.com', 'https://github.com', true)`, grant.ConnectionID); seedErr != nil {
		t.Fatal(seedErr)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id=$1`, grant.ConnectionID)
		_, _ = db.Exec(`DELETE FROM scm_project_connection_grants WHERE connection_id=$1`, grant.ConnectionID)
		_, _ = db.Exec(`DELETE FROM scm_connections WHERE id=$1`, grant.ConnectionID)
	})
	put := func(wantCreated bool) uuid.UUID {
		t.Helper()
		if _, created, grantErr := repo.GrantProjectAudited(ctx, grant); grantErr != nil || created != wantCreated {
			t.Fatalf("PUT created = %v, error = %v; want %v", created, grantErr, wantCreated)
		}
		var incarnation uuid.UUID
		if scanErr := db.QueryRowContext(ctx, `SELECT incarnation_id FROM scm_project_connection_grants WHERE project_id=$1 AND connection_id=$2`, grant.ProjectID, grant.ConnectionID).Scan(&incarnation); scanErr != nil || incarnation == uuid.Nil {
			t.Fatalf("grant incarnation = %v, error = %v", incarnation, scanErr)
		}
		return incarnation
	}
	first := put(true)
	if second := put(false); second != first {
		t.Fatal("idempotent grant changed incarnation")
	}
	if revokeErr := repo.RevokeProjectAudited(ctx, grant.ProjectID, grant.ConnectionID, grant.CreatedAt); revokeErr != nil {
		t.Fatal(revokeErr)
	}
	if replacement := put(true); replacement == first {
		t.Fatal("re-grant reused the previous incarnation")
	}
}

func TestSCMProjectGrantsPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	repo := NewAuditedSCMConnectionRepository(db)
	actorCtx := domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	connectionID, projectID, otherProjectID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO scm_connections (id, provider, display_name, deployment_kind, api_base_url, web_base_url, enabled)
		VALUES ($1, 'github', 'grant test', 'cloud', 'https://api.github.com', 'https://github.com', false);
	`, connectionID); seedErr != nil {
		t.Fatal(seedErr)
	}
	for _, id := range []string{projectID, otherProjectID} {
		if _, seedErr := db.ExecContext(ctx, `INSERT INTO projects (id, name, slug, description, created_at, updated_at) VALUES ($1, 'grant test', $2, '', now(), now())`, id, id); seedErr != nil {
			t.Fatal(seedErr)
		}
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id = $1`, connectionID)
		_, _ = db.Exec(`DELETE FROM projects WHERE id IN ($1, $2)`, projectID, otherProjectID)
		_, _ = db.Exec(`DELETE FROM scm_connections WHERE id = $1`, connectionID)
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	grant := domain.SCMProjectConnectionGrant{ProjectID: projectID, ConnectionID: connectionID, CreatedAt: now}
	assertGrant := func(project string, want bool) {
		t.Helper()
		found, lookupErr := repo.HasProjectGrant(ctx, project, connectionID)
		if lookupErr != nil || found != want {
			t.Fatalf("grant exists = %v, %v; want %v", found, lookupErr, want)
		}
	}
	if records, listErr := repo.ListProjectGrants(ctx, connectionID); listErr != nil || len(records) != 0 {
		t.Fatalf("empty list = %v, %v", records, listErr)
	}
	if _, listErr := repo.ListProjectGrants(ctx, uuid.NewString()); !errors.Is(listErr, repository.ErrSCMConnectionNotFound) {
		t.Fatalf("missing connection: %v", listErr)
	}
	if _, _, grantErr := repo.GrantProjectAudited(ctx, grant); !errors.Is(grantErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("missing audit actor: %v", grantErr)
	}
	assertGrant(projectID, false)
	type result struct {
		grant   domain.SCMProjectConnectionGrant
		created bool
		err     error
	}
	start := make(chan struct{})
	granted := make(chan result, 2)
	for _, timestamp := range []time.Time{now, now.Add(time.Second)} {
		go func() {
			<-start
			input := grant
			input.CreatedAt = timestamp
			stored, created, grantErr := repo.GrantProjectAudited(actorCtx, input)
			granted <- result{stored, created, grantErr}
		}()
	}
	close(start)
	first, second := <-granted, <-granted
	if first.err != nil || second.err != nil || first.created == second.created || first.grant != second.grant {
		t.Fatalf("concurrent grants: %+v %+v", first, second)
	}
	assertGrant(projectID, true)
	assertGrant(otherProjectID, false)
	if records, listErr := repo.ListProjectGrants(ctx, connectionID); listErr != nil || len(records) != 1 || records[0] != first.grant {
		t.Fatalf("grant list = %v, %v", records, listErr)
	}
	var enabled bool
	if readErr := db.QueryRowContext(ctx, `SELECT enabled FROM scm_connections WHERE id = $1`, connectionID).Scan(&enabled); readErr != nil || enabled {
		t.Fatalf("disabled connection changed: %v, %v", enabled, readErr)
	}
	if revokeErr := repo.RevokeProjectAudited(ctx, projectID, connectionID, now); !errors.Is(revokeErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("missing revoke audit actor: %v", revokeErr)
	}
	assertGrant(projectID, true)
	if _, deleteErr := db.ExecContext(ctx, `DELETE FROM scm_connections WHERE id = $1`, connectionID); deleteErr == nil {
		t.Fatal("connection deletion must be restricted")
	}
	start = make(chan struct{})
	revoked := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			revoked <- repo.RevokeProjectAudited(actorCtx, projectID, connectionID, now)
		}()
	}
	close(start)
	if firstErr, secondErr := <-revoked, <-revoked; firstErr != nil || secondErr != nil {
		t.Fatalf("concurrent revokes: %v, %v", firstErr, secondErr)
	}
	assertGrant(projectID, false)
	assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), connectionID, projectID, domain.AuditSCMProjectConnectionGrant, domain.AuditSCMProjectConnectionRevoke)
	start = make(chan struct{})
	go func() {
		<-start
		stored, created, grantErr := repo.GrantProjectAudited(actorCtx, grant)
		granted <- result{stored, created, grantErr}
	}()
	go func() {
		<-start
		revoked <- repo.RevokeProjectAudited(actorCtx, projectID, connectionID, now)
	}()
	close(start)
	if outcome, revokeErr := <-granted, <-revoked; outcome.err != nil || !outcome.created || revokeErr != nil {
		t.Fatalf("concurrent grant/revoke: %+v, %v", outcome, revokeErr)
	}
	found, lookupErr := repo.HasProjectGrant(ctx, projectID, connectionID)
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	operations := []domain.AuditOperation{domain.AuditSCMProjectConnectionGrant, domain.AuditSCMProjectConnectionRevoke, domain.AuditSCMProjectConnectionGrant}
	if !found {
		operations = append(operations, domain.AuditSCMProjectConnectionRevoke)
	}
	assertResourceAuditHistory(t, ctx, NewAuditEventRepository(db), connectionID, projectID, operations...)
	if _, _, grantErr := repo.GrantProjectAudited(actorCtx, grant); grantErr != nil {
		t.Fatal(grantErr)
	}
	if _, deleteErr := db.ExecContext(ctx, `DELETE FROM projects WHERE id = $1`, projectID); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	assertGrant(projectID, false)
	if revokeErr := repo.RevokeProjectAudited(actorCtx, projectID, connectionID, now); !errors.Is(revokeErr, repository.ErrProjectNotFound) {
		t.Fatalf("missing project: %v", revokeErr)
	}
	if _, deleteErr := db.ExecContext(ctx, `DELETE FROM scm_connections WHERE id = $1`, connectionID); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if _, _, grantErr := repo.GrantProjectAudited(actorCtx, grant); !errors.Is(grantErr, repository.ErrSCMConnectionNotFound) {
		t.Fatalf("missing connection: %v", grantErr)
	}
}

func TestSCMConnectionRepository_CreateGitHubAppRegistration(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := NewSCMConnectionRepository(db)
	now := time.Now().UTC()
	registration := testPostgresGitHubAppRegistration(now)

	registrationRows := sqlmock.NewRows([]string{"id", "app_id", "display_name", "api_base_url", "web_base_url", "private_key_secret_ref", "webhook_secret_ref", "created_at", "updated_at"}).
		AddRow("registration-1", "12345", nil, "https://api.github.com", "https://github.com", "secret/github/private-key", "secret/github/webhook", now, now)
	mock.ExpectQuery("INSERT INTO github_app_registrations").WillReturnRows(registrationRows)

	created, createErr := repo.CreateGitHubAppRegistration(context.Background(), registration)
	if createErr != nil {
		t.Fatalf("create registration failed: %v", createErr)
	}
	if created.ID != registration.ID {
		t.Fatalf("expected registration id to round-trip, got %q", created.ID)
	}

	if expectationsErr := mock.ExpectationsWereMet(); expectationsErr != nil {
		t.Fatalf("unmet expectations: %v", expectationsErr)
	}
}

func TestSCMConnectionRepository_ListAndGetGitHubAppRegistrations(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := NewSCMConnectionRepository(db)
	now := time.Now().UTC()
	listRows := sqlmock.NewRows([]string{"id", "app_id", "display_name", "api_base_url", "web_base_url", "private_key_secret_ref", "webhook_secret_ref", "created_at", "updated_at"}).
		AddRow("registration-2", "54321", "second", "https://ghe.example/api/v3", "https://ghe.example", "", "secret/github/webhook-2", now, now).
		AddRow("registration-1", "12345", nil, "https://api.github.com", "https://github.com", "secret/github/private-key", "secret/github/webhook", now.Add(-time.Minute), now.Add(-time.Minute))
	mock.ExpectQuery("SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at FROM github_app_registrations ORDER BY").WillReturnRows(listRows)
	list, listErr := repo.ListGitHubAppRegistrations(context.Background())
	if listErr != nil {
		t.Fatalf("list registrations failed: %v", listErr)
	}
	if len(list) != 2 {
		t.Fatalf("expected two registrations, got %d", len(list))
	}
	if list[0].ID != "registration-2" || list[1].ID != "registration-1" {
		t.Fatalf("unexpected registration ordering: %+v", list)
	}

	getRows := sqlmock.NewRows([]string{"id", "app_id", "display_name", "api_base_url", "web_base_url", "private_key_secret_ref", "webhook_secret_ref", "created_at", "updated_at"}).
		AddRow("registration-1", "12345", nil, "https://api.github.com", "https://github.com", "secret/github/private-key", "secret/github/webhook", now, now)
	mock.ExpectQuery(`SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at FROM github_app_registrations WHERE id = \$1`).WithArgs("registration-1").WillReturnRows(getRows)
	fetched, getErr := repo.GetGitHubAppRegistrationByID(context.Background(), "registration-1")
	if getErr != nil {
		t.Fatalf("get registration failed: %v", getErr)
	}
	if fetched.ID != "registration-1" {
		t.Fatalf("expected registration-1, got %q", fetched.ID)
	}

	mock.ExpectQuery(`SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at FROM github_app_registrations WHERE id = \$1`).WithArgs("missing").WillReturnError(sql.ErrNoRows)
	_, missingErr := repo.GetGitHubAppRegistrationByID(context.Background(), "missing")
	if missingErr != repository.ErrSCMGitHubAppRegistrationNotFound {
		t.Fatalf("expected not found error, got %v", missingErr)
	}

	if expectationsErr := mock.ExpectationsWereMet(); expectationsErr != nil {
		t.Fatalf("unmet expectations: %v", expectationsErr)
	}
}

func TestSCMConnectionRepository_CreateGitHubAppInstallationConnection(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := NewSCMConnectionRepository(db)
	now := time.Now().UTC()
	detail := testPostgresGitHubConnectionDetail(now)

	registrationRows := sqlmock.NewRows([]string{"id", "app_id", "display_name", "api_base_url", "web_base_url", "private_key_secret_ref", "webhook_secret_ref", "created_at", "updated_at"}).
		AddRow("registration-1", "12345", nil, "https://api.github.com", "https://github.com", "secret/github/private-key", "secret/github/webhook", now, now)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at FROM github_app_registrations").
		WithArgs("registration-1").
		WillReturnRows(registrationRows)
	mock.ExpectExec("INSERT INTO scm_connections").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO github_app_installations").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	created, createErr := repo.CreateGitHubAppInstallationConnection(context.Background(), detail)
	if createErr != nil {
		t.Fatalf("create failed: %v", createErr)
	}
	if created.GitHubAppRegistration == nil || created.GitHubAppRegistration.ID != "registration-1" {
		t.Fatalf("expected registration to round-trip, got %+v", created.GitHubAppRegistration)
	}

	if expectationsErr := mock.ExpectationsWereMet(); expectationsErr != nil {
		t.Fatalf("unmet expectations: %v", expectationsErr)
	}
}

func TestSCMConnectionRepository_CreateGitHubAppInstallationConnection_RegistrationNotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := NewSCMConnectionRepository(db)
	now := time.Now().UTC()
	detail := testPostgresGitHubConnectionDetail(now)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at FROM github_app_registrations").WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	_, createErr := repo.CreateGitHubAppInstallationConnection(context.Background(), detail)
	if createErr != repository.ErrSCMGitHubAppRegistrationNotFound {
		t.Fatalf("expected github app registration not found, got %v", createErr)
	}
}

func TestSCMConnectionRepository_CreateGitHubAppInstallationConnection_DuplicateInstallationConflict(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := NewSCMConnectionRepository(db)
	now := time.Now().UTC()
	detail := testPostgresGitHubConnectionDetail(now)

	registrationRows := sqlmock.NewRows([]string{"id", "app_id", "display_name", "api_base_url", "web_base_url", "private_key_secret_ref", "webhook_secret_ref", "created_at", "updated_at"}).
		AddRow("registration-1", "12345", nil, "https://api.github.com", "https://github.com", "secret/github/private-key", "secret/github/webhook", now, now)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at FROM github_app_registrations").
		WithArgs("registration-1").
		WillReturnRows(registrationRows)
	mock.ExpectExec("INSERT INTO scm_connections").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO github_app_installations").WillReturnError(&pgconn.PgError{Code: "23505", ConstraintName: "github_app_installations_app_registration_id_installation_id_key"})
	mock.ExpectRollback()

	_, createErr := repo.CreateGitHubAppInstallationConnection(context.Background(), detail)
	if createErr != repository.ErrSCMGitHubAppInstallationConflict {
		t.Fatalf("expected github app installation conflict, got %v", createErr)
	}
}

func TestSCMConnectionRepository_GetListAndSetEnabled(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := NewSCMConnectionRepository(db)
	now := time.Now().UTC()
	rows := scmConnectionDetailTestRows(now)

	mock.ExpectQuery("SELECT .* FROM scm_connections c").WillReturnRows(rows)
	list, listErr := repo.List(context.Background())
	if listErr != nil {
		t.Fatalf("list failed: %v", listErr)
	}
	if len(list) != 1 {
		t.Fatalf("expected one connection, got %d", len(list))
	}

	mock.ExpectQuery(`SELECT .* FROM scm_connections c.*WHERE c.id = \$1`).WithArgs("connection-1").WillReturnRows(scmConnectionDetailTestRows(now))
	fetched, getErr := repo.GetByID(context.Background(), "connection-1")
	if getErr != nil {
		t.Fatalf("get failed: %v", getErr)
	}
	if fetched.Connection.ID != "connection-1" {
		t.Fatalf("expected fetched connection id, got %q", fetched.Connection.ID)
	}

	mock.ExpectQuery("UPDATE scm_connections").WithArgs("connection-1", false, now.Add(time.Minute)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("connection-1"))
	mock.ExpectQuery(`SELECT .* FROM scm_connections c.*WHERE c.id = \$1`).WithArgs("connection-1").WillReturnRows(scmConnectionDetailTestRows(now))
	updated, updateErr := repo.SetEnabled(context.Background(), "connection-1", false, now.Add(time.Minute))
	if updateErr != nil {
		t.Fatalf("set enabled failed: %v", updateErr)
	}
	if updated.Connection.ID != "connection-1" {
		t.Fatalf("expected updated connection id, got %q", updated.Connection.ID)
	}

	checkedAt := now.Add(2 * time.Minute)
	summary := "healthy"
	mock.ExpectQuery("UPDATE scm_connections").WithArgs("connection-1", string(domain.SCMConnectionHealthStatusHealthy), &summary, checkedAt, checkedAt).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("connection-1"))
	mock.ExpectQuery(`SELECT .* FROM scm_connections c.*WHERE c.id = \$1`).WithArgs("connection-1").WillReturnRows(scmConnectionDetailTestRows(now))
	if _, err := repo.UpdateHealth(context.Background(), "connection-1", domain.SCMConnectionHealthStatusHealthy, &summary, checkedAt, checkedAt); err != nil {
		t.Fatalf("update health failed: %v", err)
	}

	if expectationsErr := mock.ExpectationsWereMet(); expectationsErr != nil {
		t.Fatalf("unmet expectations: %v", expectationsErr)
	}
}

func TestSCMConnectionRepository_GetGitHubAppInstallationConnectionScopesByRegistration(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := NewSCMConnectionRepository(db)
	now := time.Now().UTC()
	mock.ExpectQuery(`FROM github_app_installations gi.*WHERE gi.app_registration_id = \$1 AND gi.installation_id = \$2`).
		WithArgs("registration-1", "999").
		WillReturnRows(scmConnectionDetailTestRows(now))
	found, findErr := repo.GetGitHubAppInstallationConnection(context.Background(), "registration-1", "999")
	if findErr != nil {
		t.Fatalf("find connection: %v", findErr)
	}
	if found.Connection.ID != "connection-1" || found.GitHubAppInstallation == nil || found.GitHubAppInstallation.AppRegistrationID != "registration-1" {
		t.Fatalf("unexpected connection detail: %+v", found)
	}

	mock.ExpectQuery(`FROM github_app_installations gi.*WHERE gi.app_registration_id = \$1 AND gi.installation_id = \$2`).
		WithArgs("registration-2", "999").
		WillReturnError(sql.ErrNoRows)
	_, missingErr := repo.GetGitHubAppInstallationConnection(context.Background(), "registration-2", "999")
	if missingErr != repository.ErrSCMConnectionNotFound {
		t.Fatalf("expected scoped not found error, got %v", missingErr)
	}

	if expectationsErr := mock.ExpectationsWereMet(); expectationsErr != nil {
		t.Fatalf("unmet expectations: %v", expectationsErr)
	}
}

func testPostgresGitHubConnectionDetail(now time.Time) domain.SCMConnectionDetail {
	registration := testPostgresGitHubAppRegistration(now)
	return domain.SCMConnectionDetail{
		Connection:            domain.SCMConnection{ID: "connection-1", Provider: domain.SCMProviderGitHub, DisplayName: "octo connection", DeploymentKind: domain.SCMDeploymentKindCloud, APIBaseURL: "https://api.github.com", WebBaseURL: "https://github.com", Enabled: true, HealthStatus: domain.SCMConnectionHealthStatusUnknown, CreatedAt: now, UpdatedAt: now},
		GitHubAppRegistration: &registration,
		GitHubAppInstallation: &domain.GitHubAppInstallation{ConnectionID: "connection-1", AppRegistrationID: "registration-1", InstallationID: "999", AccountLogin: "octo", AccountType: "organization", AccountID: "42", CreatedAt: now, UpdatedAt: now},
	}
}

func testPostgresGitHubAppRegistration(now time.Time) domain.GitHubAppRegistration {
	return domain.GitHubAppRegistration{ID: "registration-1", AppID: "12345", APIBaseURL: "https://api.github.com", WebBaseURL: "https://github.com", PrivateKeySecretRef: "secret/github/private-key", WebhookSecretRef: "secret/github/webhook", CreatedAt: now, UpdatedAt: now}
}

func scmConnectionDetailTestRows(now time.Time) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "provider", "display_name", "deployment_kind", "api_base_url", "web_base_url", "enabled", "health_status", "health_summary", "last_health_checked_at", "created_at", "updated_at", "ga_id", "ga_app_id", "ga_display_name", "ga_api_base_url", "ga_web_base_url", "ga_private_key_secret_ref", "ga_webhook_secret_ref", "ga_created_at", "ga_updated_at", "gi_connection_id", "gi_app_registration_id", "gi_installation_id", "gi_account_login", "gi_account_type", "gi_account_id", "gi_created_at", "gi_updated_at"}).
		AddRow("connection-1", "github", "octo connection", "cloud", "https://api.github.com", "https://github.com", true, "unknown", nil, nil, now, now, "registration-1", "12345", nil, "https://api.github.com", "https://github.com", "secret/github/private-key", "secret/github/webhook", now, now, "connection-1", "registration-1", "999", "octo", "organization", "42", now, now)
}

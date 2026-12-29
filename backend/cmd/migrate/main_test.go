package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestWaitForDatabase(t *testing.T) {
	attempts := 0
	err := waitForDatabase(context.Background(), func(context.Context) error {
		attempts++
		if attempts == 1 {
			return fmt.Errorf("not ready")
		}
		return nil
	}, 0)
	if err != nil || attempts != 2 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitErr := waitForDatabase(ctx, func(context.Context) error { return ctx.Err() }, time.Hour); waitErr == nil {
		t.Fatal("expected cancellation")
	}
}

func TestPolicy(t *testing.T) {
	for _, test := range []struct {
		name                           string
		applied                        []int64
		online, maintenance, wantError bool
	}{
		{"fresh", nil, false, false, false},
		{"current retry", []int64{0, 1, 2}, false, false, false},
		{"unknown source", []int64{0, 1}, false, false, true},
		{"online", []int64{0, 1}, true, false, false},
		{"maintenance", []int64{0, 1}, false, true, false},
		{"ahead", []int64{0, 1, 2, 3}, true, true, true},
		{"unknown history", []int64{0, 9}, false, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := policy{target: 2, versions: map[int64]bool{1: true, 2: true}, guard: true, online: test.online, maintenance: test.maintenance}
			if err := p.check(test.applied); (err != nil) != test.wantError {
				t.Fatalf("check = %v, want error %v", err, test.wantError)
			}
		})
	}
}

func TestRetiredTransitions(t *testing.T) {
	for _, version := range []int64{66, 67, 68, 69, 76} {
		p := policy{target: 80, versions: map[int64]bool{version - 1: true, version: true, 80: true}, guard: true, online: true, maintenance: true}
		if checkErr := p.check([]int64{0, version - 1}); checkErr == nil || !strings.Contains(checkErr.Error(), fmt.Sprintf("migration %d is an unsupported historical transition", version)) {
			t.Errorf("pending %d: %v", version, checkErr)
		}
		if checkErr := p.check([]int64{0, version - 1, version}); checkErr != nil {
			t.Errorf("already applied %d: %v", version, checkErr)
		}
		if checkErr := p.check(nil); checkErr != nil {
			t.Errorf("fresh install with %d: %v", version, checkErr)
		}
	}
}

func TestImageTarget(t *testing.T) {
	db, err := sql.Open("pgx", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	files := fstest.MapFS{"00001_first.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}
	for _, expected := range []string{"", "1", "2", "01"} {
		_, providerErr := newProvider(db, files, expected, policy{})
		if (providerErr != nil) != (expected == "2" || expected == "01") {
			t.Fatalf("target %q: %v", expected, providerErr)
		}
	}
}

func TestRunValidation(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DATABASE_URL_FILE", "")
	t.Setenv("MIGRATION_SCHEMA_TARGET", "")
	t.Setenv("MIGRATION_GUARD_UPGRADE", "")
	for _, args := range [][]string{{"redo"}, {"up", "down"}, {"-timeout=0s"}, {"-connect-wait=-1s"}, {"-bad"}, {"up"}} {
		if err := run(context.Background(), args, &bytes.Buffer{}); err == nil {
			t.Fatalf("expected validation failure for %v", args)
		}
	}
	t.Setenv("DATABASE_URL_FILE", "/nonexistent/coyote-database")
	if err := run(context.Background(), nil, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "not readable") {
		t.Fatalf("file failure = %v", err)
	}
	var output bytes.Buffer
	if err := run(context.Background(), []string{"-dir=../../db/migrations", "target"}, &output); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(output.String()) == "" {
		t.Fatal("missing bundled target")
	}
}

func migrationDatabase(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("COYOTE_MIGRATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("COYOTE_MIGRATION_TEST_DATABASE_URL is required for disposable PostgreSQL tests")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("migration_test_%d", time.Now().UnixNano())
	if _, createErr := admin.Exec("CREATE DATABASE " + name); createErr != nil {
		t.Fatal(createErr)
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + name
	db, err := sql.Open("pgx", parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = admin.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		_ = admin.Close()
	})
	return db
}

func TestPostgresRetiredTransitionsDoNotWrite(t *testing.T) {
	for _, version := range []int64{66, 67, 68, 69, 76} {
		t.Run(strconv.FormatInt(version, 10), func(t *testing.T) {
			db := migrationDatabase(t)
			ctx := t.Context()
			files := fstest.MapFS{"00001_initial.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}
			initial, err := newProvider(db, files, "1", policy{guard: true})
			if err != nil {
				t.Fatal(err)
			}
			if upErr := migrate(ctx, initial, "up", io.Discard); upErr != nil {
				t.Fatal(upErr)
			}
			files[fmt.Sprintf("%05d_retired.sql", version)] = &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE retired_write (id integer);\n")}
			blocked, err := newProvider(db, files, strconv.FormatInt(version, 10), policy{guard: true, online: true, maintenance: true})
			if err != nil {
				t.Fatal(err)
			}
			if upErr := migrate(ctx, blocked, "up", io.Discard); upErr == nil || !strings.Contains(upErr.Error(), "unsupported historical transition") {
				t.Fatalf("expected retired transition refusal, got %v", upErr)
			}
			var unchanged bool
			if queryErr := db.QueryRowContext(ctx, `SELECT to_regclass('retired_write') IS NULL AND NOT EXISTS (SELECT FROM goose_db_version WHERE version_id > 1)`).Scan(&unchanged); queryErr != nil || !unchanged {
				t.Fatalf("guard changed database: %v", queryErr)
			}
		})
	}
}

func TestPostgresPackagedFreshInstall(t *testing.T) {
	db := migrationDatabase(t)
	provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{guard: true})
	if err != nil {
		t.Fatal(err)
	}
	if upErr := migrate(t.Context(), provider, "up", io.Discard); upErr != nil {
		t.Fatal(upErr)
	}
}

func TestPostgresMigrationLifecycle(t *testing.T) {
	db := migrationDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	files := fstest.MapFS{
		"00001_first.sql": {Data: []byte("-- +goose Up\nCREATE TABLE evidence (value integer);\nINSERT INTO evidence VALUES (7);\n-- +goose Down\nDROP TABLE evidence;\n")},
	}
	var workers sync.WaitGroup
	for index := 0; index < 3; index++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			provider, providerErr := newProvider(db, files, "1", policy{guard: true})
			if providerErr != nil {
				t.Error(providerErr)
				return
			}
			if migrateErr := migrate(ctx, provider, "up", io.Discard); migrateErr != nil {
				t.Error(migrateErr)
			}
		}()
	}
	workers.Wait()
	var count int
	if queryErr := db.QueryRow("SELECT count(*) FROM evidence WHERE value = 7").Scan(&count); queryErr != nil || count != 1 {
		t.Fatalf("count=%d error=%v", count, queryErr)
	}
	files["00002_second.sql"] = &fstest.MapFile{Data: []byte("-- +goose Up\nALTER TABLE evidence ADD COLUMN label text;\n-- +goose Down\nALTER TABLE evidence DROP COLUMN label;\n")}
	blocked, err := newProvider(db, files, "2", policy{guard: true})
	if err != nil {
		t.Fatal(err)
	}
	if migrateErr := migrate(ctx, blocked, "up", io.Discard); migrateErr == nil {
		t.Fatal("unknown-source upgrade should fail")
	}
	approved, err := newProvider(db, files, "2", policy{guard: true, online: true})
	if err != nil {
		t.Fatal(err)
	}
	if migrateErr := migrate(ctx, approved, "up", io.Discard); migrateErr != nil {
		t.Fatal(migrateErr)
	}
	if migrateErr := migrate(ctx, approved, "up", io.Discard); migrateErr != nil {
		t.Fatal(migrateErr)
	}
	oldFiles := fstest.MapFS{"00001_first.sql": files["00001_first.sql"]}
	old, err := newProvider(db, oldFiles, "1", policy{})
	if err != nil {
		t.Fatal(err)
	}
	if migrateErr := migrate(ctx, old, "up", io.Discard); migrateErr == nil {
		t.Fatal("ahead database should fail")
	}
	if migrateErr := migrate(ctx, approved, "down", io.Discard); migrateErr != nil {
		t.Fatal(migrateErr)
	}
	if migrateErr := migrate(ctx, approved, "up", io.Discard); migrateErr != nil {
		t.Fatal(migrateErr)
	}
}

func TestPostgresFailureRetry(t *testing.T) {
	db := migrationDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	files := fstest.MapFS{
		"00001_first.sql":  {Data: []byte("-- +goose Up\nCREATE TABLE ready (value integer);\n")},
		"00002_second.sql": {Data: []byte("-- +goose Up\nCREATE TABLE transactional_evidence (value integer);\nSELECT 1 / count(*) FROM ready;\n")},
	}
	provider, err := newProvider(db, files, "2", policy{})
	if err != nil {
		t.Fatal(err)
	}
	if migrateErr := migrate(ctx, provider, "up", io.Discard); migrateErr == nil {
		t.Fatal("migration should fail")
	}
	var exists bool
	if queryErr := db.QueryRow("SELECT to_regclass('transactional_evidence') IS NOT NULL").Scan(&exists); queryErr != nil || exists {
		t.Fatalf("transaction not rolled back: %v %v", exists, queryErr)
	}
	if _, insertErr := db.Exec("INSERT INTO ready VALUES (1)"); insertErr != nil {
		t.Fatal(insertErr)
	}
	if migrateErr := migrate(ctx, provider, "up", io.Discard); migrateErr != nil {
		t.Fatal(migrateErr)
	}
	if migrateErr := migrate(ctx, provider, "status", io.Discard); migrateErr != nil {
		t.Fatal(migrateErr)
	}
}

func TestPostgresPrincipalMigration65(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := migrationDatabase(t)
	provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{})
	if err != nil {
		t.Fatal(err)
	}
	if _, upErr := provider.UpTo(ctx, 64); upErr != nil {
		t.Fatal(upErr)
	}
	const adminID = "00000000-0000-0000-0000-000000000011"
	const viewerID = "00000000-0000-0000-0000-000000000012"
	const projectID = "00000000-0000-0000-0000-000000000021"
	const buildID = "00000000-0000-0000-0000-000000000031"
	const releaseID = "00000000-0000-0000-0000-000000000041"
	const channelID = "00000000-0000-0000-0000-000000000051"
	const eventID = "00000000-0000-0000-0000-000000000061"
	const tokenID = "00000000-0000-0000-0000-000000000071"
	const targetID = "00000000-0000-0000-0000-000000000081"
	const deliveryID = "00000000-0000-0000-0000-000000000082"
	const workspaceID = "00000000-0000-0000-0000-000000000083"
	const slackIdentityID = "00000000-0000-0000-0000-000000000084"
	const plaintext = service.APITokenPrefix + "migration-test-credential"
	const created = "2026-01-01T00:00:00Z"
	const updated = "2026-02-02T00:00:00Z"
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	read := func(query string) string {
		t.Helper()
		var value string
		if queryErr := db.QueryRowContext(ctx, query).Scan(&value); queryErr != nil {
			t.Fatal(queryErr)
		}
		return value
	}
	execSQL(`INSERT INTO users (id,email,display_name,global_role,created_at,updated_at)
		VALUES ($1,'admin@example.test','Original admin','admin',$3,$4),($2,'viewer@example.test',NULL,'user',$4,$3)`, adminID, viewerID, created, updated)
	sessions, sessionErr := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "migration-test-session-secret"})
	if sessionErr != nil {
		t.Fatal(sessionErr)
	}
	sessionResponse := httptest.NewRecorder()
	if createErr := sessions.CreateSession(sessionResponse, viewerID, 1); createErr != nil {
		t.Fatal(createErr)
	}
	cookies := sessionResponse.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected a session cookie fixture, got %d", len(cookies))
	}
	execSQL(`INSERT INTO projects (id,name,slug,created_at,updated_at) VALUES ($1,'Project','project',$2,$3)`, projectID, created, updated)
	execSQL(`INSERT INTO project_memberships (project_id,user_id,role,created_at,updated_at)
		VALUES ($1,$2,'owner',$4,$5),($1,$3,'viewer',$5,$4)`, projectID, adminID, viewerID, created, updated)
	execSQL(`INSERT INTO api_tokens (id,user_id,name,token_hash,token_prefix,scopes,created_at,updated_at)
		VALUES ($1,$2,'CLI',$3,$4,'["build:read","build:logs"]',$5,$6)`, tokenID, adminID, service.HashAPIToken(plaintext), service.DisplayAPITokenPrefix(plaintext), created, updated)
	execSQL(`INSERT INTO builds (id,project_id,status,created_at,build_number,trigger_actor,source_author_email)
		VALUES ($1,$2,'pending',$3,1,'original-actor','commit@example.test')`, buildID, projectID, created)
	execSQL(`INSERT INTO application_releases (id,build_id,project_id,application_version,status) VALUES ($1,$2,$3,'v1','complete')`, releaseID, buildID, projectID)
	execSQL(`INSERT INTO application_channels (id,project_id,channel_name,current_release_id) VALUES ($1,$2,'stable',$3)`, channelID, projectID, releaseID)
	execSQL(`INSERT INTO application_channel_events (id,channel_id,new_release_id,actor_user_id,reason)
		VALUES ($1,$2,$3,$4,'legacy promotion')`, eventID, channelID, releaseID, adminID)
	execSQL(`INSERT INTO notification_targets (id,type,name,recipient,owner_user_id,origin)
		VALUES ($1,'email','Legacy target','admin@example.test',$2,'manual')`, targetID, adminID)
	execSQL(`INSERT INTO notification_deliveries (id,build_id,event_type,recipient,status,transport,destination_kind,destination_key,recipient_user_id)
		VALUES ($1,$2,'build_failed','admin@example.test','pending','email','personal_email','admin@example.test',$3)`, deliveryID, buildID, adminID)
	execSQL(`INSERT INTO user_notification_preferences (user_id,commit_author_failure_email_enabled,commit_author_failure_email_source,commit_author_success_email_enabled)
		VALUES ($1,true,'user',false)`, adminID)
	execSQL(`INSERT INTO slack_workspace_integrations (id,workspace_id,bot_token_secret,connected_at)
		VALUES ($1,'TLEGACY','fixture-secret',$2)`, workspaceID, created)
	execSQL(`INSERT INTO user_slack_identities (id,user_id,slack_workspace_integration_id,slack_user_id,linked_at)
		VALUES ($1,$2,$3,'ULEGACY',$4)`, slackIdentityID, adminID, workspaceID, created)
	const legacyUsers = `SELECT jsonb_agg(to_jsonb(u) ORDER BY id)::text FROM users u`
	const legacyGrants = `SELECT jsonb_agg(to_jsonb(m) ORDER BY user_id)::text FROM project_memberships m`
	const tokens = `SELECT jsonb_agg(to_jsonb(t) ORDER BY id)::text FROM api_tokens t`
	const events = `SELECT jsonb_agg(to_jsonb(e) ORDER BY id)::text FROM application_channel_events e`
	const builds = `SELECT jsonb_agg(to_jsonb(b) ORDER BY id)::text FROM builds b`
	const humanLinks = `SELECT jsonb_build_array(
		(SELECT to_jsonb(target) FROM notification_targets target),
		(SELECT to_jsonb(delivery) FROM notification_deliveries delivery),
		(SELECT to_jsonb(preference) FROM user_notification_preferences preference),
		(SELECT to_jsonb(identity) FROM user_slack_identities identity),
		(SELECT to_jsonb(workspace) FROM slack_workspace_integrations workspace))::text`
	usersBefore, grantsBefore, tokensBefore, eventsBefore, buildsBefore := read(legacyUsers), read(legacyGrants), read(tokens), read(events), read(builds)
	linksBefore := read(humanLinks)
	const pairedUsers = `SELECT jsonb_agg(to_jsonb(u) || jsonb_build_object('global_role', p.global_role) ORDER BY u.id)::text
		FROM users u JOIN principals p ON p.id=u.id AND p.human_profile_id=u.id AND p.kind='human' AND p.status='active'
		AND p.created_at=u.created_at AND p.updated_at=u.updated_at`
	if _, queryErr := db.ExecContext(ctx, pairedUsers); queryErr == nil {
		t.Fatal("new identity query unexpectedly works before migration")
	}
	execSQL(`CREATE INDEX idx_project_memberships_principal_id ON project_memberships (user_id)`)
	if _, upErr := provider.UpTo(ctx, 65); upErr == nil || !strings.Contains(upErr.Error(), "idx_project_memberships_principal_id") {
		t.Fatalf("expected late DDL failure, got %v", upErr)
	}
	if read(`SELECT (to_regclass('principals') IS NULL AND NOT EXISTS (SELECT FROM goose_db_version WHERE version_id=65))::text`) != "true" ||
		read(legacyUsers) != usersBefore || read(legacyGrants) != grantsBefore || read(tokens) != tokensBefore || read(humanLinks) != linksBefore {
		t.Fatal("failed migration did not restore schema and data")
	}
	execSQL(`DROP INDEX idx_project_memberships_principal_id`)
	if _, upErr := provider.UpTo(ctx, 65); upErr != nil {
		t.Fatal(upErr)
	}
	const migratedGrants = `SELECT jsonb_agg((to_jsonb(m) - 'principal_id') || jsonb_build_object('user_id', principal_id) ORDER BY principal_id)::text FROM project_memberships m`
	if read(pairedUsers) != usersBefore || read(migratedGrants) != grantsBefore || read(tokens) != tokensBefore || read(events) != eventsBefore || read(builds) != buildsBefore || read(humanLinks) != linksBefore {
		t.Fatal("migration did not preserve exact users, grants, tokens, historical attribution, or human links")
	}
	if _, queryErr := db.ExecContext(ctx, `SELECT global_role FROM users`); queryErr == nil {
		t.Fatal("legacy role query unexpectedly works after migration")
	}
	if _, queryErr := db.ExecContext(ctx, `SELECT user_id FROM project_memberships`); queryErr == nil {
		t.Fatal("legacy membership query unexpectedly works after migration")
	}
	if downErr := migrate(ctx, provider, "down", io.Discard); downErr == nil || !strings.Contains(downErr.Error(), "cannot be reversed automatically") {
		t.Fatalf("expected unsupported down migration, got %v", downErr)
	}
	if read(pairedUsers) != usersBefore {
		t.Fatal("unsupported down migration changed persisted identities")
	}
	if read(`SELECT count(*)::text FROM pg_constraint WHERE conname IN ('principals_human_profile_fkey','users_human_principal_fkey','project_memberships_principal_id_fkey') AND convalidated`) != "3" {
		t.Fatal("principal foreign keys were not validated")
	}
	const principalRows = `SELECT jsonb_agg((to_jsonb(p) - 'service_account_profile_id') ORDER BY id)::text FROM principals p`
	principalsBefore := read(principalRows)
	if _, upErr := provider.UpTo(ctx, 66); upErr != nil {
		t.Fatal(upErr)
	}
	if read(principalRows) != principalsBefore || read(pairedUsers) != usersBefore || read(migratedGrants) != grantsBefore ||
		read(tokens) != tokensBefore || read(events) != eventsBefore || read(builds) != buildsBefore || read(humanLinks) != linksBefore {
		t.Fatal("migration 66 changed human identity, credentials, grants, or attribution")
	}
	if _, upErr := provider.UpTo(ctx, 68); upErr != nil {
		t.Fatal(upErr)
	}
	users := postgres.NewUserRepository(db)
	middleware := auth.Middleware(auth.MiddlewareConfig{
		Mode: auth.ModeOIDC, Sessions: sessions, APITokens: service.NewAPITokenService(postgres.NewAPITokenRepository(db), users),
	}, service.NewUserService(users))
	for _, test := range []struct {
		method auth.Method
		id     string
		role   domain.GlobalRole
	}{
		{auth.MethodOIDC, viewerID, domain.GlobalRoleUser},
		{auth.MethodAPIToken, adminID, domain.GlobalRoleAdmin},
	} {
		t.Run(string(test.method), func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil).WithContext(ctx)
			if test.method == auth.MethodAPIToken {
				request.Header.Set("Authorization", "Bearer "+plaintext)
			} else {
				request.AddCookie(cookies[0])
			}
			response := httptest.NewRecorder()
			middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				principal, principalErr := auth.PrincipalFromContext(r.Context())
				method, ok := auth.CurrentAuthMethod(r.Context())
				if principalErr != nil || principal.ID != test.id || principal.GlobalRole != test.role || !ok || method != test.method {
					t.Fatalf("unexpected migrated principal: %+v, method %q, error %v", principal, method, principalErr)
				}
				if test.method == auth.MethodAPIToken && (principal.APIToken == nil || principal.APIToken.ID != tokenID ||
					len(principal.APIToken.Scopes) != 2 || !slices.Contains(principal.APIToken.Scopes, "build:read") || !slices.Contains(principal.APIToken.Scopes, "build:logs")) {
					t.Fatalf("unexpected migrated token identity: %+v", principal.APIToken)
				}
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(response, request)
			if response.Code != http.StatusNoContent {
				t.Fatalf("legacy credential rejected: %d %s", response.Code, response.Body.String())
			}
		})
	}
	execSQL(`DELETE FROM principals WHERE id=$1`, adminID)
	if read(`SELECT count(*)::text FROM application_channel_events WHERE actor_user_id IS NULL AND reason='legacy promotion'`) != "1" ||
		read(`SELECT count(*)::text FROM api_tokens`) != "0" || read(`SELECT count(*)::text FROM project_memberships`) != "1" ||
		read(`SELECT count(*)::text FROM users`) != "1" || read(builds) != buildsBefore ||
		read(`SELECT (EXISTS (SELECT FROM notification_targets WHERE owner_user_id IS NULL AND name='Legacy target')
			AND EXISTS (SELECT FROM notification_deliveries WHERE recipient_user_id IS NULL AND destination_key='admin@example.test')
			AND EXISTS (SELECT FROM slack_workspace_integrations WHERE workspace_id='TLEGACY')
			AND NOT EXISTS (SELECT FROM user_notification_preferences)
			AND NOT EXISTS (SELECT FROM user_slack_identities))::text`) != "true" {
		t.Fatal("principal deletion did not preserve historical cascade and nulling behavior")
	}
}

func TestPostgresMachineCredentialMigration67(t *testing.T) {
	const human = "00000000-0000-4000-8000-000000000067"
	const account = "00000000-0000-4000-8000-000000000066"
	const project = "00000000-0000-0000-0000-000000000001"
	for _, source := range []int64{0, 65, 66} {
		t.Run(fmt.Sprintf("from_%d", source), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			db := migrationDatabase(t)
			files := os.DirFS("../../db/migrations")
			provider, err := newProvider(db, files, "", policy{guard: true, online: source != 0})
			if err != nil {
				t.Fatal(err)
			}
			users := postgres.NewUserRepository(db)
			tokens := service.NewAPITokenService(postgres.NewAPITokenRepository(db), users)
			var existingPAT, before string
			snapshot := func() string {
				t.Helper()
				var captured string
				if readErr := db.QueryRowContext(ctx, `SELECT jsonb_build_object(
					'principal', (SELECT to_jsonb(principal) FROM principals principal WHERE id=$1),
					'account', (SELECT to_jsonb(account) FROM service_accounts account WHERE id=$1),
					'grant', (SELECT to_jsonb(grant_row) FROM project_memberships grant_row WHERE principal_id=$1 AND project_id=$2),
					'audit', (SELECT jsonb_agg(to_jsonb(event) ORDER BY id) FROM audit_events event WHERE target_principal_id=$1),
					'pat', (SELECT to_jsonb(token) FROM api_tokens token WHERE user_id=$3))`, account, project, human).Scan(&captured); readErr != nil {
					t.Fatal(readErr)
				}
				return captured
			}
			if source != 0 {
				if _, seedErr := provider.UpTo(ctx, source); seedErr != nil {
					t.Fatal(seedErr)
				}
				existingPAT = service.APITokenPrefix + "migration-67"
				seedLegacyHumanAuthentication(t, ctx, db, human, "schema67@example.test", existingPAT)
				if source == 66 {
					seedLegacyAuditServiceAccount(t, ctx, db, human, account, project)
					before = snapshot()
				}
				if _, refusal := provider.UpTo(ctx, 67); refusal == nil || !strings.Contains(refusal.Error(), fmt.Sprintf("migration %d is an unsupported historical transition", source+1)) {
					t.Fatalf("unexpected online upgrade result: %v", refusal)
				}
				var version int64
				if readErr := db.QueryRowContext(ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&version); readErr != nil || version != source {
					t.Fatalf("refusal changed schema version to %d: %v", version, readErr)
				}
				if source == 66 && snapshot() != before {
					t.Fatal("maintenance refusal changed schema-66 account, grant, audit, or PAT rows")
				}
				provider, err = newProvider(db, files, "", policy{})
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, upErr := provider.UpTo(ctx, 67); upErr != nil {
				t.Fatal(upErr)
			}
			var version, humans int64
			var tableExists bool
			if readErr := db.QueryRowContext(ctx, `SELECT (SELECT max(version_id) FROM goose_db_version WHERE is_applied), (SELECT count(*) FROM users WHERE email='schema67@example.test'), to_regclass('service_account_credentials') IS NOT NULL`).Scan(&version, &humans, &tableExists); readErr != nil || version != 67 || !tableExists || (humans == 1) != (source != 0) {
				t.Fatalf("schema=%d preserved humans=%d credentials table=%v: %v", version, humans, tableExists, readErr)
			}
			if source == 66 && snapshot() != before {
				t.Fatal("migration 67 changed schema-66 account, grant, audit, or PAT rows")
			}
			if source != 0 {
				if _, upErr := provider.UpTo(ctx, 68); upErr != nil {
					t.Fatal(upErr)
				}
				if authenticated, authErr := tokens.AuthenticateAPIToken(ctx, existingPAT); authErr != nil || authenticated.User.ID != human {
					t.Fatalf("existing PAT stopped authenticating after migration: %v", authErr)
				}
			}
		})
	}
}

func seedLegacyHumanAuthentication(t *testing.T, ctx context.Context, db *sql.DB, id, email, plaintext string) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO principals(id,kind,global_role,status,created_at,updated_at)
		VALUES($1,'human','admin','active',now(),now())`, id); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO users(id,email,created_at,updated_at) VALUES($1,$2,now(),now())`, id, email); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO api_tokens(id,user_id,name,scopes,token_hash,token_prefix,created_at,updated_at)
		VALUES($1,$1,'legacy','["artifact:read"]',$2,'coyote_pat_fixture',now(),now())`, id, service.HashAPIToken(plaintext)); insertErr != nil {
		t.Fatal(insertErr)
	}
	if commitErr := tx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
}

func seedLegacyAuditServiceAccount(t *testing.T, ctx context.Context, db *sql.DB, actorID, accountID, projectID string) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO principals(id,kind,global_role,status,created_at,updated_at)
		VALUES($1,'service_account','user','active',now(),now())`, accountID); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO service_accounts(id,slug,display_name,created_by_principal_id,created_at,updated_at)
		VALUES($1,'existing-machine','Existing machine',$2,now(),now())`, accountID, actorID); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO project_memberships(project_id,principal_id,role,created_at,updated_at)
		VALUES($1,$2,'viewer',now(),now())`, projectID, accountID); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO audit_events(id,actor_principal_id,target_principal_id,operation,outcome,occurred_at,request_id,project_id)
		VALUES(gen_random_uuid(),$1,$2,'service_account.create','success',now(),'migration-fixture',NULL),
		(gen_random_uuid(),$1,$2,'service_account.grant','success',now(),'migration-fixture',$3)`, actorID, accountID, projectID); insertErr != nil {
		t.Fatal(insertErr)
	}
	if commitErr := tx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
}

func TestPostgresSCMAdmissionMigrations77And78(t *testing.T) {
	db := migrationDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{guard: true, online: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, upErr := provider.UpTo(ctx, 76); upErr != nil {
		t.Fatal(upErr)
	}
	const projectID = "00000000-0000-0000-0000-000000000001"
	const connectionID = "d4077000-0000-4000-8000-000000000001"
	const registrationID = "d4077000-0000-4000-8000-000000000002"
	const jobID = "d4077000-0000-4000-8000-000000000003"
	const cloneURL = "https://github.com/example/grant-test.git"
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO scm_connections (id, provider, display_name, deployment_kind, api_base_url, web_base_url)
		VALUES ($1, 'github', 'migration test', 'cloud', 'https://api.github.com', 'https://github.com')`, connectionID); seedErr != nil {
		t.Fatal(seedErr)
	}
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO scm_registered_repositories (id, connection_id, provider_repository_id,
		owner_name, repository_name, full_name, clone_url, web_url, created_at, updated_at, metadata_refreshed_at)
		VALUES ($1, $2, '123', 'example', 'grant-test', 'example/grant-test', $3, 'https://github.com/example/grant-test', now(), now(), now())`, registrationID, connectionID, cloneURL); seedErr != nil {
		t.Fatal(seedErr)
	}
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO jobs (id, project_id, name, repository_id, repository_url, created_at, updated_at)
		VALUES ($1, $2, 'migration test', $3, $4, now(), now())`, jobID, projectID, registrationID, cloneURL); seedErr != nil {
		t.Fatal(seedErr)
	}
	if _, upErr := provider.UpTo(ctx, 77); upErr != nil {
		t.Fatal(upErr)
	}
	var gotProject, gotRegistration, gotConnection, providerID, gotURL string
	if readErr := db.QueryRowContext(ctx, `SELECT j.project_id, j.repository_id, r.connection_id, r.provider_repository_id, j.repository_url
		FROM jobs j JOIN scm_registered_repositories r ON j.repository_id = r.id WHERE j.id = $1`, jobID).
		Scan(&gotProject, &gotRegistration, &gotConnection, &providerID, &gotURL); readErr != nil {
		t.Fatal(readErr)
	}
	if gotProject != projectID || gotRegistration != registrationID || gotConnection != connectionID || providerID != "123" || gotURL != cloneURL {
		t.Fatalf("existing link changed: %s %s %s %s %s", gotProject, gotRegistration, gotConnection, providerID, gotURL)
	}
	var count int
	if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM scm_project_connection_grants`).Scan(&count); readErr != nil || count != 0 {
		t.Fatalf("migration backfilled grants: %d, %v", count, readErr)
	}
	const legacyBuildID = "d4077000-0000-4000-8000-000000000004"
	const registeredBuildID = "d4077000-0000-4000-8000-000000000005"
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO builds (id, project_id, job_id, build_number, status, created_at, repo_url,
		registered_repository_id, scm_connection_id, provider_repository_id) VALUES
		($1, $3, $4, 1, 'failed', now(), $5, NULL, NULL, NULL),
		($2, $3, $4, 2, 'success', now(), $5, $6, $7, '123')`,
		legacyBuildID, registeredBuildID, projectID, jobID, cloneURL, registrationID, connectionID); seedErr != nil {
		t.Fatal(seedErr)
	}
	if _, upgradeErr := provider.UpTo(ctx, 78); upgradeErr != nil {
		t.Fatal(upgradeErr)
	}
	var preserved bool
	if readErr := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM builds WHERE id=$1 AND job_id=$3 AND build_number=1
		AND status='failed' AND repo_url=$4 AND source_mode IS NULL AND registered_repository_id IS NULL
		AND scm_connection_id IS NULL AND provider_repository_id IS NULL)
		AND EXISTS (SELECT FROM builds WHERE id=$2 AND job_id=$3 AND build_number=2 AND status='success'
		AND repo_url=$4 AND source_mode IS NULL AND registered_repository_id=$5 AND scm_connection_id=$6 AND provider_repository_id='123')`,
		legacyBuildID, registeredBuildID, jobID, cloneURL, registrationID, connectionID).Scan(&preserved); readErr != nil || !preserved {
		t.Fatalf("migration 78 did not preserve both historical snapshots without backfill: %t, %v", preserved, readErr)
	}
}

func TestPostgresSCMGrantIncarnationMigration79(t *testing.T) {
	db := migrationDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{guard: true, online: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, upErr := provider.UpTo(ctx, 78); upErr != nil {
		t.Fatal(upErr)
	}
	const projectID = "00000000-0000-0000-0000-000000000001"
	const connectionID = "d4079000-0000-4000-8000-000000000001"
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO scm_connections (id, provider, display_name, deployment_kind, api_base_url, web_base_url)
		VALUES ($1, 'github', 'migration test', 'cloud', 'https://api.github.com', 'https://github.com')`, connectionID); seedErr != nil {
		t.Fatal(seedErr)
	}
	createdAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO scm_project_connection_grants (project_id, connection_id, created_at) VALUES ($1,$2,$3)`, projectID, connectionID, createdAt); seedErr != nil {
		t.Fatal(seedErr)
	}
	upgrade := func() string {
		t.Helper()
		if _, upgradeErr := provider.UpTo(ctx, 79); upgradeErr != nil {
			t.Fatal(upgradeErr)
		}
		var incarnation string
		var persistedAt time.Time
		if readErr := db.QueryRowContext(ctx, `SELECT incarnation_id, created_at FROM scm_project_connection_grants WHERE project_id=$1 AND connection_id=$2`, projectID, connectionID).Scan(&incarnation, &persistedAt); readErr != nil || incarnation == "" || !persistedAt.Equal(createdAt) {
			t.Fatalf("existing grant changed: incarnation=%q created_at=%v err=%v", incarnation, persistedAt, readErr)
		}
		return incarnation
	}
	first := upgrade()
	if _, downErr := provider.Down(ctx); downErr != nil {
		t.Fatal(downErr)
	}
	var columnExists bool
	if readErr := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM information_schema.columns WHERE table_schema='public' AND table_name='scm_project_connection_grants' AND column_name='incarnation_id')`).Scan(&columnExists); readErr != nil || columnExists {
		t.Fatalf("rollback did not remove incarnation column: exists=%t err=%v", columnExists, readErr)
	}
	if second := upgrade(); second == first {
		t.Fatal("re-upgrade reused the grant incarnation")
	}
}

func TestPostgresAuditLedgerMigration69(t *testing.T) {
	db := migrationDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	files := os.DirFS("../../db/migrations")
	provider, err := newProvider(db, files, "", policy{guard: true, online: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, upErr := provider.UpTo(ctx, 68); upErr != nil {
		t.Fatal(upErr)
	}
	const actor = "00000000-0000-4000-8000-000000000069"
	const target = "00000000-0000-4000-8000-000000000070"
	const credential = "00000000-0000-4000-8000-000000000071"
	const project = "00000000-0000-4000-8000-000000000001"
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO audit_events(id,actor_principal_id,target_principal_id,operation,
		outcome,occurred_at,request_id,project_id,credential_id,metadata) VALUES
		(gen_random_uuid(),$1,$2,'service_account.grant','success',now(),'historical-grant',$3,NULL,'{}'),
		(gen_random_uuid(),$1,$2,'service_account.remove_grant','success',now(),'historical-removal',$3,NULL,'{}'),
		(gen_random_uuid(),$1,$2,'service_account.grant','denied',now(),'historical-denial',$3,NULL,'{}'),
		(gen_random_uuid(),$1,$2,'service_account.remove_grant','success',now(),'historical-no-project',NULL,NULL,'{}'),
		(gen_random_uuid(),$1,$1,'human_pat.issue','success',now(),'historical-pat',$3,$4,'{"scopes":["build:read"]}'),
		(gen_random_uuid(),$1,$2,'human_user.disable','success',now(),'historical-disable',NULL,NULL,'{"revoked_credential_count":2}')`, actor, target, project, credential); seedErr != nil {
		t.Fatal(seedErr)
	}
	snapshot := func(exclude string) string {
		t.Helper()
		var data string
		if readErr := db.QueryRowContext(ctx, `SELECT jsonb_agg(to_jsonb(row) - string_to_array($1, ',') ORDER BY id)
			FROM audit_events row`, exclude).Scan(&data); readErr != nil {
			t.Fatal(readErr)
		}
		return data
	}
	before := snapshot("")
	if _, refusal := provider.UpTo(ctx, 69); refusal == nil || !strings.Contains(refusal.Error(), "69 is an unsupported historical transition") {
		t.Fatalf("unexpected online upgrade result: %v", refusal)
	}
	provider, err = newProvider(db, files, "", policy{})
	if err != nil {
		t.Fatal(err)
	}
	if _, upErr := provider.UpTo(ctx, 69); upErr != nil {
		t.Fatal(upErr)
	}
	if snapshot("actor_kind,actor_origin,actor_credential_id,target_kind,target_id,audience") != before {
		t.Fatal("original audit rows changed")
	}
	var legacy, visible, targetIDs, indexes int
	if readErr := db.QueryRowContext(ctx, `SELECT
		count(*) FILTER (WHERE actor_origin='legacy' AND actor_kind IS NULL AND actor_credential_id IS NULL),
		count(*) FILTER (WHERE audience='project' AND target_kind='project_membership' AND request_id IN ('historical-grant','historical-removal')),
		count(*) FILTER (WHERE target_id=COALESCE(credential_id,target_principal_id)),
		(SELECT count(*) FROM pg_indexes WHERE tablename='audit_events' AND indexname IN ('audit_events_keyset_idx','audit_events_project_keyset_idx'))
		FROM audit_events`).Scan(&legacy, &visible, &targetIDs, &indexes); readErr != nil || legacy != 6 || visible != 2 || targetIDs != 6 || indexes != 2 {
		t.Fatalf("legacy=%d visible=%d targets=%d indexes=%d: %v", legacy, visible, targetIDs, indexes, readErr)
	}
	var totalVisible int
	if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE audience='project'`).Scan(&totalVisible); readErr != nil || totalVisible != 2 {
		t.Fatalf("unexpected historical visibility: %d, %v", totalVisible, readErr)
	}
}

func TestPostgresDirectoryReconciliationMigration70(t *testing.T) {
	db := migrationDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{})
	if err != nil {
		t.Fatal(err)
	}
	if _, upErr := provider.UpTo(ctx, 69); upErr != nil {
		t.Fatal(upErr)
	}
	const user = "00000000-0000-4000-8000-000000000070"
	const project = "00000000-0000-0000-0000-000000000001"
	seedLegacyHumanAuthentication(t, ctx, db, user, "directory-migration@example.test", service.APITokenPrefix+"migration-70")
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	execSQL(`UPDATE users SET oidc_issuer='https://accounts.google.com', oidc_subject='12345', auth_generation=2 WHERE id=$1`, user)
	execSQL(`INSERT INTO project_memberships VALUES ($1,$2,'owner',now(),now())`, project, user)
	snapshot := func() string {
		t.Helper()
		var data string
		if readErr := db.QueryRowContext(ctx, `SELECT jsonb_build_array(to_jsonb(u),to_jsonb(p),to_jsonb(m),to_jsonb(tok))
			FROM users u JOIN principals p ON p.id=u.id JOIN project_memberships m ON m.principal_id=p.id
			JOIN api_tokens tok ON tok.user_id=u.id WHERE u.id=$1 AND m.project_id=$2`, user, project).Scan(&data); readErr != nil {
			t.Fatal(readErr)
		}
		return data
	}
	before := snapshot()
	if _, upErr := provider.UpTo(ctx, 70); upErr != nil {
		t.Fatal(upErr)
	}
	if snapshot() != before {
		t.Fatal("migration changed an existing identity, token, or manual grant")
	}
	execSQL(`INSERT INTO directory_registrations VALUES ('google','google_workspace','Cexpected')`)
	const mappingSQL = `INSERT INTO directory_mappings (id,registration_id,provider,tenant_id,group_id,project_id,role)
		VALUES (gen_random_uuid(),'google','google_workspace',$1,'immutable-group',$2,$3)`
	for _, invalid := range []struct{ tenant, role string }{{"Cother", "viewer"}, {"Cexpected", "owner"}} {
		if _, insertErr := db.ExecContext(ctx, mappingSQL, invalid.tenant, project, invalid.role); insertErr == nil {
			t.Fatalf("unexpected directory mapping accepted: %+v", invalid)
		}
	}
	execSQL(mappingSQL, "Cexpected", project, "maintainer")
}

func TestPostgresApplicationConfigurationMigration73(t *testing.T) {
	for _, variant := range []string{"fresh", "populated_upgrade"} {
		t.Run(variant, func(t *testing.T) {
			db := migrationDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{})
			if err != nil {
				t.Fatal(err)
			}
			const projectID = "00000000-0000-4000-8000-000000000073"
			const slackID = "00000000-0000-4000-8000-000000000074"
			if variant == "populated_upgrade" {
				if _, baselineErr := provider.UpTo(ctx, 72); baselineErr != nil {
					t.Fatal(baselineErr)
				}
				if _, projectErr := db.ExecContext(ctx, `INSERT INTO projects (id, name, slug, created_at, updated_at)
					VALUES ($1, 'Existing project', 'existing-project', now(), now())`, projectID); projectErr != nil {
					t.Fatal(projectErr)
				}
				if _, slackErr := db.ExecContext(ctx, `INSERT INTO slack_workspace_integrations
					(id, workspace_id, bot_token_secret, connected_at) VALUES ($1, 'existing-workspace', 'synthetic-legacy-token', now())`, slackID); slackErr != nil {
					t.Fatal(slackErr)
				}
				if _, auditErr := db.ExecContext(ctx, `INSERT INTO audit_events (id, actor_origin, target_kind, target_id, operation, outcome, occurred_at, request_id, audience, metadata)
					VALUES ($1, 'system', 'slack_workspace_integration', $2, 'slack_workspace_integration.connect', 'success', now(), $3, 'system', '{}')`, projectID, slackID, projectID); auditErr != nil {
					t.Fatal(auditErr)
				}
			}
			if _, upgradeErr := provider.UpTo(ctx, 73); upgradeErr != nil {
				t.Fatal(upgradeErr)
			}
			var empty bool
			if checkErr := db.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT FROM application_config_groups)
				AND NOT EXISTS (SELECT FROM application_config_revisions) AND NOT EXISTS (SELECT FROM application_config_credentials)`).Scan(&empty); checkErr != nil || !empty {
				t.Fatalf("configuration tables must start empty: %t, %v", empty, checkErr)
			}
			if variant == "populated_upgrade" {
				var preserved bool
				if checkErr := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM projects WHERE id = $1 AND slug = 'existing-project')
					AND EXISTS (SELECT FROM slack_workspace_integrations WHERE id = $2 AND bot_token_secret = 'synthetic-legacy-token')
					AND EXISTS (SELECT FROM audit_events WHERE id = $1 AND target_id = $2 AND operation = 'slack_workspace_integration.connect')`,
					projectID, slackID).Scan(&preserved); checkErr != nil || !preserved {
					t.Fatalf("schema 72 records must be preserved: %t, %v", preserved, checkErr)
				}
			}
		})
	}
}

func seedLegacyGoogleOIDCRegistration(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	if _, insertErr := db.ExecContext(ctx, `INSERT INTO oidc_registrations (id, audit_id, issuer, tenant, hosted_domain, directory_tenant)
		VALUES ('google', '00000000-0000-4000-8000-000000000071', 'https://accounts.google.com', 'https://accounts.google.com', '', '')`); insertErr != nil {
		t.Fatal(insertErr)
	}
}

func TestPostgresAuthProviderRecoveryMigration74(t *testing.T) {
	for _, populated := range []bool{false, true} {
		name := "fresh"
		if populated {
			name = "populated_upgrade"
		}
		t.Run(name, func(t *testing.T) {
			db := migrationDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{})
			if err != nil {
				t.Fatal(err)
			}
			const admin = "00000000-0000-4000-8000-000000000074"
			execSQL := func(query string, args ...any) {
				t.Helper()
				if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
					t.Fatal(execErr)
				}
			}
			if populated {
				if _, upErr := provider.UpTo(ctx, 68); upErr != nil {
					t.Fatal(upErr)
				}
				seedLegacyHumanAuthentication(t, ctx, db, admin, "existing-admin@example.test", service.APITokenPrefix+"migration-74")
				if _, upErr := provider.UpTo(ctx, 73); upErr != nil {
					t.Fatal(upErr)
				}
				execSQL(`UPDATE users SET oidc_issuer='accounts.google.com', oidc_subject='existing-subject', auth_generation=4 WHERE id=$1`, admin)
				seedLegacyGoogleOIDCRegistration(t, ctx, db)
			}
			if _, upErr := provider.UpTo(ctx, 74); upErr != nil {
				t.Fatal(upErr)
			}
			var empty bool
			if checkErr := db.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT FROM auth_provider_recovery)`).Scan(&empty); checkErr != nil || !empty {
				t.Fatalf("migration must not designate a recovery administrator: empty=%v err=%v", empty, checkErr)
			}
			if populated {
				var preserved bool
				if checkErr := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM users WHERE id=$1 AND oidc_issuer='accounts.google.com'
					AND oidc_subject='existing-subject' AND auth_generation=4)
					AND EXISTS (SELECT FROM oidc_registrations WHERE id='google' AND issuer='https://accounts.google.com')`, admin).Scan(&preserved); checkErr != nil || !preserved {
					t.Fatalf("legacy binding, generation and pin must be preserved: preserved=%v err=%v", preserved, checkErr)
				}
				execSQL(`INSERT INTO auth_provider_recovery (user_id,registration_id,registration_issuer,binding_issuer,binding_subject)
					VALUES ($1,'google','https://accounts.google.com','accounts.google.com','existing-subject')`, admin)
			}
		})
	}
}

func TestPostgresAuthProviderVerificationMigration75(t *testing.T) {
	for _, name := range []string{"fresh", "populated_upgrade"} {
		t.Run(name, func(t *testing.T) {
			db := migrationDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{})
			if err != nil {
				t.Fatal(err)
			}
			const callbackURI = "https://coyote.example/auth/callback/google"
			var state [32]byte
			state[0] = 75
			var emptyDigest [32]byte
			if name == "populated_upgrade" {
				if _, upErr := provider.UpTo(ctx, 74); upErr != nil {
					t.Fatal(upErr)
				}
				seedLegacyGoogleOIDCRegistration(t, ctx, db)
				if _, insertErr := db.ExecContext(ctx, `INSERT INTO oidc_login_requests
					(state_digest, browser_digest, registration_id, callback_uri, revision, nonce, pkce_verifier, expires_at)
					VALUES ($1,$2,'google',$3,$2,'nonce','verifier',now() + interval '10 minutes')`, state[:], emptyDigest[:], callbackURI); insertErr != nil {
					t.Fatal(insertErr)
				}
			}
			if _, upErr := provider.UpTo(ctx, 75); upErr != nil {
				t.Fatal(upErr)
			}
			var count int
			if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM auth_provider_verifications`).Scan(&count); readErr != nil || count != 0 {
				t.Fatalf("expected empty verification storage: count=%d err=%v", count, readErr)
			}
			if name == "populated_upgrade" {
				var nonce, verifier string
				if readErr := db.QueryRowContext(ctx, `SELECT nonce, pkce_verifier FROM oidc_login_requests
					WHERE state_digest=$1 AND browser_digest=$2 AND registration_id='google' AND callback_uri=$3
					AND revision=$2 AND verification_id IS NULL AND expires_at > now()`, state[:], emptyDigest[:], callbackURI).Scan(&nonce, &verifier); readErr != nil || nonce != "nonce" || verifier != "verifier" {
					t.Fatalf("ordinary attempt did not survive upgrade: %v", readErr)
				}
			}
		})
	}
}

func TestPostgresLocalAuthRecoveryMigration76(t *testing.T) {
	for _, name := range []string{"fresh", "populated_upgrade"} {
		t.Run(name, func(t *testing.T) {
			db := migrationDatabase(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{})
			if err != nil {
				t.Fatal(err)
			}
			execSQL := func(query string, args ...any) {
				t.Helper()
				if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
					t.Fatal(execErr)
				}
			}
			assertSQL := func(query string, args ...any) {
				t.Helper()
				var ok bool
				if readErr := db.QueryRowContext(ctx, query, args...).Scan(&ok); readErr != nil || !ok {
					t.Fatalf("migration invariant %s: result=%v err=%v", query, ok, readErr)
				}
			}
			const admin = "00000000-0000-4000-8000-000000000074"
			const verification = "00000000-0000-4000-8000-000000000075"
			if _, upErr := provider.UpTo(ctx, 75); upErr != nil {
				t.Fatal(upErr)
			}
			if name == "populated_upgrade" {
				seedLegacyHumanAuthentication(t, ctx, db, admin, "external-admin@example.test", service.APITokenPrefix+"migration-76")
				execSQL(`UPDATE users SET oidc_issuer='https://issuer.example', oidc_subject='external', auth_generation=4 WHERE id=$1`, admin)
				execSQL(`INSERT INTO oidc_registrations (id,audit_id,issuer,tenant,hosted_domain,directory_tenant)
					VALUES ('external',gen_random_uuid(),'https://issuer.example','https://issuer.example','','')`)
				execSQL(`INSERT INTO auth_provider_recovery (user_id,registration_id,registration_issuer,binding_issuer,binding_subject)
					VALUES ($1,'external','https://issuer.example','https://issuer.example','external')`, admin)
				execSQL(`INSERT INTO audit_events (id,request_id,target_principal_id,target_kind,target_id,actor_origin,audience,operation,outcome,metadata,occurred_at)
					VALUES (gen_random_uuid(),gen_random_uuid(),$1,'principal',$1,'system','system','human_user.recovery_designate','success','{}',now())`, admin)
				execSQL(`INSERT INTO auth_provider_verifications (id,administrator_id,auth_generation,expected_revision,effective_revision,operation,replacements)
					VALUES ($1,$2,4,0,decode(repeat('00',32),'hex'),'{}','{}')`, verification, admin)
				execSQL(`INSERT INTO oidc_login_requests (state_digest,browser_digest,callback_uri,revision,nonce,pkce_verifier,expires_at,registration_id,verification_id,candidate_registration_id,candidate_endpoints)
					VALUES (decode(repeat('01',32),'hex'),decode(repeat('02',32),'hex'),'https://coyote.example/auth/callback/external',
					decode(repeat('03',32),'hex'),'nonce','verifier',now()+interval '5 minutes','external',NULL,NULL,NULL),
					(decode(repeat('04',32),'hex'),decode(repeat('02',32),'hex'),'https://coyote.example/auth/callback/external',
					decode(repeat('03',32),'hex'),'nonce','verifier',now()+interval '5 minutes',NULL,$1,'external',decode(repeat('05',32),'hex'))`, verification)
			}
			if _, upErr := provider.UpTo(ctx, 76); upErr != nil {
				t.Fatal(upErr)
			}
			assertSQL(`SELECT to_regclass('auth_provider_recovery') IS NULL
				AND NOT EXISTS (SELECT FROM pg_constraint WHERE conname IN ('principals_recovery_state_key','users_recovery_binding_key','oidc_registrations_recovery_issuer_key'))
				AND NOT EXISTS (SELECT FROM pg_indexes WHERE schemaname='public' AND indexname IN ('principals_recovery_state_key','users_recovery_binding_key','oidc_registrations_recovery_issuer_key'))
				AND NOT EXISTS (SELECT FROM local_auth_recovery)
				AND NOT EXISTS (SELECT FROM auth_provider_verifications)
				AND NOT EXISTS (SELECT FROM oidc_login_requests WHERE verification_id IS NOT NULL)`)
			if name == "populated_upgrade" {
				assertSQL(`SELECT EXISTS (SELECT FROM users WHERE id=$1 AND oidc_issuer='https://issuer.example' AND oidc_subject='external' AND auth_generation=5)
					AND EXISTS (SELECT FROM principals WHERE id=$1 AND kind='human' AND status='active' AND global_role='admin')
					AND EXISTS (SELECT FROM oidc_registrations WHERE id='external' AND tenant='https://issuer.example')
					AND EXISTS (SELECT FROM audit_events WHERE target_principal_id=$1 AND actor_origin='system' AND operation='human_user.recovery_designate')
					AND EXISTS (SELECT FROM oidc_login_requests WHERE registration_id='external' AND pkce_verifier='verifier' AND expires_at <= now())`, admin)
			}
		})
	}
}

func TestPostgresOIDCLoginPreservationMigration72(t *testing.T) {
	db := migrationDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	provider, err := newProvider(db, os.DirFS("../../db/migrations"), "", policy{})
	if err != nil {
		t.Fatal(err)
	}
	const user = "00000000-0000-4000-8000-000000000071"
	const account = "00000000-0000-4000-8000-000000000072"
	const project = "00000000-0000-0000-0000-000000000001"
	const mapping = "00000000-0000-4000-8000-000000000073"
	if _, upErr := provider.UpTo(ctx, 68); upErr != nil {
		t.Fatal(upErr)
	}
	seedLegacyHumanAuthentication(t, ctx, db, user, "existing-admin@example.test", service.APITokenPrefix+"migration-71")
	seedLegacyAuditServiceAccount(t, ctx, db, user, account, project)
	if _, upErr := provider.UpTo(ctx, 70); upErr != nil {
		t.Fatal(upErr)
	}
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	execSQL(`UPDATE users SET oidc_issuer='accounts.google.com', oidc_subject='real-subject', auth_generation=4 WHERE id=$1`, user)
	execSQL(`INSERT INTO project_memberships VALUES ($1,$2,'owner',now(),now())`, project, user)
	execSQL(`INSERT INTO directory_registrations VALUES ('google','google_workspace','Cexpected')`)
	execSQL(`INSERT INTO directory_mappings (id,registration_id,provider,tenant_id,group_id,project_id,role)
		VALUES ($1,'google','google_workspace','Cexpected','immutable-group',$2,'viewer')`, mapping, project)
	execSQL(`INSERT INTO directory_membership_evidence (mapping_id,principal_id,next_attempt_at,mapping_revision,auth_generation,observed_at,expires_at)
		VALUES ($1,$2,now(),1,4,now(),now()+interval '1 hour')`, mapping, user)
	tables := []string{"users", "principals", "project_memberships", "api_tokens", "service_accounts", "directory_registrations",
		"directory_mappings", "directory_membership_evidence", "audit_events"}
	snapshot := func(table string) string {
		t.Helper()
		var data string
		if readErr := db.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(record) ORDER BY to_jsonb(record)::text),'[]') FROM `+table+` record`).Scan(&data); readErr != nil {
			t.Fatal(readErr)
		}
		return data
	}
	before := make(map[string]string, len(tables))
	for _, table := range tables {
		before[table] = snapshot(table)
	}
	if _, upErr := provider.UpTo(ctx, 71); upErr != nil {
		t.Fatal(upErr)
	}
	for _, table := range tables {
		if snapshot(table) != before[table] {
			t.Errorf("migration changed historical %s", table)
		}
	}
	for _, table := range []string{"oidc_registrations", "oidc_first_binding_approvals"} {
		if snapshot(table) != "[]" {
			t.Errorf("migration invented rows in %s", table)
		}
	}
	execSQL(`INSERT INTO oidc_registrations (id,audit_id,issuer,tenant,hosted_domain,directory_tenant)
		VALUES ('google','00000000-0000-4000-8000-000000000074','https://accounts.google.com','Cexpected','example.test','Cexpected')`)
	execSQL(`INSERT INTO oidc_first_binding_approvals (user_id,registration_id,tenant,method,revoked)
		VALUES ($1,'google','Cexpected','verified_email',TRUE)`, user)
	tables = append(tables, "oidc_registrations", "oidc_first_binding_approvals")
	for _, table := range tables {
		before[table] = snapshot(table)
	}
	if _, upErr := provider.UpTo(ctx, 72); upErr != nil {
		t.Fatal(upErr)
	}
	for _, table := range tables {
		if snapshot(table) != before[table] {
			t.Errorf("schema 72 changed historical %s", table)
		}
	}
	if snapshot("oidc_login_requests") != "[]" {
		t.Fatal("migration invented login requests")
	}
}

func TestPostgresDurableHumanAuthenticationMigration68(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	db := migrationDatabase(t)
	files := os.DirFS("../../db/migrations")
	provider, err := newProvider(db, files, "", policy{guard: true, online: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, upErr := provider.UpTo(ctx, 67); upErr != nil {
		t.Fatal(upErr)
	}
	const first = "00000000-0000-4000-8000-000000000068"
	const second = "00000000-0000-4000-8000-000000000069"
	const pat = service.APITokenPrefix + "migration-68"
	seedLegacyHumanAuthentication(t, ctx, db, first, "first@example.test", pat)
	seedLegacyHumanAuthentication(t, ctx, db, second, "second@example.test", service.APITokenPrefix+"second")
	const machine = "00000000-0000-4000-8000-000000000070"
	const project = "00000000-0000-0000-0000-000000000001"
	if _, grantErr := db.ExecContext(ctx, `INSERT INTO project_memberships (project_id, principal_id, role, created_at, updated_at)
		VALUES ($1,$2,'viewer',now(),now())`, project, second); grantErr != nil {
		t.Fatal(grantErr)
	}
	seedLegacyAuditServiceAccount(t, ctx, db, first, machine, project)
	now := time.Now().UTC()
	accounts := postgres.NewServiceAccountRepository(db)
	credentials := service.NewServiceAccountCredentialService(accounts, true, time.Hour, 2*time.Hour)
	const machineSecret = "coyote_sa_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const machineCredentialID = "00000000-0000-4000-8000-000000000071"
	if _, insertErr := db.ExecContext(ctx, `INSERT INTO service_account_credentials(id,service_account_id,name,secret_hash,
		display_prefix,scopes,created_at,expires_at,issued_by_principal_id)
		VALUES($1,$2,'existing',$3,'coyote_sa_AAAAAAAA',ARRAY['build:read'],$4,$5,$6)`,
		machineCredentialID, machine, service.HashAPIToken(machineSecret), now, now.Add(time.Hour), first); insertErr != nil {
		t.Fatal(insertErr)
	}
	snapshot := func() string {
		t.Helper()
		var data string
		if readErr := db.QueryRowContext(ctx, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(to_jsonb(row) ORDER BY id) FROM principals row),
			(SELECT jsonb_agg(to_jsonb(row) - ARRAY['auth_generation','oidc_issuer','oidc_subject'] ORDER BY id) FROM users row),
			(SELECT jsonb_agg(to_jsonb(row) ORDER BY project_id,principal_id) FROM project_memberships row),
			(SELECT jsonb_agg(to_jsonb(row) ORDER BY id) FROM api_tokens row),
			(SELECT jsonb_agg(to_jsonb(row) ORDER BY id) FROM service_accounts row),
			(SELECT jsonb_agg(to_jsonb(row) ORDER BY id) FROM service_account_credentials row))`).Scan(&data); readErr != nil {
			t.Fatal(readErr)
		}
		return data
	}
	before := snapshot()
	if _, upErr := provider.UpTo(ctx, 68); upErr == nil || !strings.Contains(upErr.Error(), "68 is an unsupported historical transition") {
		t.Fatalf("expected maintenance refusal: %v", upErr)
	}
	provider, err = newProvider(db, files, "", policy{})
	if err != nil {
		t.Fatal(err)
	}
	if _, upErr := provider.UpTo(ctx, 68); upErr != nil {
		t.Fatal(upErr)
	}
	if snapshot() != before {
		t.Fatal("schema 68 changed an existing principal, profile, grant, or credential")
	}
	if authenticated, authErr := credentials.Authenticate(ctx, machineSecret); authErr != nil || authenticated.ID != machineCredentialID {
		t.Fatalf("existing machine credential no longer authenticates: %v", authErr)
	}
	var initialized int
	if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE auth_generation=1 AND oidc_issuer IS NULL AND oidc_subject IS NULL`).Scan(&initialized); readErr != nil || initialized != 2 {
		t.Fatalf("unbound generation backfill: %d, %v", initialized, readErr)
	}
	const newHuman = "00000000-0000-4000-8000-000000000072"
	var generation int
	if createErr := db.QueryRowContext(ctx, `WITH new_principal AS (
		INSERT INTO principals(id,kind,global_role,status,created_at,updated_at)
		VALUES($1,'human','admin','active',now(),now()) RETURNING id
	) INSERT INTO users(id,email,created_at,updated_at)
		SELECT id,'new@example.test',now(),now() FROM new_principal RETURNING auth_generation`, newHuman).Scan(&generation); createErr != nil || generation != 1 {
		t.Fatalf("new human generation=%d: %v", generation, createErr)
	}
	users := postgres.NewUserRepository(db)
	tokens := service.NewAPITokenService(postgres.NewAPITokenRepository(db), users)
	if authenticated, authErr := tokens.AuthenticateAPIToken(ctx, pat); authErr != nil || authenticated.User.ID != first || authenticated.User.GlobalRole != domain.GlobalRoleAdmin || authenticated.User.Email != "first@example.test" {
		t.Fatalf("existing credential and user: %+v, %v", authenticated.User, authErr)
	}
	if _, bindErr := db.ExecContext(ctx, `UPDATE users SET oidc_issuer='https://issuer.example', oidc_subject='subject' WHERE id=$1`, first); bindErr != nil {
		t.Fatal(bindErr)
	}
	for _, test := range []struct{ query, state string }{
		{`UPDATE users SET auth_generation=0 WHERE id=$1`, "23514"},
		{`UPDATE users SET auth_generation=-1 WHERE id=$1`, "23514"},
		{`UPDATE users SET oidc_issuer='https://issuer.example' WHERE id=$1`, "23514"},
		{`UPDATE users SET oidc_subject='subject' WHERE id=$1`, "23514"},
		{`UPDATE users SET oidc_issuer='', oidc_subject='subject' WHERE id=$1`, "23514"},
		{`UPDATE users SET oidc_issuer='https://issuer.example', oidc_subject='' WHERE id=$1`, "23514"},
		{`UPDATE users SET oidc_issuer='https://issuer.example', oidc_subject='subject' WHERE id=$1`, "23505"},
	} {
		var pgErr *pgconn.PgError
		if _, invalidErr := db.ExecContext(ctx, test.query, second); !errors.As(invalidErr, &pgErr) || pgErr.Code != test.state {
			t.Fatalf("expected SQLSTATE %s for %s: %v", test.state, test.query, invalidErr)
		}
	}
	if downErr := migrate(ctx, provider, "down", io.Discard); downErr == nil || !strings.Contains(downErr.Error(), "cannot be reversed automatically") {
		t.Fatalf("expected forward-only migration: %v", downErr)
	}
}

func TestPostgresServiceAccountMigration66(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		name := "upgrade"
		if fresh {
			name = "fresh"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			db := migrationDatabase(t)
			files := os.DirFS("../../db/migrations")
			provider, err := newProvider(db, files, "", policy{guard: true, online: true})
			if err != nil {
				t.Fatal(err)
			}
			if !fresh {
				if _, upErr := provider.UpTo(ctx, 65); upErr != nil {
					t.Fatal(upErr)
				}
				if _, upErr := provider.UpTo(ctx, 66); upErr == nil || !strings.Contains(upErr.Error(), "66 is an unsupported historical transition") {
					t.Fatalf("expected maintenance refusal despite online approval: %v", upErr)
				}
				provider, err = newProvider(db, files, "", policy{})
				if err != nil {
					t.Fatal(err)
				}
				if _, createErr := db.ExecContext(ctx, `CREATE TABLE audit_events (id UUID)`); createErr != nil {
					t.Fatal(createErr)
				}
				if _, upErr := provider.UpTo(ctx, 66); upErr == nil || !strings.Contains(upErr.Error(), "audit_events") {
					t.Fatalf("expected migration rollback: %v", upErr)
				}
				var rolledBack bool
				if queryErr := db.QueryRowContext(ctx, `SELECT to_regclass('service_accounts') IS NULL
					AND NOT EXISTS (SELECT FROM goose_db_version WHERE version_id=66)
					AND NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='principals'::regclass AND attname='service_account_profile_id')`).Scan(&rolledBack); queryErr != nil || !rolledBack {
					t.Fatalf("migration was not atomic: %v", queryErr)
				}
				if _, dropErr := db.ExecContext(ctx, `DROP TABLE audit_events`); dropErr != nil {
					t.Fatal(dropErr)
				}
			}
			if _, upErr := provider.UpTo(ctx, 66); upErr != nil {
				t.Fatal(upErr)
			}
			var ready bool
			if queryErr := db.QueryRowContext(ctx, `SELECT to_regclass('service_accounts') IS NOT NULL
				AND to_regclass('audit_events') IS NOT NULL AND EXISTS (SELECT FROM goose_db_version WHERE version_id=66 AND is_applied)
				AND (SELECT count(*) FROM pg_constraint WHERE conname IN ('principals_service_account_profile_fkey',
				'principals_service_account_role_check', 'service_accounts_id_fkey') AND convalidated)=3`).Scan(&ready); queryErr != nil || !ready {
				t.Fatalf("schema 66 not installed: %v", queryErr)
			}
			provider, err = newProvider(db, files, "", policy{})
			if err != nil {
				t.Fatal(err)
			}
			if downErr := migrate(ctx, provider, "down", io.Discard); downErr == nil || !strings.Contains(downErr.Error(), "66 cannot be reversed automatically") {
				t.Fatalf("expected forward-only migration: %v", downErr)
			}
		})
	}
}

func TestRunPostgresCredentials(t *testing.T) {
	db := migrationDatabase(t)
	var databaseName string
	if queryErr := db.QueryRow("SELECT current_database()").Scan(&databaseName); queryErr != nil {
		t.Fatal(queryErr)
	}
	parsed, err := url.Parse(os.Getenv("COYOTE_MIGRATION_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + databaseName
	if _, createErr := db.Exec("CREATE SCHEMA alternate"); createErr != nil {
		t.Fatal(createErr)
	}
	parameters := parsed.Query()
	parameters.Set("search_path", "alternate")
	parsed.RawQuery = parameters.Encode()
	directory := t.TempDir()
	credential := filepath.Join(directory, "database-url")
	if writeErr := os.WriteFile(credential, []byte(parsed.String()+"\n"), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if writeErr := os.WriteFile(filepath.Join(directory, "00001_init.sql"), []byte("-- +goose Up\nCREATE TABLE evidence (id integer);\n"), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	t.Setenv("DATABASE_URL", "invalid://must-not-be-used")
	t.Setenv("DATABASE_URL_FILE", credential)
	t.Setenv("MIGRATION_GUARD_UPGRADE", "true")
	t.Setenv("MIGRATION_SCHEMA_TARGET", "1")
	t.Setenv("MIGRATION_ONLINE_APPROVED", "false")
	t.Setenv("MIGRATION_MAINTENANCE_ACKNOWLEDGED", "false")
	if runErr := run(context.Background(), []string{"-dir=" + directory, "-connect-wait=2s"}, io.Discard); runErr != nil {
		t.Fatal(runErr)
	}
	var publicOnly bool
	if queryErr := db.QueryRow("SELECT to_regclass('public.evidence') IS NOT NULL AND to_regclass('alternate.evidence') IS NULL").Scan(&publicOnly); queryErr != nil || !publicOnly {
		t.Fatalf("migrations must use public: %v", queryErr)
	}
	if runErr := run(context.Background(), []string{"-dir=" + directory, "down"}, io.Discard); runErr == nil {
		t.Fatal("Helm must reject down")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if runErr := run(ctx, []string{"-dir=" + directory}, io.Discard); runErr == nil {
		t.Fatal("canceled migration must fail")
	}
	if runErr := run(context.Background(), []string{"-dir=" + directory}, io.Discard); runErr != nil {
		t.Fatal(runErr)
	}
	t.Setenv("MIGRATION_SCHEMA_TARGET", "")
	if runErr := run(context.Background(), []string{"-dir=" + directory}, io.Discard); runErr == nil {
		t.Fatal("Helm must require a target")
	}
	t.Setenv("DATABASE_URL_FILE", "")
	t.Setenv("DATABASE_URL", "postgres://postgres:do-not-print@127.0.0.1:1/postgres")
	t.Setenv("MIGRATION_GUARD_UPGRADE", "false")
	if runErr := run(context.Background(), []string{"-dir=" + directory, "-connect-wait=50ms", "-timeout=100ms"}, io.Discard); runErr == nil || !strings.Contains(runErr.Error(), "waiting for database connection") || strings.Contains(runErr.Error(), "do-not-print") {
		t.Fatalf("unsafe database error: %v", runErr)
	}
}

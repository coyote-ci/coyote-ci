package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type applicationTestSettings struct {
	Label string `json:"label"`
}

func (applicationTestSettings) NonsecretApplicationSettings() {}

type applicationTestCandidate = service.ApplicationConfigurationCandidate[applicationTestSettings]
type applicationTestValues = service.ApplicationConfigurationValues[applicationTestSettings]
type applicationTestService = service.ApplicationConfiguration[applicationTestSettings]
type applicationTestRepository = postgres.ApplicationConfigurationRepository[applicationTestSettings]
type applicationTestSnapshot = domain.ApplicationConfigurationSnapshot[applicationTestSettings]

func applicationTestKeyringJSON(write string, includeOld bool) string {
	newKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{19}, 32))
	oldKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{17}, 32))
	keys := `"new":"` + newKey + `"`
	if includeOld {
		keys += `,"old":"` + oldKey + `"`
	}
	return `{"version":1,"write_key_id":"` + write + `","keys":{` + keys + `}}`
}

func applicationTestCipher(t *testing.T, write string, includeOld bool) *secret.CredentialCipher {
	t.Helper()
	ring, err := secret.ParseKeyring(strings.NewReader(applicationTestKeyringJSON(write, includeOld)))
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func applicationTestDatabases(t *testing.T) (*sql.DB, *sql.DB, string) {
	t.Helper()
	baseURL := os.Getenv("COYOTE_TEST_DATABASE_URL")
	if baseURL == "" {
		t.Skip("set COYOTE_TEST_DATABASE_URL to run Postgres integration tests")
	}
	databaseURL, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal("invalid PostgreSQL test URL")
	}
	admin, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Fatal("cannot open PostgreSQL test connection")
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := "app_config_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if _, createErr := admin.ExecContext(ctx, "CREATE DATABASE "+name); createErr != nil {
		t.Fatalf("cannot create isolated test database: %v", createErr)
	}
	t.Cleanup(func() {
		dropCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if _, dropErr := admin.ExecContext(dropCtx, "DROP DATABASE "+name+" WITH (FORCE)"); dropErr != nil {
			t.Errorf("cannot drop isolated test database: %v", dropErr)
		}
	})
	databaseURL.Path = "/" + name
	databaseURL.RawPath = ""
	open := func() *sql.DB {
		t.Helper()
		pool, openErr := sql.Open("pgx", databaseURL.String())
		if openErr != nil {
			t.Fatal("cannot open isolated test database")
		}
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	first, second := open(), open()
	second.SetMaxOpenConns(1)
	provider, err := goose.NewProvider(goose.DialectPostgres, first, os.DirFS("../../db/migrations"), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, migrationErr := provider.Up(ctx); migrationErr != nil {
		t.Fatal(migrationErr)
	}
	return first, second, databaseURL.String()
}

func applicationTestNewService(t *testing.T, db *sql.DB, group, mode, epoch string, ring *secret.CredentialCipher,
	validate func(applicationTestValues) error) (*applicationTestService, *applicationTestRepository) {
	t.Helper()
	policy, err := config.ParseApplicationConfigurationPolicy(mode, epoch)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := postgres.NewApplicationConfigurationRepository[applicationTestSettings](db, group)
	if err != nil {
		t.Fatal(err)
	}
	if validate == nil {
		validate = applicationTestValidate
	}
	configService, err := service.NewApplicationConfiguration(repo, policy, func() (*secret.CredentialCipher, error) {
		if ring == nil {
			return nil, secret.ErrInvalidKeyring
		}
		return ring, nil
	}, []string{"client"}, validate)
	if err != nil {
		t.Fatal(err)
	}
	return configService, repo
}

func applicationTestValidate(values applicationTestValues) error {
	if values.Settings.Label == "" || (strings.HasSuffix(values.Settings.Label, "_required") && len(values.Credentials["client"]) == 0) {
		return errors.New("synthetic validator details")
	}
	return nil
}

func applicationTestCandidateFor(label, credential string) applicationTestCandidate {
	candidate := applicationTestCandidate{Settings: applicationTestSettings{Label: label}}
	if credential != "" {
		candidate.Credentials = service.ApplicationCredentialChanges{"client": []byte(credential)}
	}
	return candidate
}

func applicationTestContext(t *testing.T) (context.Context, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	request := uuid.NewString()
	return domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: request}), request
}

func testApplicationSnapshot(t *testing.T, ctx context.Context, repo *applicationTestRepository) applicationTestSnapshot {
	t.Helper()
	snapshot, err := repo.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func testApplicationResolved(t *testing.T, ctx context.Context, configService *applicationTestService, label, credential string) {
	t.Helper()
	values, err := configService.Resolve(ctx, applicationTestDeployment)
	if err != nil || values.Settings.Label != label || string(values.Credentials["client"]) != credential {
		t.Fatalf("wrong resolved settings/credential combination (error %v)", err)
	}
}

func applicationTestDeployment(context.Context) (applicationTestValues, error) {
	return applicationTestValues{Settings: applicationTestSettings{Label: "deployment"}, Credentials: map[string][]byte{"client": []byte("deployment-token")}}, nil
}

type incompatibleApplicationTestSettings struct {
	Label int    `json:"label"`
	Extra string `json:"extra"`
}

func (incompatibleApplicationTestSettings) NonsecretApplicationSettings() {}

func TestApplicationConfigurationIncompatibleSettingsPostgres(t *testing.T) {
	db, _, _ := applicationTestDatabases(t)
	ring := applicationTestCipher(t, "old", true)
	for _, operation := range []string{"update", "activate", "restore", "deployment"} {
		t.Run(operation, func(t *testing.T) {
			ctx, _ := applicationTestContext(t)
			configService, repo := applicationTestNewService(t, db, operation, "application", "1", ring, nil)
			initial, err := configService.Activate(ctx, 0, applicationTestCandidateFor("original", "stored-token"))
			if err != nil {
				t.Fatal(err)
			}
			before := testApplicationSnapshot(t, ctx, repo)
			legacy, err := postgres.NewApplicationConfigurationRepository[incompatibleApplicationTestSettings](db, operation)
			if err != nil {
				t.Fatal(err)
			}
			incompatible := incompatibleApplicationTestSettings{Label: 42, Extra: "preserve me"}
			active, err := legacy.Update(ctx, initial, uuid.Nil, before.Ownership, incompatible, nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if _, resolveErr := configService.Resolve(ctx, applicationTestDeployment); !errors.Is(resolveErr, domain.ErrApplicationConfigurationInvalid) {
				t.Fatalf("resolving incompatible settings: got %v, want invalid configuration", resolveErr)
			}
			label := "replacement"
			var next int64
			switch operation {
			case "update":
				next, err = configService.Update(ctx, active, applicationTestCandidateFor(label, ""))
			case "activate":
				recovery, _ := applicationTestNewService(t, db, operation, "recovery", "1", nil, nil)
				testApplicationResolved(t, ctx, recovery, "deployment", "deployment-token")
				next, err = configService.Activate(ctx, active, applicationTestCandidateFor(label, ""))
			case "restore":
				label = "original"
				next, err = configService.Restore(ctx, active, initial, nil)
			case "deployment":
				next, err = configService.UseDeployment(ctx, active, applicationTestDeployment)
			}
			if err != nil || next != active+1 {
				t.Fatalf("%s: revision %d, error %v; want revision %d", operation, next, err, active+1)
			}
			if operation == "deployment" {
				preserved, getErr := legacy.Get(ctx)
				if getErr != nil || preserved.Settings != incompatible || preserved.Ownership.Owner != domain.ApplicationConfigurationDeployment ||
					preserved.Credentials["client"].StorageGeneration != before.Credentials["client"].StorageGeneration {
					t.Fatalf("deployment handoff did not preserve settings and credentials (error %v)", getErr)
				}
				testApplicationResolved(t, ctx, configService, "deployment", "deployment-token")
				return
			}
			testApplicationResolved(t, ctx, configService, label, "stored-token")
			if _, restoreErr := configService.Restore(ctx, next, active, nil); !errors.Is(restoreErr, domain.ErrApplicationConfigurationInvalid) {
				t.Fatalf("restoring incompatible historical settings: got %v, want invalid configuration", restoreErr)
			}
		})
	}
}

func testApplicationPublicationRace(t *testing.T, ctx context.Context, first, second *sql.DB, ring *secret.CredentialCipher, expected int64, candidate applicationTestCandidate) {
	t.Helper()
	staged, release := make(chan struct{}, 2), make(chan struct{})
	validate := func(values applicationTestValues) error {
		staged <- struct{}{}
		select {
		case <-release:
			return applicationTestValidate(values)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	results := make(chan error, 2)
	for _, db := range []*sql.DB{first, second} {
		writer, _ := applicationTestNewService(t, db, "test_group", "application", "1", ring, validate)
		go func() {
			if expected == 0 {
				_, err := writer.Activate(ctx, expected, candidate)
				results <- err
				return
			}
			_, err := writer.Update(ctx, expected, candidate)
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-staged:
		case <-ctx.Done():
			close(release)
			t.Fatal("concurrent candidates did not both stage")
		}
	}
	close(release)
	firstErr, secondErr := <-results, <-results
	if firstErr == nil {
		firstErr, secondErr = secondErr, firstErr
	}
	if firstErr != domain.ErrApplicationConfigurationConflict || secondErr != nil {
		t.Fatalf("expected one publication and one stale candidate: %v, %v", firstErr, secondErr)
	}
}

func TestApplicationConfigurationTypedLifecyclePostgres(t *testing.T) {
	first, second, _ := applicationTestDatabases(t)
	ctx, request := applicationTestContext(t)
	ring := applicationTestCipher(t, "old", true)
	writer, repo := applicationTestNewService(t, first, "test_group", "application", "1", ring, nil)
	reader, _ := applicationTestNewService(t, second, "test_group", "application", "1", ring, nil)
	testApplicationResolved(t, ctx, reader, "deployment", "deployment-token")
	testApplicationPublicationRace(t, ctx, first, second, ring, 0, applicationTestCandidateFor("first", "retired-secret"))
	testApplicationResolved(t, ctx, reader, "first", "retired-secret")
	initial := testApplicationSnapshot(t, ctx, repo)
	if initial.Revision != 1 || initial.GroupID == uuid.Nil || initial.Credentials["client"].LogicalVersion != 1 {
		t.Fatal("initial group or credential was not committed atomically")
	}
	testApplicationPublicationRace(t, ctx, first, second, ring, 1, applicationTestCandidateFor("second", "current-secret"))
	testApplicationResolved(t, ctx, reader, "second", "current-secret")
	testApplicationAtomicResolution(t, ctx, first, second, writer, reader)
	beforeOmission := testApplicationSnapshot(t, ctx, repo)
	if revision, updateErr := writer.Update(ctx, 3, applicationTestCandidateFor("changed", "")); updateErr != nil || revision != 4 {
		t.Fatalf("omit credential: %d %v", revision, updateErr)
	}
	omitted := testApplicationSnapshot(t, ctx, repo)
	if omitted.Credentials["client"].StorageGeneration != beforeOmission.Credentials["client"].StorageGeneration {
		t.Fatal("omitted credential was rewritten")
	}
	rejectHistory, _ := applicationTestNewService(t, second, "test_group", "application", "1", ring, func(values applicationTestValues) error {
		if values.Settings.Label == "first" {
			return errors.New("synthetic private error")
		}
		return nil
	})
	if _, restoreErr := rejectHistory.Restore(ctx, 4, 1, nil); restoreErr != domain.ErrApplicationConfigurationInvalid {
		t.Fatal("restore did not validate historical settings before publication")
	}
	if revision, restoreErr := writer.Restore(ctx, 4, 1, nil); restoreErr != nil || revision != 5 {
		t.Fatalf("restore with retained credential: %d %v", revision, restoreErr)
	}
	testApplicationResolved(t, ctx, reader, "first", "atomic-secret")
	clearCandidate := applicationTestCandidateFor("cleared", "")
	clearCandidate.Credentials = service.ApplicationCredentialChanges{"client": nil}
	if revision, clearErr := writer.Update(ctx, 5, clearCandidate); clearErr != nil || revision != 6 {
		t.Fatalf("clear credential: %d %v", revision, clearErr)
	}
	if revision, restoreErr := writer.Restore(ctx, 6, 2, nil); restoreErr != nil || revision != 7 {
		t.Fatalf("restore after clear: %d %v", revision, restoreErr)
	}
	testApplicationResolved(t, ctx, reader, "second", "")
	if revision, restoreErr := writer.Restore(ctx, 7, 1, service.ApplicationCredentialChanges{"client": []byte("restored-secret")}); restoreErr != nil || revision != 8 {
		t.Fatalf("restore with replacement: %d %v", revision, restoreErr)
	}
	testApplicationResolved(t, ctx, reader, "first", "restored-secret")
	testApplicationRecovery(t, ctx, first, second, ring)
	testApplicationAuditRollback(t, ctx, first, second, ring, repo, request)
	testApplicationIneligibleRead(t, ctx, first, second, ring)
}

func testApplicationIneligibleRead(t *testing.T, ctx context.Context, first, second *sql.DB, ring *secret.CredentialCipher) {
	t.Helper()
	writer, repo := applicationTestNewService(t, first, "invalid_settings", "application", "1", ring, nil)
	if _, err := writer.Activate(ctx, 0, applicationTestCandidateFor("valid", "inactive-secret")); err != nil {
		t.Fatal(err)
	}
	initial := testApplicationSnapshot(t, ctx, repo)
	if _, err := first.ExecContext(ctx, `UPDATE application_config_revisions SET settings = '{"label":1}' WHERE group_id = $1`, initial.GroupID); err != nil {
		t.Fatal(err)
	}
	stale, readErr := repo.GetEffective(ctx, 2)
	if readErr != nil || stale.Ownership != initial.Ownership || stale.Settings.Label != "" || stale.Credentials != nil {
		t.Fatal("ineligible snapshot decoded settings or returned credentials")
	}
	resumed, _ := applicationTestNewService(t, second, "invalid_settings", "application", "2", nil, nil)
	testApplicationResolved(t, ctx, resumed, "deployment", "deployment-token")
	active, _ := applicationTestNewService(t, second, "invalid_settings", "application", "1", nil, nil)
	if _, resolveErr := active.Resolve(ctx, nil); resolveErr != domain.ErrApplicationConfigurationInvalid {
		t.Fatal("eligible configuration with invalid settings did not fail safely")
	}
}

func testApplicationAtomicResolution(t *testing.T, ctx context.Context, first, second *sql.DB, writer, reader *applicationTestService) {
	t.Helper()
	blocker, err := first.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	if _, lockErr := blocker.ExecContext(ctx, `LOCK TABLE audit_events IN SHARE MODE`); lockErr != nil {
		t.Fatal(lockErr)
	}
	var blockerPID int
	if queryErr := blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); queryErr != nil {
		t.Fatal(queryErr)
	}
	done := make(chan error, 1)
	go func() {
		_, updateErr := writer.Update(ctx, 2, applicationTestCandidateFor("third", "atomic-secret"))
		done <- updateErr
	}()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if queryErr := second.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, blockerPID).Scan(&blocked); queryErr != nil {
			t.Fatal(queryErr)
		}
		if blocked {
			break
		}
		select {
		case writeErr := <-done:
			t.Fatalf("writer completed before audit lock released: %v", writeErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	testApplicationResolved(t, ctx, reader, "second", "current-secret")
	if releaseErr := blocker.Rollback(); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if writeErr := <-done; writeErr != nil {
		t.Fatal(writeErr)
	}
	testApplicationResolved(t, ctx, reader, "third", "atomic-secret")
}

func testApplicationRecovery(t *testing.T, ctx context.Context, first, second *sql.DB, ring *secret.CredentialCipher) {
	t.Helper()
	recovery, _ := applicationTestNewService(t, second, "test_group", "recovery", "2", nil, nil)
	testApplicationResolved(t, ctx, recovery, "deployment", "deployment-token")
	resumed, repo := applicationTestNewService(t, second, "test_group", "application", "2", ring, nil)
	testApplicationResolved(t, ctx, resumed, "deployment", "deployment-token")
	if revision, activateErr := resumed.Activate(ctx, 8, applicationTestCandidateFor("resumed_required", "")); activateErr != nil || revision != 9 {
		t.Fatalf("explicit reactivation: %d %v", revision, activateErr)
	}
	testApplicationResolved(t, ctx, resumed, "resumed_required", "restored-secret")
	stale, _ := applicationTestNewService(t, first, "test_group", "application", "1", nil, nil)
	if _, resolveErr := stale.Resolve(ctx, nil); resolveErr != service.ErrApplicationConfigurationFuture {
		t.Fatal("old replica did not reject future activation")
	}
	before := testApplicationSnapshot(t, ctx, repo)
	countAudit := func() int {
		t.Helper()
		var count int
		if err := first.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE target_kind = 'application_configuration' AND target_id = $1`, before.GroupID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	auditBefore := countAudit()
	if revision, deployErr := resumed.UseDeployment(ctx, 9, func(context.Context) (applicationTestValues, error) {
		return applicationTestValues{Settings: applicationTestSettings{Label: "deployment_required"}}, nil
	}); deployErr != domain.ErrApplicationConfigurationInvalid || revision != 0 {
		t.Fatal("invalid deployment baseline was accepted or validator error was not sanitized")
	}
	if after := testApplicationSnapshot(t, ctx, repo); !reflect.DeepEqual(before, after) || countAudit() != auditBefore {
		t.Fatal("failed deployment validation modified the snapshot or audit history")
	}
	if revision, deployErr := resumed.UseDeployment(ctx, 9, applicationTestDeployment); deployErr != nil || revision != 10 {
		t.Fatalf("use deployment: %d %v", revision, deployErr)
	}
	deploymentOnly, _ := applicationTestNewService(t, second, "test_group", "application", "2", nil, nil)
	testApplicationResolved(t, ctx, deploymentOnly, "deployment", "deployment-token")
}

func testApplicationAuditRollback(t *testing.T, ctx context.Context, db, second *sql.DB, ring *secret.CredentialCipher, repo *applicationTestRepository, request string) {
	t.Helper()
	blockedRequest := uuid.NewString()
	if _, setupErr := db.ExecContext(ctx, `ALTER TABLE audit_events ADD CONSTRAINT test_config_block_audit CHECK (request_id::text <> '`+blockedRequest+`') NOT VALID`); setupErr != nil {
		t.Fatal(setupErr)
	}
	blocked := domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: blockedRequest})
	before := testApplicationSnapshot(t, ctx, repo)
	writer, _ := applicationTestNewService(t, second, "test_group", "application", "2", ring, nil)
	if _, activateErr := writer.Activate(blocked, before.Revision, applicationTestCandidateFor("rollback_required", "rollback-secret")); activateErr != domain.ErrApplicationConfigurationPersistence {
		t.Fatal("failed audit did not reject activation with a sanitized error")
	}
	after := testApplicationSnapshot(t, ctx, repo)
	if after.Revision != before.Revision || after.Credentials["client"].StorageGeneration != before.Credentials["client"].StorageGeneration {
		t.Fatal("publication escaped audit rollback")
	}
	var count, unsafe int
	if queryErr := db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE actor_origin <> 'system' OR request_id::text <> $2
		OR outcome <> 'success' OR audience <> 'system' OR metadata - 'revision' <> '{}' OR metadata::text LIKE '%secret%')
		FROM audit_events WHERE target_kind = 'application_configuration' AND target_id = $1`, after.GroupID, request).Scan(&count, &unsafe); queryErr != nil || count == 0 || unsafe != 0 {
		t.Fatalf("missing or unsafe configuration audit: count=%d unsafe=%d error=%v", count, unsafe, queryErr)
	}
}

type testApplicationRotationStore struct {
	applicationRotationStore
	beforeWrite       func(context.Context, postgres.ApplicationCredentialLocation)
	afterWrite        func()
	conflicts, writes int
}

func (store *testApplicationRotationStore) Reencrypt(ctx context.Context, location postgres.ApplicationCredentialLocation, generation uuid.UUID,
	envelope domain.EncryptedApplicationCredential, now time.Time) error {
	if store.beforeWrite != nil {
		store.beforeWrite(ctx, location)
	}
	err := store.applicationRotationStore.Reencrypt(ctx, location, generation, envelope, now)
	if err == domain.ErrApplicationConfigurationConflict {
		store.conflicts++
	}
	if err == nil {
		store.writes++
		if store.afterWrite != nil {
			store.afterWrite()
		}
	}
	return err
}

func TestApplicationConfigurationRotationCommandPostgres(t *testing.T) {
	first, second, databaseURL := applicationTestDatabases(t)
	ctx, _ := applicationTestContext(t)
	oldRing, newRing := applicationTestCipher(t, "old", true), applicationTestCipher(t, "new", true)
	store := postgres.NewApplicationCredentialRotationRepository(first)
	oldCount := 0
	for _, name := range []string{"replace", "recreate", "inactive", "remaining"} {
		writer, _ := applicationTestNewService(t, second, name, "application", "1", oldRing, nil)
		if revision, activateErr := writer.Activate(ctx, 0, applicationTestCandidateFor(name, "rotation-secret")); activateErr != nil || revision != 1 {
			t.Fatalf("application rotation fixture failed: %v", activateErr)
		}
		if name == "inactive" {
			if _, deployErr := writer.UseDeployment(ctx, 1, applicationTestDeployment); deployErr != nil {
				t.Fatal(deployErr)
			}
		}
		oldCount++
	}
	t.Setenv("DATABASE_URL", databaseURL)
	keyFile := filepath.Join(t.TempDir(), "mounted-keyring")
	if writeErr := os.WriteFile(keyFile, []byte(applicationTestKeyringJSON("new", true)), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_KEYRING_FILE", keyFile)
	locations, err := store.ListNonWriteKey(ctx, "new", nil, 128)
	if err != nil || len(locations) != oldCount {
		t.Fatalf("fixture enumeration count=%d error=%v", len(locations), err)
	}
	before := make(map[uuid.UUID]domain.StoredApplicationCredential, len(locations))
	for _, location := range locations {
		stored, readErr := store.Get(ctx, location)
		if readErr != nil {
			t.Fatal(readErr)
		}
		before[location.GroupID] = stored
	}
	var output bytes.Buffer
	if verifyErr := runApplicationConfigurationCommand(ctx, []string{"rotate", "--verify-only"}, &output); verifyErr != errApplicationRotationRemaining || output.Len() != 0 {
		t.Fatal("read-only verification did not report remaining old keys")
	}
	for _, location := range locations {
		if stored, readErr := store.Get(ctx, location); readErr != nil || stored.StorageGeneration != before[location.GroupID].StorageGeneration {
			t.Fatal("verification modified a credential")
		}
	}
	if count := applicationRotationAuditCount(t, ctx, first); count != 0 {
		t.Fatal("verification emitted audit writes")
	}
	applicationTestRotationAuditRollback(t, ctx, first, store, newRing, locations[0], before[locations[0].GroupID])
	interrupt, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupted := &testApplicationRotationStore{applicationRotationStore: store, afterWrite: cancel}
	if rotateErr := runApplicationCredentialRotation(interrupt, interrupted, newRing, false, &output); rotateErr != errApplicationRotationCanceled || interrupted.writes != 1 {
		t.Fatal("interrupted rotation did not retain exactly one committed rewrite")
	}
	applicationTestRotationRaces(t, ctx, second, oldRing, newRing, store, &output)
	if verifyErr := runApplicationConfigurationCommand(ctx, []string{"rotate", "--verify-only"}, &output); verifyErr != nil {
		t.Fatal(verifyErr)
	}
	applicationTestRotationResult(t, ctx, first, second, newRing, before, store, output.String())
	if rotateErr := runApplicationConfigurationCommand(ctx, []string{"rotate"}, &output); rotateErr != nil {
		t.Fatalf("idempotent command rerun: %v", rotateErr)
	}
}

func applicationTestRotationAuditRollback(t *testing.T, ctx context.Context, db *sql.DB, store *postgres.ApplicationCredentialRotationRepository,
	ring *secret.CredentialCipher, location postgres.ApplicationCredentialLocation, before domain.StoredApplicationCredential) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `ALTER TABLE audit_events ADD CONSTRAINT test_no_reencrypt CHECK (operation <> 'application_configuration.credential_reencrypt') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if rotateErr := runApplicationCredentialRotation(ctx, store, ring, false, io.Discard); rotateErr != errApplicationRotationWrite {
		t.Fatal("rotation with failed audit did not return a safe error")
	}
	if stored, readErr := store.Get(ctx, location); readErr != nil || stored.StorageGeneration != before.StorageGeneration || stored.Envelope.KeyID != before.Envelope.KeyID {
		t.Fatal("rotation escaped audit rollback")
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE audit_events DROP CONSTRAINT test_no_reencrypt`); err != nil {
		t.Fatal(err)
	}
}

func applicationTestRotationRaces(t *testing.T, ctx context.Context, other *sql.DB, oldRing, newRing *secret.CredentialCipher,
	store *postgres.ApplicationCredentialRotationRepository, output *bytes.Buffer) {
	t.Helper()
	groups := make(map[uuid.UUID]string)
	for _, name := range []string{"replace", "recreate"} {
		oldWriter, repo := applicationTestNewService(t, other, name, "application", "1", oldRing, nil)
		if _, updateErr := oldWriter.Update(ctx, 1, applicationTestCandidateFor(name, "old-key-test-secret")); updateErr != nil {
			t.Fatal(updateErr)
		}
		groups[testApplicationSnapshot(t, ctx, repo).GroupID] = name
	}
	tracing := &testApplicationRotationStore{applicationRotationStore: store}
	tracing.beforeWrite = func(writeCtx context.Context, location postgres.ApplicationCredentialLocation) {
		group, ok := groups[location.GroupID]
		if !ok {
			return
		}
		delete(groups, location.GroupID)
		newWriter, _ := applicationTestNewService(t, other, group, "application", "1", newRing, nil)
		expected := int64(2)
		if group == "recreate" {
			clearCandidate := applicationTestCandidateFor(group, "")
			clearCandidate.Credentials = service.ApplicationCredentialChanges{"client": nil}
			if revision, clearErr := newWriter.Update(writeCtx, expected, clearCandidate); clearErr != nil || revision != 3 {
				t.Fatal("concurrent clear failed")
			}
			expected++
		}
		if _, replaceErr := newWriter.Update(writeCtx, expected, applicationTestCandidateFor(group, group+"-winner-secret")); replaceErr != nil {
			t.Fatal("concurrent replacement failed")
		}
	}
	if rotateErr := runApplicationCredentialRotation(ctx, tracing, newRing, false, output); rotateErr != nil || tracing.conflicts != 2 || len(groups) != 0 {
		t.Fatalf("rotation did not re-read concurrent winners: error=%v conflicts=%d", rotateErr, tracing.conflicts)
	}
	for _, name := range []string{"replace", "recreate"} {
		reader, _ := applicationTestNewService(t, other, name, "application", "1", newRing, nil)
		testApplicationResolved(t, ctx, reader, name, name+"-winner-secret")
	}
}

func applicationRotationAuditCount(t *testing.T, ctx context.Context, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE operation = 'application_configuration.credential_reencrypt'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func applicationTestRotationResult(t *testing.T, ctx context.Context, first, second *sql.DB, ring *secret.CredentialCipher,
	before map[uuid.UUID]domain.StoredApplicationCredential, store *postgres.ApplicationCredentialRotationRepository, output string) {
	t.Helper()
	for name, revision := range map[string]int64{"remaining": 1, "inactive": 2} {
		_, repo := applicationTestNewService(t, second, name, "application", "1", ring, nil)
		snapshot := testApplicationSnapshot(t, ctx, repo)
		current, initial := snapshot.Credentials["client"], before[snapshot.GroupID]
		if snapshot.Revision != revision || current.LogicalVersion != initial.LogicalVersion || current.StorageGeneration == initial.StorageGeneration || current.Envelope.KeyID != "new" {
			t.Fatal("rotation changed logical state or skipped an inactive group")
		}
		plaintext, openErr := ring.Decrypt(snapshot.GroupID, "client", current.Envelope)
		if openErr != nil || string(plaintext) != "rotation-secret" {
			t.Fatal("rotation did not preserve the credential")
		}
	}
	for _, marker := range []string{"rotation-secret", "winner-secret", "keys", "ciphertext"} {
		if strings.Contains(output, marker) {
			t.Fatal("rotation leaked protected data in output")
		}
	}
	rows, err := first.QueryContext(ctx, `SELECT request_id::text, actor_origin, metadata - 'revision' = '{}'::jsonb
		FROM audit_events WHERE operation = 'application_configuration.credential_reencrypt'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	requests := make(map[string]bool)
	for rows.Next() {
		var request, origin string
		var safe bool
		if scanErr := rows.Scan(&request, &origin, &safe); scanErr != nil || origin != "system" || !safe || !strings.Contains(output, "request_id="+request) {
			t.Fatal("rotation audit did not preserve safe attribution")
		}
		requests[request] = true
	}
	if rows.Err() != nil || len(requests) != 2 {
		t.Fatal("rotation audit lacks one request ID per writing invocation")
	}
	if remaining, verifyErr := store.HasNonWriteKey(ctx, "new"); verifyErr != nil || remaining {
		t.Fatal("verification did not observe the completed rotation")
	}
}

func TestApplicationConfigurationRotationArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"other"}, {"rotate", "sensitive marker"}, {"rotate", "--verify-only", "extra"}} {
		if err := runApplicationConfigurationCommand(t.Context(), args, io.Discard); err != errApplicationRotationUsage {
			t.Fatal("invalid rotation command was accepted or echoed arguments")
		}
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_KEYRING_FILE", "")
	if err := runApplicationConfigurationCommand(t.Context(), []string{"rotate"}, io.Discard); err != secret.ErrInvalidKeyring {
		t.Fatal("rotation command did not require a keyring")
	}
}

type applicationRotationFailureStore struct {
	location                              postgres.ApplicationCredentialLocation
	stored                                domain.StoredApplicationCredential
	listErr, readErr, writeErr, verifyErr error
	reads, writes                         int
}

func (store *applicationRotationFailureStore) ListNonWriteKey(_ context.Context, _ string, after *postgres.ApplicationCredentialLocation, _ int) ([]postgres.ApplicationCredentialLocation, error) {
	if store.listErr != nil || after != nil {
		return nil, store.listErr
	}
	return []postgres.ApplicationCredentialLocation{store.location}, nil
}

func (store *applicationRotationFailureStore) Get(context.Context, postgres.ApplicationCredentialLocation) (domain.StoredApplicationCredential, error) {
	store.reads++
	return store.stored, store.readErr
}

func (store *applicationRotationFailureStore) Reencrypt(context.Context, postgres.ApplicationCredentialLocation, uuid.UUID, domain.EncryptedApplicationCredential, time.Time) error {
	store.writes++
	return store.writeErr
}

func (store *applicationRotationFailureStore) HasNonWriteKey(context.Context, string) (bool, error) {
	return true, store.verifyErr
}

func TestApplicationConfigurationRotationRetryAndVerify(t *testing.T) {
	oldRing, newRing := applicationTestCipher(t, "old", true), applicationTestCipher(t, "new", true)
	location := postgres.ApplicationCredentialLocation{GroupID: uuid.New(), Slot: "client"}
	envelope, err := oldRing.Encrypt(location.GroupID, location.Slot, []byte("retry-secret"))
	if err != nil {
		t.Fatal(err)
	}
	store := &applicationRotationFailureStore{
		stored: domain.StoredApplicationCredential{Envelope: envelope, StorageGeneration: uuid.New()}, writeErr: domain.ErrApplicationConfigurationConflict,
	}
	if rotateErr := rotateApplicationCredential(t.Context(), store, newRing, location); rotateErr != errApplicationRotationConflicts || store.reads != applicationRotationAttempts || store.writes != applicationRotationAttempts {
		t.Fatal("rotation retries were not bounded or did not re-read")
	}
	store.reads, store.writes = 0, 0
	if verifyErr := runApplicationCredentialRotation(t.Context(), store, applicationTestCipher(t, "new", false), true, io.Discard); verifyErr != errApplicationRotationRemaining || store.reads != 0 || store.writes != 0 {
		t.Fatal("verification was not a key-ID-only check")
	}
}

func TestApplicationConfigurationRotationFailureMessages(t *testing.T) {
	oldRing := applicationTestCipher(t, "old", true)
	newRing := applicationTestCipher(t, "new", true)
	newOnly := applicationTestCipher(t, "new", false)
	location := postgres.ApplicationCredentialLocation{GroupID: uuid.New(), Slot: "client"}
	const credential = "synthetic private credential"
	envelope, err := oldRing.Encrypt(location.GroupID, location.Slot, []byte(credential))
	if err != nil {
		t.Fatal(err)
	}
	damaged := envelope
	damaged.Ciphertext = bytes.Clone(envelope.Ciphertext)
	damaged.Ciphertext[0] ^= 1
	rawErr := errors.New("synthetic private driver detail")
	for _, test := range []struct {
		name                string
		store               applicationRotationFailureStore
		ring                *secret.CredentialCipher
		envelope            domain.EncryptedApplicationCredential
		verifyOnly, expired bool
		want                error
	}{
		{name: "missing read key", ring: newOnly, envelope: envelope, want: errApplicationRotationReadKey},
		{name: "damaged ciphertext", ring: newRing, envelope: damaged, want: errApplicationRotationDecrypt},
		{name: "list failure", store: applicationRotationFailureStore{listErr: rawErr}, ring: newRing, want: errApplicationRotationList},
		{name: "read failure", store: applicationRotationFailureStore{readErr: rawErr}, ring: newRing, want: errApplicationRotationRead},
		{name: "write failure", store: applicationRotationFailureStore{writeErr: rawErr}, ring: newRing, envelope: envelope, want: errApplicationRotationWrite},
		{name: "verify failure", store: applicationRotationFailureStore{verifyErr: rawErr}, ring: newRing, verifyOnly: true, want: errApplicationRotationVerify},
		{name: "deadline", ring: newRing, expired: true, want: errApplicationRotationDeadline},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			if test.expired {
				deadlineCtx, cancel := context.WithDeadline(ctx, time.Time{})
				defer cancel()
				ctx = deadlineCtx
			}
			store := test.store
			store.location = location
			store.stored = domain.StoredApplicationCredential{Envelope: test.envelope, StorageGeneration: uuid.New()}
			var output bytes.Buffer
			rotateErr := runApplicationCredentialRotation(ctx, &store, test.ring, test.verifyOnly, &output)
			if rotateErr != test.want {
				t.Fatalf("expected %q, got %v", test.want, rotateErr)
			}
			for _, value := range []string{credential, rawErr.Error(), base64.StdEncoding.EncodeToString(envelope.Ciphertext)} {
				if strings.Contains(rotateErr.Error(), value) || strings.Contains(output.String(), value) {
					t.Fatal("rotation exposed protected data")
				}
			}
		})
	}
}

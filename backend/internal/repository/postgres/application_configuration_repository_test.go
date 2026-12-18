package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type testApplicationSettings struct {
	Label string `json:"label"`
}

func (testApplicationSettings) NonsecretApplicationSettings() {}

type testApplicationRepository = ApplicationConfigurationRepository[testApplicationSettings]
type testApplicationSnapshot = domain.ApplicationConfigurationSnapshot[testApplicationSettings]

func testApplicationRepositoryFor(t *testing.T, db *sql.DB, key string) *testApplicationRepository {
	t.Helper()
	repo, err := NewApplicationConfigurationRepository[testApplicationSettings](db, key)
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func applicationConfigurationTest(t *testing.T) (*sql.DB, context.Context, *testApplicationRepository) {
	t.Helper()
	db, ctx := principalTestDB(t)
	ctx = domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: uuid.NewString()})
	key := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	return db, ctx, testApplicationRepositoryFor(t, db, key)
}

func applicationTestOwnership() domain.ApplicationConfigurationOwnership {
	return domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationApplication, ActivationEpoch: 1 << 33}
}

func syntheticApplicationEnvelope(key string) *domain.EncryptedApplicationCredential {
	return &domain.EncryptedApplicationCredential{FormatVersion: 1, KeyID: key, Nonce: make([]byte, 12), Ciphertext: []byte("synthetic-ciphertext-data")}
}

func updateApplicationTest(t *testing.T, ctx context.Context, repo *testApplicationRepository, expected int64, label string,
	credentials map[string]*domain.EncryptedApplicationCredential, want int64) {
	t.Helper()
	var groupID uuid.UUID
	if expected == 0 {
		groupID = uuid.New()
	}
	revision, err := repo.Update(ctx, expected, groupID, applicationTestOwnership(), testApplicationSettings{Label: label}, credentials, time.Now())
	if err != nil || revision != want {
		t.Fatalf("update revision = %d, error = %v; want %d", revision, err, want)
	}
	if expected == 0 && getApplicationTest(t, ctx, repo).GroupID != groupID {
		t.Fatal("created group ID does not match the envelope binding ID")
	}
}

func getApplicationTest(t *testing.T, ctx context.Context, repo *testApplicationRepository) testApplicationSnapshot {
	t.Helper()
	snapshot, err := repo.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestApplicationConfigurationLifecyclePostgres(t *testing.T) {
	db, ctx, repo := applicationConfigurationTest(t)
	if _, getErr := repo.Get(ctx); !errors.Is(getErr, domain.ErrApplicationConfigurationNotFound) {
		t.Fatalf("empty configuration: %v", getErr)
	}
	secret := syntheticApplicationEnvelope("old_key")
	updateApplicationTest(t, ctx, repo, 0, "first", map[string]*domain.EncryptedApplicationCredential{"client": secret, "other": secret}, 1)
	first := getApplicationTest(t, ctx, repo)
	if first.Ownership != applicationTestOwnership() || len(first.Credentials) != 2 || first.Credentials["client"].LogicalVersion != 1 {
		t.Fatal("initial snapshot missing ownership or credentials")
	}
	updateApplicationTest(t, ctx, repo, 1, "first", nil, 1)
	actor, _ := domain.AuditActorFromContext(ctx)
	assertApplicationAudit(t, ctx, db, first.GroupID, actor.RequestID, 2)
	updateApplicationTest(t, ctx, repo, 1, "second", nil, 2)
	second := getApplicationTest(t, ctx, repo)
	if second.Credentials["client"].StorageGeneration != first.Credentials["client"].StorageGeneration {
		t.Fatal("omitted credential changed")
	}
	updateApplicationTest(t, ctx, repo, 2, "second", map[string]*domain.EncryptedApplicationCredential{"client": secret}, 3)
	third := getApplicationTest(t, ctx, repo)
	if third.Credentials["client"].LogicalVersion != 3 || third.Credentials["client"].StorageGeneration == second.Credentials["client"].StorageGeneration {
		t.Fatal("identical explicit replacement did not create a new logical version and generation")
	}
	updateApplicationTest(t, ctx, repo, 3, "second", map[string]*domain.EncryptedApplicationCredential{"client": nil}, 4)
	restored, err := repo.Restore(ctx, 4, 1, nil, time.Now())
	if err != nil || restored != 5 {
		t.Fatalf("restore revision = %d, error = %v", restored, err)
	}
	last := getApplicationTest(t, ctx, repo)
	if last.Revision != 5 || last.Settings.Label != "first" || len(last.Credentials) != 1 || last.Credentials["other"].StorageGeneration != first.Credentials["other"].StorageGeneration {
		t.Fatal("restore did not copy only historical settings into a new revision")
	}
	deployment := domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationDeployment}
	if revision, switchErr := repo.Update(ctx, 5, uuid.Nil, deployment, last.Settings, nil, time.Now()); switchErr != nil || revision != 6 {
		t.Fatalf("switch ownership revision = %d, error = %v", revision, switchErr)
	}
	if switched := getApplicationTest(t, ctx, repo); switched.Ownership != deployment {
		t.Fatal("deployment ownership did not persist")
	}
	assertApplicationAudit(t, ctx, db, first.GroupID, actor.RequestID, 7)
	if revision, clearErr := repo.Update(ctx, 6, uuid.Nil, deployment, last.Settings,
		map[string]*domain.EncryptedApplicationCredential{"client": nil}, time.Now()); clearErr != nil || revision != 7 {
		t.Fatalf("clearing absent credential: revision = %d, error = %v", revision, clearErr)
	}
	assertApplicationAudit(t, ctx, db, first.GroupID, actor.RequestID, 8)
	clearEvents, readErr := NewAuditEventRepository(db).ListSystem(ctx, repository.AuditQuery{
		Filters: repository.AuditFilters{TargetID: first.GroupID.String(), Operation: domain.AuditApplicationConfigurationCredentialClear},
		Limit:   10,
	})
	if readErr != nil || len(clearEvents) != 2 {
		t.Fatalf("system audit reader returned %d clear events, error = %v", len(clearEvents), readErr)
	}
	wantRevisions := map[int64]bool{4: true, 7: true}
	for _, event := range clearEvents {
		var metadata domain.ApplicationConfigurationAuditMetadata
		if decodeErr := json.Unmarshal(event.Metadata, &metadata); decodeErr != nil || !wantRevisions[metadata.Revision] ||
			event.Target.Kind != domain.AuditTargetApplicationConfiguration || event.Audience != domain.AuditAudienceSystem || event.Actor.RequestID != actor.RequestID {
			t.Fatal("system audit reader did not preserve the clear event attribution and revision")
		}
		delete(wantRevisions, metadata.Revision)
	}
}

func assertApplicationAudit(t *testing.T, ctx context.Context, db *sql.DB, groupID uuid.UUID, requestID string, expected int) {
	t.Helper()
	var count, safe int
	if err := db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE audience = 'system' AND outcome = 'success'
		AND actor_origin = 'system' AND request_id::text = $2 AND metadata - 'revision' = '{}'
		AND (metadata->>'revision')::bigint > 0) FROM audit_events WHERE target_id = $1 AND target_kind = 'application_configuration'`,
		groupID, requestID).Scan(&count, &safe); err != nil || count != expected || safe != expected {
		t.Fatalf("audit counts total=%d safe=%d want=%d, error=%v", count, safe, expected, err)
	}
}

func TestApplicationConfigurationConcurrentWritersPostgres(t *testing.T) {
	db, ctx, repo := applicationConfigurationTest(t)
	otherDB, _ := humanAuthTestConnection(t, ctx)
	other := testApplicationRepositoryFor(t, otherDB, repo.groupKey)
	for _, expected := range []int64{0, 1} {
		start, results := make(chan struct{}), make(chan error, 2)
		for index, writer := range []*testApplicationRepository{repo, other} {
			go func() {
				<-start
				var groupID uuid.UUID
				if expected == 0 {
					groupID = uuid.New()
				}
				_, updateErr := writer.Update(ctx, expected, groupID, applicationTestOwnership(),
					testApplicationSettings{Label: fmt.Sprintf("%d-%d", expected, index)}, nil, time.Now())
				results <- updateErr
			}()
		}
		close(start)
		firstErr, secondErr := <-results, <-results
		if firstErr == nil {
			firstErr, secondErr = secondErr, firstErr
		}
		if secondErr != nil || !errors.Is(firstErr, domain.ErrApplicationConfigurationConflict) {
			t.Fatalf("revision %d: expected one success and one conflict, got %v and %v", expected, firstErr, secondErr)
		}
		if snapshot := getApplicationTest(t, ctx, other); snapshot.Revision != expected+1 {
			t.Fatalf("expected one committed revision after %d, got %d", expected, snapshot.Revision)
		}
	}
	snapshot := getApplicationTest(t, ctx, other)
	actor, _ := domain.AuditActorFromContext(ctx)
	assertApplicationAudit(t, ctx, db, snapshot.GroupID, actor.RequestID, 2)
}

func TestApplicationConfigurationSnapshotPostgres(t *testing.T) {
	db, ctx, repo := applicationConfigurationTest(t)
	writerDB, writerPID := humanAuthTestConnection(t, ctx)
	writer := testApplicationRepositoryFor(t, writerDB, repo.groupKey)
	updateApplicationTest(t, ctx, repo, 0, "old", map[string]*domain.EncryptedApplicationCredential{"client": syntheticApplicationEnvelope("old")}, 1)
	blocker, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	if _, lockErr := blocker.ExecContext(ctx, `LOCK TABLE audit_events IN SHARE MODE`); lockErr != nil {
		t.Fatal(lockErr)
	}
	var blockerPID int
	if readErr := blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); readErr != nil {
		t.Fatal(readErr)
	}
	done := make(chan error, 1)
	go func() {
		_, updateErr := writer.Update(ctx, 1, uuid.Nil, applicationTestOwnership(), testApplicationSettings{Label: "new"},
			map[string]*domain.EncryptedApplicationCredential{"client": syntheticApplicationEnvelope("new")}, time.Now())
		done <- updateErr
	}()
	waitForHumanAuthBlock(t, ctx, db, writerPID, blockerPID)
	if snapshot := getApplicationTest(t, ctx, repo); snapshot.Revision != 1 || snapshot.Settings.Label != "old" || snapshot.Credentials["client"].Envelope.KeyID != "old" {
		t.Fatal("reader observed an uncommitted or mixed snapshot")
	}
	if releaseErr := blocker.Rollback(); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if writeErr := <-done; writeErr != nil {
		t.Fatal(writeErr)
	}
	if snapshot := getApplicationTest(t, ctx, repo); snapshot.Revision != 2 || snapshot.Settings.Label != "new" || snapshot.Credentials["client"].Envelope.KeyID != "new" {
		t.Fatal("replica did not read the complete committed snapshot")
	}
}

func TestApplicationConfigurationRotationPostgres(t *testing.T) {
	_, ctx, repo := applicationConfigurationTest(t)
	otherDB, _ := humanAuthTestConnection(t, ctx)
	rotator := testApplicationRepositoryFor(t, otherDB, repo.groupKey)
	updateApplicationTest(t, ctx, repo, 0, "settings", map[string]*domain.EncryptedApplicationCredential{"client": syntheticApplicationEnvelope("initial")}, 1)
	initial := getApplicationTest(t, ctx, rotator).Credentials["client"]
	rotate := func(expected uuid.UUID, want error) {
		t.Helper()
		if err := rotator.Reencrypt(ctx, "client", expected, *syntheticApplicationEnvelope("rotated"), time.Now()); !errors.Is(err, want) {
			t.Fatalf("rotation error = %v, want %v", err, want)
		}
	}
	rotate(initial.StorageGeneration, nil)
	rotated := getApplicationTest(t, ctx, repo)
	current := rotated.Credentials["client"]
	if rotated.Revision != 1 || current.LogicalVersion != initial.LogicalVersion || current.StorageGeneration == initial.StorageGeneration || current.Envelope.KeyID != "rotated" {
		t.Fatal("rotation changed logical state or failed to update the envelope and generation")
	}
	updateApplicationTest(t, ctx, repo, 1, "settings", map[string]*domain.EncryptedApplicationCredential{"client": syntheticApplicationEnvelope("replacement")}, 2)
	rotate(current.StorageGeneration, domain.ErrApplicationConfigurationConflict)
	replaced := getApplicationTest(t, ctx, rotator).Credentials["client"]
	if replaced.Envelope.KeyID != "replacement" || replaced.LogicalVersion != 2 {
		t.Fatal("stale rotation overwrote the replacement")
	}
	updateApplicationTest(t, ctx, repo, 2, "settings", map[string]*domain.EncryptedApplicationCredential{"client": nil}, 3)
	rotate(replaced.StorageGeneration, domain.ErrApplicationConfigurationConflict)
	updateApplicationTest(t, ctx, repo, 3, "settings", map[string]*domain.EncryptedApplicationCredential{"client": syntheticApplicationEnvelope("recreated")}, 4)
	for _, previous := range []domain.StoredApplicationCredential{initial, current, replaced} {
		rotate(previous.StorageGeneration, domain.ErrApplicationConfigurationConflict)
	}
	recreated := getApplicationTest(t, ctx, repo).Credentials["client"]
	if recreated.LogicalVersion != 4 || recreated.Envelope.KeyID != "recreated" {
		t.Fatal("clear/recreate reused a generation or accepted a stale rotation")
	}
}

func TestApplicationConfigurationRollbackPostgres(t *testing.T) {
	db, ctx, repo := applicationConfigurationTest(t)
	updateApplicationTest(t, ctx, repo, 0, "original", nil, 1)
	initial := getApplicationTest(t, ctx, repo)
	actor, _ := domain.AuditActorFromContext(ctx)
	malformed := syntheticApplicationEnvelope("old")
	malformed.Nonce = []byte("too short")
	mutate := func(mutationCtx context.Context, envelope *domain.EncryptedApplicationCredential, want error) {
		t.Helper()
		revision, err := repo.Update(mutationCtx, 1, uuid.Nil, applicationTestOwnership(), testApplicationSettings{Label: "new"},
			map[string]*domain.EncryptedApplicationCredential{"client": envelope}, time.Now())
		if revision != 0 || !errors.Is(err, want) || err.Error() != want.Error() {
			t.Fatalf("rejected mutation revision=%d error=%v, want %v", revision, err, want)
		}
	}
	mutate(ctx, malformed, domain.ErrApplicationConfigurationInvalid)
	writeConstraint := "test_config_write_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	addApplicationTestCheck(t, ctx, db, "application_config_credentials", writeConstraint, `key_id <> 'forced_write_failure'`)
	mutate(ctx, syntheticApplicationEnvelope("forced_write_failure"), domain.ErrApplicationConfigurationPersistence)
	blockedRequest := uuid.NewString()
	auditConstraint := "test_config_audit_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	addApplicationTestCheck(t, ctx, db, "audit_events", auditConstraint, `request_id::text <> '`+blockedRequest+`'`)
	blockedCtx := domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: blockedRequest})
	mutate(blockedCtx, syntheticApplicationEnvelope("valid"), domain.ErrApplicationConfigurationPersistence)
	mutate(context.WithoutCancel(t.Context()), syntheticApplicationEnvelope("valid"), domain.ErrInvalidAuditEvent)
	if snapshot := getApplicationTest(t, ctx, repo); snapshot.Revision != 1 || snapshot.Settings.Label != "original" || len(snapshot.Credentials) != 0 {
		t.Fatal("failed mutation leaked a partial revision or credential")
	}
	assertApplicationAudit(t, ctx, db, initial.GroupID, actor.RequestID, 1)
	updateApplicationTest(t, ctx, repo, 1, "new", map[string]*domain.EncryptedApplicationCredential{"client": syntheticApplicationEnvelope("valid")}, 2)
}

func addApplicationTestCheck(t *testing.T, ctx context.Context, db *sql.DB, table, name, check string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `ALTER TABLE `+table+` ADD CONSTRAINT `+name+` CHECK (`+check+`) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, dropErr := db.ExecContext(context.Background(), `ALTER TABLE `+table+` DROP CONSTRAINT `+name); dropErr != nil {
			t.Error(dropErr)
		}
	})
}

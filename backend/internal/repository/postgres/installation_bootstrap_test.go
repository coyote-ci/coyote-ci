package postgres

import (
	"database/sql"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/google/uuid"
)

func TestInstallationBootstrapPostgres(t *testing.T) {
	db, replica, ctx := authCatalogTestDB(t, "00082")
	policy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 7, Intent: domain.InstallationIntentNormal}
	actor := domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: uuid.NewString()}
	repo := NewInstallationBootstrapRepository(db)
	other := NewInstallationBootstrapRepository(replica)
	code, newCode := [32]byte{1}, [32]byte{2}
	check := func(expires time.Time, eligible bool, err error, wantExpiry, wantEligible bool) {
		t.Helper()
		if err != nil || eligible != wantEligible || expires.IsZero() == wantExpiry {
			t.Fatalf("expiry=%v eligible=%v err=%v, want expiry=%v eligible=%v", expires, eligible, err, wantExpiry, wantEligible)
		}
	}
	issued, eligible, issueErr := repo.Issue(ctx, policy, code, time.Minute, false, actor)
	check(issued, eligible, issueErr, false, false)
	installationExec(t, db, ctx, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent) VALUES (7, 'normal')`)
	issued, eligible, issueErr = repo.Issue(ctx, policy, code, time.Minute, false, actor)
	check(issued, eligible, issueErr, false, false)
	installationExec(t, db, ctx, `UPDATE installation_lifecycle SET armed_epoch=7`)
	issued, _, issueErr = repo.Issue(ctx, policy, code, time.Minute, false, domain.AuditActor{})
	if issueErr == nil || !issued.IsZero() {
		t.Fatal("invalid audit actor did not roll back issuance")
	}
	issued, eligible, issueErr = repo.Issue(ctx, policy, code, time.Minute, false, actor)
	check(issued, eligible, issueErr, true, true)
	issued, eligible, issueErr = other.Issue(ctx, policy, newCode, time.Minute, false, actor)
	check(issued, eligible, issueErr, false, true)

	type redemption struct {
		token [32]byte
		until time.Time
		ok    bool
		err   error
	}
	start := make(chan struct{})
	results := make(chan redemption, 2)
	for index, repository := range []*InstallationBootstrapRepository{repo, other} {
		go func() {
			<-start
			token := [32]byte{byte(index + 3)}
			until, ok, redeemErr := repository.Redeem(ctx, policy, code, token, time.Minute, actor)
			results <- redemption{token, until, ok, redeemErr}
		}()
	}
	close(start)
	var winner [32]byte
	var wins int
	for range 2 {
		result := <-results
		check(result.until, result.ok, result.err, !result.until.IsZero(), true)
		if !result.until.IsZero() {
			winner = result.token
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("redemption winners=%d, want 1", wins)
	}
	until, eligible, validateErr := other.Validate(ctx, policy, winner)
	check(until, eligible, validateErr, true, true)
	issued, eligible, issueErr = other.Issue(ctx, policy, newCode, time.Minute, true, actor)
	check(issued, eligible, issueErr, true, true)
	until, eligible, validateErr = repo.Validate(ctx, policy, winner)
	check(until, eligible, validateErr, false, true)
	until, eligible, redeemErr := repo.Redeem(ctx, policy, code, winner, time.Minute, actor)
	check(until, eligible, redeemErr, false, true)
	installationExec(t, db, ctx, `UPDATE installation_bootstrap SET code_expires_at=clock_timestamp() - interval '1 second'`)
	until, eligible, redeemErr = repo.Redeem(ctx, policy, newCode, winner, time.Minute, actor)
	check(until, eligible, redeemErr, false, true)
	issued, eligible, issueErr = repo.Issue(ctx, policy, newCode, time.Minute, false, actor)
	check(issued, eligible, issueErr, true, true)
	until, eligible, redeemErr = repo.Redeem(ctx, policy, newCode, winner, time.Minute, actor)
	check(until, eligible, redeemErr, true, true)
	installationExec(t, db, ctx, `UPDATE installation_bootstrap SET session_expires_at=clock_timestamp() - interval '1 second'`)
	until, eligible, validateErr = repo.Validate(ctx, policy, winner)
	check(until, eligible, validateErr, false, true)
	issued, eligible, issueErr = repo.Issue(ctx, policy, newCode, time.Minute, false, actor)
	check(issued, eligible, issueErr, true, true)

	var replicaPID int
	if scanErr := replica.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&replicaPID); scanErr != nil {
		t.Fatal(scanErr)
	}
	tx, beginErr := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if beginErr != nil {
		t.Fatal(beginErr)
	}
	defer func() { _ = tx.Rollback() }()
	var completionPID int
	if scanErr := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&completionPID); scanErr != nil {
		t.Fatal(scanErr)
	}
	if lockErr := lockAuthProviderCatalog(ctx, tx, false); lockErr != nil {
		t.Fatal(lockErr)
	}
	if _, updateErr := tx.ExecContext(ctx, `UPDATE installation_lifecycle SET completed_at=clock_timestamp()`); updateErr != nil {
		t.Fatal(updateErr)
	}
	go func() {
		expires, ok, err := other.Redeem(ctx, policy, newCode, winner, time.Minute, actor)
		results <- redemption{until: expires, ok: ok, err: err}
	}()
	waitForHumanAuthBlock(t, ctx, db, replicaPID, completionPID)
	if commitErr := tx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	result := <-results
	check(result.until, result.ok, result.err, false, false)
	until, eligible, validateErr = repo.Validate(ctx, policy, winner)
	check(until, eligible, validateErr, false, false)
	var count int
	if scanErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE operation LIKE 'installation.setup_code_%'
		AND metadata = '{"epoch":7,"intent":"normal"}'::jsonb`).Scan(&count); scanErr != nil || count != 6 {
		t.Fatalf("bootstrap audits=%d err=%v", count, scanErr)
	}
}

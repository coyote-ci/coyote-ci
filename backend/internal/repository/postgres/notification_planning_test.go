package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
	"github.com/google/uuid"
)

func TestNotificationPlanMarkerFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT notification_plan_complete").WillReturnRows(sqlmock.NewRows([]string{"complete"}).AddRow(false))
	mock.ExpectExec("INSERT INTO notification_deliveries").WillReturnResult(sqlmock.NewResult(0, 1))
	failure := errors.New("marker update failed")
	mock.ExpectExec("UPDATE builds").WillReturnError(failure)
	mock.ExpectRollback()
	row := domain.NotificationDelivery{BuildID: "one", EventType: domain.NotificationEventTypeBuildFailed, Transport: domain.NotificationTransportEmail, DestinationKind: domain.NotificationDestinationKindSharedTarget, DestinationKey: "target", Status: domain.NotificationDeliveryStatusPending, MaxAttempts: 3}
	if won, planErr := NewNotificationDeliveryRepository(db).CommitNotificationPlan(context.Background(), row.BuildID, domain.BuildStatusFailed, []domain.NotificationDelivery{row}); won || !errors.Is(planErr, failure) {
		t.Fatalf("marker failure: %v %v", won, planErr)
	}
	if expectationErr := mock.ExpectationsWereMet(); expectationErr != nil {
		t.Fatal(expectationErr)
	}
}

func TestNotificationPlanHumanDisablePostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	actor := domain.HumanAuditActor(admin.ID, domain.AuditOriginOIDC, uuid.NewString())
	users, ledger, tokens := NewUserRepository(db), NewNotificationDeliveryRepository(db), NewAPITokenRepository(db)
	now := time.Now().UTC()
	for _, expiresAt := range []time.Time{now.Add(-time.Hour), now.Add(time.Hour)} {
		id := uuid.NewString()
		if _, issueErr := tokens.Create(ctx, domain.APIToken{ID: id, UserID: owner.ID, Name: id, TokenHash: service.HashAPIToken(id),
			TokenPrefix: "fixture", Scopes: []domain.APITokenScope{domain.APITokenScopeBuildRead}, ExpiresAt: &expiresAt,
			CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour)}); issueErr != nil {
			t.Fatal(issueErr)
		}
	}
	terminalBuild := func() string {
		t.Helper()
		id := createNotificationIntegrationBuild(t, db, ctx)
		if _, updateErr := db.ExecContext(ctx, `UPDATE builds SET status='failed',finished_at=now() WHERE id=$1`, id); updateErr != nil {
			t.Fatal(updateErr)
		}
		return id
	}
	buildID := terminalBuild()
	private := domain.NotificationDelivery{BuildID: buildID, EventType: domain.NotificationEventTypeBuildFailed, Transport: domain.NotificationTransportEmail,
		DestinationKind: domain.NotificationDestinationKindPersonalEmail, DestinationKey: "personal", RecipientUserID: &owner.ID, Recipient: owner.Email,
		Status: domain.NotificationDeliveryStatusPending, MaxAttempts: 3, PlannedRecipientGeneration: owner.AuthGeneration}
	shared := private
	shared.DestinationKind, shared.DestinationKey, shared.RecipientUserID = domain.NotificationDestinationKindSharedTarget, "shared", nil
	claimed := private
	claimed.DestinationKey = "claimed"
	retrying := private
	retrying.DestinationKey = "retrying"
	slack := private
	slack.DestinationKind, slack.Transport, slack.DestinationKey = domain.NotificationDestinationKindSlackIdentity, domain.NotificationTransportSlackDM, "slack"
	if committed, planErr := ledger.CommitNotificationPlan(ctx, buildID, domain.BuildStatusFailed, []domain.NotificationDelivery{private, shared, claimed, retrying, slack}); planErr != nil || !committed {
		t.Fatalf("initial plan: %v, %v", committed, planErr)
	}
	acquire := func(delivery domain.NotificationDelivery) repository.NotificationDeliveryClaimResult {
		t.Helper()
		result, claimErr := ledger.AcquireForDelivery(ctx, repository.NotificationDeliveryClaimInput{Delivery: delivery,
			ExistingOnly: true, ClaimOwner: "lifecycle-test", ClaimDuration: time.Minute, Now: now, MaxAttempts: 3})
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		return result
	}
	claim := acquire(claimed).Delivery
	retryClaim := acquire(retrying).Delivery
	retryAt := now.Add(time.Minute)
	failure := repository.NotificationDeliveryRecordFailureInput{DeliveryID: retryClaim.ID, ClaimOwner: *retryClaim.ClaimedBy,
		ClaimedAt: *retryClaim.ClaimedAt, FailedAt: now, NextAttemptAt: &retryAt,
		FailureCategory: domain.NotificationDeliveryFailureCategoryRetryable, FailureReason: "test_retry"}
	if result, failureErr := ledger.RecordRetryableFailure(ctx, failure); failureErr != nil || result.Delivery.Status != domain.NotificationDeliveryStatusRetryWaiting {
		t.Fatalf("initial retry: %+v, %v", result, failureErr)
	}
	assertDispatch := func(want bool) {
		t.Helper()
		if allowed, checkErr := ledger.CanDispatchPrivateDelivery(ctx, claim, now); checkErr != nil || allowed != want {
			t.Fatalf("private dispatch allowed=%v, want %v: %v", allowed, want, checkErr)
		}
	}
	assertDispatch(true)
	brokenActor := domain.AuditActor{PrincipalID: admin.ID}
	_, rollbackErr := users.SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusInactive, brokenActor, now)
	requireInvalidAuditEvent(t, rollbackErr)
	assertDispatch(true)
	if current, readErr := tokens.ListByUserID(ctx, owner.ID); readErr != nil || len(current) != 2 || current[0].RevokedAt != nil || current[1].RevokedAt != nil {
		t.Fatalf("audit rollback changed credentials: %v", readErr)
	}
	if _, disableErr := users.SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusInactive, actor, now); disableErr != nil {
		t.Fatal(disableErr)
	}
	assertDispatch(false)
	if result, sentErr := ledger.MarkSent(ctx, repository.NotificationDeliveryMarkSentInput{DeliveryID: claim.ID,
		ClaimOwner: *claim.ClaimedBy, ClaimedAt: *claim.ClaimedAt, SentAt: now}); sentErr != nil || result.Outcome != repository.NotificationDeliveryUpdateOutcomeLostClaim {
		t.Fatalf("late success: %+v, %v", result, sentErr)
	}
	failure.DeliveryID, failure.ClaimedAt = claim.ID, *claim.ClaimedAt
	if result, failureErr := ledger.RecordRetryableFailure(ctx, failure); failureErr != nil || result.Outcome != repository.NotificationDeliveryUpdateOutcomeLostClaim {
		t.Fatalf("late retry: %+v, %v", result, failureErr)
	}
	if result, failureErr := ledger.RecordPermanentFailure(ctx, failure); failureErr != nil || result.Outcome != repository.NotificationDeliveryUpdateOutcomeLostClaim {
		t.Fatalf("late permanent failure: %+v, %v", result, failureErr)
	}
	if current, readErr := tokens.ListByUserID(ctx, owner.ID); readErr != nil || len(current) != 2 || current[0].RevokedAt == nil || current[1].RevokedAt == nil {
		t.Fatalf("disable did not permanently revoke both PAT records: %v", readErr)
	}
	var count int64
	if auditErr := db.QueryRowContext(ctx, `SELECT (metadata->>'revoked_credential_count')::bigint FROM audit_events WHERE target_principal_id=$1 AND operation='human_user.disable'`, owner.ID).Scan(&count); auditErr != nil || count != 2 {
		t.Fatalf("disable audit revoked count=%d: %v", count, auditErr)
	}
	stale := private
	stale.BuildID = terminalBuild()
	if committed, planErr := ledger.CommitNotificationPlan(ctx, stale.BuildID, domain.BuildStatusFailed, []domain.NotificationDelivery{stale}); planErr != nil || !committed {
		t.Fatalf("stale plan: %v, %v", committed, planErr)
	}
	if lookupErr := db.QueryRowContext(ctx, `SELECT count(*) FROM notification_deliveries WHERE build_id=$1`, stale.BuildID).Scan(&count); lookupErr != nil || count != 0 {
		t.Fatalf("stale plan wrote private delivery: %d, %v", count, lookupErr)
	}
	reactivated, reactivateErr := users.SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusActive, actor, now.Add(time.Second))
	if reactivateErr != nil {
		t.Fatal(reactivateErr)
	}
	assertDispatch(false)
	for _, delivery := range []domain.NotificationDelivery{private, claimed, retrying, slack} {
		if result := acquire(delivery); result.Outcome != repository.NotificationDeliveryClaimOutcomePermanentlyFailed || result.Delivery.FailureReason == nil || *result.Delivery.FailureReason != "inactive_human_recipient" {
			t.Fatalf("private delivery resurrected: %+v", result)
		}
	}
	recoverable, scanErr := ledger.ListRecoverable(ctx, repository.NotificationDeliveryRecoverableScanInput{Now: retryAt.Add(time.Hour), Limit: 100})
	if scanErr != nil || slices.ContainsFunc(recoverable, func(delivery domain.NotificationDelivery) bool {
		return delivery.BuildID == buildID && delivery.DestinationKind != domain.NotificationDestinationKindSharedTarget
	}) {
		t.Fatalf("suppressed delivery became recoverable: %+v, %v", recoverable, scanErr)
	}
	if committed, planErr := ledger.CommitNotificationPlan(ctx, buildID, domain.BuildStatusFailed, []domain.NotificationDelivery{private}); planErr != nil || committed {
		t.Fatalf("stale plan reopened completed build: %v, %v", committed, planErr)
	}
	if result := acquire(shared); result.Outcome != repository.NotificationDeliveryClaimOutcomeCreatedClaimed {
		t.Fatalf("shared delivery did not survive: %+v", result)
	}
	stale.BuildID = terminalBuild()
	shared.BuildID = stale.BuildID
	fresh := stale
	fresh.DestinationKey, fresh.PlannedRecipientGeneration = "fresh", reactivated.AuthGeneration
	other := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	unchanged := stale
	unchanged.DestinationKey, unchanged.RecipientUserID, unchanged.Recipient = "other", &other.ID, other.Email
	unchanged.PlannedRecipientGeneration = other.AuthGeneration
	missing := stale
	missing.DestinationKey, missing.RecipientUserID = "missing", nil
	legacy := fresh
	legacy.DestinationKey = "legacy"
	legacySlack := legacy
	legacySlack.DestinationKind, legacySlack.Transport = domain.NotificationDestinationKindSlackIdentity, domain.NotificationTransportSlackDM
	if committed, planErr := ledger.CommitNotificationPlan(ctx, stale.BuildID, domain.BuildStatusFailed, []domain.NotificationDelivery{stale, shared, fresh, unchanged, missing, legacy, legacySlack}); planErr != nil || !committed {
		t.Fatalf("mixed plan after reactivation: %v, %v", committed, planErr)
	}
	if lookupErr := db.QueryRowContext(ctx, `SELECT count(*) FROM notification_deliveries WHERE build_id=$1`, stale.BuildID).Scan(&count); lookupErr != nil || count != 5 {
		t.Fatalf("mixed plan rows=%d, want 5: %v", count, lookupErr)
	}
	for _, delivery := range []domain.NotificationDelivery{stale, missing} {
		if _, claimErr := ledger.AcquireForDelivery(ctx, repository.NotificationDeliveryClaimInput{Delivery: delivery,
			ClaimOwner: "direct", ClaimDuration: time.Minute, Now: now, MaxAttempts: 3}); !errors.Is(claimErr, repository.ErrNotificationDeliveryNotFound) {
			t.Fatalf("unplanned private direct acquisition: %v", claimErr)
		}
	}
	if _, clearErr := db.ExecContext(ctx, `UPDATE notification_deliveries SET recipient_user_id=NULL,
		recipient=CASE WHEN transport='email' THEN $3 ELSE 'slack_dm:legacy:unlinked' END
		WHERE build_id=$1 AND destination_key=$2`, legacy.BuildID, legacy.DestinationKey, other.Email); clearErr != nil {
		t.Fatal(clearErr)
	}
	for _, delivery := range []domain.NotificationDelivery{legacy, legacySlack} {
		if result := acquire(delivery); result.Delivery.FailureReason == nil || *result.Delivery.FailureReason != "unresolved_human_recipient" ||
			result.Delivery.RecipientUserID != nil || result.Delivery.Status != domain.NotificationDeliveryStatusFailedPermanent {
			t.Fatalf("missing persisted identity was inferred from request or address: %+v", result)
		}
	}
	for _, delivery := range []domain.NotificationDelivery{shared, unchanged, fresh} {
		if result := acquire(delivery); result.Outcome != repository.NotificationDeliveryClaimOutcomeCreatedClaimed {
			t.Fatalf("eligible destination lost: %+v", result)
		}
	}
}

func TestNotificationPlanHumanLockOrderPostgres(t *testing.T) {
	for _, planFirst := range []bool{false, true} {
		name := "disable_first"
		if planFirst {
			name = "plan_first"
		}
		t.Run(name, func(t *testing.T) {
			db, ctx := principalTestDB(t)
			admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
			owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
			other := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
			if owner.ID > other.ID {
				owner, other = other, owner
			}
			buildID := createNotificationIntegrationBuild(t, db, ctx)
			if _, updateErr := db.ExecContext(ctx, `UPDATE builds SET status='failed',finished_at=now() WHERE id=$1`, buildID); updateErr != nil {
				t.Fatal(updateErr)
			}
			planned := make([]domain.NotificationDelivery, 0, 2)
			for _, user := range []domain.User{owner, other} {
				planned = append(planned, domain.NotificationDelivery{BuildID: buildID, EventType: domain.NotificationEventTypeBuildFailed,
					Transport: domain.NotificationTransportEmail, DestinationKind: domain.NotificationDestinationKindPersonalEmail,
					DestinationKey: user.ID, RecipientUserID: &user.ID, PlannedRecipientGeneration: user.AuthGeneration,
					Recipient: user.Email, Status: domain.NotificationDeliveryStatusPending, MaxAttempts: 3})
			}
			plannerDB, plannerPID := humanAuthTestConnection(t, ctx)
			disableDB, disablePID := humanAuthTestConnection(t, ctx)
			held := owner.ID
			if planFirst {
				held = other.ID
			}
			gate, gatePID := holdHumanAuthPrincipal(t, ctx, db, held)
			planResult, disableResult := make(chan error, 1), make(chan error, 1)
			plan := func() {
				committed, planErr := NewNotificationDeliveryRepository(plannerDB).CommitNotificationPlan(ctx, buildID, domain.BuildStatusFailed, planned)
				if !committed && planErr == nil {
					planErr = errors.New("plan did not complete")
				}
				planResult <- planErr
			}
			disable := func() {
				_, disableErr := NewUserRepository(disableDB).SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusInactive,
					domain.HumanAuditActor(admin.ID, domain.AuditOriginOIDC, uuid.NewString()), time.Now())
				disableResult <- disableErr
			}
			if planFirst {
				go plan()
				waitForHumanAuthBlock(t, ctx, db, plannerPID, gatePID)
				go disable()
				waitForHumanAuthBlock(t, ctx, db, disablePID, plannerPID)
			} else {
				go disable()
				waitForHumanAuthBlock(t, ctx, db, disablePID, gatePID)
				go plan()
				waitForHumanAuthBlock(t, ctx, db, plannerPID, disablePID)
			}
			if commitErr := gate.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			for _, result := range []chan error{planResult, disableResult} {
				select {
				case operationErr := <-result:
					if operationErr != nil {
						t.Fatal(operationErr)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			var state string
			if readErr := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT status FROM notification_deliveries
				WHERE build_id=$1 AND recipient_user_id=$2), 'absent')`, buildID, owner.ID).Scan(&state); readErr != nil {
				t.Fatal(readErr)
			}
			want := "absent"
			if planFirst {
				want = string(domain.NotificationDeliveryStatusFailedPermanent)
			}
			if state != want {
				t.Fatalf("owner delivery state=%s, want %s", state, want)
			}
			var preserved bool
			if readErr := db.QueryRowContext(ctx, `SELECT notification_plan_complete AND EXISTS (SELECT 1 FROM notification_deliveries
				WHERE build_id=$1 AND recipient_user_id=$2 AND status='pending') FROM builds WHERE id=$1`, buildID, other.ID).Scan(&preserved); readErr != nil || !preserved {
				t.Fatalf("other recipient or plan completion lost: %v, %v", preserved, readErr)
			}
		})
	}
}

func TestNotificationPlanRestartPostgres(t *testing.T) {
	db := openNotificationIntegrationDB(t)
	t.Cleanup(func() { closeNotificationIntegrationDB(t, db) })
	ctx := context.Background()
	ledger := NewNotificationDeliveryRepository(db)
	sender := &countingEmailSender{}
	drain := func(enabled bool) buildsvc.NotificationRecoveryIterationResult {
		notifier, err := buildsvc.NewBuildNotificationService(buildsvc.BuildNotificationConfig{Enabled: enabled, Recipients: "restart@example.com", Sender: sender, BuildRepo: NewBuildRepository(db), DeliveryRepo: ledger, PlanningRepo: ledger, SubscriptionRepo: NewNotificationSubscriptionRepository(db)})
		if err != nil {
			t.Fatal(err)
		}
		server, err := buildsvc.NewNotificationRecoveryDrain(buildsvc.NotificationRecoveryDrainConfig{Notifier: notifier, Interval: time.Second, BatchSize: 10})
		if err != nil {
			t.Fatal(err)
		}
		result, err := server.RunIteration(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	terminal := func(status domain.BuildStatus) string {
		id := createNotificationIntegrationBuild(t, db, ctx)
		if _, err := db.Exec(`UPDATE builds SET status=$2, finished_at='2000-01-01' WHERE id=$1`, id, status); err != nil {
			t.Fatal(err)
		}
		return id
	}
	suppressed := terminal(domain.BuildStatusSuccess)
	if result := drain(false); result.Sent != 0 {
		t.Fatal(result)
	}
	failed := terminal(domain.BuildStatusFailed)
	if result := drain(true); result.Sent != 1 || result.ClaimAcquired != 1 || result.RetryClaimed != 0 {
		t.Fatal(result)
	}
	if result := drain(true); result.Scanned != 0 {
		t.Fatal(result)
	}
	var complete bool
	var count int
	if err := db.QueryRow(`SELECT notification_plan_complete,(SELECT count(*) FROM notification_deliveries WHERE build_id=$1) FROM builds WHERE id=$1`, suppressed).Scan(&complete, &count); err != nil || !complete || count != 0 {
		t.Fatalf("disabled plan: %v %d %v", complete, count, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE build_id=$1 AND status='sent' AND attempts=1`, failed).Scan(&count); err != nil || count != 1 {
		t.Fatalf("recovered plan: %d %v", count, err)
	}
}

func TestNotificationPlanAtomicityPostgres(t *testing.T) {
	db := openNotificationIntegrationDB(t)
	t.Cleanup(func() { closeNotificationIntegrationDB(t, db) })
	ctx := context.Background()
	id := createNotificationIntegrationBuild(t, db, ctx)
	ledger := NewNotificationDeliveryRepository(db)
	status := domain.BuildStatusFailed
	commit := func(keys ...string) (bool, error) {
		var rows []domain.NotificationDelivery
		for _, key := range keys {
			row := domain.NotificationDelivery{BuildID: id, EventType: domain.NotificationEventTypeBuildFailed, Transport: domain.NotificationTransportEmail, DestinationKind: domain.NotificationDestinationKindSharedTarget, DestinationKey: key, Recipient: key, MaxAttempts: 3, Status: domain.NotificationDeliveryStatusPending}
			if key == "invalid-fk" {
				missing := uuid.NewString()
				row.NotificationTargetID = &missing
			}
			rows = append(rows, row)
		}
		return ledger.CommitNotificationPlan(ctx, id, status, rows)
	}
	owed := func() bool {
		ids, err := ledger.ListUnplannedBuildIDs(ctx, "", 1000)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(ids, id)
	}
	if won, err := commit(); err != nil || won || owed() {
		t.Fatalf("pending build planned: %v %v", won, err)
	}
	if _, err := db.Exec(`UPDATE builds SET status='failed' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if won, err := commit("first", "invalid-fk"); err == nil || won || !owed() {
		t.Fatalf("partial plan: %v %v", won, err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE build_id=$1`, id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("surviving partial rows: %d, %v", count, err)
	}
	type result struct {
		key string
		won bool
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, key := range []string{"left", "right"} {
		go func() { <-start; won, err := commit(key, key+"2"); results <- result{key, won, err} }()
	}
	close(start)
	winner := ""
	for range 2 {
		received := <-results
		if received.err != nil {
			t.Fatal(received.err)
		}
		if received.won {
			if winner != "" {
				t.Fatal("two winners")
			}
			winner = received.key
		}
	}
	if winner == "" || owed() {
		t.Fatal("no completed winning plan")
	}
	if err := db.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE build_id=$1 AND (destination_key NOT IN ($2,$3) OR status!='pending' OR attempts!=0)`, id, winner, winner+"2").Scan(&count); err != nil || count != 0 {
		t.Fatalf("mixed plan: %d %v", count, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE build_id=$1`, id).Scan(&count); err != nil || count != 2 {
		t.Fatalf("missing rows: %d %v", count, err)
	}
}

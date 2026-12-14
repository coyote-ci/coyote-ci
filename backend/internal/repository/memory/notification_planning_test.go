package memory

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestNotificationPlanPagesUnfinishedBuildsAndFreezesMembership(t *testing.T) {
	ctx := context.Background()
	builds := NewBuildRepository()
	ledger := NewNotificationDeliveryRepository()
	plans := NewNotificationPlanningRepository(builds, NewUserRepositoryWithNotificationLedger(ledger))
	for id, status := range map[string]domain.BuildStatus{"a": domain.BuildStatusSuccess, "b": domain.BuildStatusCanceled, "c": domain.BuildStatusFailed} {
		if _, err := builds.Create(ctx, domain.Build{ID: id, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	assertPage := func(after string, limit int, want ...string) {
		t.Helper()
		ids, err := plans.ListUnplannedBuildIDs(ctx, after, limit)
		if err != nil || !slices.Equal(ids, want) {
			t.Fatalf("page after %q: got %v, %v; want %v", after, ids, err, want)
		}
	}
	assertPage("", 1, "a")
	assertPage("a", 1, "c")
	delivery := domain.NotificationDelivery{BuildID: "a", EventType: domain.NotificationEventTypeBuildSucceeded, Transport: domain.NotificationTransportEmail, DestinationKind: domain.NotificationDestinationKindSharedTarget, DestinationKey: "original", Status: domain.NotificationDeliveryStatusPending, MaxAttempts: 3}
	if won, err := plans.CommitNotificationPlan(ctx, "a", domain.BuildStatusSuccess, []domain.NotificationDelivery{delivery, delivery}); err != nil || !won {
		t.Fatalf("first plan: won=%v, err=%v", won, err)
	}
	delivery.DestinationKey = "added-later"
	if won, err := plans.CommitNotificationPlan(ctx, "a", domain.BuildStatusSuccess, []domain.NotificationDelivery{delivery}); err != nil || won {
		t.Fatalf("replayed plan: won=%v, err=%v", won, err)
	}
	assertPage("", 3, "c")
	rows, err := ledger.ListRecoverable(ctx, repository.NotificationDeliveryRecoverableScanInput{Now: time.Now(), Limit: 3})
	if err != nil || len(rows) != 1 || rows[0].DestinationKey != "original" || rows[0].Status != domain.NotificationDeliveryStatusPending {
		t.Fatalf("expected only original pending delivery, got %+v, %v", rows, err)
	}
}

func TestNotificationPlanRejectsInvalidMembership(t *testing.T) {
	ctx := context.Background()
	builds := NewBuildRepository()
	ledger := NewNotificationDeliveryRepository()
	plans := NewNotificationPlanningRepository(builds, NewUserRepositoryWithNotificationLedger(ledger))
	build, err := builds.Create(ctx, domain.Build{ID: "failed", Status: domain.BuildStatusFailed})
	if err != nil {
		t.Fatal(err)
	}
	valid := domain.NotificationDelivery{BuildID: build.ID, EventType: domain.NotificationEventTypeBuildFailed, Transport: domain.NotificationTransportEmail, DestinationKind: domain.NotificationDestinationKindSharedTarget, DestinationKey: "target", Status: domain.NotificationDeliveryStatusPending, MaxAttempts: 3}
	invalid := valid
	invalid.BuildID = "other"
	if won, planErr := plans.CommitNotificationPlan(ctx, build.ID, build.Status, []domain.NotificationDelivery{valid, invalid}); planErr == nil || won {
		t.Fatalf("invalid set committed: %v %v", won, planErr)
	}
	if _, claimErr := ledger.AcquireForDelivery(ctx, repository.NotificationDeliveryClaimInput{Delivery: valid, ExistingOnly: true, ClaimOwner: "server", Now: time.Now(), ClaimDuration: time.Minute, MaxAttempts: 3}); !errors.Is(claimErr, repository.ErrNotificationDeliveryNotFound) {
		t.Fatalf("unexpected claim: %v", claimErr)
	}
	if _, listErr := plans.ListUnplannedBuildIDs(ctx, "", 0); listErr == nil {
		t.Fatal("accepted invalid batch")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, listErr := plans.ListUnplannedBuildIDs(canceled, "", 1); !errors.Is(listErr, context.Canceled) {
		t.Fatal(listErr)
	}
	if _, planErr := plans.CommitNotificationPlan(canceled, build.ID, build.Status, nil); !errors.Is(planErr, context.Canceled) {
		t.Fatal(planErr)
	}
	if won, planErr := plans.CommitNotificationPlan(ctx, build.ID, build.Status, nil); !won || planErr != nil {
		t.Fatalf("empty retry: %v %v", won, planErr)
	}
}

func TestNotificationPlanFencesPrivateDeliveriesAcrossHumanLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	builds := NewBuildRepository()
	ledger := NewNotificationDeliveryRepository()
	users := NewUserRepositoryWithNotificationLedger(ledger)
	plans := NewNotificationPlanningRepository(builds, users)
	createUser := func(email string) domain.User {
		t.Helper()
		user, createErr := users.Create(ctx, domain.User{Email: email})
		if createErr != nil {
			t.Fatal(createErr)
		}
		return user
	}
	recipient := createUser("recipient@example.test")
	other := createUser("other@example.test")
	private := func(buildID, key string, user domain.User) domain.NotificationDelivery {
		return domain.NotificationDelivery{BuildID: buildID, EventType: domain.NotificationEventTypeBuildFailed,
			Transport: domain.NotificationTransportEmail, DestinationKind: domain.NotificationDestinationKindPersonalEmail,
			DestinationKey: key, RecipientUserID: &user.ID, PlannedRecipientGeneration: user.AuthGeneration,
			Status: domain.NotificationDeliveryStatusPending, MaxAttempts: 3, CreatedAt: now}
	}
	commit := func(buildID string, deliveries ...domain.NotificationDelivery) {
		t.Helper()
		if _, createErr := builds.Create(ctx, domain.Build{ID: buildID, Status: domain.BuildStatusFailed}); createErr != nil {
			t.Fatal(createErr)
		}
		if won, planErr := plans.CommitNotificationPlan(ctx, buildID, domain.BuildStatusFailed, deliveries); !won || planErr != nil {
			t.Fatalf("commit %s: won=%v, err=%v", buildID, won, planErr)
		}
	}
	acquire := func(delivery domain.NotificationDelivery) (repository.NotificationDeliveryClaimResult, error) {
		return ledger.AcquireForDelivery(ctx, repository.NotificationDeliveryClaimInput{Delivery: delivery,
			ExistingOnly: true, ClaimOwner: "worker", Now: now, ClaimDuration: time.Minute, MaxAttempts: 3})
	}
	pending := private("before", "pending", recipient)
	retrying := private("before", "retrying", recipient)
	sending := private("before", "sending", recipient)
	unrelated := private("before", "unrelated", other)
	shared := private("before", "shared", recipient)
	shared.DestinationKind, shared.RecipientUserID = domain.NotificationDestinationKindSharedTarget, nil
	commit("before", pending, retrying, sending, unrelated, shared)
	retry, retryClaimErr := acquire(retrying)
	claim, sendingClaimErr := acquire(sending)
	if retryClaimErr != nil || sendingClaimErr != nil || retry.Delivery.ClaimedAt == nil || claim.Delivery.ClaimedAt == nil {
		t.Fatalf("expected retry and sending claims: %v, %v", retryClaimErr, sendingClaimErr)
	}
	retryAt := now.Add(time.Minute)
	if result, failureErr := ledger.RecordRetryableFailure(ctx, repository.NotificationDeliveryRecordFailureInput{
		DeliveryID: retry.Delivery.ID, ClaimOwner: "worker", ClaimedAt: *retry.Delivery.ClaimedAt,
		FailedAt: now, NextAttemptAt: &retryAt, FailureCategory: domain.NotificationDeliveryFailureCategoryRetryable,
	}); failureErr != nil || result.Outcome != repository.NotificationDeliveryUpdateOutcomeUpdated {
		t.Fatalf("record retry: %+v, %v", result, failureErr)
	}
	disabled, disableErr := users.SetHumanStatus(ctx, recipient.ID, domain.PrincipalStatusInactive, domain.AuditActor{}, now.Add(time.Second))
	if disableErr != nil {
		t.Fatal(disableErr)
	}
	inactive := private("inactive", "inactive", disabled)
	commit("inactive", inactive)
	reactivated, reactivateErr := users.SetHumanStatus(ctx, recipient.ID, domain.PrincipalStatusActive, domain.AuditActor{}, now.Add(2*time.Second))
	if reactivateErr != nil {
		t.Fatal(reactivateErr)
	}
	if allowed, dispatchErr := ledger.CanDispatchPrivateDelivery(ctx, claim.Delivery, now.Add(2*time.Second)); dispatchErr != nil || allowed {
		t.Fatalf("retired dispatch: allowed=%v, err=%v", allowed, dispatchErr)
	}
	if result, sentErr := ledger.MarkSent(ctx, repository.NotificationDeliveryMarkSentInput{
		DeliveryID: claim.Delivery.ID, ClaimOwner: "worker", ClaimedAt: *claim.Delivery.ClaimedAt, SentAt: now.Add(3 * time.Second),
	}); sentErr != nil || result.Outcome != repository.NotificationDeliveryUpdateOutcomeLostClaim {
		t.Fatalf("retired completion: %+v, %v", result, sentErr)
	}
	for _, delivery := range []domain.NotificationDelivery{pending, retrying, sending} {
		result, claimErr := acquire(delivery)
		stored := result.Delivery
		if claimErr != nil || result.Outcome != repository.NotificationDeliveryClaimOutcomePermanentlyFailed ||
			stored.FailureReason == nil || *stored.FailureReason != "inactive_human_recipient" || stored.Attempts != 1 ||
			stored.ClaimedBy != nil || stored.ClaimedAt != nil || stored.ClaimExpiresAt != nil || stored.NextAttemptAt != nil {
			t.Fatalf("%s not terminally suppressed: %+v, %v", delivery.DestinationKey, result, claimErr)
		}
	}
	stale := private("after", "stale", recipient)
	fresh := private("after", "fresh", reactivated)
	unversioned := private("after", "unversioned", reactivated)
	unversioned.PlannedRecipientGeneration = 0
	commit("after", stale, fresh, unversioned)
	for _, delivery := range []domain.NotificationDelivery{inactive, stale, unversioned} {
		if _, claimErr := acquire(delivery); !errors.Is(claimErr, repository.ErrNotificationDeliveryNotFound) {
			t.Fatalf("%s unexpectedly persisted: %v", delivery.DestinationKey, claimErr)
		}
	}
	for _, delivery := range []domain.NotificationDelivery{shared, unrelated, fresh} {
		if result, claimErr := acquire(delivery); claimErr != nil || result.Delivery.Status != domain.NotificationDeliveryStatusSending {
			t.Fatalf("%s should still be eligible: %+v, %v", delivery.DestinationKey, result, claimErr)
		}
	}
}

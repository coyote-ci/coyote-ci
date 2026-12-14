package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type directoryReconciliationProvider struct {
	scope   domain.DirectoryScope
	observe func(context.Context, domain.DirectoryAttempt) domain.DirectoryObservation
}

func (provider directoryReconciliationProvider) Scope() domain.DirectoryScope { return provider.scope }

func (provider directoryReconciliationProvider) Observe(ctx context.Context, attempt domain.DirectoryAttempt) domain.DirectoryObservation {
	return provider.observe(ctx, attempt)
}

type directoryReconciliationStore struct {
	expire func(context.Context, domain.DirectoryScope, int) error
	claim  func(context.Context, domain.DirectoryScope, []string, int, time.Duration) ([]domain.DirectoryAttempt, error)
	finish func(context.Context, domain.DirectoryAttempt, domain.DirectoryVerdict, time.Duration, time.Duration, time.Duration) (bool, error)
}

func (store directoryReconciliationStore) ExpireDirectoryEvidence(ctx context.Context, scope domain.DirectoryScope, limit int) error {
	return store.expire(ctx, scope, limit)
}

func (store directoryReconciliationStore) ClaimDirectoryAttempts(ctx context.Context, scope domain.DirectoryScope, issuers []string, limit int, lease time.Duration) ([]domain.DirectoryAttempt, error) {
	return store.claim(ctx, scope, issuers, limit, lease)
}

func (store directoryReconciliationStore) FinishDirectoryAttempt(ctx context.Context, attempt domain.DirectoryAttempt, verdict domain.DirectoryVerdict, refresh, stale, expiry time.Duration) (bool, error) {
	return store.finish(ctx, attempt, verdict, refresh, stale, expiry)
}

func TestDirectoryReconcilerRecoversAndDiscardsTimedOutObservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		scope := domain.DirectoryScope{RegistrationID: "registration", Provider: "google_workspace", TenantID: "tenant"}
		issuers := []string{"https://accounts.google.com"}
		outage := errors.New("fixture store unavailable")
		expiryCalls, claimCalls := 0, 0
		type outcome struct {
			token   string
			verdict domain.DirectoryVerdict
		}
		committed := make(chan outcome, 3)
		assertDeadline := func(callCtx context.Context, timeout time.Duration) {
			t.Helper()
			deadline, ok := callCtx.Deadline()
			if remaining := time.Until(deadline); !ok || remaining != timeout {
				t.Errorf("expected %v deadline, got %v (set=%t)", timeout, remaining, ok)
			}
		}
		reconciler := DirectoryReconciler{
			Issuers: issuers, Refresh: time.Minute, Stale: 2 * time.Minute, Expiry: 3 * time.Minute,
			Provider: directoryReconciliationProvider{scope: scope, observe: func(callCtx context.Context, attempt domain.DirectoryAttempt) domain.DirectoryObservation {
				assertDeadline(callCtx, directoryAPITimeout)
				if attempt.Token == "timed-out" {
					<-callCtx.Done()
				}
				return domain.DirectoryObservation{Verdict: domain.DirectoryPresent}
			}},
			Store: directoryReconciliationStore{
				expire: func(callCtx context.Context, gotScope domain.DirectoryScope, limit int) error {
					assertDeadline(callCtx, directoryDBTimeout)
					if gotScope != scope || limit != directoryExpiryPage {
						t.Errorf("unexpected expiry scope or page: %+v, %d", gotScope, limit)
					}
					expiryCalls++
					if expiryCalls == 1 {
						return outage
					}
					return nil
				},
				claim: func(callCtx context.Context, gotScope domain.DirectoryScope, gotIssuers []string, limit int, lease time.Duration) ([]domain.DirectoryAttempt, error) {
					assertDeadline(callCtx, directoryDBTimeout)
					if gotScope != scope || !slices.Equal(gotIssuers, issuers) || limit != directoryWorkers || lease != directoryLease {
						t.Errorf("unexpected claim scope, issuers, limit or lease: %+v %v %d %v", gotScope, gotIssuers, limit, lease)
					}
					claimCalls++
					switch claimCalls {
					case 1:
						return nil, outage
					case 2:
						return []domain.DirectoryAttempt{{Token: "timed-out"}, {Token: "confirmed"}, {Token: "commit-fails"}}, nil
					default:
						cancel()
						return nil, nil
					}
				},
				finish: func(callCtx context.Context, attempt domain.DirectoryAttempt, verdict domain.DirectoryVerdict, refresh, stale, expiry time.Duration) (bool, error) {
					assertDeadline(callCtx, directoryDBTimeout)
					if refresh != time.Minute || stale != 2*time.Minute || expiry != 3*time.Minute {
						t.Errorf("unexpected evidence durations: %v %v %v", refresh, stale, expiry)
					}
					committed <- outcome{token: attempt.Token, verdict: verdict}
					if attempt.Token == "commit-fails" {
						return false, outage
					}
					return attempt.Token == "timed-out", nil
				},
			},
		}
		reconciler.Run(ctx)
		close(committed)
		want := map[string]domain.DirectoryVerdict{"timed-out": domain.DirectoryUnknown, "confirmed": domain.DirectoryPresent, "commit-fails": domain.DirectoryPresent}
		for result := range committed {
			if verdict, ok := want[result.token]; !ok || result.verdict != verdict {
				t.Errorf("unexpected evidence commit: %+v", result)
			}
			delete(want, result.token)
		}
		if claimCalls != 3 || expiryCalls != 3 || len(want) != 0 {
			t.Fatalf("unexpected reconciliation: claims=%d expiry=%d missing commits=%v", claimCalls, expiryCalls, want)
		}
	})
}

func TestDirectoryReconcilerShutdownDoesNotCommitCanceledObservation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reconciler := DirectoryReconciler{
		Provider: directoryReconciliationProvider{observe: func(context.Context, domain.DirectoryAttempt) domain.DirectoryObservation {
			cancel()
			return domain.DirectoryObservation{Verdict: domain.DirectoryPresent}
		}},
		Store: directoryReconciliationStore{
			expire: func(context.Context, domain.DirectoryScope, int) error { return nil },
			claim: func(context.Context, domain.DirectoryScope, []string, int, time.Duration) ([]domain.DirectoryAttempt, error) {
				return []domain.DirectoryAttempt{{Token: "canceled"}}, nil
			},
			finish: func(context.Context, domain.DirectoryAttempt, domain.DirectoryVerdict, time.Duration, time.Duration, time.Duration) (bool, error) {
				t.Error("canceled observation reached the evidence store")
				return false, nil
			},
		},
	}
	reconciler.Run(ctx)
	if ctx.Err() != context.Canceled {
		t.Fatal("reconciler exited without observing shutdown")
	}
}

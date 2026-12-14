package service

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type DirectoryProvider interface {
	Scope() domain.DirectoryScope
	Observe(context.Context, domain.DirectoryAttempt) domain.DirectoryObservation
}

type DirectoryReconciliationStore interface {
	ClaimDirectoryAttempts(context.Context, domain.DirectoryScope, []string, int, time.Duration) ([]domain.DirectoryAttempt, error)
	FinishDirectoryAttempt(context.Context, domain.DirectoryAttempt, domain.DirectoryVerdict, time.Duration, time.Duration, time.Duration) (bool, error)
	ExpireDirectoryEvidence(context.Context, domain.DirectoryScope, int) error
}

type DirectoryReconciler struct {
	Provider               DirectoryProvider
	Store                  DirectoryReconciliationStore
	Issuers                []string
	Refresh, Stale, Expiry time.Duration
}

const (
	directoryPoll       = 5 * time.Second
	directoryLease      = 45 * time.Second
	directoryAPITimeout = 18 * time.Second
	directoryDBTimeout  = 4 * time.Second
	directoryWorkers    = 4
	directoryExpiryPage = 64
)

func (reconciler DirectoryReconciler) Run(ctx context.Context) {
	ticker := time.NewTicker(directoryPoll)
	defer ticker.Stop()
	for ctx.Err() == nil {
		reconciler.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (reconciler DirectoryReconciler) reconcile(ctx context.Context) {
	scope := reconciler.Provider.Scope()
	expiryCtx, cancelExpiry := context.WithTimeout(ctx, directoryDBTimeout)
	expiryErr := reconciler.Store.ExpireDirectoryEvidence(expiryCtx, scope, directoryExpiryPage)
	cancelExpiry()
	if expiryErr != nil && ctx.Err() == nil {
		slog.Warn("directory reconciliation", "stage", "expire", "result", "store_failure")
	}
	claimCtx, cancelClaim := context.WithTimeout(ctx, directoryDBTimeout)
	attempts, err := reconciler.Store.ClaimDirectoryAttempts(claimCtx, scope, reconciler.Issuers, directoryWorkers, directoryLease)
	cancelClaim()
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("directory reconciliation", "stage", "claim", "result", "store_failure")
		}
		return
	}
	var workers sync.WaitGroup
	for _, attempt := range attempts {
		workers.Go(func() { reconciler.observe(ctx, attempt) })
	}
	workers.Wait()
}

func (reconciler DirectoryReconciler) observe(ctx context.Context, attempt domain.DirectoryAttempt) {
	apiCtx, cancelAPI := context.WithTimeout(ctx, directoryAPITimeout)
	result := reconciler.Provider.Observe(apiCtx, attempt)
	if apiCtx.Err() != nil {
		result = domain.DirectoryObservation{Verdict: domain.DirectoryUnknown, Reason: domain.DirectoryAPIFailure}
	}
	cancelAPI()
	if ctx.Err() != nil {
		return
	}
	commitCtx, cancelCommit := context.WithTimeout(ctx, directoryDBTimeout)
	defer cancelCommit()
	stale, err := reconciler.Store.FinishDirectoryAttempt(commitCtx, attempt, result.Verdict, reconciler.Refresh, reconciler.Stale, reconciler.Expiry)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		slog.Warn("directory reconciliation", "stage", "commit", "result", "store_failure")
	} else if result.Verdict == domain.DirectoryUnknown {
		slog.Warn("directory reconciliation", "result", "unknown", "reason", result.Reason, "stale_evidence", stale)
	}
}

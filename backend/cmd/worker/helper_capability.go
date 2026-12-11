package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

const helperOwnershipAllowance = 90 * time.Second

type helperCapability struct {
	token string
	limit helperRequestLimit
}

type helperSession struct {
	apiURL, tokenPath, executionJobID, podUID string
	role                                      domain.WorkspaceHelperRole
	capability                                helperCapability
	recoveryStarted                           time.Time
}

func (session *helperSession) exchange(ctx context.Context, limit helperRequestLimit) (helperCapability, error) {
	projectedToken, err := os.ReadFile(session.tokenPath)
	if err != nil || strings.TrimSpace(string(projectedToken)) == "" {
		return helperCapability{}, errors.New("helper workload identity is unavailable")
	}
	return exchangeHelperCapability(ctx, session.apiURL, strings.TrimSpace(string(projectedToken)), session.executionJobID, session.podUID, session.role, limit)
}

func runWithHelperCapability(ctx context.Context, session *helperSession, operation string, run func(helperCapability) error) error {
	_, err := withHelperCapability(ctx, session, operation, func(capability helperCapability) (struct{}, error) {
		return struct{}{}, run(capability)
	})
	return err
}

func withHelperCapability[Result any](ctx context.Context, session *helperSession, operation string, run func(helperCapability) (Result, error)) (Result, error) {
	var result Result
	var last error
	attempts := 0
	var limit helperRequestLimit
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 4*time.Second) {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if observation, ok := ctx.Value(helperDiagnosticKey{}).(*helperObservation); ok && attempts > 0 {
			observation.ownershipRetries++
		}
		if session.capability.token == "" {
			session.capability, last = session.exchange(ctx, limit)
		}
		attempts++
		if last == nil {
			capability := session.capability
			capability.limit = capability.limit.earlier(limit.deadline, limit.reason)
			if !capability.limit.deadline.IsZero() && !time.Now().Before(capability.limit.deadline) {
				return result, &helperRetryError{operation: operation, stop: capability.limit.reason, cause: context.DeadlineExceeded}
			}
			result, last = run(capability)
		}
		if !errors.Is(last, errLeaseTransition) {
			if last == nil {
				recordHelperRecovery(ctx, attempts)
			}
			return result, last
		}
		session.capability = helperCapability{}
		if session.recoveryStarted.IsZero() {
			session.recoveryStarted = time.Now()
		}
		limit = helperRequestLimit{session.recoveryStarted.Add(helperOwnershipAllowance), "ownership recovery budget"}
		if deadline, ok := ctx.Deadline(); ok {
			limit = limit.earlier(deadline, "operation deadline")
		}
		wait := helperJitter(delay)
		var failure *helperRequestError
		if errors.As(last, &failure) {
			wait = max(wait, time.Until(failure.retryAfter))
		}
		if wait >= time.Until(limit.deadline) {
			if failure != nil && !failure.retryAfter.IsZero() && !failure.retryAfter.Before(limit.deadline) {
				limit.reason = "Retry-After exceeds " + limit.reason
			}
			return result, &helperRetryError{operation, attempts, time.Since(session.recoveryStarted).Round(time.Millisecond), limit.reason, last, context.DeadlineExceeded}
		}
		if waitErr := waitForHelperRetry(ctx, wait); waitErr != nil {
			return result, &helperRetryError{operation, attempts, time.Since(session.recoveryStarted).Round(time.Millisecond), "context ended", last, waitErr}
		}
		last = nil
	}
}

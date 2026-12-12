package main

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
)

type helperDiagnosticKey struct{}

type helperObservation struct {
	recovered        bool
	warning          bool
	httpRetries      int
	ownershipRetries int
}

func recordHelperRecovery(ctx context.Context, attempts int) {
	if observation, ok := ctx.Value(helperDiagnosticKey{}).(*helperObservation); ok && attempts > 1 {
		observation.recovered = true
	}
}

func helperRetryExhausted(err error) bool {
	var retryErr *helperRetryError
	if !errors.As(err, &retryErr) || retryErr.last == nil || errors.Is(retryErr.cause, context.Canceled) {
		return false
	}
	var failure *helperRequestError
	if !errors.Is(retryErr.last, errLeaseTransition) && (!errors.As(retryErr.last, &failure) || !failure.transient) {
		return false
	}
	switch retryErr.stop {
	case "elapsed budget", "operation deadline", "capability expiration", "attempt limit", "Retry-After exceeds budget", "ownership recovery budget", "Retry-After exceeds ownership recovery budget", "Retry-After exceeds operation deadline":
		return true
	default:
		return false
	}
}

func writeHelperDiagnostic(path, marker string) {
	if marker != "" {
		if writeErr := os.WriteFile(path, []byte(marker), 0o644); writeErr != nil {
			log.Print("WARN could not write helper termination diagnostic")
		}
	}
}

func observeHelperCommand(ctx context.Context, role domain.WorkspaceHelperRole, operation string, run func(context.Context) error) (*helperObservation, error) {
	observation := &helperObservation{}
	started := time.Now()
	err := run(context.WithValue(ctx, helperDiagnosticKey{}, observation))
	logHelperOperation(role, operation, os.Getenv(workspaceHelperExecutionJobID), os.Getenv(workspaceHelperPodUID), started, *observation, err)
	return observation, err
}

func logHelperOperation(role domain.WorkspaceHelperRole, operation, jobID, podUID string, started time.Time, observation helperObservation, err error) {
	level, outcome, reason := "INFO", "success", ""
	switch {
	case helperRetryExhausted(err):
		level, outcome, reason = "WARN", "failed", "retry_exhausted"
	case errors.Is(err, context.Canceled):
		outcome = "canceled"
	case err != nil:
		level, outcome, reason = "ERROR", "failed", "operation_failed"
	case observation.warning:
		level, outcome, reason = "WARN", "degraded", "best_effort_failure"
	case observation.recovered:
		outcome = "recovered"
	}
	observability.LogExecutionLifecycle(level, "helper_operation_finished", "trusted_helper",
		observability.LifecycleValue("execution_job_id", jobID), observability.LifecycleValue("k8s_pod_uid", podUID),
		observability.LifecycleValue("helper_role", string(role)), observability.LifecycleValue("operation", operation),
		observability.LifecycleValue("outcome", outcome), observability.LifecycleValue("reason", reason),
		observability.LifecycleNumber("http_retries", int64(observation.httpRetries)), observability.LifecycleNumber("ownership_retries", int64(observation.ownershipRetries)),
		observability.LifecycleNumber("duration_ms", time.Since(started).Milliseconds()),
	)
}

func runObservedHelper(ctx context.Context, path string, role domain.WorkspaceHelperRole, operation string, run func(context.Context) error) error {
	observation, err := observeHelperCommand(ctx, role, operation, run)
	switch {
	case helperRetryExhausted(err):
		writeHelperDiagnostic(path, workspace.HelperRetryExhausted)
	case err == nil && observation.warning:
		writeHelperDiagnostic(path, workspace.HelperCacheWarning)
	case err == nil && observation.recovered:
		writeHelperDiagnostic(path, workspace.HelperRecovered)
	}
	return err
}

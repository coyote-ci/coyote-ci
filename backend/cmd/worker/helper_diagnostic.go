package main

import (
	"context"
	"errors"
	"log"
	"os"

	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
)

type helperDiagnosticKey struct{}

type helperObservation struct {
	recovered bool
	warning   bool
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

func runObservedHelper(ctx context.Context, path string, run func(context.Context) error) error {
	observation := &helperObservation{}
	err := run(context.WithValue(ctx, helperDiagnosticKey{}, observation))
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

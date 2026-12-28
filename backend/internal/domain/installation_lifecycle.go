package domain

import (
	"context"
	"time"
)

type InstallationIntent string

const (
	InstallationIntentNormal   InstallationIntent = "normal"
	InstallationIntentRecovery InstallationIntent = "recovery"
)

type InstallationLifecycle struct {
	Epoch       int64
	Intent      InstallationIntent
	CompletedAt *time.Time
	ArmedEpoch  *int64
}

type InstallationLifecycleMode string

const (
	InstallationLifecycleLegacy  InstallationLifecycleMode = "legacy"
	InstallationLifecycleManaged InstallationLifecycleMode = "managed"
)

type InstallationLifecyclePolicy struct {
	Mode   InstallationLifecycleMode
	Epoch  int64
	Intent InstallationIntent
}

type InstallationLifecycleState string

const (
	InstallationLegacy       InstallationLifecycleState = "legacy"
	InstallationUnclassified InstallationLifecycleState = "unclassified"
	InstallationCommissioned InstallationLifecycleState = "commissioned"
	InstallationInitialized  InstallationLifecycleState = "initialized"
	InstallationRecovering   InstallationLifecycleState = "recovering"
	InstallationBlocked      InstallationLifecycleState = "blocked"
)

func ResolveInstallationLifecycle(policy InstallationLifecyclePolicy, record InstallationLifecycle, readErr error) InstallationLifecycleState {
	if policy.Mode == InstallationLifecycleLegacy {
		return InstallationLegacy
	}
	if policy.Mode != InstallationLifecycleManaged || readErr != nil || policy.Epoch <= 0 ||
		(policy.Intent != InstallationIntentNormal && policy.Intent != InstallationIntentRecovery) {
		return InstallationBlocked
	}
	if record == (InstallationLifecycle{}) {
		return InstallationUnclassified
	}
	if record.Epoch != policy.Epoch || record.Intent != policy.Intent ||
		(record.CompletedAt != nil && record.CompletedAt.IsZero()) {
		return InstallationBlocked
	}
	if record.Intent == InstallationIntentRecovery {
		if record.CompletedAt == nil {
			return InstallationBlocked
		}
		return InstallationRecovering
	}
	if record.CompletedAt == nil {
		return InstallationCommissioned
	}
	return InstallationInitialized
}

type NativeAuthLifecycle struct {
	Policy InstallationLifecyclePolicy
	State  InstallationLifecycleState
}

type nativeAuthLifecycleKey struct{}

func WithNativeAuthLifecycle(ctx context.Context, lifecycle NativeAuthLifecycle) context.Context {
	return context.WithValue(ctx, nativeAuthLifecycleKey{}, lifecycle)
}

// Repository transactions must verify that the installation is unarmed before using legacy authority.
func NativeAuthLifecycleFromContext(ctx context.Context) (NativeAuthLifecycle, bool) {
	lifecycle, ok := ctx.Value(nativeAuthLifecycleKey{}).(NativeAuthLifecycle)
	return lifecycle, ok
}

func (lifecycle NativeAuthLifecycle) Allows(intent InstallationIntent) bool {
	if lifecycle.Policy.Mode != InstallationLifecycleManaged || lifecycle.Policy.Epoch <= 0 || lifecycle.Policy.Intent != intent {
		return false
	}
	return (intent == InstallationIntentNormal && lifecycle.State == InstallationInitialized) ||
		(intent == InstallationIntentRecovery && lifecycle.State == InstallationRecovering)
}

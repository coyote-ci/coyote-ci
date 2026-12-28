package domain

import "time"

type InstallationIntent string

const (
	InstallationIntentNormal   InstallationIntent = "normal"
	InstallationIntentRecovery InstallationIntent = "recovery"
)

type InstallationLifecycle struct {
	Epoch       int64
	Intent      InstallationIntent
	CompletedAt *time.Time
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

package domain

import (
	"errors"
	"testing"
	"time"
)

func TestResolveInstallationLifecycle(t *testing.T) {
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	zeroTime := time.Time{}
	normal := InstallationLifecyclePolicy{Mode: InstallationLifecycleManaged, Epoch: 7, Intent: InstallationIntentNormal}
	recovery := InstallationLifecyclePolicy{Mode: InstallationLifecycleManaged, Epoch: 7, Intent: InstallationIntentRecovery}
	commissioned := InstallationLifecycle{Epoch: 7, Intent: InstallationIntentNormal}
	initialized := InstallationLifecycle{Epoch: 7, Intent: InstallationIntentNormal, CompletedAt: &completed}
	recovering := InstallationLifecycle{Epoch: 7, Intent: InstallationIntentRecovery, CompletedAt: &completed}
	readErr := errors.New("database unavailable")
	for _, test := range []struct {
		name   string
		policy InstallationLifecyclePolicy
		record InstallationLifecycle
		err    error
		want   InstallationLifecycleState
	}{
		{"explicit legacy ignores lifecycle storage", InstallationLifecyclePolicy{Mode: InstallationLifecycleLegacy}, recovering, readErr, InstallationLegacy},
		{"missing deployment policy", InstallationLifecyclePolicy{}, initialized, nil, InstallationBlocked},
		{"invalid deployment mode", InstallationLifecyclePolicy{Mode: "other", Epoch: 7, Intent: InstallationIntentNormal}, initialized, nil, InstallationBlocked},
		{"invalid deployment epoch", InstallationLifecyclePolicy{Mode: InstallationLifecycleManaged, Intent: InstallationIntentNormal}, commissioned, nil, InstallationBlocked},
		{"invalid deployment intent", InstallationLifecyclePolicy{Mode: InstallationLifecycleManaged, Epoch: 7}, initialized, nil, InstallationBlocked},
		{"missing classification", normal, InstallationLifecycle{}, nil, InstallationUnclassified},
		{"failed read is not missing classification", normal, InstallationLifecycle{}, readErr, InstallationBlocked},
		{"failed read overrides a populated record", normal, initialized, readErr, InstallationBlocked},
		{"commissioned", normal, commissioned, nil, InstallationCommissioned},
		{"initialized", normal, initialized, nil, InstallationInitialized},
		{"recovering", recovery, recovering, nil, InstallationRecovering},
		{"stale deployment", normal, InstallationLifecycle{Epoch: 8, Intent: InstallationIntentNormal}, nil, InstallationBlocked},
		{"future deployment", normal, InstallationLifecycle{Epoch: 6, Intent: InstallationIntentNormal}, nil, InstallationBlocked},
		{"normal deployment against recovery intent", normal, recovering, nil, InstallationBlocked},
		{"recovery deployment against normal intent", recovery, initialized, nil, InstallationBlocked},
		{"invalid persisted intent", normal, InstallationLifecycle{Epoch: 7, Intent: "other"}, nil, InstallationBlocked},
		{"partial persisted record", normal, InstallationLifecycle{Intent: InstallationIntentNormal}, nil, InstallationBlocked},
		{"invalid completion timestamp", normal, InstallationLifecycle{Epoch: 7, Intent: InstallationIntentNormal, CompletedAt: &zeroTime}, nil, InstallationBlocked},
		{"recovery without completion", recovery, InstallationLifecycle{Epoch: 7, Intent: InstallationIntentRecovery}, nil, InstallationBlocked},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ResolveInstallationLifecycle(test.policy, test.record, test.err); got != test.want {
				t.Fatalf("state = %q, want %q", got, test.want)
			}
		})
	}
}

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

func TestInstallationCommandPolicy(t *testing.T) {
	for _, scenario := range []struct {
		name, mode, configuredEpoch string
		args                        []string
		want                        domain.AuditOperation
		wantErr                     error
	}{
		{name: "status", args: []string{"status"}},
		{name: "missing command", wantErr: errInstallationUsage},
		{name: "alternate flag", args: []string{"commission", "--force", "1"}, wantErr: errInstallationUsage},
		{name: "unknown command", args: []string{"complete", "--epoch", "1"}, wantErr: errInstallationUsage},
		{name: "bad epoch", args: []string{"commission", "--epoch", "01"}, wantErr: errInstallationUsage},
		{name: "no explicit bootstrap policy", configuredEpoch: "1", args: []string{"commission", "--epoch", "1"}, wantErr: errInstallationPolicy},
		{name: "mismatch", mode: "deployment", configuredEpoch: "2", args: []string{"commission", "--epoch", "1"}, wantErr: errInstallationPolicy},
		{name: "invalid deployment epoch", mode: "deployment", configuredEpoch: "01", args: []string{"commission", "--epoch", "1"}, wantErr: errInstallationPolicy},
		{name: "commission", mode: "deployment", configuredEpoch: "1", args: []string{"commission", "--epoch", "1"}, want: domain.AuditInstallationCommission},
		{name: "adopt", mode: "application", configuredEpoch: "1", args: []string{"adopt", "--epoch", "1"}, want: domain.AuditInstallationAdopt},
		{name: "recovery", mode: "recovery", configuredEpoch: "1", args: []string{"accept-recovery", "--epoch", "1"}, want: domain.AuditInstallationAcceptRecovery},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			operation, _, err := parseInstallationCommand(scenario.args, scenario.mode, scenario.configuredEpoch)
			if operation != scenario.want || !errors.Is(err, scenario.wantErr) {
				t.Fatalf("got %q, %v; want %q, %v", operation, err, scenario.want, scenario.wantErr)
			}
		})
	}
}

func TestInstallationCommandPostgres(t *testing.T) {
	_, replica, dsn := applicationTestDatabases(t)
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("DATABASE_URL_FILE", "")
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "deployment")
	t.Setenv("COYOTE_APPLICATION_CONFIG_EPOCH", "4")
	path := filepath.Join(t.TempDir(), "recovery-descriptor")
	t.Setenv("COYOTE_LOCAL_AUTH_RECOVERY_FILE", path)
	ctx := t.Context()
	var output bytes.Buffer
	commission := []string{"commission", "--epoch", "4"}
	if err := runInstallationCommand(ctx, commission, &output); !errors.Is(err, errInstallationDescriptor) || strings.Contains(err.Error(), path) {
		t.Fatalf("descriptor error was not redacted: %v", err)
	}
	hash, err := auth.HashRecoveryPassword([]byte(testAuthRecoveryPassword))
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Appendf(nil, "administrator_id: %s\nusername: recovery\npassword_hash: '%s'\ngeneration: 1\n", uuid.New(), hash)
	if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if initErr := dispatchAuthRecoveryCommand(ctx, []string{"initialize"}, nil); initErr != nil {
		t.Fatal(initErr)
	}
	for _, scenario := range []struct {
		args []string
		want string
	}{
		{[]string{"status"}, "unclassified"},
		{commission, "commissioned"},
		{commission, "commissioned"},
	} {
		output.Reset()
		if commandErr := runInstallationCommand(ctx, scenario.args, &output); commandErr != nil || !strings.Contains(output.String(), scenario.want) ||
			!strings.Contains(output.String(), "do not control running replicas") || strings.Contains(output.String(), hash) {
			t.Fatalf("command failed or output did not describe %s: %v", scenario.want, commandErr)
		}
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_EPOCH", "5")
	users := postgres.NewUserRepository(replica)
	native, startErr := configureNativeAuthentication(ctx, config.Config{PublicURL: "https://ci.example"}, replica, users,
		service.NewUserService(users), postgres.NewOIDCLoginRepository(replica))
	if startErr != nil || native.recovery == nil || !native.disableOrdinaryOIDC {
		t.Fatalf("the staged record changed existing deployment auth: %v", startErr)
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "recovery")
	if commandErr := runInstallationCommand(ctx, []string{"accept-recovery", "--epoch", "5"}, &output); !errors.Is(commandErr, postgres.ErrInstallationConflict) {
		t.Fatalf("recorded recovery for incomplete installation: %v", commandErr)
	}
	t.Setenv("DATABASE_URL_FILE", filepath.Join(t.TempDir(), "missing-db-url"))
	if commandErr := runInstallationCommand(ctx, []string{"status"}, &output); !errors.Is(commandErr, errInstallationDatabase) {
		t.Fatalf("unexpected database error: %v", commandErr)
	}
}

func TestInstallationMigrationDowngradePostgres(t *testing.T) {
	db, _, _ := applicationTestDatabases(t)
	ctx := t.Context()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("../../db/migrations"), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, downErr := provider.DownTo(ctx, 79); downErr != nil {
		t.Fatalf("downgrade empty lifecycle: %v", downErr)
	}
	if _, upErr := provider.UpTo(ctx, 80); upErr != nil {
		t.Fatalf("reapply lifecycle: %v", upErr)
	}
	if _, insertErr := db.ExecContext(ctx, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent) VALUES (1, 'normal')`); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, downErr := provider.DownTo(ctx, 79); downErr == nil || !strings.Contains(downErr.Error(), "has recorded state") {
		t.Fatalf("downgrade did not protect recorded state: %v", downErr)
	}
	state, readErr := postgres.NewInstallationLifecycleRepository(db, nil).Status(ctx)
	if readErr != nil || state.Epoch != 1 || state.Intent != "normal" {
		t.Fatalf("state after refused downgrade: %+v, %v", state, readErr)
	}
}

func TestInstallationStatusOutput(t *testing.T) {
	completed := time.Date(2026, 12, 28, 1, 2, 3, 0, time.UTC)
	for intent, want := range map[string]string{"normal": "initialized", "recovery": "recovery_recorded"} {
		var output bytes.Buffer
		err := writeInstallationStatus(&output, postgres.InstallationLifecycle{Epoch: 5, Intent: intent, CompletedAt: &completed})
		if err != nil || !strings.Contains(output.String(), "Installation: "+want) ||
			!strings.Contains(output.String(), "Accepted epoch: 5\nCompleted at: 2026-12-28T01:02:03Z") {
			t.Fatalf("status %s: %q, %v", want, output.String(), err)
		}
	}
}

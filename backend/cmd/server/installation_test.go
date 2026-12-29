package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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
		state                       domain.InstallationLifecycleState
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
		{name: "issue setup code", mode: "application", configuredEpoch: "1", args: []string{"issue-setup-code", "--epoch", "1"}, want: domain.AuditInstallationSetupIssue},
		{name: "no issuance in recovery", mode: "recovery", configuredEpoch: "1", args: []string{"issue-setup-code", "--epoch", "1"}, wantErr: errInstallationPolicy},
		{name: "recovery", mode: "recovery", configuredEpoch: "1", args: []string{"accept-recovery", "--epoch", "1"}, want: domain.AuditInstallationAcceptRecovery},
		{name: "arm commissioned", mode: "application", configuredEpoch: "1", args: []string{"arm", "--epoch", "1", "--expect", "commissioned"}, want: domain.AuditInstallationArm, state: domain.InstallationCommissioned},
		{name: "arm initialized", mode: "application", configuredEpoch: "1", args: []string{"arm", "--epoch", "1", "--expect", "initialized"}, want: domain.AuditInstallationArm, state: domain.InstallationInitialized},
		{name: "arm recovering", mode: "recovery", configuredEpoch: "1", args: []string{"arm", "--epoch", "1", "--expect", "recovering"}, want: domain.AuditInstallationArm, state: domain.InstallationRecovering},
		{name: "arm requires expectation", args: []string{"arm", "--epoch", "1"}, wantErr: errInstallationUsage},
		{name: "arm disallows unknown state", args: []string{"arm", "--epoch", "1", "--expect", "unclassified"}, wantErr: errInstallationUsage},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			operation, _, state, err := parseInstallationCommand(scenario.args, scenario.mode, scenario.configuredEpoch)
			if operation != scenario.want || state != scenario.state || !errors.Is(err, scenario.wantErr) {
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
	t.Setenv("COYOTE_APPLICATION_CONFIG_EPOCH", "4")
	t.Setenv("AUTH_MODE", "oidc")
	arm := []string{"arm", "--epoch", "4", "--expect", "commissioned"}
	if commandErr := runInstallationCommand(ctx, arm, &output); !errors.Is(commandErr, errInstallationPolicy) {
		t.Fatalf("armed in the recovery deployment mode: %v", commandErr)
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "application")
	for _, command := range [][]string{arm, arm, {"status"}} {
		output.Reset()
		if commandErr := runInstallationCommand(ctx, command, &output); commandErr != nil || !strings.Contains(output.String(), "Enforcement: armed (epoch 4)") ||
			!strings.Contains(output.String(), "Accepted intent: normal") || strings.Contains(output.String(), "Completed at:") {
			t.Fatalf("unexpected arm status: %v, %q", commandErr, output.String())
		}
	}
	validStartup := config.Config{PublicURL: "https://ci.example", SessionSecret: "synthetic-session-secret"}
	t.Run("preflight reuses runtime validation without publishing", func(t *testing.T) {
		t.Setenv("COYOTE_EXECUTION_PROFILES_JSON", "{")
		cfg := config.Load()
		cfg.PublicURL, cfg.SessionSecret = validStartup.PublicURL, validStartup.SessionSecret
		cfg.SessionSecretFile, cfg.EmailNotificationsEnabled = "", false
		cfg.ArtifactStorageRoot = t.TempDir()
		policy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 4, Intent: domain.InstallationIntentNormal}
		completion := service.NewInstallationCompletion(func(context.Context) (*time.Time, error) { return nil, nil })
		if _, err := composeServer(ctx, cfg, replica, auth.ModeOIDC, config.ServiceAccountCredentialConfig{}, policy, completion, true); err == nil ||
			!strings.Contains(err.Error(), "execution profile catalog") {
			t.Fatalf("preflight did not reject invalid runtime settings: %v", err)
		}
		t.Setenv("COYOTE_EXECUTION_PROFILES_JSON", "")
		for range 2 {
			runtime, err := composeServer(ctx, cfg, replica, auth.ModeOIDC, config.ServiceAccountCredentialConfig{}, policy, completion, true)
			if err != nil || runtime.handler != nil || runtime.run != nil || runtime.close != nil {
				t.Fatalf("preflight must not publish or start a runtime: %v", err)
			}
		}
	})
	issue := []string{"issue-setup-code", "--epoch", "4"}
	output.Reset()
	if issueErr := runInstallationCommand(ctx, issue, failingSetupCodeOutput{}); issueErr == nil || !strings.Contains(issueErr.Error(), "--replace") {
		t.Fatal("failed delivery must advise replacement without revealing the code")
	}
	if issueErr := runInstallationCommand(ctx, issue, &output); !errors.Is(issueErr, service.ErrInstallationSetupActive) || output.Len() != 0 {
		t.Fatal("an active code must not be retrievable or overwritten")
	}
	if issueErr := runInstallationCommand(ctx, append(slices.Clone(issue), "--replace"), &output); issueErr != nil {
		t.Fatal(issueErr)
	}
	setupCode := strings.TrimSuffix(output.String(), "\n")
	if len(setupCode) != 22 || strings.ContainsAny(setupCode, "\r\n ") {
		t.Fatal("operator command did not emit exactly one opaque code")
	}
	startupEnv := []string{
		"AUTH_MODE=oidc", "DATABASE_URL=" + dsn, "COYOTE_APPLICATION_CONFIG_MODE=application",
		"COYOTE_APPLICATION_CONFIG_EPOCH=4", "COYOTE_LOCAL_AUTH_RECOVERY_FILE=" + path,
		"COYOTE_PUBLIC_URL=" + validStartup.PublicURL, "SESSION_SECRET=" + validStartup.SessionSecret,
	}
	startupChild := func(ctx context.Context) *exec.Cmd {
		args := []string{"-test.run=^TestAuthRecoveryServerDispatch$"}
		if coverage := flag.Lookup("test.gocoverdir"); coverage != nil && coverage.Value.String() != "" {
			args = append(args, "-test.gocoverdir="+coverage.Value.String())
		}
		return exec.CommandContext(ctx, os.Args[0], append(args, "--", "auth-recovery-test-child")...)
	}
	if startupErr := validateArmedNativeStartup(ctx, validStartup, replica); startupErr != nil {
		t.Fatalf("valid deployment-owned startup inputs: %v", startupErr)
	}
	stalePath := filepath.Join(t.TempDir(), "stale-descriptor")
	if writeErr := os.WriteFile(stalePath, bytes.ReplaceAll(data, []byte("generation: 1"), []byte("generation: 2")), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	for _, scenario := range []struct{ name, key, value, want string }{
		{"missing descriptor", "COYOTE_LOCAL_AUTH_RECOVERY_FILE", stalePath + ".missing", "invalid local authentication recovery descriptor"},
		{"unaccepted descriptor", "COYOTE_LOCAL_AUTH_RECOVERY_FILE", stalePath, "not initialized or does not match"},
		{"invalid public origin", "COYOTE_PUBLIC_URL", "http://ci.example", "canonical HTTPS public origin"},
		{"missing signing material", "SESSION_SECRET", "", "session secret is required"},
		{"unreadable signing file", "SESSION_SECRET_FILE", stalePath + ".missing", "failed to resolve session secret"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			childCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			child := startupChild(childCtx)
			child.Env = append(slices.Clone(startupEnv), "COYOTE_EXECUTION_PROFILES_JSON={", scenario.key+"="+scenario.value)
			logs, startErr := child.CombinedOutput()
			if startErr == nil || childCtx.Err() != nil || !bytes.Contains(logs, []byte(scenario.want)) {
				t.Fatalf("expected fail-fast startup error %q, got %v: %s", scenario.want, startErr, logs)
			}
		})
	}
	runCommissionedServer := func(t *testing.T, complete bool) {
		t.Helper()
		listener, listenErr := net.Listen("tcp4", "127.0.0.1:0")
		if listenErr != nil {
			t.Fatal(listenErr)
		}
		address := listener.Addr().String()
		if closeErr := listener.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		_, port, splitErr := net.SplitHostPort(address)
		if splitErr != nil {
			t.Fatal(splitErr)
		}
		childCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		child := startupChild(childCtx)
		child.Env = append(slices.Clone(startupEnv), "APP_PORT="+port,
			"ARTIFACT_STORAGE_ROOT="+t.TempDir(), "EMAIL_NOTIFICATIONS_ENABLED=false")
		if !complete {
			child.Env = append(child.Env, "COYOTE_EXECUTION_PROFILES_JSON={")
		}
		var logs bytes.Buffer
		var setupCookie *http.Cookie
		child.Stdout, child.Stderr = &logs, &logs
		if startErr := child.Start(); startErr != nil {
			t.Fatal(startErr)
		}
		defer func() {
			_ = child.Process.Signal(syscall.SIGTERM)
			if waitErr := child.Wait(); waitErr != nil {
				t.Errorf("server did not shut down cleanly: %v\n%s", waitErr, &logs)
			}
			if strings.Contains(logs.String(), setupCode) || (setupCookie != nil && strings.Contains(logs.String(), setupCookie.Value)) {
				t.Error("server logs contain setup credentials")
			}
		}()
		client := &http.Client{Timeout: time.Second}
		defer client.CloseIdleConnections()
		awaitStatus := func(path string, want int) {
			t.Helper()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			var status int
			for childCtx.Err() == nil {
				request, requestErr := http.NewRequestWithContext(childCtx, http.MethodGet, "http://"+address+path, nil)
				if requestErr != nil {
					t.Fatal(requestErr)
				}
				if response, requestErr := client.Do(request); requestErr == nil {
					status = response.StatusCode
					_ = response.Body.Close()
					if status == want {
						return
					}
				}
				select {
				case <-childCtx.Done():
				case <-ticker.C:
				}
			}
			t.Fatalf("%s: last status %d, want %d", path, status, want)
		}
		awaitStatus("/readyz", http.StatusOK)
		awaitStatus("/api/projects", http.StatusServiceUnavailable)
		requestSetup := func(method, requestPath, body string, cookie *http.Cookie, wantStatus int) []*http.Cookie {
			t.Helper()
			request, requestErr := http.NewRequestWithContext(childCtx, method, "http://"+address+requestPath, strings.NewReader(body))
			if requestErr != nil {
				t.Fatal(requestErr)
			}
			request.Host = "ci.example"
			request.Header.Set("Origin", validStartup.PublicURL)
			request.Header.Set("Content-Type", "application/json")
			if cookie != nil {
				request.AddCookie(cookie)
			}
			response, requestErr := client.Do(request)
			if requestErr != nil {
				t.Fatal(requestErr)
			}
			defer func() { _ = response.Body.Close() }()
			if response.StatusCode != wantStatus {
				t.Fatalf("%s %s: got %d, want %d", method, requestPath, response.StatusCode, wantStatus)
			}
			return response.Cookies()
		}
		requestSetup("GET", "/api/setup/session", "", nil, http.StatusUnauthorized)
		requestSetup("GET", "/api/setup/%73ession", "", nil, http.StatusServiceUnavailable)
		if !complete {
			return
		}
		payload := fmt.Sprintf(`{"code":%q}`, setupCode)
		cookies := requestSetup("POST", "/api/setup/session", payload, nil, http.StatusNoContent)
		if len(cookies) != 1 {
			t.Fatal("expected one setup cookie")
		}
		setupCookie = cookies[0]
		requestSetup("POST", "/api/setup/session", payload, nil, http.StatusUnauthorized)
		requestSetup("GET", "/api/setup/session", "", setupCookie, http.StatusOK)
		requestSetup("GET", "/api/setup/progress", "", setupCookie, http.StatusOK)
		requestSetup("POST", "/api/setup/storage/validate", "", setupCookie, http.StatusNoContent)
		if _, completeErr := replica.ExecContext(childCtx, `UPDATE installation_lifecycle SET completed_at = now() WHERE singleton`); completeErr != nil {
			t.Fatal(completeErr)
		}
		awaitStatus("/api/projects", http.StatusUnauthorized)
		requestSetup("GET", "/api/projects", "", setupCookie, http.StatusUnauthorized)
		requestSetup("GET", "/api/setup/session", "", setupCookie, http.StatusNotFound)
	}
	t.Run("shutdown while waiting for completion", func(t *testing.T) { runCommissionedServer(t, false) })
	t.Run("completion opens the same running server", func(t *testing.T) { runCommissionedServer(t, true) })
	output.Reset()
	if issueErr := runInstallationCommand(ctx, append(slices.Clone(issue), "--replace"), &output); !errors.Is(issueErr, service.ErrInstallationSetupUnavailable) || output.Len() != 0 {
		t.Fatal("operator command issued a code after completion")
	}
	t.Setenv("DATABASE_URL_FILE", filepath.Join(t.TempDir(), "missing-db-url"))
	if commandErr := runInstallationCommand(ctx, []string{"status"}, &output); !errors.Is(commandErr, errInstallationDatabase) {
		t.Fatalf("unexpected database error: %v", commandErr)
	}
}

type failingSetupCodeOutput struct{}

func (failingSetupCodeOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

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
	if _, upErr := provider.Up(ctx); upErr != nil {
		t.Fatalf("reapply arming migration: %v", upErr)
	}
	state, readErr := postgres.NewInstallationLifecycleRepository(db, nil).Status(ctx)
	if readErr != nil || state.Epoch != 1 || state.Intent != "normal" || state.ArmedEpoch != nil {
		t.Fatalf("state after refused downgrade: %+v, %v", state, readErr)
	}
	if _, downErr := provider.DownTo(ctx, 80); downErr != nil {
		t.Fatalf("unarmed migration 81 downgrade: %v", downErr)
	}
	if _, upErr := provider.Up(ctx); upErr != nil {
		t.Fatalf("reapply migration 81: %v", upErr)
	}
	if _, armErr := db.ExecContext(ctx, `UPDATE installation_lifecycle SET armed_epoch=accepted_epoch WHERE singleton`); armErr != nil {
		t.Fatal(armErr)
	}
	for _, statement := range []string{`UPDATE installation_lifecycle SET armed_epoch=NULL`, `DELETE FROM installation_lifecycle`} {
		if _, writeErr := db.ExecContext(ctx, statement); writeErr == nil || !strings.Contains(writeErr.Error(), "arming is permanent") {
			t.Fatalf("armed marker not protected: %v", writeErr)
		}
	}
	if _, downErr := provider.DownTo(ctx, 80); downErr == nil || !strings.Contains(downErr.Error(), "lifecycle is armed") {
		t.Fatalf("armed migration 81 downgrade was not refused: %v", downErr)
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

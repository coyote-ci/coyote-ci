package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestInstallationHandoffKeepsCompletionResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var committed atomic.Bool
	observe := func(context.Context) (*time.Time, error) {
		if committed.Load() {
			now := time.Now()
			return &now, nil
		}
		return nil, nil
	}
	entered, release, started := make(chan struct{}), make(chan struct{}), make(chan struct{})
	setup := http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		committed.Store(true)
		close(entered)
		select {
		case <-release:
			response.WriteHeader(http.StatusNoContent)
		case <-request.Context().Done():
			response.WriteHeader(http.StatusRequestTimeout)
		}
	})
	routes := &installationHTTP{completion: service.NewInstallationCompletion(observe), setup: setup}
	server := httptest.NewServer(routes)
	t.Cleanup(server.Close)
	request := func(method, path string) (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, nil)
		if err != nil {
			return 0, "", err
		}
		response, err := server.Client().Do(req)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		return response.StatusCode, string(body), err
	}
	check := func(path string, wantCode int, wantBody string) {
		t.Helper()
		code, body, err := request(http.MethodGet, path)
		if err != nil || code != wantCode || !strings.Contains(body, wantBody) {
			t.Fatalf("%s: status=%d body=%q err=%v", path, code, body, err)
		}
	}
	waitFor := func(signal <-chan struct{}) {
		t.Helper()
		select {
		case <-signal:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	check("/api/setup/status", http.StatusOK, "setup_required")
	completed := make(chan struct{})
	var completionCode int
	var completionErr error
	go func() {
		defer close(completed)
		completionCode, _, completionErr = request(http.MethodPost, "/api/setup/complete")
	}()
	waitFor(entered)
	check("/api/setup/status", http.StatusOK, "starting")
	check("/api/setup/session", http.StatusServiceUnavailable, "unavailable")
	replica := &installationHTTP{completion: service.NewInstallationCompletion(observe), setup: setup}
	probe := httptest.NewRecorder()
	replica.ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/api/setup/session", nil))
	if probe.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale replica exposed setup: %d", probe.Code)
	}
	go routes.activate(ctx, func(context.Context) (serverRuntime, error) {
		return serverRuntime{handler: http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(response, "product")
		}), run: func(ctx context.Context) {
			close(started)
			<-ctx.Done()
		}}, nil
	})
	waitFor(started)
	check("/api/setup/status", http.StatusOK, "ready")
	check("/api/setup/session", http.StatusNotFound, "404")
	check("/api/projects", http.StatusOK, "product")
	close(release)
	waitFor(completed)
	if completionErr != nil || completionCode != http.StatusNoContent {
		t.Fatalf("completion response interrupted: code=%d err=%v", completionCode, completionErr)
	}
}

func TestInstallationActivationRetriesWithoutReopeningSetup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var durableReadFails atomic.Bool
	durableReadFails.Store(true)
	completion := service.NewInstallationCompletion(func(context.Context) (*time.Time, error) {
		if durableReadFails.Load() {
			return nil, errors.New("fixture database outage")
		}
		now := time.Now()
		return &now, nil
	})
	server := &installationHTTP{completion: completion, setup: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("setup must remain closed")
	}), ping: func(context.Context) error { return errors.New("fixture database outage") }}
	checkCode := func(method, path string, want int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
		if recorder.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, path, recorder.Code, want)
		}
	}
	checkCode(http.MethodGet, "/api/setup/status", http.StatusServiceUnavailable)
	checkCode(http.MethodPost, "/api/setup/status", http.StatusMethodNotAllowed)
	checkCode(http.MethodGet, "/auth/callback/github", http.StatusServiceUnavailable)
	checkCode(http.MethodGet, "/readyz", http.StatusServiceUnavailable)
	checkCode(http.MethodGet, "/healthz", http.StatusOK)
	durableReadFails.Store(false)
	failed, allowRetry, running, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		attempts := 0
		server.activate(ctx, func(context.Context) (serverRuntime, error) {
			attempts++
			if attempts == 1 {
				close(failed)
				return serverRuntime{}, errors.New("fixture composition error")
			}
			select {
			case <-allowRetry:
			case <-ctx.Done():
				return serverRuntime{}, ctx.Err()
			}
			return serverRuntime{run: func(ctx context.Context) {
				close(running)
				<-ctx.Done()
			}}, nil
		})
	}()
	select {
	case <-failed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	checkCode(http.MethodGet, "/api/setup/session", http.StatusServiceUnavailable)
	close(allowRetry)
	select {
	case <-running:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	<-stopped
}

func TestInstallationStorageProbeDoesNotFallBack(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	for _, settings := range []artifact.StoreConfig{{Provider: "gcs", StorageRoot: root}, {Provider: "unknown", StorageRoot: root},
		{Provider: "filesystem", StorageRoot: filepath.Join(root, "missing")}} {
		if err := probeInstallationStorage(ctx, settings); err == nil {
			t.Fatalf("invalid storage config accepted: %+v", settings)
		}
	}
	if err := probeInstallationStorage(ctx, artifact.StoreConfig{Provider: "filesystem", StorageRoot: root}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("probe left files behind: %v, %v", entries, err)
	}
}

func TestInstallationStorageValidationFollowsServerTopology(t *testing.T) {
	root, revisions, cache := t.TempDir(), t.TempDir(), t.TempDir()
	validate := func(cfg config.Config, wantFailure string) string {
		t.Helper()
		fingerprint, probe, err := installationStorageValidation(cfg)
		if err != nil {
			t.Fatal(err)
		}
		probeErr := probe(t.Context())
		if wantFailure == "" {
			if probeErr != nil {
				t.Fatal(probeErr)
			}
		} else if probeErr == nil || !strings.Contains(probeErr.Error(), wantFailure) {
			t.Fatalf("expected %s probe failure, got %v", wantFailure, probeErr)
		}
		return fingerprint
	}
	cfg := config.Config{ArtifactStorageRoot: root, WorkspaceRevisionStorageStrict: true,
		WorkerCacheStorageProvider: "gcs", WorkerCacheStorageStrict: true}
	artifactOnly := validate(cfg, "")
	cfg.WorkspaceRevisionStorageRoot = revisions
	cfg.WorkerCacheGCSBucket = "worker-only-bucket"
	if got := validate(cfg, ""); got != artifactOnly {
		t.Fatal("worker-only storage changed the server validation fingerprint")
	}
	cfg.WorkspaceHelperCapabilityEnabled = true
	cfg.WorkspaceRevisionStorageRoot = ""
	validate(cfg, "workspace revisions")
	cfg.WorkspaceRevisionStorageRoot = revisions
	cfg.WorkspaceRevisionGCSBucket = "secondary-read-only-bucket"
	workspaceEnabled := validate(cfg, "")
	cfg.WorkspaceRevisionStorageRoot = t.TempDir()
	if got := validate(cfg, ""); got == workspaceEnabled || got == artifactOnly {
		t.Fatal("changing the server workspace target did not invalidate earlier validation")
	}
	cfg.WorkspaceRevisionStorageRoot = revisions
	cfg.KubernetesCacheHelperEnabled = true
	cfg.WorkerCacheGCSBucket = ""
	validate(cfg, "brokered cache")
	cfg.WorkerCacheStorageProvider, cfg.WorkerCacheStorageRoot = "filesystem", cache
	cacheEnabled := validate(cfg, "")
	cfg.WorkerCacheStorageRoot = t.TempDir()
	if got := validate(cfg, ""); got == cacheEnabled || got == workspaceEnabled {
		t.Fatal("changing the server cache target did not invalidate earlier validation")
	}
	const key = ".coyote-installation-probe"
	marker := filepath.Join(cache, key)
	if err := os.WriteFile(marker, []byte("previous probe"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.WorkerCacheStorageRoot = cache
	validate(cfg, "brokered cache")
	if stored, err := os.ReadFile(marker); err != nil || string(stored) != "previous probe" {
		t.Fatalf("preexisting probe was altered: %q, %v", stored, err)
	}
	for _, cleanRoot := range []string{root, revisions} {
		if entries, err := os.ReadDir(cleanRoot); err != nil || len(entries) != 0 {
			t.Fatalf("probe left files behind: %v, %v", entries, err)
		}
	}
}

type setupDeadlineWriter struct {
	http.ResponseWriter
	deadlines chan<- time.Time
}

func (writer setupDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	writer.deadlines <- deadline
	return http.NewResponseController(writer.ResponseWriter).SetReadDeadline(time.Now().Add(50 * time.Millisecond))
}

func TestInstallationBodyDeadlineDoesNotAffectProductUploads(t *testing.T) {
	setup, err := handler.NewInstallationSetupHandler(nil, "https://ci.example")
	if err != nil {
		t.Fatal(err)
	}
	completion := service.NewInstallationCompletion(func(context.Context) (*time.Time, error) { return nil, nil })
	routes := &installationHTTP{completion: completion, setup: setup}
	deadlines := make(chan time.Time, 2)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		routes.ServeHTTP(setupDeadlineWriter{ResponseWriter: response, deadlines: deadlines}, request)
	}))
	t.Cleanup(server.Close)
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err = conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(conn, "POST /api/setup/session HTTP/1.1\r\nHost: ci.example\r\nOrigin: https://ci.example\r\nContent-Type: application/json\r\nContent-Length: 40\r\n\r\n{\"code\":"); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("setup did not return after a stalled body: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("stalled body returned %d", response.StatusCode)
	}
	select {
	case deadline := <-deadlines:
		if remaining := time.Until(deadline); remaining < 7*time.Second || remaining > 10*time.Second {
			t.Fatalf("unexpected setup read budget: %s", remaining)
		}
	default:
		t.Fatal("setup request did not install a read deadline")
	}
	unsupported := httptest.NewRecorder()
	routes.ServeHTTP(unsupported, httptest.NewRequest(http.MethodPost, "/api/setup/session", strings.NewReader("{}")))
	if unsupported.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable deadline did not fail closed: %d", unsupported.Code)
	}
	routes.active.Store(&serverRuntime{handler: http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if copied, copyErr := io.Copy(response, request.Body); copyErr != nil || copied != 7 {
			t.Errorf("product upload was interrupted: bytes=%d err=%v", copied, copyErr)
		}
	})})
	response, err = server.Client().Post(server.URL+"/api/artifacts/upload", "application/octet-stream", strings.NewReader("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(body) != "fixture" || len(deadlines) != 0 {
		t.Fatalf("product body=%q err=%v setup deadlines=%d", body, err, len(deadlines))
	}
}

func TestInstallationDirectoryPreflightUsesVerifiedPin(t *testing.T) {
	ctx := t.Context()
	t.Setenv("COYOTE_DIRECTORY_ENABLED", "false")
	if err := validateInstallationDirectory(ctx, domain.OIDCRegistrationPin{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COYOTE_DIRECTORY_ENABLED", "true")
	t.Setenv("COYOTE_DIRECTORY_GOOGLE_SERVICE_ACCOUNT", "fixture@project.iam.gserviceaccount.com")
	t.Setenv("COYOTE_DIRECTORY_GOOGLE_DELEGATED_ADMIN", "admin@example.com")
	t.Setenv("COYOTE_DIRECTORY_REGISTRATION_ID", "workspace")
	for _, pin := range []domain.OIDCRegistrationPin{{RegistrationID: "github"}, {RegistrationID: "workspace"}} {
		if err := validateInstallationDirectory(ctx, pin); err == nil {
			t.Fatalf("unexpectedly accepted pin %v", pin)
		}
	}
	pin := domain.OIDCRegistrationPin{RegistrationID: "workspace", Issuer: "https://accounts.google.com",
		HostedDomain: "example.com", DirectoryTenant: "C01234567"}
	credentials := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentials)
	if err := validateInstallationDirectory(ctx, pin); err == nil {
		t.Fatal("unexpectedly accepted missing deployment credentials")
	}
	if err := os.WriteFile(credentials, []byte(`{"type":"authorized_user","client_id":"fixture","client_secret":"fixture","refresh_token":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateInstallationDirectory(ctx, pin); err != nil {
		t.Fatal(err)
	}
}

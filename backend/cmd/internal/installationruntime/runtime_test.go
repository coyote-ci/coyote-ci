package installationruntime

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestInstallationServerPolicy(t *testing.T) {
	epoch, completedAt := int64(7), time.Now()
	commissioned := domain.InstallationLifecycle{Epoch: 7, Intent: "normal", ArmedEpoch: &epoch}
	initialized := commissioned
	initialized.CompletedAt = &completedAt
	recovering := initialized
	recovering.Intent, recovering.Epoch = "recovery", 8
	for _, scenario := range []struct {
		name, mode, epoch string
		authMode          auth.Mode
		record            domain.InstallationLifecycle
		want              domain.InstallationLifecycleState
	}{
		{"legacy", "", "", auth.ModeHeader, domain.InstallationLifecycle{}, domain.InstallationLegacy},
		{"commissioned", "application", "7", auth.ModeOIDC, commissioned, domain.InstallationCommissioned},
		{"initialized without changing policy", "application", "7", auth.ModeOIDC, initialized, domain.InstallationInitialized},
		{"recovery", "recovery", "8", auth.ModeOIDC, recovering, domain.InstallationRecovering},
		{"legacy auth", "application", "7", auth.ModeDisabled, commissioned, domain.InstallationBlocked},
		{"stale epoch", "application", "6", auth.ModeOIDC, initialized, domain.InstallationBlocked},
		{"stale intent", "application", "8", auth.ModeOIDC, recovering, domain.InstallationBlocked},
		{"deployment is not recovery", "deployment", "8", auth.ModeOIDC, recovering, domain.InstallationBlocked},
		{"no epoch", "application", "", auth.ModeOIDC, commissioned, domain.InstallationBlocked},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			policy, err := ServerPolicy(scenario.record, scenario.authMode, scenario.mode, scenario.epoch)
			if scenario.want == domain.InstallationBlocked {
				if !errors.Is(err, ErrPolicy) {
					t.Fatalf("wanted startup failure, got %+v, %v", policy, err)
				}
			} else if err != nil || domain.ResolveInstallationLifecycle(policy, scenario.record, nil) != scenario.want {
				t.Fatalf("startup policy %+v, %v, want %s", policy, err, scenario.want)
			}
		})
	}
}

func TestInstallationCompletionUsesArmedRecordAndLatches(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()
	read := postgres.NewInstallationLifecycleRepository(db, nil).RuntimeStatus
	if Completion(ctx, read, domain.InstallationLifecycle{Epoch: 7}) != nil {
		t.Fatal("an unarmed classification must not enable gating")
	}
	const query = "SELECT accepted_epoch, accepted_intent, completed_at, armed_epoch FROM installation_lifecycle"
	mock.ExpectQuery(query).WillReturnError(errors.New("unavailable"))
	epoch := int64(7)
	completion := Completion(ctx, read, domain.InstallationLifecycle{Epoch: 7, ArmedEpoch: &epoch})
	if completion.Confirmed() {
		t.Fatal("read failure opened completion gate")
	}
	for _, row := range []struct {
		armedEpoch   int64
		completedAt  any
		wantComplete bool
	}{{6, time.Now(), false}, {7, nil, false}, {7, time.Now(), true}} {
		mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"epoch", "intent", "completed_at", "armed_epoch"}).AddRow(8, "recovery", row.completedAt, row.armedEpoch))
		if complete := completion.Check(ctx); complete != row.wantComplete {
			t.Fatalf("completion = %t, want %t", complete, row.wantComplete)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if !completion.Check(ctx) {
		t.Fatal("completed runtime did not retain the latch")
	}
	if mockErr := mock.ExpectationsWereMet(); mockErr != nil {
		t.Fatal(mockErr)
	}
}

func TestInstallationWaitServesOnlyProbes(t *testing.T) {
	var databaseReady atomic.Bool
	var installed atomic.Bool
	handler := probeHandler(func(context.Context) error {
		if !databaseReady.Load() {
			return errors.New("unavailable")
		}
		return nil
	}, []string{"/healthz", "/readyz"})
	for _, check := range []struct {
		method, path string
		status       int
	}{{"GET", "/healthz", 200}, {"HEAD", "/readyz", 503}, {"POST", "/healthz", 503}, {"GET", "/%68ealthz", 503}, {"GET", "/api/projects", 503}} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(check.method, check.path, nil))
		if response.Code != check.status || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: %d", check.method, check.path, response.Code)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if waitErr := Wait(t.Context(), service.NewInstallationCompletion(nil), listener.Addr().String(), nil); waitErr == nil {
		t.Fatal("expected port collision to fail startup")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	completion := service.NewInstallationCompletion(func(context.Context) (*time.Time, error) {
		if !installed.Load() {
			return nil, nil
		}
		completedAt := time.Now()
		return &completedAt, nil
	})
	served := make(chan error, 1)
	go func() { served <- waitWithProbes(ctx, completion, listener, handler) }()
	databaseReady.Store(true)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || completion.Confirmed() {
		t.Fatalf("commissioned probe status=%d, completed=%v", response.StatusCode, completion.Confirmed())
	}
	installed.Store(true)
	if waitErr := <-served; waitErr != nil || !completion.Confirmed() {
		t.Fatalf("completion did not release probe-only startup: %v", waitErr)
	}
	if waitErr := Wait(ctx, completion, "", nil); waitErr != nil {
		t.Fatal(waitErr)
	}
	cancel()
	if waitErr := Wait(ctx, service.NewInstallationCompletion(nil), "", nil); !errors.Is(waitErr, context.Canceled) {
		t.Fatalf("probe-less worker did not cancel: %v", waitErr)
	}
}

func TestInstallationWaitPropagatesListenerFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := listener.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	completion := service.NewInstallationCompletion(nil)
	if waitErr := waitWithProbes(ctx, completion, listener, http.NotFoundHandler()); !errors.Is(waitErr, net.ErrClosed) || ctx.Err() != nil {
		t.Fatalf("expected listener failure before timeout, got %v (context: %v)", waitErr, ctx.Err())
	}
}

func TestInstallationStartupDispatch(t *testing.T) {
	const path = "/api/setup/session"
	route := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) { response.WriteHeader(http.StatusNoContent) })
	for _, row := range []struct {
		path  string
		route http.Handler
		want  int
	}{
		{path, route, http.StatusNoContent},
		{path, nil, http.StatusServiceUnavailable},
		{"/api/setup/%73ession", route, http.StatusServiceUnavailable},
		{path + "/", route, http.StatusServiceUnavailable},
		{"/readyz", route, http.StatusOK},
		{"/api/projects", route, http.StatusServiceUnavailable},
	} {
		handler := startupHandler(func(context.Context) error { return nil }, []string{"/readyz"}, path, row.route)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, row.path, nil))
		if response.Code != row.want {
			t.Fatalf("path %s returned %d, want %d", row.path, response.Code, row.want)
		}
	}
}

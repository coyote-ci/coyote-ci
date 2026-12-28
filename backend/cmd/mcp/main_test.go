package main

import (
	"context"
	"database/sql"
	"errors"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	coyotemcp "github.com/coyote-ci/coyote-ci/backend/internal/mcp"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	platformdb "github.com/coyote-ci/coyote-ci/backend/internal/platform/db"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestValidateAuthMode(t *testing.T) {
	tests := []struct {
		name    string
		mode    auth.Mode
		config  coyotemcp.Config
		wantErr bool
	}{
		{name: "disabled mode requires opt in", mode: auth.ModeDisabled, config: testMCPConfig(), wantErr: true},
		{name: "disabled mode explicitly allowed on loopback", mode: auth.ModeDisabled, config: coyotemcp.Config{ListenAddr: "127.0.0.1:8081", AllowDisabledAuth: true}},
		{name: "disabled mode rejects external listener", mode: auth.ModeDisabled, config: coyotemcp.Config{ListenAddr: "0.0.0.0:8081", AllowDisabledAuth: true}, wantErr: true},
		{name: "header mode", mode: auth.ModeHeader, config: testMCPConfig()},
		{name: "oidc mode", mode: auth.ModeOIDC, config: testMCPConfig()},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateAuthMode(testCase.mode, testCase.config)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("validate auth mode error=%v", err)
			}
		})
	}
}

func TestRunRejectsDisabledAuthBeforeOpeningDatabase(t *testing.T) {
	openCalled := false
	runErr := run(context.Background(), config.Config{AuthMode: string(auth.ModeDisabled)}, testMCPConfig(), nil, func(string, platformdb.PoolConfig) (*sql.DB, error) {
		openCalled = true
		return nil, nil
	}, func(*nethttp.Server) error {
		return nil
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "MCP_ALLOW_DISABLED_AUTH") {
		t.Fatalf("run error=%v", runErr)
	}
	if openCalled {
		t.Fatal("database opener should not run when auth is disabled")
	}
}

func TestRunReportsDatabaseConfigurationFailure(t *testing.T) {
	runErr := run(context.Background(), config.Config{
		AuthMode:        string(auth.ModeOIDC),
		DatabaseURLFile: "/does/not/exist",
	}, testMCPConfig(), nil, func(string, platformdb.PoolConfig) (*sql.DB, error) {
		t.Fatal("database opener should not be called")
		return nil, nil
	}, func(*nethttp.Server) error {
		return nil
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "failed to resolve database configuration") {
		t.Fatalf("run error=%v", runErr)
	}
}

func TestRunWiresHealthServerAndShutsDown(t *testing.T) {
	db, mock, mockErr := sqlmock.New()
	if mockErr != nil {
		t.Fatalf("new mock database: %v", mockErr)
	}
	mock.ExpectClose()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	appConfig := config.Config{
		AuthMode:          string(auth.ModeOIDC),
		DatabaseURLValue:  "postgres://coyote:secret@db/coyote_ci?sslmode=disable",
		DBMaxOpenConns:    2,
		DBMaxIdleConns:    1,
		DBConnMaxLifetime: time.Minute,
		DBConnMaxIdleTime: time.Minute,
	}
	runErr := run(ctx, appConfig, testMCPConfig(), nil, func(databaseURL string, pool platformdb.PoolConfig) (*sql.DB, error) {
		if databaseURL != appConfig.DatabaseURLValue {
			t.Fatalf("database URL=%q", databaseURL)
		}
		if pool.MaxOpenConns != 2 || pool.MaxIdleConns != 1 {
			t.Fatalf("database pool=%+v", pool)
		}
		return db, nil
	}, func(server *nethttp.Server) error {
		request := httptest.NewRequest(nethttp.MethodGet, coyotemcp.HealthPath, nil)
		response := httptest.NewRecorder()
		server.Handler.ServeHTTP(response, request)
		if response.Code != nethttp.StatusOK || response.Body.String() != "ok" {
			t.Fatalf("health status=%d body=%q", response.Code, response.Body.String())
		}
		return nethttp.ErrServerClosed
	})
	if runErr != nil {
		t.Fatalf("run: %v", runErr)
	}
	if expectationsErr := mock.ExpectationsWereMet(); expectationsErr != nil {
		t.Fatalf("database expectations: %v", expectationsErr)
	}
}

func TestRunReturnsDatabaseOpenFailure(t *testing.T) {
	wantErr := errors.New("database unavailable")
	runErr := run(context.Background(), config.Config{
		AuthMode:         string(auth.ModeOIDC),
		DatabaseURLValue: "postgres://coyote:secret@db/coyote_ci?sslmode=disable",
	}, testMCPConfig(), nil, func(string, platformdb.PoolConfig) (*sql.DB, error) {
		return nil, wantErr
	}, func(*nethttp.Server) error {
		return nil
	})
	if !errors.Is(runErr, wantErr) {
		t.Fatalf("run error=%v", runErr)
	}
}

func TestInstallationMCPAccess(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectClose()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var installed atomic.Bool
	completedAt := time.Now()
	completion := service.NewInstallationCompletion(func(context.Context) (*time.Time, error) {
		if installed.Load() {
			return &completedAt, nil
		}
		return nil, nil
	})
	cfg := config.Config{AuthMode: string(auth.ModeOIDC), DatabaseURLValue: "postgres://fixture@db/coyote_ci?sslmode=disable"}
	runErr := run(ctx, cfg, testMCPConfig(), completion, func(string, platformdb.PoolConfig) (*sql.DB, error) {
		return db, nil
	}, func(server *nethttp.Server) error {
		check := func(method, path, bearer string, want int) {
			t.Helper()
			req := httptest.NewRequest(method, path, nil)
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			response := httptest.NewRecorder()
			server.Handler.ServeHTTP(response, req)
			if response.Code != want {
				t.Errorf("%s %s: got %d, want %d", method, path, response.Code, want)
			}
		}
		check("GET", coyotemcp.HealthPath, "", nethttp.StatusOK)
		check("POST", coyotemcp.Path, "fixture", nethttp.StatusServiceUnavailable)
		installed.Store(true)
		if !completion.Check(ctx) {
			t.Fatal("could not confirm fixture completion")
		}
		check("POST", coyotemcp.Path, "", nethttp.StatusUnauthorized)
		return nethttp.ErrServerClosed
	})
	if runErr != nil {
		t.Fatal(runErr)
	}
	if expectationsErr := mock.ExpectationsWereMet(); expectationsErr != nil {
		t.Fatal(expectationsErr)
	}
}

func testMCPConfig() coyotemcp.Config {
	return coyotemcp.Config{
		ListenAddr:          "127.0.0.1:8081",
		RequestTimeout:      time.Second,
		ShutdownTimeout:     time.Second,
		MaxRequestBodyBytes: 1024,
	}
}

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type serverRuntime struct {
	handler http.Handler
	run     func(context.Context)
	close   func()
}

type runtimeCleanup struct {
	resources []io.Closer
}

func (cleanup *runtimeCleanup) add(resource any) {
	if closer, ok := resource.(io.Closer); cleanup != nil && ok {
		cleanup.resources = append(cleanup.resources, closer)
	}
}

func (cleanup *runtimeCleanup) close() {
	for index := len(cleanup.resources) - 1; index >= 0; index-- {
		if err := cleanup.resources[index].Close(); err != nil {
			log.Print("failed to close a server runtime resource")
		}
	}
}

func serverArtifactConfig(cfg config.Config) artifact.StoreConfig {
	return artifact.StoreConfig{Provider: cfg.ArtifactStorageProvider, StorageRoot: cfg.ArtifactStorageRoot,
		GCSBucket: cfg.ArtifactGCSBucket, GCSPrefix: cfg.ArtifactGCSPrefix, GCSProject: cfg.ArtifactGCSProject, Strict: cfg.ArtifactStorageStrict}
}

func configureInstallationSetup(cfg config.Config, db *sql.DB, policy domain.InstallationLifecyclePolicy,
	preflight func(context.Context) error) (http.Handler, error) {
	store := postgres.NewInstallationBootstrapRepository(db)
	session, err := handler.NewInstallationSetupHandler(service.NewInstallationBootstrap(store, policy), cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	outbound := auth.OIDCOutboundPolicy{}
	oauth := providerVerificationOAuth(func(values catalogValues, revision [32]byte) (*auth.OIDCLoginFlow, error) {
		configs, registrations, buildErr := auth.CatalogOIDCProviders(values.Settings, values.Credentials, cfg.PublicURL, outbound)
		if buildErr != nil {
			return nil, buildErr
		}
		return auth.NewCatalogOIDCLoginFlow(configs, registrations, revision, nil, outbound), nil
	})
	wizard := service.NewInstallationWizard(store, policy, config.LoadApplicationConfigurationKeyring,
		func(settings domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
			return auth.CatalogOIDCPins(settings, cfg.PublicURL, outbound)
		}, oauth)
	fingerprint, probe, err := installationStorageValidation(cfg)
	if err != nil {
		return nil, err
	}
	return handler.NewInstallationWizardHandler(session, wizard, fingerprint, probe,
		func(ctx context.Context, pin domain.OIDCRegistrationPin) error {
			if err := validateInstallationDirectory(ctx, pin); err != nil {
				return err
			}
			return preflight(ctx)
		}), nil
}

func installationStorageValidation(cfg config.Config) (string, func(context.Context) error, error) {
	type target struct {
		Kind  string
		Store artifact.StoreConfig
	}
	targets := []target{{Kind: "artifacts", Store: serverArtifactConfig(cfg)}}
	if cfg.WorkspaceHelperCapabilityEnabled {
		settings := serverWorkspaceRevisionConfig(cfg)
		targets = append(targets, target{Kind: "workspace revisions", Store: artifact.StoreConfig{
			Provider: settings.Provider, StorageRoot: strings.TrimSpace(settings.StorageRoot),
			GCSBucket: strings.TrimSpace(settings.GCSBucket), GCSPrefix: strings.Trim(strings.TrimSpace(settings.GCSPrefix), "/"), Strict: settings.Strict,
		}})
		if cfg.KubernetesCacheHelperEnabled {
			settings := serverCacheConfig(cfg)
			targets = append(targets, target{Kind: "brokered cache", Store: artifact.StoreConfig{
				Provider: settings.Provider, StorageRoot: strings.TrimSpace(settings.StorageRoot),
				GCSBucket: strings.TrimSpace(settings.GCSBucket), GCSPrefix: strings.Trim(strings.TrimSpace(settings.GCSPrefix), "/"), Strict: settings.Strict,
			}})
		}
	}
	encoded, err := json.Marshal(targets)
	if err != nil {
		return "", nil, err
	}
	fingerprint := sha256.Sum256(encoded)
	return hex.EncodeToString(fingerprint[:]), func(ctx context.Context) error {
		for _, target := range targets {
			if err := probeInstallationStorage(ctx, target.Store); err != nil {
				return fmt.Errorf("%s storage probe: %w", target.Kind, err)
			}
		}
		return nil
	}, nil
}

func probeInstallationStorage(ctx context.Context, settings artifact.StoreConfig) (result error) {
	settings.Provider = strings.ToLower(strings.TrimSpace(settings.Provider))
	if settings.Provider != "" && settings.Provider != "filesystem" && settings.Provider != "gcs" {
		return domain.ErrApplicationConfigurationInvalid
	}
	settings.Strict = true
	resolver, err := artifact.ResolveStores(settings)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, resolver.Close()) }()
	store, ok := resolver.Default().(interface{ ProbeInstallationAccess(context.Context) error })
	if !ok {
		return domain.ErrApplicationConfigurationInvalid
	}
	return store.ProbeInstallationAccess(ctx)
}

type installationHTTP struct {
	active     atomic.Pointer[serverRuntime]
	completion *service.InstallationCompletion
	setup      http.Handler
	ping       func(context.Context) error
}

func (server *installationHTTP) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	active := server.active.Load()
	setupPath := strings.HasPrefix(request.URL.Path, "/api/setup/")
	startupCallback := active == nil && strings.HasPrefix(request.URL.Path, "/auth/callback/")
	if (active == nil || setupPath) && request.Body != nil && request.Body != http.NoBody {
		if err := http.NewResponseController(response).SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			response.Header().Set("Cache-Control", "no-store")
			http.Error(response, "installation unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	if request.URL.Path == handler.InstallationStatusPath {
		server.status(response, request, active)
		return
	}
	if active != nil {
		if setupPath {
			response.Header().Set("Cache-Control", "no-store")
			http.NotFound(response, request)
		} else {
			active.handler.ServeHTTP(response, request)
		}
		return
	}
	response.Header().Set("Cache-Control", "no-store")
	if server.setup != nil && (setupPath || startupCallback) {
		complete, err := server.completion.Observe(request.Context())
		if err == nil && !complete {
			server.setup.ServeHTTP(response, request)
			return
		}
	}
	if request.URL.RawPath == "" && (request.Method == http.MethodGet || request.Method == http.MethodHead) {
		switch request.URL.Path {
		case "/health", "/healthz", "/api/health", "/api/healthz":
			response.WriteHeader(http.StatusOK)
			return
		case "/readyz", "/api/readyz":
			ctx, cancel := context.WithTimeout(request.Context(), 2*time.Second)
			defer cancel()
			if server.ping(ctx) == nil {
				response.WriteHeader(http.StatusOK)
				return
			}
		}
	}
	http.Error(response, "installation unavailable", http.StatusServiceUnavailable)
}

type installationRuntimeStatus struct {
	Status string `json:"status" enums:"setup_required,starting,ready"`
}

// @Summary Read public installation activation status
// @Description Returns setup_required before completion, starting after durable completion while this replica activates, or ready once this replica serves normal routes. No setup cookie is required.
// @Tags installation
// @Produce json
// @Success 200 {object} installationRuntimeStatus
// @Failure 405 {string} string
// @Failure 503 {string} string
// @Router /setup/status [get]
func (server *installationHTTP) status(response http.ResponseWriter, request *http.Request, active *serverRuntime) {
	response.Header().Set("Cache-Control", "no-store")
	if request.Method != http.MethodGet {
		response.Header().Set("Allow", http.MethodGet)
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	state := "setup_required"
	if active != nil {
		state = "ready"
	} else {
		complete, err := server.completion.Observe(request.Context())
		if err != nil {
			http.Error(response, "installation unavailable", http.StatusServiceUnavailable)
			return
		}
		if complete {
			state = "starting"
		}
	}
	response.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(response).Encode(installationRuntimeStatus{Status: state})
}

func serveInstallationRuntime(ctx context.Context, address string, completion *service.InstallationCompletion, setup http.Handler,
	ping func(context.Context) error, activate func(context.Context) (serverRuntime, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	routes := &installationHTTP{completion: completion, setup: setup, ping: ping}
	var immediate serverRuntime
	if completion == nil {
		var err error
		immediate, err = activate(ctx)
		if err != nil {
			return err
		}
		defer immediate.close()
		routes.active.Store(&immediate)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	log.Printf("starting server on %s", address)
	server := &http.Server{Handler: routes, ReadHeaderTimeout: 10 * time.Second}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		if completion == nil {
			immediate.run(ctx)
			return
		}
		routes.activate(ctx, activate)
	}()
	shutdown := make(chan struct{})
	go func() {
		defer close(shutdown)
		<-ctx.Done()
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
			_ = server.Close()
		}
	}()
	err = server.Serve(listener)
	cancel()
	<-shutdown
	<-finished
	if active := routes.active.Load(); completion != nil && active != nil {
		active.close()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (server *installationHTTP) activate(ctx context.Context, compose func(context.Context) (serverRuntime, error)) {
	if err := server.completion.Wait(ctx, time.Second); err != nil {
		return
	}
	backoff := time.Second
	for ctx.Err() == nil {
		runtime, err := compose(ctx)
		if err == nil {
			server.active.Store(&runtime)
			runtime.run(ctx)
			return
		}
		log.Printf("server runtime activation failed; retrying: %v", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			backoff = min(backoff*2, 15*time.Second)
		}
	}
}

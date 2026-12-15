package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	memoryrepo "github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type stubProjectRepository struct {
	project domain.Project
}

func TestNotificationRecoveryEmailSender(t *testing.T) {
	valid := config.Config{SMTPHost: "localhost", SMTPPort: "1025", SMTPFromAddress: "alerts@example.com"}
	if sender, err := notificationRecoveryEmailSender(valid); err != nil || sender == nil {
		t.Fatalf("disabled planning should retain SMTP: %v", err)
	}
	if sender, err := notificationRecoveryEmailSender(config.Config{}); err != nil || sender != nil {
		t.Fatalf("disabled unconfigured SMTP: %v %v", sender, err)
	}
	if _, err := notificationRecoveryEmailSender(config.Config{EmailNotificationsEnabled: true}); err == nil {
		t.Fatal("enabled invalid SMTP must fail startup")
	}
}

func TestDatabaseConfigError(t *testing.T) {
	if got, want := databaseConfigError(errors.New("mounted URL is empty")), "failed to resolve database configuration: mounted URL is empty"; got != want {
		t.Fatalf("database configuration error=%q, want %q", got, want)
	}
}

type serverAuditReader struct {
	repository.AuditEventReader
}

func (serverAuditReader) ListSystem(context.Context, repository.AuditQuery) ([]repository.SystemAuditRecord, error) {
	return []repository.SystemAuditRecord{{Operation: domain.AuditProjectCreate}}, nil
}

func TestTrustedHeaderAuditSigningKeyConfiguration(t *testing.T) {
	const secret = "test-signing-key"
	admin := authorization.NewHumanPrincipal("e7c5916b-b633-4f6f-8e90-e6c00aa5838d", domain.GlobalRoleAdmin)
	for _, test := range []struct {
		name string
		cfg  config.Config
		key  string
	}{
		{name: "missing"},
		{name: "unreadable file takes precedence", cfg: config.Config{SessionSecret: secret, SessionSecretFile: t.TempDir() + "/missing"}},
		{name: "configured", cfg: config.Config{SessionSecret: secret}, key: secret},
	} {
		t.Run(test.name, func(t *testing.T) {
			audit, configured, err := configureAuditReads(test.cfg, auth.ModeHeader, serverAuditReader{}, authorization.NewAuthorizer(false, nil))
			if err != nil || audit == nil || configured != test.key {
				t.Fatalf("trusted-header audit initialization failed: %v", err)
			}
			page, listErr := audit.ListSystem(t.Context(), admin, domain.AuditOriginTrustedHeader, service.AuditListOptions{})
			if test.key == "" {
				if !errors.Is(listErr, service.ErrAuditReadsUnavailable) {
					t.Fatalf("authorized unconfigured read: %v", listErr)
				}
				if _, oidcSecret, oidcErr := configureAuditReads(test.cfg, auth.ModeOIDC, serverAuditReader{}, authorization.NewAuthorizer(false, nil)); oidcErr == nil || oidcSecret != "" {
					t.Fatal("OIDC accepted missing session signing material")
				}
			} else if listErr != nil || len(page.Records) != 1 || page.Records[0].Operation != domain.AuditProjectCreate {
				t.Fatalf("configured read: %+v %v", page, listErr)
			}
		})
	}
}

func TestMainFailsForInvalidDatabaseURLFile(t *testing.T) {
	if os.Getenv("COYOTE_TEST_INVALID_DATABASE_CONFIG") == "1" {
		main()
		return
	}

	command := exec.Command(os.Args[0], "-test.run=^TestMainFailsForInvalidDatabaseURLFile$")
	command.Env = append(os.Environ(), "COYOTE_TEST_INVALID_DATABASE_CONFIG=1", "DATABASE_URL_FILE=/does/not/exist")
	output, commandErr := command.CombinedOutput()
	if commandErr == nil || !strings.Contains(string(output), "failed to resolve database configuration: resolve database URL: read DATABASE_URL_FILE") {
		t.Fatalf("server startup error=%v output=%q", commandErr, output)
	}
}

func TestMainRejectsMachineCredentialConfigurationBeforeDatabase(t *testing.T) {
	const subprocess = "COYOTE_TEST_INVALID_MACHINE_CREDENTIAL_CONFIG"
	if os.Getenv(subprocess) == "1" {
		main()
		return
	}
	for _, test := range []struct {
		name, mode, enabled, defaultLifetime, maxLifetime, reason string
	}{
		{"invalid boolean", "oidc", "False", "1h", "2h", "must be true or false"},
		{"empty lifetime while disabled", "disabled", "false", "", "2h", "must be a duration of at least 1us"},
		{"sub-microsecond maximum", "header", "false", "1us", "999ns", "must be a duration of at least 1us"},
		{"default exceeds maximum", "oidc", "true", "2h", "1h", "default lifetime exceeds maximum lifetime"},
		{"enabled without authentication", "disabled", "true", "1h", "2h", "require enabled authentication"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMainRejectsMachineCredentialConfigurationBeforeDatabase$")
			command.Env = append(os.Environ(), subprocess+"=1", "DATABASE_URL_FILE=/does/not/exist", "AUTH_MODE="+test.mode,
				"COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED="+test.enabled,
				"COYOTE_SERVICE_ACCOUNT_CREDENTIAL_DEFAULT_LIFETIME="+test.defaultLifetime,
				"COYOTE_SERVICE_ACCOUNT_CREDENTIAL_MAX_LIFETIME="+test.maxLifetime)
			output, commandErr := command.CombinedOutput()
			message := string(output)
			if commandErr == nil || !strings.Contains(message, "invalid service account credential configuration:") ||
				!strings.Contains(message, test.reason) || strings.Contains(message, "database config:") {
				t.Fatalf("server startup error=%v output=%q", commandErr, output)
			}
		})
	}
}

func TestNewWorkspaceHelperHandlerIsControlledByHelperConfiguration(t *testing.T) {
	workspaceHelperHandler, handlerErr := newWorkspaceHelperHandler(config.Config{ExecutionBackend: "docker"}, nil, nil)
	if handlerErr != nil {
		t.Fatalf("new handler: %v", handlerErr)
	}
	if workspaceHelperHandler != nil {
		t.Fatal("expected no workspace helper handler when helper configuration is disabled")
	}

	workspaceHelperHandler, handlerErr = newWorkspaceHelperHandlerWithVerifier(config.Config{
		ExecutionBackend:                 "docker",
		WorkspaceHelperCapabilityEnabled: true,
		WorkspaceHelperKubeconfig:        "/server/kubeconfig",
		WorkspaceHelperServiceAccount:    "workspace-helper",
		WorkspaceHelperCapabilitySecret:  strings.Repeat("a", 32),
	}, memoryrepo.NewExecutionJobRepository(), memoryrepo.NewBuildRepository(), func(kubeconfig string, serviceAccount string) (service.WorkloadIdentityVerifier, error) {
		if kubeconfig != "/server/kubeconfig" || serviceAccount != "workspace-helper" {
			t.Fatalf("verifier config kubeconfig=%q serviceAccount=%q", kubeconfig, serviceAccount)
		}
		return &workspaceHelperIdentityVerifier{}, nil
	})
	if handlerErr != nil {
		t.Fatalf("new enabled handler: %v", handlerErr)
	}
	if workspaceHelperHandler == nil {
		t.Fatal("expected helper handler with Docker server execution backend")
	}
}

func TestWorkspaceHelperCompositionFailuresAndRevisionStoreSelection(t *testing.T) {
	verifierErr := errors.New("verifier unavailable")
	_, handlerErr := newWorkspaceHelperHandlerWithVerifier(config.Config{WorkspaceHelperCapabilityEnabled: true}, memoryrepo.NewExecutionJobRepository(), memoryrepo.NewBuildRepository(), func(string, string) (service.WorkloadIdentityVerifier, error) {
		return nil, verifierErr
	})
	if !errors.Is(handlerErr, verifierErr) {
		t.Fatalf("verifier error=%v", handlerErr)
	}
	_, handlerErr = newWorkspaceHelperHandlerWithVerifier(config.Config{WorkspaceHelperCapabilityEnabled: true, WorkspaceHelperCapabilitySecret: "short"}, memoryrepo.NewExecutionJobRepository(), memoryrepo.NewBuildRepository(), func(string, string) (service.WorkloadIdentityVerifier, error) {
		return &workspaceHelperIdentityVerifier{}, nil
	})
	if handlerErr == nil {
		t.Fatal("expected invalid capability secret error")
	}
	if store, storeErr := workspaceRevisionStoreFromConfig(config.Config{}); storeErr != nil || store != nil {
		t.Fatalf("store=%T, want nil", store)
	}
	if store, storeErr := workspaceRevisionStoreFromConfig(config.Config{WorkspaceRevisionStorageRoot: t.TempDir()}); storeErr != nil || store == nil {
		t.Fatal("expected filesystem workspace revision store")
	} else if store.Provider() != domain.StorageProviderFilesystem {
		t.Fatalf("store=%T", store)
	}
}

func TestConfigureWorkspaceHelperServices(t *testing.T) {
	executionJobs := memoryrepo.NewExecutionJobRepository()
	revisions := memoryrepo.NewWorkspaceRevisionRepository(executionJobs)
	workspaceHelperHandler, handlerErr := newWorkspaceHelperHandlerWithVerifier(config.Config{WorkspaceHelperCapabilityEnabled: true, WorkspaceHelperCapabilitySecret: strings.Repeat("a", 32)}, executionJobs, memoryrepo.NewBuildRepository(), func(string, string) (service.WorkloadIdentityVerifier, error) {
		return &workspaceHelperIdentityVerifier{}, nil
	})
	if handlerErr != nil {
		t.Fatalf("new handler: %v", handlerErr)
	}
	if configureErr := configureWorkspaceHelperServices(config.Config{}, nil, executionJobs, memoryrepo.NewBuildRepository(), revisions, nil); configureErr != nil {
		t.Fatalf("disabled helper services: %v", configureErr)
	}
	if configureErr := configureWorkspaceHelperServices(config.Config{}, workspaceHelperHandler, executionJobs, memoryrepo.NewBuildRepository(), revisions, nil); configureErr == nil {
		t.Fatal("expected missing workspace storage error")
	}
	if configureErr := configureWorkspaceHelperServices(config.Config{WorkspaceRevisionStorageRoot: t.TempDir(), WorkspaceHelperMaxUploadSizeMB: 1}, workspaceHelperHandler, executionJobs, memoryrepo.NewBuildRepository(), revisions, nil); configureErr != nil {
		t.Fatalf("configure helper services: %v", configureErr)
	}
	if configureErr := configureWorkspaceHelperServices(config.Config{KubernetesCacheHelperEnabled: true}, nil, executionJobs, memoryrepo.NewBuildRepository(), revisions, nil); configureErr == nil {
		t.Fatal("expected cache helper capability requirement")
	}
	cacheConfig := config.Config{
		KubernetesCacheHelperEnabled: true,
		WorkspaceRevisionStorageRoot: t.TempDir(),
		WorkerCacheStorageProvider:   "filesystem",
		WorkerCacheStorageRoot:       t.TempDir(),
	}
	if configureErr := configureWorkspaceHelperServices(cacheConfig, workspaceHelperHandler, executionJobs, memoryrepo.NewBuildRepository(), revisions, nil); configureErr == nil {
		t.Fatal("expected cache entry repository requirement")
	}
	if configureErr := configureWorkspaceHelperServices(cacheConfig, workspaceHelperHandler, executionJobs, memoryrepo.NewBuildRepository(), revisions, nil, memoryrepo.NewCacheEntryRepository()); configureErr != nil {
		t.Fatalf("configure cache helper services: %v", configureErr)
	}
	artifactConfig := config.Config{KubernetesArtifactHelperEnabled: true, WorkspaceRevisionStorageRoot: t.TempDir(), WorkspaceHelperMaxUploadSizeMB: 1}
	if configureErr := configureWorkspaceHelperServices(artifactConfig, workspaceHelperHandler, executionJobs, memoryrepo.NewBuildRepository(), revisions, nil); configureErr == nil {
		t.Fatal("expected artifact repository and store requirement")
	}
	artifactResolver := artifact.NewStoreResolver(domain.StorageProviderFilesystem, map[domain.StorageProvider]artifact.Store{domain.StorageProviderFilesystem: artifact.NewFilesystemStore(t.TempDir())})
	if configureErr := configureWorkspaceHelperServices(artifactConfig, workspaceHelperHandler, executionJobs, memoryrepo.NewBuildRepository(), revisions, nil, artifactRepositoryStub{}, artifactResolver); configureErr != nil {
		t.Fatalf("configure artifact helper services: %v", configureErr)
	}
}

type artifactRepositoryStub struct {
	repository.ArtifactRepository
}

type workspaceHelperIdentityVerifier struct{}

func (*workspaceHelperIdentityVerifier) VerifyWorkspaceHelper(context.Context, string, string, string, domain.WorkspaceHelperRole) (service.VerifiedWorkloadIdentity, error) {
	return service.VerifiedWorkloadIdentity{}, nil
}

func (r *stubProjectRepository) Create(context.Context, domain.Project) (domain.Project, error) {
	return domain.Project{}, errors.New("not implemented")
}

func (r *stubProjectRepository) GetByID(context.Context, string) (domain.Project, error) {
	return r.project, nil
}

func (r *stubProjectRepository) GetByIDs(context.Context, []string) ([]domain.Project, error) {
	return []domain.Project{r.project}, nil
}

func (r *stubProjectRepository) GetBySlug(context.Context, string) (domain.Project, error) {
	return r.project, nil
}

func (r *stubProjectRepository) List(context.Context) ([]domain.Project, error) {
	return []domain.Project{r.project}, nil
}

func (r *stubProjectRepository) Update(context.Context, domain.Project) (domain.Project, error) {
	return domain.Project{}, errors.New("not implemented")
}

func (r *stubProjectRepository) Delete(context.Context, string) error {
	return errors.New("not implemented")
}

func TestConfigureSCMStatusRuntime(t *testing.T) {
	originalHostname := osServerHostname
	t.Cleanup(func() {
		osServerHostname = originalHostname
	})
	osServerHostname = func() (string, error) { return "server-test", nil }

	enabled, enabledErr := configureSCMStatusRuntime(config.Config{
		PublicURL:                  "https://ci.example.com",
		SCMStatusRecoveryInterval:  time.Second,
		SCMStatusRecoveryBatchSize: 5,
	}, memoryrepo.NewBuildRepository(), &stubProjectRepository{project: domain.Project{ID: "project-1", Slug: "payments"}}, memoryrepo.NewSCMStatusDeliveryRepository(), memoryrepo.NewSCMConnectionRepository(), memoryrepo.NewSCMRepositoryRegistrationRepository())
	if enabledErr != nil {
		t.Fatalf("enabled runtime should not error: %v", enabledErr)
	}
	if enabled.reporter == nil || enabled.reporterImpl == nil || enabled.recoveryDrain == nil {
		t.Fatalf("expected enabled runtime dependencies, got %+v", enabled)
	}
	if enabled.reporter == nil {
		t.Fatal("expected interface reporter to be non-nil")
	}
	if _, ok := enabled.reporter.(interface {
		NotifyBuildStatus(context.Context, domain.Build) error
	}); !ok {
		t.Fatal("expected configured reporter to satisfy build status reporter interface")
	}
	if enabled.recoveryDrain == nil {
		t.Fatal("expected recovery drain to be configured")
	}

	_, invalidErr := configureSCMStatusRuntime(config.Config{
		SCMStatusRecoveryInterval:  0,
		SCMStatusRecoveryBatchSize: 0,
	}, memoryrepo.NewBuildRepository(), &stubProjectRepository{project: domain.Project{ID: "project-1", Slug: "payments"}}, memoryrepo.NewSCMStatusDeliveryRepository(), memoryrepo.NewSCMConnectionRepository(), memoryrepo.NewSCMRepositoryRegistrationRepository())
	if invalidErr == nil {
		t.Fatal("expected invalid recovery configuration to error")
	}
	if !strings.Contains(invalidErr.Error(), "interval") && !strings.Contains(invalidErr.Error(), "batch size") {
		t.Fatalf("expected recovery validation error, got %v", invalidErr)
	}

	t.Run("reporter dependency errors bubble up", func(t *testing.T) {
		cfg := config.Config{
			SCMStatusRecoveryInterval:  time.Second,
			SCMStatusRecoveryBatchSize: 1,
		}
		cases := []struct {
			name         string
			buildRepo    scmStatusBuildStore
			projectRepo  repository.ProjectRepository
			deliveryRepo repository.SCMStatusDeliveryRepository
		}{
			{name: "missing build repo", projectRepo: &stubProjectRepository{project: domain.Project{ID: "project-1", Slug: "payments"}}, deliveryRepo: memoryrepo.NewSCMStatusDeliveryRepository()},
			{name: "missing project repo", buildRepo: memoryrepo.NewBuildRepository(), deliveryRepo: memoryrepo.NewSCMStatusDeliveryRepository()},
			{name: "missing delivery repo", buildRepo: memoryrepo.NewBuildRepository(), projectRepo: &stubProjectRepository{project: domain.Project{ID: "project-1", Slug: "payments"}}},
		}
		for _, test := range cases {
			t.Run(test.name, func(t *testing.T) {
				if _, err := configureSCMStatusRuntime(cfg, test.buildRepo, test.projectRepo, test.deliveryRepo, memoryrepo.NewSCMConnectionRepository(), memoryrepo.NewSCMRepositoryRegistrationRepository()); err == nil {
					t.Fatal("expected configureSCMStatusRuntime to return dependency error")
				}
			})
		}
	})
}

func TestDefaultServerNotificationClaimOwner(t *testing.T) {
	originalHostname := osServerHostname
	t.Cleanup(func() {
		osServerHostname = originalHostname
	})

	osServerHostname = func() (string, error) { return "ci-host", nil }
	owner := defaultServerNotificationClaimOwner()
	if !strings.HasPrefix(owner, "server-ci-host-") {
		t.Fatalf("expected owner prefix with hostname, got %q", owner)
	}

	osServerHostname = func() (string, error) { return "  ", nil }
	fallbackOwner := defaultServerNotificationClaimOwner()
	if !strings.HasPrefix(fallbackOwner, "server-unknown-host-") {
		t.Fatalf("expected fallback owner prefix, got %q", fallbackOwner)
	}

	osServerHostname = func() (string, error) { return "", repository.ErrProjectNotFound }
	errorOwner := defaultServerNotificationClaimOwner()
	if !strings.HasPrefix(errorOwner, "server-unknown-host-") {
		t.Fatalf("expected error fallback owner prefix, got %q", errorOwner)
	}
}

func TestNewRepositoryAwareCheckoutResolver(t *testing.T) {
	resolver, err := newRepositoryAwareCheckoutResolver(memoryrepo.NewSCMConnectionRepository(), memoryrepo.NewSCMRepositoryRegistrationRepository())
	if err != nil || resolver == nil {
		t.Fatalf("expected configured checkout resolver, resolver=%v err=%v", resolver, err)
	}
}

type startupOIDCStore struct{ auth.OIDCLoginStore }

func TestConfigureOIDCRuntime(t *testing.T) {
	t.Setenv("OIDC_PROVIDERS", "")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		const discoveryPath = "/.well-known/openid-configuration"
		if req.URL.Path != discoveryPath && req.URL.Path != "/realm"+discoveryPath {
			http.NotFound(w, req)
			return
		}
		issuer := "http://" + req.Host + strings.TrimSuffix(req.URL.Path, discoveryPath)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
		})
	}))
	t.Cleanup(provider.Close)
	settings := config.Config{OIDCRegistrationID: "work", OIDCIssuerURL: provider.URL, OIDCClientID: "coyote",
		OIDCClientSecret: "test-secret", OIDCRedirectURL: "https://ci.example/auth/callback"}
	otherPin := domain.OIDCRegistrationPin{OIDCAuthority: domain.OIDCAuthority{RegistrationID: "work", Tenant: "https://other.example"}, Issuer: "https://other.example"}

	t.Run("successful discovery pins the authority and enables scoped bootstrap", func(t *testing.T) {
		repo := memoryrepo.NewUserRepository()
		users := service.NewUserService(repo)
		flow, err := configureOIDCRuntime(t.Context(), settings, auth.ModeOIDC, repo, users, startupOIDCStore{})
		if err != nil || flow == nil {
			t.Fatalf("unexpected OIDC runtime: %v", err)
		}
		registration, found := flow.Registration("work")
		if !found || registration.Pin().Tenant != provider.URL || flow.Providers()[0].LoginURL != "/auth/login" {
			t.Fatal("legacy registration or login route changed")
		}
		if pinErr := repo.PinOIDCRegistration(t.Context(), otherPin); !errors.Is(pinErr, repository.ErrOIDCRegistrationConflict) {
			t.Fatalf("successful startup did not reserve registration: %v", pinErr)
		}
		bootstrap := config.Config{OIDCBootstrapRegistrationID: "work", OIDCBootstrapTenant: provider.URL, OIDCBootstrapSubject: "recovery-subject"}
		if bootstrapErr := bootstrapAdminsAtStartup(t.Context(), users, auth.ParseBootstrapAdminEmails("admin@example.com"), auth.ModeOIDC, registration, bootstrap); bootstrapErr != nil {
			t.Fatalf("startup did not enable scoped bootstrap: %v", bootstrapErr)
		}
	})

	t.Run("registry pins all authorities and restricts bootstrap to OIDC", func(t *testing.T) {
		t.Setenv("OIDC_STARTUP_TEST_SECRET", "test-secret")
		settings.PublicURL = "https://ci.example"
		registry, marshalErr := json.Marshal([]config.OIDCProvider{
			{ID: "work", Label: "Work", Issuer: provider.URL, ClientID: "coyote", ClientSecretEnv: "OIDC_STARTUP_TEST_SECRET", CallbackURI: settings.PublicURL + "/auth/callback"},
			{ID: "custom", Label: "Custom", Issuer: provider.URL + "/realm", ClientID: "coyote", ClientSecretEnv: "OIDC_STARTUP_TEST_SECRET", CallbackURI: settings.PublicURL + "/auth/callback/custom"},
			{Kind: "github", ID: "github", Label: "GitHub", ClientID: "github-client", ClientSecretEnv: "OIDC_STARTUP_TEST_SECRET", CallbackURI: settings.PublicURL + "/auth/callback/github"},
		})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		t.Setenv("OIDC_PROVIDERS", string(registry))
		repo := memoryrepo.NewUserRepository()
		users := service.NewUserService(repo)
		flow, err := configureOIDCRuntime(t.Context(), settings, auth.ModeOIDC, repo, users, startupOIDCStore{})
		if err != nil || flow == nil {
			t.Fatalf("unexpected OIDC runtime: %v", err)
		}
		providers := flow.Providers()
		if len(providers) != 3 || providers[0].ID != "work" || providers[1].LoginURL != "/auth/login/custom" || providers[2].LoginURL != "/auth/login/github" {
			t.Fatal("expected active registrations in configuration order")
		}
		for _, entry := range providers {
			registration, found := flow.Registration(entry.ID)
			if !found {
				t.Fatalf("registration %s not found", entry.ID)
			}
			pin := registration.Pin()
			conflict := domain.OIDCRegistrationPin{OIDCAuthority: domain.OIDCAuthority{RegistrationID: entry.ID, Tenant: otherPin.Tenant}, Issuer: otherPin.Issuer}
			if pinErr := repo.PinOIDCRegistration(t.Context(), conflict); !errors.Is(pinErr, repository.ErrOIDCRegistrationConflict) {
				t.Fatalf("startup did not reserve registration %s: %v", entry.ID, pinErr)
			}
			bootstrap := config.Config{OIDCBootstrapRegistrationID: entry.ID, OIDCBootstrapTenant: otherPin.Tenant, OIDCBootstrapSubject: "recovery"}
			emails := auth.ParseBootstrapAdminEmails(entry.ID + "@example.com")
			if bootstrapErr := bootstrapAdminsAtStartup(t.Context(), users, emails, auth.ModeOIDC, registration, bootstrap); !errors.Is(bootstrapErr, service.ErrInvalidOIDCApproval) {
				t.Fatalf("bootstrap accepted an unrelated approval scope for %s: %v", entry.ID, bootstrapErr)
			}
			bootstrap.OIDCBootstrapTenant = pin.Tenant
			if entry.ID == "github" {
				bootstrap.OIDCBootstrapSubject = "123"
				if bootstrapErr := bootstrapAdminsAtStartup(t.Context(), users, emails, auth.ModeOIDC, registration, bootstrap); !errors.Is(bootstrapErr, service.ErrInvalidOIDCApproval) {
					t.Fatalf("bootstrap accepted GitHub exact subject: %v", bootstrapErr)
				}
				continue
			}
			if bootstrapErr := bootstrapAdminsAtStartup(t.Context(), users, emails, auth.ModeOIDC, registration, bootstrap); bootstrapErr != nil {
				t.Fatalf("bootstrap rejected the configured approval scope for %s: %v", entry.ID, bootstrapErr)
			}
		}
	})

	for _, test := range []struct {
		name      string
		change    func(*config.Config)
		wantError string
	}{
		{"invalid registration", func(cfg *config.Config) { cfg.OIDCRegistrationID = "INVALID" }, "OIDC_REGISTRATION_ID"},
		{"unreadable secret", func(cfg *config.Config) { cfg.OIDCClientSecretFile = filepath.Join(t.TempDir(), "missing") }, "failed to resolve OIDC client secret"},
		{"failed discovery", func(cfg *config.Config) { cfg.OIDCIssuerURL += "/missing" }, "failed to configure OIDC"},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := memoryrepo.NewUserRepository()
			cfg := settings
			test.change(&cfg)
			authenticator, err := configureOIDCRuntime(t.Context(), cfg, auth.ModeOIDC, repo, service.NewUserService(repo), startupOIDCStore{})
			if authenticator != nil || err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("expected %q and no authenticator, got %v, %v", test.wantError, authenticator, err)
			}
			if pinErr := repo.PinOIDCRegistration(t.Context(), otherPin); pinErr != nil {
				t.Fatalf("failed startup reserved registration: %v", pinErr)
			}
		})
	}

	t.Run("conflicting pin rejects startup", func(t *testing.T) {
		repo := memoryrepo.NewUserRepository()
		if pinErr := repo.PinOIDCRegistration(t.Context(), otherPin); pinErr != nil {
			t.Fatal(pinErr)
		}
		authenticator, err := configureOIDCRuntime(t.Context(), settings, auth.ModeOIDC, repo, service.NewUserService(repo), startupOIDCStore{})
		if authenticator != nil || !errors.Is(err, repository.ErrOIDCRegistrationConflict) {
			t.Fatalf("expected a registration conflict and no authenticator, got %v, %v", authenticator, err)
		}
	})

	t.Run("non-OIDC mode ignores provider settings", func(t *testing.T) {
		authenticator, err := configureOIDCRuntime(t.Context(), config.Config{}, auth.ModeHeader, nil, nil, nil)
		if err != nil || authenticator != nil {
			t.Fatalf("non-OIDC startup initialized OIDC: %v, %v", authenticator, err)
		}
	})
}

func TestBootstrapAdminsAtStartup(t *testing.T) {
	repo := memoryrepo.NewUserRepository()
	registration, registrationErr := auth.NewOIDCRegistration(auth.OIDCRegistrationConfig{ID: "work", IssuerURL: "https://issuer.example"})
	if registrationErr != nil {
		t.Fatal(registrationErr)
	}
	pin := registration.Pin()
	if pinErr := repo.PinOIDCRegistration(t.Context(), pin); pinErr != nil {
		t.Fatal(pinErr)
	}
	userService := service.NewUserService(repo).WithOIDCAdmission(repo, registration.ValidateApproval)
	emails := auth.ParseBootstrapAdminEmails("ADMIN@example.com")
	if bootstrapErr := bootstrapAdminsAtStartup(t.Context(), userService, nil, auth.ModeOIDC, registration, config.Config{}); bootstrapErr != nil {
		t.Fatalf("startup without bootstrap settings: %v", bootstrapErr)
	}
	if err := bootstrapAdminsAtStartup(t.Context(), userService, emails, auth.ModeOIDC, registration, config.Config{}); !errors.Is(err, service.ErrInvalidOIDCApproval) {
		t.Fatalf("unscoped bootstrap: %v", err)
	}
	settings := config.Config{OIDCBootstrapRegistrationID: pin.RegistrationID, OIDCBootstrapTenant: pin.Tenant, OIDCBootstrapSubject: "subject"}
	if err := bootstrapAdminsAtStartup(t.Context(), userService, emails, auth.ModeOIDC, registration, settings); err != nil {
		t.Fatalf("bootstrap startup provisioning failed: %v", err)
	}

	user, err := userService.ResolveOIDCUser(t.Context(), pin.Issuer, "subject", "", nil, domain.OIDCAdmission{OIDCAuthority: pin.OIDCAuthority, TenantVerified: true})
	if err != nil {
		t.Fatalf("resolve bootstrapped admin failed: %v", err)
	}
	if user.GlobalRole != domain.GlobalRoleAdmin {
		t.Fatalf("expected bootstrapped admin role, got %q", user.GlobalRole)
	}

	recoveryEmails := auth.ParseBootstrapAdminEmails("recovery@example.com")
	settings.OIDCBootstrapSubject = "recovery-subject"
	if bootstrapErr := bootstrapAdminsAtStartup(t.Context(), userService, recoveryEmails, auth.ModeOIDC, registration, settings); bootstrapErr != nil {
		t.Fatal(bootstrapErr)
	}
	recovery, lookupErr := repo.GetByEmail(t.Context(), "recovery@example.com")
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	conflicting := settings
	conflicting.OIDCBootstrapSubject = "different-subject"
	if bootstrapErr := bootstrapAdminsAtStartup(t.Context(), userService, recoveryEmails, auth.ModeOIDC, registration, conflicting); !errors.Is(bootstrapErr, repository.ErrOIDCApprovalConflict) {
		t.Fatalf("bootstrap replaced a pending approval: %v", bootstrapErr)
	}
	if pending, readErr := userService.OIDCApproval(t.Context(), recovery.ID); readErr != nil || pending == nil || pending.Subject != settings.OIDCBootstrapSubject {
		t.Fatalf("pending approval changed after conflict: %+v, %v", pending, readErr)
	}
	actor := domain.HumanAuditActor(user.ID, domain.AuditOriginOIDC, "revoke-recovery")
	if revokeErr := userService.SetOIDCApproval(t.Context(), recovery.ID, nil, actor); revokeErr != nil {
		t.Fatal(revokeErr)
	}
	if bootstrapErr := bootstrapAdminsAtStartup(t.Context(), userService, recoveryEmails, auth.ModeOIDC, registration, settings); bootstrapErr != nil {
		t.Fatalf("stale bootstrap settings should not prevent startup: %v", bootstrapErr)
	}
	if pending, readErr := userService.OIDCApproval(t.Context(), recovery.ID); readErr != nil || pending != nil {
		t.Fatalf("stale bootstrap settings restored a revoked approval: %+v, %v", pending, readErr)
	}
}

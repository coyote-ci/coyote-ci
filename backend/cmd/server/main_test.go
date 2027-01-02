package main

import (
	"context"
	"crypto/x509"
	"encoding/pem"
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
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	memoryrepo "github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	postgresrepo "github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type stubProjectRepository struct {
	project domain.Project
}

func TestPrivateExecutionEvidenceListener(t *testing.T) {
	if authority, err := newExecutionEvidenceAuthority(config.Config{}, nil, nil); err != nil || authority != nil {
		t.Fatalf("unconfigured authority=%v error=%v", authority, err)
	}
	cfg := config.Config{KubernetesEvidenceListenAddr: "127.0.0.1:0"}
	if _, err := newExecutionEvidenceAuthority(cfg, nil, nil); err == nil {
		t.Fatal("expected invalid partial configuration to fail")
	}
	if server, listener, err := newExecutionEvidenceListener(cfg, nil); err != nil || server != nil || listener != nil {
		t.Fatalf("unconfigured listener: %v %v %v", server, listener, err)
	}
	evidence := &handler.ExecutionEvidenceHandler{}
	if _, _, err := newExecutionEvidenceListener(cfg, evidence); err == nil {
		t.Fatal("expected missing TLS credentials to fail")
	}
	template := httptest.NewTLSServer(http.NotFoundHandler())
	defer template.Close()
	key, err := x509.MarshalPKCS8PrivateKey(template.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg.KubernetesEvidenceTLSCertFile = filepath.Join(dir, "tls.crt")
	cfg.KubernetesEvidenceTLSKeyFile = filepath.Join(dir, "tls.key")
	for path, block := range map[string]*pem.Block{
		cfg.KubernetesEvidenceTLSCertFile: {Type: "CERTIFICATE", Bytes: template.Certificate().Raw},
		cfg.KubernetesEvidenceTLSKeyFile:  {Type: "PRIVATE KEY", Bytes: key},
	} {
		if writeErr := os.WriteFile(path, pem.EncodeToMemory(block), 0600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	invalid := cfg
	invalid.KubernetesEvidenceListenAddr = "invalid"
	if _, _, bindErr := newExecutionEvidenceListener(invalid, evidence); bindErr == nil {
		t.Fatal("expected invalid address to fail")
	}
	server, listener, err := newExecutionEvidenceListener(cfg, evidence)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveExecutionEvidence(ctx, server, listener)
	}()
	t.Cleanup(func() { cancel(); <-done })
	for _, test := range []struct {
		path string
		want int
	}{
		{path: "/readyz", want: http.StatusNoContent},
		{path: "/api/info", want: http.StatusNotFound},
		{path: executionprotocol.ExchangePath, want: http.StatusNotFound},
	} {
		response, requestErr := template.Client().Get("https://" + listener.Addr().String() + test.path)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		_ = response.Body.Close()
		if response.StatusCode != test.want {
			t.Errorf("%s status=%d want=%d", test.path, response.StatusCode, test.want)
		}
	}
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
	command.Env = []string{"COYOTE_TEST_INVALID_DATABASE_CONFIG=1", "DATABASE_URL_FILE=/does/not/exist", "AUTH_MODE=disabled"}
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
			command.Env = []string{subprocess + "=1", "DATABASE_URL_FILE=/does/not/exist", "AUTH_MODE=" + test.mode,
				"COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED=" + test.enabled,
				"COYOTE_SERVICE_ACCOUNT_CREDENTIAL_DEFAULT_LIFETIME=" + test.defaultLifetime,
				"COYOTE_SERVICE_ACCOUNT_CREDENTIAL_MAX_LIFETIME=" + test.maxLifetime}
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
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if writeErr := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: local, cluster: {server: https://127.0.0.1:1}}]
contexts: [{name: local, context: {cluster: local, user: local}}]
current-context: local
users: [{name: local, user: {token: test}}]
`), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	settings := cacheConfig
	settings.WorkspaceHelperCapabilityEnabled = true
	settings.WorkspaceHelperCapabilitySecret = strings.Repeat("a", 32)
	settings.WorkspaceHelperServiceAccount = "helper"
	settings.WorkspaceHelperKubeconfig = kubeconfig
	settings.WorkerKubernetesNamespace = "execution"
	settings.KubernetesEvidenceListenAddr = ":8443"
	settings.KubernetesEvidenceTLSCertFile = "cert"
	settings.KubernetesEvidenceTLSKeyFile = "key"
	settings.KubernetesArtifactHelperEnabled = true
	settings.WorkspaceHelperMaxUploadSizeMB = 3
	settings.WorkspaceHelperCacheMaxUploadSizeMB = 7
	jobs := postgresrepo.NewExecutionJobRepository(nil)
	builds := memoryrepo.NewBuildRepository()
	authority, authorityErr := newExecutionEvidenceAuthority(settings, jobs, builds)
	if authorityErr != nil {
		t.Fatal(authorityErr)
	}
	evidence := &handler.ExecutionEvidenceHandler{Authority: authority}
	if configureErr := configureWorkspaceHelperServices(settings, workspaceHelperHandler, jobs, builds, postgresrepo.NewWorkspaceRevisionRepository(nil), nil, artifactRepositoryStub{}, artifactResolver, postgresrepo.NewCacheEntryRepository(nil), evidence, authority); configureErr != nil {
		t.Fatal(configureErr)
	}
	if evidence.Workspace == nil || evidence.Cache == nil || evidence.Artifacts == nil {
		t.Fatal("missing evidence publication adapter")
	}
	if evidence.ArtifactMaxUploadBytes != 3*1024*1024 || evidence.CacheMaxUploadBytes != 7*1024*1024 {
		t.Fatalf("unexpected evidence upload caps: artifact=%d cache=%d", evidence.ArtifactMaxUploadBytes, evidence.CacheMaxUploadBytes)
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
	}, memoryrepo.NewBuildRepository(), &stubProjectRepository{project: domain.Project{ID: "project-1", Slug: "payments"}}, memoryrepo.NewSCMStatusDeliveryRepository(), postgresrepo.NewSCMConnectionRepository(nil), memoryrepo.NewSCMRepositoryRegistrationRepository())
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
	}, memoryrepo.NewBuildRepository(), &stubProjectRepository{project: domain.Project{ID: "project-1", Slug: "payments"}}, memoryrepo.NewSCMStatusDeliveryRepository(), postgresrepo.NewSCMConnectionRepository(nil), memoryrepo.NewSCMRepositoryRegistrationRepository())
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
				if _, err := configureSCMStatusRuntime(cfg, test.buildRepo, test.projectRepo, test.deliveryRepo, postgresrepo.NewSCMConnectionRepository(nil), memoryrepo.NewSCMRepositoryRegistrationRepository()); err == nil {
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
	resolver, err := newRepositoryAwareCheckoutResolver(postgresrepo.NewSCMConnectionRepository(nil), memoryrepo.NewSCMRepositoryRegistrationRepository())
	if err != nil || resolver == nil {
		t.Fatalf("expected configured checkout resolver, resolver=%v err=%v", resolver, err)
	}
}

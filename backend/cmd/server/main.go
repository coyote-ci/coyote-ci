package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"expvar"
	"fmt"
	"log"
	"net"
	nethttp "net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/cmd/internal/installationruntime"
	docs "github.com/coyote-ci/coyote-ci/backend/docs"
	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	cachepkg "github.com/coyote-ci/coyote-ci/backend/internal/cache"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	apphttp "github.com/coyote-ci/coyote-ci/backend/internal/http"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	kubernetesexec "github.com/coyote-ci/coyote-ci/backend/internal/kubernetes"
	"github.com/coyote-ci/coyote-ci/backend/internal/logs"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	platformdb "github.com/coyote-ci/coyote-ci/backend/internal/platform/db"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/dbopen"
	platformemail "github.com/coyote-ci/coyote-ci/backend/internal/platform/email"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	platformgithubapp "github.com/coyote-ci/coyote-ci/backend/internal/platform/githubapp"
	platformsecret "github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	platformslack "github.com/coyote-ci/coyote-ci/backend/internal/platform/slack"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	repositorypostgres "github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	artifactsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/artifact"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
	managedimagesvc "github.com/coyote-ci/coyote-ci/backend/internal/service/managedimage"
	releasesvc "github.com/coyote-ci/coyote-ci/backend/internal/service/release"
	versiontagsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/versiontag"
	webhooksvc "github.com/coyote-ci/coyote-ci/backend/internal/service/webhook"
	workersvc "github.com/coyote-ci/coyote-ci/backend/internal/service/worker"
	"github.com/coyote-ci/coyote-ci/backend/internal/source"
	"github.com/coyote-ci/coyote-ci/backend/internal/versioninfo"
	workspacepkg "github.com/coyote-ci/coyote-ci/backend/internal/workspace"
	httpSwagger "github.com/swaggo/http-swagger"
)

var osServerHostname = os.Hostname
var serverWebhookMetrics = sync.OnceValue(observability.NewExpvarWebhookIngressMetrics)
var serverNotificationMetrics = sync.OnceValue(observability.NewExpvarNotificationDeliveryMetrics)

type scmStatusRuntime struct {
	reporter      buildsvc.BuildSCMStatusReporter
	reporterImpl  *buildsvc.SCMStatusReporter
	recoveryDrain *buildsvc.SCMStatusRecoveryDrain
}

type checkoutResolverConnectionRepository interface {
	repository.SCMRuntimeAuthorizer
	GetByID(context.Context, string) (domain.SCMConnectionDetail, error)
}

type checkoutResolverRegistrationRepository interface {
	GetByID(context.Context, string) (domain.SCMRepositoryRegistration, error)
}

func newRepositoryAwareCheckoutResolver(connections checkoutResolverConnectionRepository, registrations checkoutResolverRegistrationRepository) (*buildsvc.RepositoryAwareCheckoutResolver, error) {
	return buildsvc.NewRepositoryAwareCheckoutResolver(buildsvc.RepositoryAwareCheckoutResolverConfig{
		Connections: connections, Registrations: registrations, Secrets: platformsecret.NewEnvResolver(), GitHub: platformgithubapp.NewClient(nil),
	})
}

func notificationRecoveryEmailSender(cfg config.Config) (platformemail.Sender, error) {
	sender, err := platformemail.NewSender(platformemail.Config{
		Enabled:     true,
		Host:        cfg.SMTPHost,
		Port:        cfg.SMTPPort,
		Username:    cfg.SMTPUsername,
		Password:    cfg.SMTPPassword,
		FromAddress: cfg.SMTPFromAddress,
	})
	if err != nil && !cfg.EmailNotificationsEnabled {
		log.Printf("email planning disabled and SMTP transport unavailable for committed deliveries: %v", err)
		return nil, nil
	}
	return sender, err
}

// @title Coyote CI API
// @version 0.1
// @description HTTP API for Coyote CI control-plane workflows.
// @BasePath /api
// @schemes http

func main() {
	runServer()
}

func runServer() {
	if len(os.Args) > 1 && os.Args[1] == "installation" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		commandErr := runInstallationCommand(ctx, os.Args[2:], os.Stdout)
		stop()
		if commandErr != nil {
			log.Fatal(commandErr)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "auth-recovery" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		commandErr := dispatchAuthRecoveryCommand(ctx, os.Args[2:], func() ([]byte, error) {
			return promptAuthRecoveryPassword(os.Stdin, os.Stderr)
		})
		stop()
		if commandErr != nil {
			log.Fatal(commandErr)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "application-config" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		commandErr := runApplicationConfigurationCommand(ctx, os.Args[2:], os.Stdout)
		stop()
		if commandErr != nil {
			log.Fatal(commandErr)
		}
		return
	}
	cfg := config.Load()
	if authConfigErr := config.ValidateServerAuthentication(cfg.AuthMode); authConfigErr != nil {
		log.Fatal(authConfigErr)
	}
	machineCredentials, credentialConfigErr := config.LoadServiceAccountCredentials(cfg.AuthMode)
	if credentialConfigErr != nil {
		log.Fatalf("invalid service account credential configuration: %v", credentialConfigErr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Printf("database config: %s", dbopen.ConfigMode(cfg))
	dbURL, dbPoolCfg, databaseConfigErr := dbopen.FromConfig(cfg)
	if databaseConfigErr != nil {
		log.Fatal(databaseConfigError(databaseConfigErr))
	}
	db, err := platformdb.Open(dbURL, dbPoolCfg)
	if err != nil {
		log.Fatalf("failed to connect to database: %v", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			log.Printf("error closing database: %v", closeErr)
		}
	}()
	authMode := auth.ParseMode(cfg.AuthMode)
	addr := ":" + cfg.AppPort
	readLifecycle := repositorypostgres.NewInstallationLifecycleRepository(db, nil).RuntimeStatus
	state, lifecycleErr := installationruntime.Read(ctx, readLifecycle)
	if lifecycleErr != nil {
		log.Fatal("could not read installation lifecycle; verify PostgreSQL availability and migrations")
	}
	configuredMode, configuredEpoch := os.Getenv("COYOTE_APPLICATION_CONFIG_MODE"), os.Getenv("COYOTE_APPLICATION_CONFIG_EPOCH")
	policy, policyErr := installationruntime.ServerPolicy(state, authMode, configuredMode, configuredEpoch)
	if policyErr != nil {
		log.Fatal(policyErr)
	}
	if state.ArmedEpoch != nil {
		if startupErr := validateArmedNativeStartup(ctx, cfg, db); startupErr != nil {
			log.Fatal(startupErr)
		}
	}
	completion := installationruntime.Completion(ctx, readLifecycle, state)
	docs.SwaggerInfo.BasePath = "/api"
	docs.SwaggerInfo.Version = versioninfo.Current().Version
	compose := func(ctx context.Context, preflight bool) (serverRuntime, error) {
		return composeServer(ctx, cfg, db, authMode, machineCredentials, policy, completion, preflight)
	}
	var setupRoute nethttp.Handler
	if state.ArmedEpoch != nil && *state.ArmedEpoch == policy.Epoch &&
		domain.ResolveInstallationLifecycle(policy, state, nil) == domain.InstallationCommissioned {
		setupHandler, setupErr := configureInstallationSetup(cfg, db, policy, func(ctx context.Context) error {
			_, err := compose(ctx, true)
			return err
		})
		if setupErr != nil {
			log.Fatal(setupErr)
		}
		setupRoute = setupHandler
	}
	checkActivation := func(ctx context.Context) error {
		current, readErr := installationruntime.Read(ctx, readLifecycle)
		if readErr != nil || current.CompletedAt == nil || current.ArmedEpoch == nil || *current.ArmedEpoch != *state.ArmedEpoch {
			return errors.New("installation lifecycle changed during startup")
		}
		_, err := installationruntime.ServerPolicy(current, authMode, configuredMode, configuredEpoch)
		return err
	}
	activate := func(ctx context.Context) (serverRuntime, error) {
		if completion == nil {
			return compose(ctx, false)
		}
		if err := checkActivation(ctx); err != nil {
			return serverRuntime{}, err
		}
		runtime, err := compose(ctx, false)
		if err != nil {
			return serverRuntime{}, err
		}
		if err = checkActivation(ctx); err != nil {
			runtime.close()
			return serverRuntime{}, err
		}
		return runtime, nil
	}
	if serveErr := serveInstallationRuntime(ctx, addr, completion, setupRoute, db.PingContext, activate); serveErr != nil {
		log.Fatal(serveErr)
	}
}

func composeServer(ctx context.Context, cfg config.Config, db *sql.DB, authMode auth.Mode, machineCredentials config.ServiceAccountCredentialConfig,
	policy domain.InstallationLifecyclePolicy, completion *service.InstallationCompletion, preflight bool) (runtime serverRuntime, result error) {
	cleanup := &runtimeCleanup{}
	defer func() {
		if preflight || result != nil {
			cleanup.close()
		}
	}()
	profiles, profilesDigest, profilesErr := config.LoadExecutionProfiles()
	if profilesErr != nil {
		return serverRuntime{}, fmt.Errorf("invalid execution profile catalog: %w", profilesErr)
	}
	log.Printf("execution configuration backend=%q profiles_digest=%s", cfg.ExecutionBackend, profilesDigest)
	emailSender, emailSenderErr := notificationRecoveryEmailSender(cfg)
	if emailSenderErr != nil {
		return serverRuntime{}, fmt.Errorf("failed to configure email sender: %w", emailSenderErr)
	}
	if cfg.EmailNotificationsEnabled {
		log.Printf("email notifications enabled via smtp %s:%s", cfg.SMTPHost, cfg.SMTPPort)
		if strings.TrimSpace(cfg.EmailNotificationRecipients) == "" {
			log.Printf("email notifications enabled but no recipients configured")
		}
	} else {
		log.Printf("email notifications disabled")
	}
	if strings.TrimSpace(cfg.PublicURL) == "" {
		log.Printf("public url is not configured; slack project/job/build links are disabled")
	} else {
		log.Printf("public url configured for notification links: %s", cfg.PublicURL)
	}

	buildRepo := repositorypostgres.NewBuildRepository(db)
	applicationReleaseRepo := repositorypostgres.NewApplicationReleaseRepository(db)
	executionJobRepo := repositorypostgres.NewExecutionJobRepository(db)
	workspaceRevisionRepo := repositorypostgres.NewWorkspaceRevisionRepository(db)
	executionJobOutputRepo := repositorypostgres.NewExecutionJobOutputRepository(db)
	jobRepo := repositorypostgres.NewJobRepository(db)
	projectRepo := repositorypostgres.NewProjectRepository(db)
	userRepo := repositorypostgres.NewUserRepository(db)
	apiTokenRepo := repositorypostgres.NewAPITokenRepository(db)
	projectMembershipRepo := repositorypostgres.NewProjectMembershipRepository(db)
	jobManagedImageConfigRepo := repositorypostgres.NewJobManagedImageConfigRepository(db)
	sourceCredentialRepo := repositorypostgres.NewAuditedSourceCredentialRepository(db)
	scmConnectionRepo := repositorypostgres.NewAuditedSCMConnectionRepository(db)
	scmRepositoryRegistrationRepo := repositorypostgres.NewAuditedSCMRepositoryRegistrationRepository(db)
	managedImageCatalogRepo := repositorypostgres.NewManagedImageCatalogRepository(db)
	versionTagRepo := repositorypostgres.NewVersionTagRepository(db)
	artifactLabelRepo := repositorypostgres.NewArtifactLabelRepository(db)
	webhookDeliveryRepo := repositorypostgres.NewWebhookDeliveryRepository(db)
	artifactTriggerDeliveryRepo := repositorypostgres.NewArtifactTriggerDeliveryRepository(db)
	notificationDeliveryRepo := repositorypostgres.NewNotificationDeliveryRepository(db)
	scmStatusDeliveryRepo := repositorypostgres.NewSCMStatusDeliveryRepository(db)
	notificationSubscriptionRepo := repositorypostgres.NewAuditedNotificationSubscriptionRepository(db)
	notificationPreferenceRepo := repositorypostgres.NewUserNotificationPreferenceRepository(db)
	notificationInstanceSettingsRepo := repositorypostgres.NewNotificationInstanceSettingsRepository(db)
	slackWorkspaceIntegrationRepo := repositorypostgres.NewAuditedSlackWorkspaceIntegrationRepository(db)
	userSlackIdentityRepo := repositorypostgres.NewUserSlackIdentityRepository(db)
	artifactRepo := repositorypostgres.NewArtifactRepository(db)
	cacheEntryRepo := repositorypostgres.NewCacheEntryRepository(db)
	workerRepo := repositorypostgres.NewWorkerRepository(db)
	notificationMetrics := observability.NewNoopNotificationDeliveryMetrics()
	if !preflight {
		notificationMetrics = serverNotificationMetrics()
	}
	buildNotificationService, buildNotificationErr := buildsvc.NewBuildNotificationService(buildsvc.BuildNotificationConfig{
		Enabled:          cfg.EmailNotificationsEnabled,
		Recipients:       cfg.EmailNotificationRecipients,
		Sender:           emailSender,
		SlackSender:      buildsvc.NewSlackWebhookSender(nil),
		SlackClient:      platformslack.NewClient(nil),
		BuildRepo:        buildRepo,
		ArtifactRepo:     artifactRepo,
		JobRepo:          jobRepo,
		ProjectRepo:      projectRepo,
		DeliveryRepo:     notificationDeliveryRepo,
		PlanningRepo:     notificationDeliveryRepo,
		SubscriptionRepo: notificationSubscriptionRepo,
		UserRepo:         userRepo,
		PreferenceRepo:   notificationPreferenceRepo,
		IdentityRepo:     userSlackIdentityRepo,
		WorkspaceRepo:    slackWorkspaceIntegrationRepo,
		PublicBaseURL:    cfg.PublicURL,
		ClaimOwner:       defaultServerNotificationClaimOwner(),
		DeliveryMetrics:  notificationMetrics,
	})
	if buildNotificationErr != nil {
		return serverRuntime{}, fmt.Errorf("failed to configure build notifications: %w", buildNotificationErr)
	}
	notificationRecoveryDrain, notificationRecoveryErr := buildsvc.NewNotificationRecoveryDrain(buildsvc.NotificationRecoveryDrainConfig{
		Notifier:  buildNotificationService,
		Interval:  cfg.NotificationRecoveryInterval,
		BatchSize: cfg.NotificationRecoveryBatchSize,
	})
	if notificationRecoveryErr != nil {
		return serverRuntime{}, fmt.Errorf("failed to configure notification recovery drain: %w", notificationRecoveryErr)
	}
	var scmStatusReporter buildsvc.BuildSCMStatusReporter
	var scmStatusRecoveryDrain *buildsvc.SCMStatusRecoveryDrain
	scmStatusDeps, err := configureSCMStatusRuntime(cfg, buildRepo, projectRepo, scmStatusDeliveryRepo, scmConnectionRepo, scmRepositoryRegistrationRepo)
	if err != nil {
		return serverRuntime{}, fmt.Errorf("failed to configure scm status reporting: %w", err)
	}
	if scmStatusDeps.reporterImpl != nil {
		scmStatusRecoveryDrain = scmStatusDeps.recoveryDrain
		scmStatusReporter = scmStatusDeps.reporter
	}
	managedImageRefresher := managedimagesvc.NewService(
		source.NewGitFetcher(),
		jobManagedImageConfigRepo,
		sourceCredentialRepo,
		managedImageCatalogRepo,
		managedimagesvc.NewDeterministicPublisher(),
		source.NewGitWriteBackClient(),
		source.NewGitHubPullRequestClient("", nil),
	)
	artifactResolver, err := artifact.ResolveStores(serverArtifactConfig(cfg))
	if err != nil {
		return serverRuntime{}, fmt.Errorf("failed to resolve artifact stores: %w", err)
	}
	cleanup.add(artifactResolver)
	logSink := logs.NewPostgresSink(db)
	versionTagService := versiontagsvc.NewService(versionTagRepo).WithArtifactLabels(artifactLabelRepo)
	checkoutResolver, checkoutResolverErr := newRepositoryAwareCheckoutResolver(scmConnectionRepo, scmRepositoryRegistrationRepo)
	if checkoutResolverErr != nil {
		return serverRuntime{}, fmt.Errorf("failed to configure repository-aware checkout: %w", checkoutResolverErr)
	}
	artifactService := artifactsvc.NewService(artifactRepo)
	applicationReleaseService := releasesvc.NewService(applicationReleaseRepo)
	buildService := buildsvc.NewBuildServiceFromConfig(buildRepo, nil, logSink, buildsvc.BuildServiceConfig{
		ResourceProfiles: profiles, ExecutionBackend: cfg.ExecutionBackend,
		ExecutionJobRepo:      executionJobRepo,
		ExecutionOutputRepo:   executionJobOutputRepo,
		BuildNotifier:         buildNotificationService,
		SCMStatusReporter:     scmStatusReporter,
		SCMStatusDeliveryRepo: scmStatusDeliveryRepo,
		RepoFetcher:           source.NewGitFetcher(),
		RepositoryCheckout:    checkoutResolver,
		ManagedImageRefresher: managedImageRefresher,
		VersionTagger:         versionTagService,
		ArtifactRepo:          artifactRepo,
		ArtifactResolver:      artifactResolver,
		ArtifactWorkspace:     cfg.ExecutionWorkspaceRoot,
		ExecutionWorkspace:    cfg.ExecutionWorkspaceRoot,
		DefaultImage:          cfg.ExecutionDefaultImage,
		ReleaseSnapshotter:    applicationReleaseService,
	})
	applicationReleaseService.WithArtifactVersioner(buildService)
	projectService := service.NewProjectService(projectRepo)
	userService := service.NewUserService(userRepo)
	apiTokenService := service.NewAuditedAPITokenService(apiTokenRepo, userRepo)
	projectMembershipService := service.NewProjectMembershipService(projectRepo, projectMembershipRepo)
	jobService := service.NewJobService(jobRepo, buildService).
		WithProjectRepository(projectRepo).
		WithSCMRepositoryRegistrationRepository(scmRepositoryRegistrationRepo).
		WithSCMProjectAccess(scmConnectionRepo).
		WithManagedImageConfigRepository(jobManagedImageConfigRepo, sourceCredentialRepo).
		WithArtifactTriggerDeliveryRepository(artifactTriggerDeliveryRepo)
	sourceCredentialService := service.NewSourceCredentialService(sourceCredentialRepo)
	scmAdminService := service.NewSCMAdminService(scmConnectionRepo, scmRepositoryRegistrationRepo).
		WithProjectGrantRepository(scmConnectionRepo)
	notificationService := service.NewNotificationService(notificationSubscriptionRepo).
		WithPreferenceRepository(notificationPreferenceRepo).
		WithInstanceSettingsRepository(notificationInstanceSettingsRepo).
		WithUserSlackIdentityRepository(userSlackIdentityRepo).
		WithSlackWorkspaceIntegrationRepository(slackWorkspaceIntegrationRepo)
	slackWorkspaceIntegrationService := service.NewSlackWorkspaceIntegrationService(slackWorkspaceIntegrationRepo, platformslack.NewClient(nil))
	personalSlackIdentityService := service.NewUserSlackIdentityService(userSlackIdentityRepo, slackWorkspaceIntegrationRepo, platformslack.NewClient(nil))
	webhookService := webhooksvc.NewDeliveryIngressService(webhookDeliveryRepo, jobService)
	buildHandler := handler.NewBuildHandler(buildService)
	applicationReleaseHandler := handler.NewApplicationReleaseHandler(applicationReleaseService)
	workerVisibilityService := workersvc.NewVisibilityService(workerRepo, buildService)
	workerVisibilityService.SetProjectRepository(projectRepo)
	workerVisibilityService.SetJobRepository(jobRepo)
	workerHandler := handler.NewWorkerHandler(workerVisibilityService)
	workspaceHelperHandler, workspaceHelperErr := newWorkspaceHelperHandler(cfg, executionJobRepo, buildRepo)
	if workspaceHelperErr != nil {
		return serverRuntime{}, fmt.Errorf("failed to configure workspace helper capability exchange: %w", workspaceHelperErr)
	}
	evidenceAuthority, evidenceErr := newExecutionEvidenceAuthority(cfg, executionJobRepo, buildRepo)
	if evidenceErr != nil {
		return serverRuntime{}, evidenceErr
	}
	var evidenceHandler *handler.ExecutionEvidenceHandler
	if evidenceAuthority != nil {
		evidenceHandler = &handler.ExecutionEvidenceHandler{Authority: evidenceAuthority}
	}
	if workspaceHelperErr := configureWorkspaceHelperServices(cfg, workspaceHelperHandler, executionJobRepo, buildRepo, workspaceRevisionRepo, checkoutResolver, artifactRepo, artifactResolver, cacheEntryRepo, cleanup, evidenceHandler, evidenceAuthority); workspaceHelperErr != nil {
		return serverRuntime{}, fmt.Errorf("failed to configure workspace helper services: %w", workspaceHelperErr)
	}
	buildHandler.SetVersionTagService(versionTagService)
	buildHandler.SetProjectService(projectService)
	buildHandler.SetJobService(jobService)
	artifactHandler := handler.NewArtifactHandler(artifactService)
	artifactHandler.SetVersionTagService(versionTagService)
	artifactHandler.SetProjectService(projectService)
	artifactHandler.SetJobService(jobService)
	jobHandler := handler.NewJobHandler(jobService)
	projectHandler := handler.NewProjectHandler(projectService, jobService)
	projectHandler.SetSCMDiscovery(scmAdminService)
	jobService.WithSCMDiscovery(scmAdminService)
	publicHandler := handler.NewPublicHandler(projectService, buildService, jobService)
	var resolveNativeAuth func(context.Context) service.NativeAuthLifecycle
	var localRecovery *service.LocalAuthRecovery
	var disableOrdinaryOIDC bool
	var oidcLogin *auth.OIDCLoginFlow
	var authProviderAdmin *service.AuthProviderAdministration
	loginRequests := repositorypostgres.NewOIDCLoginRepository(db)
	if authMode == auth.ModeOIDC {
		nativeAuth, nativeErr := configureNativeAuthentication(ctx, cfg, db, userRepo, userService, loginRequests)
		if nativeErr != nil {
			return serverRuntime{}, nativeErr
		}
		localRecovery, disableOrdinaryOIDC = nativeAuth.recovery, nativeAuth.disableOrdinaryOIDC
		oidcLogin, authProviderAdmin = nativeAuth.login, nativeAuth.providers
		if completion != nil {
			resolveNativeAuth = managedNativeAuthResolver(db, policy, &nativeAuth.descriptor)
		}
	}
	var directoryReconciler *service.DirectoryReconciler
	directoryStore := effectiveDirectoryStore{login: oidcLogin}
	if !preflight && !disableOrdinaryOIDC && directoryStore.enableAtStartup(ctx, completion, resolveNativeAuth) {
		var active func(domain.DirectoryScope) bool
		if completion != nil {
			active = func(scope domain.DirectoryScope) bool {
				return directoryStore.registrationEffective(ctx, scope) && directoryStore.authorityCurrent(ctx, false)
			}
		}
		var directoryErr error
		directoryReconciler, directoryStore.DirectoryRepository, directoryErr = configureDirectory(ctx, oidcLogin, db, active)
		if directoryErr != nil {
			return serverRuntime{}, fmt.Errorf("failed to configure directory reconciliation: %w", directoryErr)
		}
	}
	var projectRoles auth.ProjectRoleLookup = projectMembershipService
	directoryAdmin := service.NewDirectoryAdministration(projectMembershipService, nil, domain.DirectoryScope{}, nil, 0)
	if directoryReconciler != nil {
		if directoryStore.resolve != nil {
			directoryReconciler.Store = directoryStore
		}
		projectRoles = directoryProjectRoles{ProjectMembershipService: projectMembershipService, store: directoryStore,
			scope: directoryReconciler.Provider.Scope(), issuers: directoryReconciler.Issuers}
		directoryAdmin = service.NewDirectoryAdministration(projectMembershipService, directoryStore, directoryReconciler.Provider.Scope(),
			directoryReconciler.Issuers, directoryReconciler.Stale)
	}
	bootstrapAdmins := auth.ParseBootstrapAdminEmails(cfg.BootstrapAdminEmails)
	if authMode == auth.ModeHeader {
		if bootstrapErr := userService.BootstrapAdmins(ctx, bootstrapAdmins); bootstrapErr != nil {
			return serverRuntime{}, fmt.Errorf("failed to provision bootstrap admins: %w", bootstrapErr)
		}
	}
	buildHandler.SetAuthorization(authMode, projectRoles)
	applicationReleaseHandler.SetAuthorization(authMode, projectRoles)
	artifactHandler.SetAuthorization(authMode, projectRoles)
	jobHandler.SetAuthorization(authMode, projectRoles)
	projectHandler.SetAuthorization(authMode, projectRoles)
	userHandler := handler.NewUserHandler(userService, authMode).WithAdministration(projectMembershipService, cfg.PublicURL).WithOIDCLogin(oidcLogin)
	if localRecovery != nil {
		userHandler.WithLocalRecoveryLogin()
	}
	serviceAccountRepo := repositorypostgres.NewServiceAccountRepository(db)
	serviceAccountService := service.NewServiceAccountService(serviceAccountRepo)
	credentialService := service.NewServiceAccountCredentialService(serviceAccountRepo, machineCredentials.Enabled, machineCredentials.DefaultLifetime, machineCredentials.MaxLifetime)
	serviceAccountHandler := handler.NewServiceAccountHandler(serviceAccountService, credentialService, authMode, cfg.PublicURL)
	serverInfoHandler := handler.NewServerInfoHandler()
	apiTokenHandler := handler.NewAPITokenHandler(apiTokenService).WithPublicOrigin(cfg.PublicURL)
	projectMembershipHandler := handler.NewProjectMembershipHandler(projectMembershipService, authMode).WithProjectRoleLookup(projectRoles)
	versionTagHandler := handler.NewVersionTagHandler(versionTagService, jobService, artifactService, versionTagRepo)
	versionTagHandler.SetAuthorization(authMode, projectRoles)
	credentialHandler := handler.NewSourceCredentialHandler(sourceCredentialService)
	credentialHandler.SetAuthorization(authMode)
	scmHandler := handler.NewSCMHandler(scmAdminService)
	scmHandler.SetAuthorization(authMode)
	notificationHandler := handler.NewNotificationHandler(nil)
	notificationHandler.SetAdminService(notificationService)
	notificationHandler.SetSlackWorkspaceIntegrationService(slackWorkspaceIntegrationService)
	notificationHandler.SetPersonalSlackIdentityService(personalSlackIdentityService)
	notificationHandler.SetAuthorization(authMode)
	if authMode == auth.ModeDisabled {
		notificationHandler = handler.NewNotificationHandler(buildNotificationService)
		notificationHandler.SetAdminService(notificationService)
		notificationHandler.SetSlackWorkspaceIntegrationService(slackWorkspaceIntegrationService)
		notificationHandler.SetPersonalSlackIdentityService(personalSlackIdentityService)
		notificationHandler.SetAuthorization(authMode)
	}
	githubWebhookResolver := webhooksvc.NewGitHubConnectionResolver(scmConnectionRepo, platformsecret.NewEnvResolver())
	readyHandler := handler.NewReadinessHandler(handler.ReadinessCheckFunc(func(ctx context.Context) error {
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()

		if err := db.PingContext(checkCtx); err != nil {
			return err
		}

		const readinessQuery = `
			SELECT
				to_regclass('public.goose_db_version') IS NOT NULL
				AND to_regclass('public.builds') IS NOT NULL
				AND to_regclass('public.build_jobs') IS NOT NULL
		`
		var ready bool
		if err := db.QueryRowContext(checkCtx, readinessQuery).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			return errors.New("database schema not ready")
		}
		return nil
	}))

	var sessionManager *auth.CookieSessionManager
	var authHandler *handler.AuthHandler
	var localRecoveryHandler *handler.LocalAuthRecoveryHandler
	var recoverySessions auth.LocalRecoverySessionAuthenticator
	auditService, sessionSecret, auditErr := configureAuditReads(cfg, authMode, repositorypostgres.NewAuditEventRepository(db),
		authorization.NewAuthorizer(false, projectMembershipService))
	if auditErr != nil {
		return serverRuntime{}, auditErr
	}
	if authMode == auth.ModeHeader && sessionSecret == "" {
		log.Print("WARNING: audit reads unavailable: configure SESSION_SECRET or SESSION_SECRET_FILE")
	}
	if authMode == auth.ModeOIDC {
		createdSessionManager, sessionErr := configureNativeSessions(cfg, sessionSecret)
		if sessionErr != nil {
			return serverRuntime{}, sessionErr
		}
		sessionManager = createdSessionManager
		recoveryHandler, recoveryErr := handler.NewLocalAuthRecoveryHandler(localRecovery, sessionManager, cfg.PublicURL)
		if recoveryErr != nil {
			return serverRuntime{}, errors.New("native authentication requires a canonical HTTPS public origin")
		}
		if localRecovery != nil {
			localRecoveryHandler = recoveryHandler
			recoverySessions = localRecovery
		}

		authHandler = handler.NewDurableAuthHandler(oidcLogin, sessionManager, userService, handler.AuthHandlerConfig{
			PostLoginRedirectURL:  cfg.AuthPostLoginRedirectURL,
			PostLogoutRedirectURL: cfg.AuthPostLogoutRedirectURL,
		})
	}

	authMiddleware := auth.Middleware(auth.MiddlewareConfig{
		Mode:                authMode,
		Sessions:            sessionManager,
		APITokens:           apiTokenService,
		LocalRecovery:       recoverySessions,
		DisableOIDCSessions: disableOrdinaryOIDC,
	}, userService)
	if preflight {
		return serverRuntime{}, nil
	}
	webhookMetrics := serverWebhookMetrics()
	webhookService.SetMetrics(webhookMetrics)
	eventHandler := handler.NewEventHandler(jobService, webhookService, webhookMetrics, githubWebhookResolver)
	router := apphttp.NewRouter(
		buildHandler,
		artifactHandler,
		jobHandler,
		projectHandler,
		versionTagHandler,
		credentialHandler,
		eventHandler,
		cfg.PushEventSecret,
		apphttp.WithAuthHandler(authHandler),
		apphttp.WithLocalAuthRecoveryHandler(localRecoveryHandler),
		apphttp.WithoutOrdinaryOIDC(disableOrdinaryOIDC),
		apphttp.WithAuthMiddleware(authMiddleware),
		apphttp.WithMachineCredentials(credentialService),
		apphttp.WithSCMHandler(scmHandler),
		apphttp.WithNotificationHandler(notificationHandler),
		apphttp.WithUserHandler(userHandler),
		apphttp.WithAuthProviderHandler(handler.NewAuthProviderHandler(authProviderAdmin, cfg.PublicURL)),
		apphttp.WithAuditHandler(handler.NewAuditHandler(auditService, authMode)),
		apphttp.WithDirectoryHandler(handler.NewDirectoryHandler(directoryAdmin, cfg.PublicURL)),
		apphttp.WithServiceAccountHandler(serviceAccountHandler),
		apphttp.WithServerInfoHandler(serverInfoHandler),
		apphttp.WithAPITokenHandler(apiTokenHandler),
		apphttp.WithProjectMembershipHandler(projectMembershipHandler),
		apphttp.WithWorkerHandler(workerHandler),
		apphttp.WithWorkspaceHelperHandler(workspaceHelperHandler),
		apphttp.WithPublicHandler(publicHandler),
		apphttp.WithApplicationReleaseHandler(applicationReleaseHandler),
		apphttp.WithManagedNativeAuth(installationNativeAuthResolver(completion, resolveNativeAuth)),
	)
	mux := nethttp.NewServeMux()
	mux.Handle("/debug/vars", expvar.Handler())
	mux.Handle("/swagger/", httpSwagger.Handler(httpSwagger.URL("/swagger/doc.json")))
	mux.Handle("/readyz", nethttp.HandlerFunc(readyHandler.Ready))
	mux.Handle("/api/readyz", nethttp.HandlerFunc(readyHandler.Ready))
	mux.Handle("/", router)

	evidenceServer, evidenceListener, listenerErr := newExecutionEvidenceListener(cfg, evidenceHandler)
	if listenerErr != nil {
		return serverRuntime{}, listenerErr
	}
	return serverRuntime{handler: installationServerHandler(router, mux, completion), close: cleanup.close, run: func(ctx context.Context) {
		var wg sync.WaitGroup
		if evidenceServer != nil {
			wg.Go(func() { serveExecutionEvidence(ctx, evidenceServer, evidenceListener) })
		}
		wg.Go(func() { runOIDCLoginCleanup(ctx, loginRequests) })
		if directoryReconciler != nil {
			wg.Go(func() { directoryReconciler.Run(ctx) })
		}
		var scmDrain func(context.Context) error
		if scmStatusRecoveryDrain != nil {
			scmDrain = scmStatusRecoveryDrain.Run
		}
		wg.Go(func() {
			runInstallationBackground(ctx, completion, time.Second,
				releasesvc.NewRecoveryService(applicationReleaseService, 10*time.Second).Run,
				func(ctx context.Context) { jobService.RunArtifactTriggerRecovery(ctx, 10*time.Second) },
				backgroundDrain("notification", notificationRecoveryDrain.Run), backgroundDrain("scm status", scmDrain))
		})
		wg.Wait()
	}}, nil
}

func installationServerHandler(router nethttp.Handler, mux *nethttp.ServeMux, completion *service.InstallationCompletion) nethttp.Handler {
	isolated := apphttp.IsolateRESTCredentials(router, mux)
	if completion == nil {
		return isolated
	}
	return apphttp.GateInstallationAccess(isolated, completion.Confirmed,
		"/health", "/healthz", "/api/health", "/api/healthz", "/readyz", "/api/readyz")
}

func installationNativeAuthResolver(completion *service.InstallationCompletion, resolve func(context.Context) service.NativeAuthLifecycle) func(context.Context) service.NativeAuthLifecycle {
	if completion == nil {
		return nil
	}
	return func(ctx context.Context) service.NativeAuthLifecycle {
		if resolve != nil {
			if lifecycle := resolve(ctx); lifecycle.Policy.Mode == domain.InstallationLifecycleManaged {
				return lifecycle
			}
		}
		return service.NativeAuthLifecycle{Policy: domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged}, State: domain.InstallationBlocked}
	}
}

func backgroundDrain(name string, run func(context.Context) error) func(context.Context) {
	if run == nil {
		return nil
	}
	return func(ctx context.Context) {
		if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("%s recovery drain stopped with error: %v", name, err)
		}
	}
}

func runInstallationBackground(ctx context.Context, completion *service.InstallationCompletion, interval time.Duration, loops ...func(context.Context)) {
	if completion != nil && completion.Wait(ctx, interval) != nil {
		return
	}
	var workers sync.WaitGroup
	for _, loop := range loops {
		if ctx.Err() != nil {
			break
		}
		if loop == nil {
			continue
		}
		workers.Go(func() { loop(ctx) })
	}
	workers.Wait()
}

func databaseConfigError(err error) string {
	return fmt.Sprintf("failed to resolve database configuration: %v", err)
}

func configureAuditReads(cfg config.Config, mode auth.Mode, reader repository.AuditEventReader, authorizer authorization.Authorizer) (*service.AuditService, string, error) {
	if mode == auth.ModeDisabled {
		return nil, "", nil
	}
	secret, err := cfg.SessionSecretValue()
	if err != nil && mode == auth.ModeOIDC {
		return nil, "", fmt.Errorf("failed to resolve session secret: %w", err)
	}
	key, err := service.DeriveAuditCursorKey(secret)
	if err != nil {
		if mode == auth.ModeHeader {
			return service.NewUnavailableAuditService(authorizer), "", nil
		}
		return nil, "", fmt.Errorf("failed to configure audit cursors: %w", err)
	}
	audit, err := service.NewAuditService(reader, authorizer, key)
	if err != nil {
		return nil, "", fmt.Errorf("failed to configure audit reads: %w", err)
	}
	return audit, secret, nil
}

func newWorkspaceHelperHandler(cfg config.Config, executionJobs repository.ExecutionJobRepository, builds repository.BuildRepository) (*handler.WorkspaceHelperHandler, error) {
	return newWorkspaceHelperHandlerWithVerifier(cfg, executionJobs, builds, func(kubeconfig string, serviceAccount string) (service.WorkloadIdentityVerifier, error) {
		return kubernetesexec.NewWorkloadIdentityVerifier(kubeconfig, serviceAccount, cfg.WorkerKubernetesNamespace)
	})
}

func newExecutionEvidenceAuthority(cfg config.Config, jobs *repositorypostgres.ExecutionJobRepository, builds repository.BuildRepository) (*service.ExecutionEvidenceService, error) {
	if cfg.KubernetesEvidenceListenAddr == "" && cfg.KubernetesEvidenceTLSCertFile == "" && cfg.KubernetesEvidenceTLSKeyFile == "" {
		return nil, nil
	}
	if !cfg.WorkspaceHelperCapabilityEnabled || jobs == nil || cfg.KubernetesEvidenceListenAddr == "" || cfg.KubernetesEvidenceTLSCertFile == "" || cfg.KubernetesEvidenceTLSKeyFile == "" {
		return nil, errors.New("execution evidence requires workspace helper capabilities, Postgres and private TLS listener settings")
	}
	verifier, err := kubernetesexec.NewWorkloadIdentityVerifier(cfg.WorkspaceHelperKubeconfig, cfg.WorkspaceHelperServiceAccount, cfg.WorkerKubernetesNamespace)
	if err != nil {
		return nil, err
	}
	secret, err := cfg.WorkspaceHelperCapabilitySecretValue()
	if err != nil {
		return nil, err
	}
	capabilities, err := service.NewWorkspaceHelperCapabilityService(jobs, builds, verifier, secret)
	if err != nil {
		return nil, err
	}
	return service.NewExecutionEvidenceService(capabilities, kubernetesexec.EvidenceIdentityVerifier{Workloads: verifier, Evidence: jobs}, jobs)
}

func newExecutionEvidenceListener(cfg config.Config, evidenceHandler *handler.ExecutionEvidenceHandler) (*nethttp.Server, net.Listener, error) {
	if evidenceHandler == nil {
		return nil, nil, nil
	}
	certificate, err := tls.LoadX509KeyPair(cfg.KubernetesEvidenceTLSCertFile, cfg.KubernetesEvidenceTLSKeyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("load execution evidence TLS credentials: %w", err)
	}
	listener, err := net.Listen("tcp", cfg.KubernetesEvidenceListenAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("bind execution evidence TLS listener: %w", err)
	}
	mux := nethttp.NewServeMux()
	prefix, _, _ := strings.Cut(executionprotocol.ExchangePath, "/capabilities")
	mux.Handle(prefix+"/", evidenceHandler)
	mux.HandleFunc("GET /readyz", func(writer nethttp.ResponseWriter, _ *nethttp.Request) {
		writer.WriteHeader(nethttp.StatusNoContent)
	})
	return &nethttp.Server{
		Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}},
	}, listener, nil
}

func serveExecutionEvidence(ctx context.Context, server *nethttp.Server, listener net.Listener) {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		drain, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := server.Shutdown(drain); err != nil {
			_ = server.Close()
		}
	})
	if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, nethttp.ErrServerClosed) {
		log.Printf("execution evidence TLS listener failed: %v", err)
	}
	if !stop() {
		<-done
	}
}

func workspaceRevisionStoreFromConfig(cfg config.Config) (workspacepkg.WorkspaceRevisionStore, error) {
	settings := serverWorkspaceRevisionConfig(cfg)
	provider := strings.ToLower(strings.TrimSpace(settings.Provider))
	if provider == "" || provider == string(domain.StorageProviderFilesystem) {
		if strings.TrimSpace(settings.StorageRoot) == "" {
			return nil, nil
		}
	}
	return workspacepkg.ResolveWorkspaceRevisionStore(settings)
}

func serverWorkspaceRevisionConfig(cfg config.Config) workspacepkg.WorkspaceRevisionStoreConfig {
	return workspacepkg.WorkspaceRevisionStoreConfig{
		Provider:    cfg.WorkspaceRevisionStorageProvider,
		StorageRoot: cfg.WorkspaceRevisionStorageRoot,
		GCSBucket:   cfg.WorkspaceRevisionGCSBucket,
		GCSPrefix:   cfg.WorkspaceRevisionGCSPrefix,
		Strict:      cfg.WorkspaceRevisionStorageStrict,
	}
}

func serverCacheConfig(cfg config.Config) cachepkg.StoreConfig {
	return cachepkg.StoreConfig{Provider: cfg.WorkerCacheStorageProvider, StorageRoot: cfg.WorkerCacheStorageRoot,
		MaxSizeMB: cfg.WorkerCacheMaxSizeMB, GCSBucket: cfg.WorkerCacheGCSBucket, GCSPrefix: cfg.WorkerCacheGCSPrefix,
		GCSProject: cfg.WorkerCacheGCSProject, Strict: cfg.WorkerCacheStorageStrict}
}

func configureWorkspaceHelperServices(cfg config.Config, workspaceHelperHandler *handler.WorkspaceHelperHandler, executionJobs repository.ExecutionJobRepository, builds repository.BuildRepository, revisions repository.WorkspaceRevisionRepository, checkoutResolver *buildsvc.RepositoryAwareCheckoutResolver, dependencies ...any) error {
	var artifactRepo repository.ArtifactRepository
	var artifactResolver *artifact.StoreResolver
	var cacheEntries []repository.CacheEntryRepository
	var cleanup *runtimeCleanup
	var evidence *handler.ExecutionEvidenceHandler
	var evidenceAuthority *service.ExecutionEvidenceService
	for _, dependency := range dependencies {
		switch value := dependency.(type) {
		case repository.ArtifactRepository:
			artifactRepo = value
		case *artifact.StoreResolver:
			artifactResolver = value
		case repository.CacheEntryRepository:
			cacheEntries = append(cacheEntries, value)
		case *runtimeCleanup:
			cleanup = value
		case *handler.ExecutionEvidenceHandler:
			evidence = value
		case *service.ExecutionEvidenceService:
			evidenceAuthority = value
		}
	}
	if workspaceHelperHandler == nil {
		if cfg.KubernetesCacheHelperEnabled {
			return errors.New("kubernetes cache helper requires workspace helper capabilities")
		}
		return nil
	}
	workspaceRevisionStore, storeErr := workspaceRevisionStoreFromConfig(cfg)
	if storeErr != nil {
		return storeErr
	}
	cleanup.add(workspaceRevisionStore)
	archiveReader, archiveReaderOK := workspaceRevisionStore.(workspacepkg.WorkspaceRevisionArchiveReader)
	if workspaceRevisionStore == nil || !archiveReaderOK {
		return errors.New("workspace helper prepare requires workspace revision storage")
	}
	sourceArchives, sourceArchiveErr := service.NewServerSourceArchivePreparer(source.NewGitWorkspaceSourceResolver(), checkoutResolver)
	if sourceArchiveErr != nil {
		return sourceArchiveErr
	}
	prepareService, prepareErr := service.NewWorkspacePrepareService(service.WorkspacePrepareServiceConfig{
		CapabilityAuthorizer: workspaceHelperHandler.PrepareCapabilityAuthorizer(),
		ExecutionJobs:        executionJobs,
		Builds:               builds,
		WorkspaceRevisions:   revisions,
		RevisionArchives:     archiveReader,
		SourceArchives:       sourceArchives,
	})
	if prepareErr != nil {
		return prepareErr
	}
	workspaceHelperHandler.SetPrepareService(prepareService)
	publishService, publishErr := service.NewWorkspacePublishService(service.WorkspacePublishServiceConfig{
		CapabilityAuthorizer: workspaceHelperHandler.PrepareCapabilityAuthorizer(),
		ExecutionJobs:        executionJobs,
		WorkspaceRevisions:   revisions,
		RevisionStore:        workspaceRevisionStore,
		MaxUploadBytes:       int64(cfg.WorkspaceRevisionMaxUploadSizeMB) * 1024 * 1024,
		MaxUncompressedBytes: int64(cfg.WorkspaceRevisionMaxUncompressedSizeMB) * 1024 * 1024,
		MaxArchiveEntries:    cfg.WorkspaceRevisionMaxArchiveEntries,
	})
	if publishErr != nil {
		return publishErr
	}
	workspaceHelperHandler.SetPublishService(publishService)
	if evidence != nil {
		workspace, err := service.NewExecutionWorkspaceService(evidenceAuthority, prepareService, publishService)
		if err != nil {
			return err
		}
		evidence.Workspace = workspace
	}
	if cfg.KubernetesArtifactHelperEnabled {
		if artifactRepo == nil || artifactResolver == nil || artifactResolver.Default() == nil {
			return errors.New("kubernetes artifact helper requires artifact repository and store")
		}
		artifactService, artifactServiceErr := service.NewWorkspaceHelperArtifactService(service.WorkspaceHelperArtifactServiceConfig{CapabilityAuthorizer: workspaceHelperHandler.PrepareCapabilityAuthorizer(), ExecutionJobs: executionJobs, Builds: builds, Artifacts: artifactRepo, Collector: artifact.NewCollector(artifactResolver.Default()), Provider: artifactResolver.DefaultProvider()})
		if artifactServiceErr != nil {
			return artifactServiceErr
		}
		workspaceHelperHandler.SetArtifactService(artifactService)
		maxUploadBytes := int64(cfg.WorkspaceHelperMaxUploadSizeMB) * 1024 * 1024
		workspaceHelperHandler.SetArtifactMaxUploadBytes(maxUploadBytes)
		if evidence != nil {
			publications, ok := executionJobs.(repository.ExecutionArtifactCollectionRepository)
			if !ok {
				return errors.New("execution evidence requires a durable artifact collection repository")
			}
			artifacts, err := service.NewExecutionArtifactService(evidenceAuthority, publications, artifact.NewCollector(artifactResolver.Default()), artifactResolver.DefaultProvider())
			if err != nil {
				return err
			}
			evidence.Artifacts = artifacts
			evidence.ArtifactMaxUploadBytes = maxUploadBytes
		}
	}
	if cfg.KubernetesCacheHelperEnabled {
		if len(cacheEntries) != 1 || cacheEntries[0] == nil {
			return errors.New("kubernetes cache helper requires cache entry repository")
		}
		cacheStore, cacheErr := cachepkg.ResolveStore(serverCacheConfig(cfg))
		if cacheErr != nil {
			return cacheErr
		}
		cleanup.add(cacheStore)
		cacheService, cacheServiceErr := service.NewWorkspaceHelperCacheService(service.WorkspaceHelperCacheServiceConfig{CapabilityAuthorizer: workspaceHelperHandler.PrepareCapabilityAuthorizer(), ExecutionJobs: executionJobs, Builds: builds, Entries: cacheEntries[0], Store: cacheStore, MaxUncompressedBytes: int64(cfg.CacheArchiveMaxUncompressedSizeMB) * 1024 * 1024, MaxArchiveEntries: cfg.CacheArchiveMaxEntries})
		if cacheServiceErr != nil {
			return cacheServiceErr
		}
		workspaceHelperHandler.SetCacheService(cacheService)
		maxUploadBytes := int64(cfg.WorkspaceHelperCacheMaxUploadSizeMB) * 1024 * 1024
		workspaceHelperHandler.SetCacheMaxUploadBytes(maxUploadBytes)
		if evidence != nil {
			cache, err := service.NewExecutionCacheService(evidenceAuthority, cacheService)
			if err != nil {
				return err
			}
			evidence.Cache = cache
			evidence.CacheMaxUploadBytes = maxUploadBytes
		}
	}
	return nil
}

func newWorkspaceHelperHandlerWithVerifier(cfg config.Config, executionJobs repository.ExecutionJobRepository, builds repository.BuildRepository, newVerifier func(string, string) (service.WorkloadIdentityVerifier, error)) (*handler.WorkspaceHelperHandler, error) {
	if !cfg.WorkspaceHelperCapabilityEnabled {
		return nil, nil
	}
	capabilitySecret, err := cfg.WorkspaceHelperCapabilitySecretValue()
	if err != nil {
		return nil, err
	}
	verifier, err := newVerifier(cfg.WorkspaceHelperKubeconfig, cfg.WorkspaceHelperServiceAccount)
	if err != nil {
		return nil, err
	}
	capabilities, err := service.NewWorkspaceHelperCapabilityService(executionJobs, builds, verifier, capabilitySecret)
	if err != nil {
		return nil, err
	}
	return handler.NewWorkspaceHelperHandler(capabilities), nil
}

func cleanOIDCLoginRequests(ctx context.Context, store *repositorypostgres.OIDCLoginRepository) error {
	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return store.DeleteExpired(cleanupCtx)
}

func runOIDCLoginCleanup(ctx context.Context, store *repositorypostgres.OIDCLoginRepository) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if cleanupErr := cleanOIDCLoginRequests(ctx, store); cleanupErr != nil && ctx.Err() == nil {
				log.Print("could not clean expired OIDC login requests")
			}
		}
	}
}

type scmStatusBuildStore interface {
	GetByID(context.Context, string) (domain.Build, error)
	ListByJobID(context.Context, string) ([]domain.Build, error)
	ListSCMTerminalBuilds(context.Context, time.Time, time.Time, string, int) ([]domain.Build, error)
}

func configureSCMStatusRuntime(cfg config.Config, buildRepo scmStatusBuildStore, projectRepo repository.ProjectRepository, deliveryRepo repository.SCMStatusDeliveryRepository, connectionRepo checkoutResolverConnectionRepository, registrationRepo repository.SCMRepositoryRegistrationRepository) (scmStatusRuntime, error) {
	publisher, err := buildsvc.NewGitHubAppCommitStatusPublisher(buildsvc.GitHubAppCommitStatusPublisherConfig{
		Connections:   connectionRepo,
		Registrations: registrationRepo,
		Secrets:       platformsecret.NewEnvResolver(),
		GitHubApps:    platformgithubapp.NewClient(&nethttp.Client{Timeout: 30 * time.Second}),
	})
	if err != nil {
		return scmStatusRuntime{}, err
	}
	reporterImpl, err := buildsvc.NewSCMStatusReporter(buildsvc.SCMStatusReporterConfig{
		BuildRepo:     buildRepo,
		ProjectRepo:   projectRepo,
		DeliveryRepo:  deliveryRepo,
		Publisher:     publisher,
		PublicBaseURL: cfg.PublicURL,
		ClaimOwner:    defaultServerNotificationClaimOwner(),
	})
	if err != nil {
		return scmStatusRuntime{}, err
	}

	recoveryDrain, err := buildsvc.NewSCMStatusRecoveryDrain(buildsvc.SCMStatusRecoveryDrainConfig{
		ListTerminalBuilds: buildRepo.ListSCMTerminalBuilds,
		Reporter:           reporterImpl,
		Interval:           cfg.SCMStatusRecoveryInterval,
		BatchSize:          cfg.SCMStatusRecoveryBatchSize,
	})
	if err != nil {
		return scmStatusRuntime{}, err
	}

	return scmStatusRuntime{reporter: reporterImpl, reporterImpl: reporterImpl, recoveryDrain: recoveryDrain}, nil
}

func defaultServerNotificationClaimOwner() string {
	hostname, err := osServerHostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		hostname = "unknown-host"
	}
	return "server-" + hostname + "-" + fmt.Sprintf("%d", os.Getpid())
}

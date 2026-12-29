package http

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	nethttp "net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

// maxRequestBodySize is the default limit applied to POST/PUT/PATCH request
// bodies. Requests exceeding this size receive 413 Request Entity Too Large.
const maxRequestBodySize = 1 << 20 // 1 MiB

func administrationRequestID(next nethttp.Handler) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		humanMutation := (r.URL.Path == "/api/users" || strings.HasPrefix(r.URL.Path, "/api/users/")) &&
			(r.Method == nethttp.MethodPatch || r.Method == nethttp.MethodPost ||
				(strings.HasSuffix(r.URL.Path, "/oidc-approval") && (r.Method == nethttp.MethodPut || r.Method == nethttp.MethodDelete)))
		patMutation := (r.Method == nethttp.MethodPost && r.URL.Path == "/api/me/tokens") ||
			(r.Method == nethttp.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/me/tokens/"))
		projectMutation := (r.URL.Path == "/api/projects" || strings.HasPrefix(r.URL.Path, "/api/projects/")) &&
			(r.Method == nethttp.MethodPost || r.Method == nethttp.MethodPut || r.Method == nethttp.MethodPatch || r.Method == nethttp.MethodDelete)
		credentialMutation := (r.URL.Path == "/api/source-credentials" || strings.HasPrefix(r.URL.Path, "/api/source-credentials/")) &&
			(r.Method == nethttp.MethodPost || r.Method == nethttp.MethodPut || r.Method == nethttp.MethodDelete)
		scmMutation := strings.HasPrefix(r.URL.Path, "/api/settings/scm/") && (r.Method == nethttp.MethodPost || r.Method == nethttp.MethodPatch ||
			(strings.HasPrefix(r.URL.Path, "/api/settings/scm/connections/") && strings.Contains(r.URL.Path, "/project-grants/") &&
				(r.Method == nethttp.MethodPut || r.Method == nethttp.MethodDelete)))
		notificationMutation := (strings.HasPrefix(r.URL.Path, "/api/notification-") || r.URL.Path == "/api/settings/notifications/defaults" ||
			r.URL.Path == "/api/settings/integrations/slack") && r.Method != nethttp.MethodGet
		executionMutation := r.Method == nethttp.MethodPost && strings.HasPrefix(r.URL.Path, "/api/builds/") &&
			(strings.HasSuffix(r.URL.Path, "/cancel") || strings.HasSuffix(r.URL.Path, "/rerun") || strings.HasSuffix(r.URL.Path, "/retry"))
		artifactMutation := r.Method == nethttp.MethodPost && ((strings.HasPrefix(r.URL.Path, "/api/jobs/") && strings.HasSuffix(r.URL.Path, "/version-tags")) ||
			(strings.HasPrefix(r.URL.Path, "/api/application-releases/") && strings.HasSuffix(r.URL.Path, "/channels/stable")))
		jobMutation := ((r.URL.Path == "/api/jobs" || r.URL.Path == "/api/jobs/") && r.Method == nethttp.MethodPost) ||
			(strings.HasPrefix(r.URL.Path, "/api/jobs/") && r.Method == nethttp.MethodPut)
		providerMutation := authProviderAdminPath(r.URL.Path) && (r.Method == nethttp.MethodPost || r.Method == nethttp.MethodPatch)
		if humanMutation || patMutation || projectMutation || credentialMutation || scmMutation || notificationMutation || executionMutation || artifactMutation || jobMutation || providerMutation || serviceAccountAdminPath(r.URL.Path) || humanBearerAttempt(r) {
			r = r.Clone(r.Context())
			r.Header.Set(middleware.RequestIDHeader, uuid.NewString())
		}
		next.ServeHTTP(w, r)
	})
}

func serviceAccountAdminPath(value string) bool {
	const path = "/api/admin/service-accounts"
	return value == path || strings.HasPrefix(value, path+"/")
}

func authProviderAdminPath(value string) bool {
	const path = "/api/admin/auth/providers"
	return value == path || strings.HasPrefix(value, path+"/")
}

func recordServiceAccountAdministration(next nethttp.Handler) nethttp.Handler {
	admin := handler.RecordServiceAccountAdministration(next)
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if serviceAccountAdminPath(r.URL.Path) {
			admin.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type routerConfig struct {
	machineCredentials        MachineCredentials
	authMiddleware            func(nethttp.Handler) nethttp.Handler
	authHandler               *handler.AuthHandler
	localRecoveryHandler      *handler.LocalAuthRecoveryHandler
	disableOrdinaryOIDC       bool
	managedAuth               func(context.Context) service.NativeAuthLifecycle
	notificationHandler       *handler.NotificationHandler
	userHandler               *handler.UserHandler
	serviceAccountHandler     *handler.ServiceAccountHandler
	auditHandler              *handler.AuditHandler
	directoryHandler          *handler.DirectoryHandler
	authProviderHandler       *handler.AuthProviderHandler
	serverInfoHandler         *handler.ServerInfoHandler
	apiTokenHandler           *handler.APITokenHandler
	projectMembershipHandler  *handler.ProjectMembershipHandler
	workerHandler             *handler.WorkerHandler
	workspaceHelperHandler    *handler.WorkspaceHelperHandler
	scmHandler                *handler.SCMHandler
	publicHandler             *handler.PublicHandler
	applicationReleaseHandler *handler.ApplicationReleaseHandler
}

func WithApplicationReleaseHandler(applicationReleaseHandler *handler.ApplicationReleaseHandler) RouterOption {
	return func(cfg *routerConfig) { cfg.applicationReleaseHandler = applicationReleaseHandler }
}

type RouterOption func(*routerConfig)

func WithMachineCredentials(credentials MachineCredentials) RouterOption {
	return func(cfg *routerConfig) { cfg.machineCredentials = credentials }
}

func WithAuthMiddleware(middleware func(nethttp.Handler) nethttp.Handler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.authMiddleware = middleware
	}
}

func WithUserHandler(userHandler *handler.UserHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.userHandler = userHandler
	}
}

func WithServiceAccountHandler(accounts *handler.ServiceAccountHandler) RouterOption {
	return func(cfg *routerConfig) { cfg.serviceAccountHandler = accounts }
}

func WithAuditHandler(audit *handler.AuditHandler) RouterOption {
	return func(cfg *routerConfig) { cfg.auditHandler = audit }
}

func WithDirectoryHandler(directory *handler.DirectoryHandler) RouterOption {
	return func(cfg *routerConfig) { cfg.directoryHandler = directory }
}

func WithAuthProviderHandler(providers *handler.AuthProviderHandler) RouterOption {
	return func(cfg *routerConfig) { cfg.authProviderHandler = providers }
}

func WithNotificationHandler(notificationHandler *handler.NotificationHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.notificationHandler = notificationHandler
	}
}

func WithServerInfoHandler(serverInfoHandler *handler.ServerInfoHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.serverInfoHandler = serverInfoHandler
	}
}

func WithAPITokenHandler(apiTokenHandler *handler.APITokenHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.apiTokenHandler = apiTokenHandler
	}
}

func WithAuthHandler(authHandler *handler.AuthHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.authHandler = authHandler
	}
}

func WithLocalAuthRecoveryHandler(recovery *handler.LocalAuthRecoveryHandler) RouterOption {
	return func(cfg *routerConfig) { cfg.localRecoveryHandler = recovery }
}

func WithoutOrdinaryOIDC(disabled bool) RouterOption {
	return func(cfg *routerConfig) { cfg.disableOrdinaryOIDC = disabled }
}

func WithManagedNativeAuth(resolve func(context.Context) service.NativeAuthLifecycle) RouterOption {
	return func(cfg *routerConfig) { cfg.managedAuth = resolve }
}

func (cfg routerConfig) nativeAuthScope(next nethttp.HandlerFunc) nethttp.HandlerFunc {
	return func(w nethttp.ResponseWriter, req *nethttp.Request) {
		if _, present := service.NativeAuthLifecycleFromContext(req.Context()); !present {
			lifecycle := cfg.managedAuth(req.Context())
			req = req.WithContext(service.WithNativeAuthLifecycle(req.Context(), lifecycle))
		}
		next(w, req.WithContext(auth.WithNativeLifecycleResolver(req.Context(), cfg.managedAuth)))
	}
}

func (cfg routerConfig) managedAuthRoutes(router chi.Router, operations *operationRouter) {
	require := func(intent domain.InstallationIntent, next nethttp.HandlerFunc) nethttp.HandlerFunc {
		return cfg.nativeAuthScope(func(w nethttp.ResponseWriter, req *nethttp.Request) {
			lifecycle, _ := service.NativeAuthLifecycleFromContext(req.Context())
			if !lifecycle.Allows(intent) {
				w.Header().Set("Cache-Control", "no-store")
				if lifecycle.State == domain.InstallationBlocked {
					nethttp.Error(w, "authentication unavailable", nethttp.StatusServiceUnavailable)
				} else {
					nethttp.NotFound(w, req)
				}
				return
			}
			next(w, req)
		})
	}
	if cfg.localRecoveryHandler != nil {
		recovery := require(domain.InstallationIntentRecovery, cfg.localRecoveryHandler.Login)
		router.Get("/auth/recovery/login", recovery)
		router.Post("/auth/recovery/login", recovery)
		router.Post("/auth/logout", cfg.localRecoveryHandler.ManagedLogout)
	}
	if cfg.authHandler == nil {
		return
	}
	login := require(domain.InstallationIntentNormal, cfg.authHandler.Login)
	router.Get("/auth/login", login)
	router.Get("/auth/login/{registrationID}", login)
	ordinary := require(domain.InstallationIntentNormal, cfg.authHandler.Callback)
	callback := ordinary
	if cfg.authProviderHandler != nil && cfg.userHandler != nil && cfg.authMiddleware != nil {
		verification := cfg.nativeAuthScope(func(w nethttp.ResponseWriter, req *nethttp.Request) {
			lifecycle, _ := service.NativeAuthLifecycleFromContext(req.Context())
			if !lifecycle.Allows(domain.InstallationIntentNormal) && !lifecycle.Allows(domain.InstallationIntentRecovery) {
				w.Header().Set("Cache-Control", "no-store")
				nethttp.Error(w, "authentication unavailable", nethttp.StatusServiceUnavailable)
				return
			}
			cfg.authProviderHandler.Callback(w, req)
		})
		verify := operations.authenticateInteractive(cfg.userHandler.RequireOIDCApprovalAdministrator(verification))
		router.Post("/auth/callback/{registrationID}", func(w nethttp.ResponseWriter, req *nethttp.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			verify.ServeHTTP(w, req)
		})
		callback = func(w nethttp.ResponseWriter, req *nethttp.Request) {
			if auth.IsAuthProviderVerificationCallback(req.URL.Query()) {
				verification(w, req)
				return
			}
			ordinary(w, req)
		}
	}
	router.Get("/auth/callback/{registrationID}", callback)
}

func WithProjectMembershipHandler(projectMembershipHandler *handler.ProjectMembershipHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.projectMembershipHandler = projectMembershipHandler
	}
}

func WithWorkerHandler(workerHandler *handler.WorkerHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.workerHandler = workerHandler
	}
}

func WithWorkspaceHelperHandler(workspaceHelperHandler *handler.WorkspaceHelperHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.workspaceHelperHandler = workspaceHelperHandler
	}
}

func WithSCMHandler(scmHandler *handler.SCMHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.scmHandler = scmHandler
	}
}

func WithPublicHandler(publicHandler *handler.PublicHandler) RouterOption {
	return func(cfg *routerConfig) {
		cfg.publicHandler = publicHandler
	}
}

func NewRouter(buildHandler *handler.BuildHandler, artifactHandler *handler.ArtifactHandler, jobHandler *handler.JobHandler, projectHandler *handler.ProjectHandler, versionTagHandler *handler.VersionTagHandler, credentialHandler *handler.SourceCredentialHandler, eventHandler *handler.EventHandler, pushEventSecret string, options ...RouterOption) nethttp.Handler {
	cfg := routerConfig{}
	for _, option := range options {
		option(&cfg)
	}
	if cfg.managedAuth != nil && cfg.authMiddleware != nil {
		legacyAuth := cfg.authMiddleware
		cfg.authMiddleware = func(next nethttp.Handler) nethttp.Handler {
			authenticate := legacyAuth(next)
			scoped := cfg.nativeAuthScope(func(w nethttp.ResponseWriter, req *nethttp.Request) {
				lifecycle, _ := service.NativeAuthLifecycleFromContext(req.Context())
				if lifecycle.State == domain.InstallationBlocked {
					w.Header().Set("Cache-Control", "no-store")
					nethttp.Error(w, "authentication unavailable", nethttp.StatusServiceUnavailable)
					return
				}
				authenticate.ServeHTTP(w, req)
			})
			return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
				if _, bearer := auth.BearerToken(req); bearer {
					authenticate.ServeHTTP(w, req)
					return
				}
				scoped(w, req)
			})
		}
	}

	r := chi.NewRouter()
	policies := newRESTOperationPolicies()
	operations := &operationRouter{Mux: r, policies: policies, credentials: cfg.machineCredentials, authMiddleware: cfg.authMiddleware}

	r.Use(administrationRequestID)
	r.Use(middleware.RequestID)
	if cfg.authProviderHandler != nil {
		r.Use(func(next nethttp.Handler) nethttp.Handler {
			return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
				if authProviderAdminPath(req.URL.Path) {
					w.Header().Set("Cache-Control", "no-store")
				}
				next.ServeHTTP(w, req)
			})
		})
	}
	if cfg.serviceAccountHandler != nil {
		r.Use(recordServiceAccountAdministration)
	}
	r.Use(operations.logAccess)
	r.Use(middleware.Recoverer)
	r.Use(operations.authenticate)
	r.Use(operations.authorizePATDispatch)
	r.Use(limitRequestBody(maxRequestBodySize))

	// Keep bare health endpoints for simple infra probes.
	r.Get("/health", handler.Health)
	r.Get("/healthz", handler.Health)
	if cfg.managedAuth != nil {
		cfg.managedAuthRoutes(r, operations)
	} else if cfg.localRecoveryHandler != nil {
		r.Get("/auth/recovery/login", cfg.localRecoveryHandler.Login)
		r.Post("/auth/recovery/login", cfg.localRecoveryHandler.Login)
		r.Post("/auth/logout", cfg.localRecoveryHandler.Logout)
	}
	if cfg.managedAuth == nil && cfg.authHandler != nil {
		ordinaryOIDC := !cfg.disableOrdinaryOIDC && cfg.localRecoveryHandler == nil
		if ordinaryOIDC {
			r.Get("/auth/login", cfg.authHandler.Login)
			r.Get("/auth/login/{registrationID}", cfg.authHandler.Login)
		}
		callback := func(w nethttp.ResponseWriter, req *nethttp.Request) {
			if !ordinaryOIDC {
				nethttp.NotFound(w, req)
				return
			}
			cfg.authHandler.Callback(w, req)
		}
		if cfg.authProviderHandler != nil && cfg.userHandler != nil && cfg.authMiddleware != nil {
			verify := operations.authenticateInteractive(cfg.userHandler.RequireOIDCApprovalAdministrator(nethttp.HandlerFunc(cfg.authProviderHandler.Callback)))
			r.Post("/auth/callback/{registrationID}", func(w nethttp.ResponseWriter, req *nethttp.Request) {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Referrer-Policy", "no-referrer")
				verify.ServeHTTP(w, req)
			})
			ordinary := callback
			callback = func(w nethttp.ResponseWriter, req *nethttp.Request) {
				if auth.IsAuthProviderVerificationCallback(req.URL.Query()) {
					cfg.authProviderHandler.Callback(w, req)
					return
				}
				ordinary(w, req)
			}
		}
		if ordinaryOIDC {
			r.Post("/auth/logout", cfg.authHandler.Logout)
		}
		r.Get("/auth/callback/{registrationID}", callback)
	}

	r.Route("/api", func(r chi.Router) {
		r.Get("/health", handler.Health)
		r.Get("/healthz", handler.Health)
		if cfg.serverInfoHandler != nil {
			r.Group(func(r chi.Router) {
				if cfg.authMiddleware != nil {
					r.Use(operations.authenticateInteractive)
				}
				r.Get("/info", cfg.serverInfoHandler.GetInfo)
			})
		}
		if cfg.userHandler != nil {
			authConfig := cfg.userHandler.GetAuthConfig
			if cfg.managedAuth != nil {
				authConfig = cfg.nativeAuthScope(authConfig)
			}
			r.Get("/auth/config", authConfig)
		}
		if cfg.notificationHandler != nil {
			if cfg.notificationHandler.HasSampleSender() {
				r.Post("/dev/notifications/sample-build", cfg.notificationHandler.SendSampleBuildFailure)
			}
		}
		if cfg.publicHandler != nil {
			r.Route("/public", func(r chi.Router) {
				r.Get("/projects", cfg.publicHandler.ListProjects)
				r.Get("/projects/{slug}", cfg.publicHandler.GetProject)
				r.Get("/projects/{slug}/builds", cfg.publicHandler.ListProjectBuilds)
				r.Get("/projects/{slug}/builds/{buildID}", cfg.publicHandler.GetProjectBuild)
			})
		}
		if cfg.workspaceHelperHandler != nil {
			r.Post("/internal/workspace-helper/capabilities", cfg.workspaceHelperHandler.ExchangeCapability)
			r.Post("/internal/workspace-helper/prepare", cfg.workspaceHelperHandler.PrepareWorkspace)
			r.Post("/internal/workspace-helper/publish", cfg.workspaceHelperHandler.PublishWorkspace)
			r.Post("/internal/workspace-helper/cache/restore", cfg.workspaceHelperHandler.RestoreCache)
			r.Post("/internal/workspace-helper/cache/publish-claim", cfg.workspaceHelperHandler.ClaimCachePublish)
			r.Post("/internal/workspace-helper/cache/publish-claim/release", cfg.workspaceHelperHandler.ReleaseCachePublishClaim)
			r.Post("/internal/workspace-helper/cache/save", cfg.workspaceHelperHandler.SaveCache)
			r.Post("/internal/workspace-helper/artifacts/plan", cfg.workspaceHelperHandler.PlanArtifacts)
			r.Post("/internal/workspace-helper/artifacts/upload", cfg.workspaceHelperHandler.UploadArtifact)
		}

		r.Route("/events", func(r chi.Router) {
			r.Use(requireSecret(pushEventSecret))
			r.Post("/push", eventHandler.IngestPushEvent)
		})

		r.Route("/webhooks", func(r chi.Router) {
			r.Post("/github/apps/{registrationID}", eventHandler.IngestGitHubWebhook)
		})

		if accounts := cfg.serviceAccountHandler; accounts != nil {
			r.Group(func(r chi.Router) {
				if cfg.authMiddleware != nil {
					r.Use(operations.authenticateInteractive)
				}
				r.Use(accounts.RequireAdministrator)
				r.Post("/admin/service-accounts", accounts.Create)
				r.Get("/admin/service-accounts", accounts.List)
				r.Get("/admin/service-accounts/{id}", accounts.Get)
				r.Patch("/admin/service-accounts/{id}", accounts.Update)
				r.Put("/admin/service-accounts/{id}/projects/{projectID}", accounts.Grant)
				r.Delete("/admin/service-accounts/{id}/projects/{projectID}", accounts.RemoveGrant)
				r.Post("/admin/service-accounts/{id}/disable", accounts.Disable)
				r.Post("/admin/service-accounts/{id}/reactivate", accounts.Reactivate)
				r.Post("/admin/service-accounts/{id}/credentials", accounts.IssueCredential)
				r.Get("/admin/service-accounts/{id}/credentials", accounts.ListCredentials)
				r.Delete("/admin/service-accounts/{id}/credentials/{credentialID}", accounts.RevokeCredential)
			})
		}

		r.Group(func(r chi.Router) {
			if cfg.authMiddleware != nil {
				r.Use(operations.authenticateInteractive)
			}

			if audit := cfg.auditHandler; audit != nil {
				r.Get("/admin/audit-events", audit.ListSystem)
				r.Get("/projects/{id}/audit-events", audit.ListProject)
			}
			if directory := cfg.directoryHandler; directory != nil {
				r.With(directory.RequireAdministrator).Route("/admin/directory", func(r chi.Router) {
					r.Get("/mappings", directory.List)
					r.Post("/mappings", directory.Create)
					r.Patch("/mappings/{id}", directory.Update)
					r.Delete("/mappings/{id}", directory.Delete)
					r.Get("/mappings/{id}/status", directory.Status)
					r.Get("/provenance", directory.Provenance)
				})
			}
			r.Get("/queue", buildHandler.ListQueue)
			if cfg.workerHandler != nil {
				r.Get("/workers", cfg.workerHandler.ListWorkers)
			}

			if cfg.userHandler != nil {
				r.With(cfg.userHandler.RequireOIDCApprovalAdministrator).Get("/admin/oidc/registrations", cfg.userHandler.ListOIDCRegistrations)
				if providers := cfg.authProviderHandler; providers != nil {
					r.With(cfg.userHandler.RequireOIDCApprovalAdministrator).Route("/admin/auth/providers", func(r chi.Router) {
						r.Get("/", providers.Get)
						r.Patch("/", providers.Patch)
						r.Get("/revisions", providers.History)
						r.Post("/verifications", providers.Create)
						r.Get("/verifications/{id}", providers.Status)
						r.Post("/verifications/{id}/providers/{provider_id}/authorize", providers.Authorize)
					})
				}
				r.Get("/me", cfg.userHandler.GetMe)
				if cfg.apiTokenHandler != nil {
					r.Get("/me/tokens", cfg.apiTokenHandler.ListMyTokens)
					r.Post("/me/tokens", cfg.apiTokenHandler.CreateMyToken)
					r.Delete("/me/tokens/{token_id}", cfg.apiTokenHandler.RevokeMyToken)
				}
				r.Route("/users", func(r chi.Router) {
					r.Get("/", cfg.userHandler.ListUsers)
					r.Post("/", cfg.userHandler.CreateUser)
					r.Get("/{id}", cfg.userHandler.GetUser)
					r.Patch("/{id}", cfg.userHandler.UpdateUser)
					r.Post("/{id}/disable", cfg.userHandler.DisableUser)
					r.Post("/{id}/reactivate", cfg.userHandler.ReactivateUser)
					r.Get("/{id}/memberships", cfg.userHandler.ListMemberships)
					r.Group(func(r chi.Router) {
						r.Use(cfg.userHandler.RequireOIDCApprovalAdministrator)
						r.Get("/{id}/oidc-approval", cfg.userHandler.GetOIDCApproval)
						r.Put("/{id}/oidc-approval", cfg.userHandler.SetOIDCApproval)
						r.Delete("/{id}/oidc-approval", cfg.userHandler.RevokeOIDCApproval)
					})
				})
			}

			if cfg.notificationHandler != nil {
				r.Get("/me/slack-identity", cfg.notificationHandler.GetMySlackIdentity)
				r.Post("/me/slack-identity/resolve", cfg.notificationHandler.ResolveMySlackIdentity)
				r.Post("/me/slack-identity", cfg.notificationHandler.CreateMySlackIdentity)
				r.Patch("/me/slack-identity", cfg.notificationHandler.PatchMySlackIdentity)
				r.Delete("/me/slack-identity", cfg.notificationHandler.DeleteMySlackIdentity)
				r.Get("/me/notification-targets/email", cfg.notificationHandler.GetMyEmailTarget)
				r.Post("/me/notification-targets/email", cfg.notificationHandler.EnsureMyEmailTarget)
				r.Put("/me/notification-targets/email", cfg.notificationHandler.SetMyEmailTarget)
				r.Get("/me/notification-preferences/commit-author-failures", cfg.notificationHandler.GetMyCommitAuthorFailureNotificationPreference)
				r.Put("/me/notification-preferences/commit-author-failures", cfg.notificationHandler.SetMyCommitAuthorFailureNotificationPreference)
				r.Get("/me/notification-preferences/commit-author-successes", cfg.notificationHandler.GetMyCommitAuthorSuccessNotificationPreference)
				r.Put("/me/notification-preferences/commit-author-successes", cfg.notificationHandler.SetMyCommitAuthorSuccessNotificationPreference)
				r.Get("/settings/notifications/defaults", cfg.notificationHandler.GetNotificationDefaults)
				r.Put("/settings/notifications/defaults", cfg.notificationHandler.SetNotificationDefaults)
				r.Get("/settings/integrations/slack", cfg.notificationHandler.GetSlackWorkspaceIntegration)
				r.Put("/settings/integrations/slack", cfg.notificationHandler.PutSlackWorkspaceIntegration)
				r.Patch("/settings/integrations/slack", cfg.notificationHandler.PatchSlackWorkspaceIntegration)
				r.Delete("/settings/integrations/slack", cfg.notificationHandler.DeleteSlackWorkspaceIntegration)
				r.Post("/settings/integrations/slack/test", cfg.notificationHandler.TestSlackWorkspaceIntegration)
				r.Route("/notification-targets", func(r chi.Router) {
					r.Get("/", cfg.notificationHandler.ListTargets)
					r.Post("/", cfg.notificationHandler.CreateTarget)
					r.Patch("/{targetID}", cfg.notificationHandler.UpdateTarget)
					r.Delete("/{targetID}", cfg.notificationHandler.DeleteTarget)
				})
				r.Route("/notification-subscriptions", func(r chi.Router) {
					r.Get("/", cfg.notificationHandler.ListSubscriptions)
					r.Post("/", cfg.notificationHandler.CreateSubscription)
					r.Patch("/{subscriptionID}", cfg.notificationHandler.UpdateSubscription)
					r.Delete("/{subscriptionID}", cfg.notificationHandler.DeleteSubscription)
				})
			}

			if cfg.scmHandler != nil {
				r.Route("/settings/scm", func(r chi.Router) {
					r.Route("/github-apps", func(r chi.Router) {
						r.Get("/", cfg.scmHandler.ListGitHubAppRegistrations)
						r.Post("/", cfg.scmHandler.CreateGitHubAppRegistration)
						r.Get("/{registrationID}", cfg.scmHandler.GetGitHubAppRegistration)
					})
					r.Route("/connections", func(r chi.Router) {
						r.Get("/", cfg.scmHandler.ListConnections)
						r.Post("/github-app-installations", cfg.scmHandler.CreateGitHubAppInstallationConnection)
						r.Get("/{connectionID}", cfg.scmHandler.GetConnection)
						r.Patch("/{connectionID}", cfg.scmHandler.PatchConnection)
						r.Post("/{connectionID}/test", cfg.scmHandler.TestConnection)
						r.Get("/{connectionID}/project-grants", cfg.scmHandler.ListProjectGrants)
						r.Put("/{connectionID}/project-grants/{projectID}", cfg.scmHandler.GrantProject)
						r.Delete("/{connectionID}/project-grants/{projectID}", cfg.scmHandler.RevokeProject)
					})
					r.Route("/repositories", func(r chi.Router) {
						r.Get("/", cfg.scmHandler.ListRegisteredRepositories)
						r.Post("/", cfg.scmHandler.CreateRegisteredRepository)
						r.Get("/{repositoryID}", cfg.scmHandler.GetRegisteredRepository)
						r.Post("/{repositoryID}/refresh", cfg.scmHandler.RefreshRegisteredRepository)
					})
				})
			}

			r.Route("/builds", func(r chi.Router) {
				r.Post("/", buildHandler.CreateBuild)
				r.Post("/pipeline", buildHandler.CreatePipelineBuild)
				r.Post("/repo", buildHandler.CreateRepoBuild)
				r.Post("/jobs/{jobID}/retry", buildHandler.RetryJob)
				r.Get("/", buildHandler.ListBuilds)
				policies.registerRead(r, "/api/builds", "/{buildID}", buildHandler.GetBuild, domain.APITokenScopeBuildRead)
				if cfg.applicationReleaseHandler != nil {
					r.Get("/{buildID}/application-release", cfg.applicationReleaseHandler.GetByBuild)
				}
				r.Get("/{buildID}/artifact-triggers", buildHandler.GetBuildArtifactTriggers)
				r.Post("/{buildID}/rerun", buildHandler.RerunBuild)
				r.Get("/{buildID}/steps", buildHandler.GetBuildSteps)
				r.Get("/{buildID}/steps/{stepIndex}/logs", buildHandler.GetBuildStepLogs)
				r.Get("/{buildID}/steps/{stepIndex}/logs/stream", buildHandler.StreamBuildStepLogs)
				r.Get("/{buildID}/logs", buildHandler.GetBuildLogs)
				r.Get("/{buildID}/artifacts", buildHandler.GetBuildArtifacts)
				policies.registerRead(r, "/api/builds", "/{buildID}/artifacts/{artifactID}/download", buildHandler.DownloadBuildArtifact, domain.APITokenScopeArtifactRead)
				r.Post("/{buildID}/queue", buildHandler.QueueBuild)
				r.Post("/{buildID}/start", buildHandler.StartBuild)
				r.Post("/{buildID}/complete", buildHandler.CompleteBuild)
				r.Post("/{buildID}/fail", buildHandler.FailBuild)
				r.Post("/{buildID}/cancel", buildHandler.CancelBuild)
			})
			r.Post("/artifact-trigger-deliveries/{deliveryID}/retry", buildHandler.RetryArtifactTriggerDelivery)
			if cfg.applicationReleaseHandler != nil {
				r.Get("/application-releases/{releaseID}", cfg.applicationReleaseHandler.Get)
				r.Post("/application-releases/{releaseID}/channels/stable", cfg.applicationReleaseHandler.PromoteStable)
			}

			r.Route("/jobs", func(r chi.Router) {
				r.Post("/", jobHandler.CreateJob)
				r.Get("/", jobHandler.ListJobs)
				r.Get("/resolve", jobHandler.ResolveJob)
				policies.registerRead(r, "/api/jobs", "/{jobID}", jobHandler.GetJob, domain.APITokenScopeBuildRead)
				r.Put("/{jobID}", jobHandler.UpdateJob)
				r.Get("/{jobID}/builds", jobHandler.ListJobBuilds)
				r.Post("/{jobID}/run", jobHandler.RunNow)
				if versionTagHandler != nil {
					r.Post("/{jobID}/version-tags", versionTagHandler.CreateJobVersionTags)
					policies.registerRead(r, "/api/jobs", "/{jobID}/version-tags", versionTagHandler.ListJobVersionTags, domain.APITokenScopeBuildRead, domain.APITokenScopeArtifactRead)
				}
			})

			if projectHandler != nil {
				r.Route("/projects", func(r chi.Router) {
					r.Get("/", projectHandler.ListProjects)
					r.Post("/", projectHandler.CreateProject)
					policies.registerRead(r, "/api/projects", "/{id}", projectHandler.GetProject, domain.APITokenScopeBuildRead)
					r.Patch("/{id}", projectHandler.UpdateProject)
					r.Delete("/{id}", projectHandler.DeleteProject)
					r.Get("/{id}/jobs", projectHandler.ListProjectJobs)
					r.Get("/{id}/scm/connections", projectHandler.ListSCMConnections)
					r.Get("/{id}/scm/connections/{connectionID}/repositories", projectHandler.ListSCMRepositories)
					if cfg.projectMembershipHandler != nil {
						r.Get("/{id}/members", cfg.projectMembershipHandler.ListProjectMembers)
						r.Put("/{id}/members/{user_id}", cfg.projectMembershipHandler.UpsertProjectMember)
						r.Patch("/{id}/members/{user_id}", cfg.projectMembershipHandler.UpdateProjectMember)
						r.Delete("/{id}/members/{user_id}", cfg.projectMembershipHandler.DeleteProjectMember)
					}
				})
			}

			if artifactHandler != nil {
				r.Get("/artifacts/catalog", artifactHandler.ListArtifactCatalog)
				r.Get("/artifacts", artifactHandler.ListArtifacts)
			}

			if versionTagHandler != nil {
				r.Get("/artifacts/{artifactID}/version-tags", versionTagHandler.ListArtifactVersionTags)
				r.Get("/managed-image-versions/{managedImageVersionID}/version-tags", versionTagHandler.ListManagedImageVersionTags)
			}

			if artifactHandler != nil {
				policies.registerRead(r, "/api", "/artifacts/{artifactID}", artifactHandler.GetArtifact, domain.APITokenScopeArtifactRead)
			}

			if credentialHandler != nil {
				r.Route("/source-credentials", func(r chi.Router) {
					r.Post("/", credentialHandler.CreateSourceCredential)
					r.Get("/", credentialHandler.ListSourceCredentials)
					r.Get("/{credentialID}", credentialHandler.GetSourceCredential)
					r.Put("/{credentialID}", credentialHandler.UpdateSourceCredential)
					r.Delete("/{credentialID}", credentialHandler.DeleteSourceCredential)
				})
			}
		})
	})

	return operations
}

// limitRequestBody returns a middleware that caps the request body size for
// mutating HTTP methods (POST, PUT, PATCH). GET, HEAD, DELETE, and OPTIONS
// requests are passed through unchanged.
func limitRequestBody(maxBytes int64) func(nethttp.Handler) nethttp.Handler {
	return func(next nethttp.Handler) nethttp.Handler {
		return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
			if r.URL.Path == "/api/internal/workspace-helper/publish" || r.URL.Path == "/api/internal/workspace-helper/cache/restore" || r.URL.Path == "/api/internal/workspace-helper/cache/save" || r.URL.Path == "/api/internal/workspace-helper/artifacts/upload" {
				next.ServeHTTP(w, r)
				return
			}
			switch r.Method {
			case nethttp.MethodPost, nethttp.MethodPut, nethttp.MethodPatch:
				r.Body = nethttp.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requireSecret returns a middleware that validates the X-Coyote-Secret header
// against the configured secret. Requests with a missing or incorrect secret
// are rejected with 401 Unauthorized.
func requireSecret(secret string) func(nethttp.Handler) nethttp.Handler {
	configured := strings.TrimSpace(secret) != ""
	return func(next nethttp.Handler) nethttp.Handler {
		return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
			if !configured || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Coyote-Secret")), []byte(secret)) != 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(nethttp.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(api.ErrorResponse{
					Error: api.ErrorBody{Code: "unauthorized", Message: "invalid or missing secret"},
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

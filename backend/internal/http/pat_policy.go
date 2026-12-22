package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	nethttp "net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type authorizedPATDispatchKey struct{}

func newRESTOperationPolicies() operationPolicies {
	policies := make(operationPolicies)
	for key, scopes := range map[operationKey][]domain.APITokenScope{
		{nethttp.MethodGet, "/api/me"}:                                                          nil,
		{nethttp.MethodGet, "/api/info"}:                                                        nil,
		{nethttp.MethodGet, "/api/projects/"}:                                                   {domain.APITokenScopeProjectRead},
		{nethttp.MethodGet, "/api/projects/{id}"}:                                               {domain.APITokenScopeProjectRead},
		{nethttp.MethodGet, "/api/projects/{id}/jobs"}:                                          {domain.APITokenScopeProjectRead},
		{nethttp.MethodGet, "/api/jobs/"}:                                                       {domain.APITokenScopeProjectRead},
		{nethttp.MethodGet, "/api/jobs/resolve"}:                                                {domain.APITokenScopeProjectRead},
		{nethttp.MethodGet, "/api/jobs/{jobID}"}:                                                {domain.APITokenScopeProjectRead},
		{nethttp.MethodGet, "/api/jobs/{jobID}/builds"}:                                         {domain.APITokenScopeBuildRead},
		{nethttp.MethodGet, "/api/queue"}:                                                       {domain.APITokenScopeBuildRead},
		{nethttp.MethodGet, "/api/builds/"}:                                                     {domain.APITokenScopeBuildRead},
		{nethttp.MethodGet, "/api/builds/{buildID}"}:                                            {domain.APITokenScopeBuildRead},
		{nethttp.MethodGet, "/api/builds/{buildID}/steps"}:                                      {domain.APITokenScopeBuildRead},
		{nethttp.MethodGet, "/api/builds/{buildID}/artifact-triggers"}:                          {domain.APITokenScopeBuildRead},
		{nethttp.MethodGet, "/api/builds/{buildID}/logs"}:                                       {domain.APITokenScopeBuildLogs},
		{nethttp.MethodGet, "/api/builds/{buildID}/steps/{stepIndex}/logs"}:                     {domain.APITokenScopeBuildLogs},
		{nethttp.MethodGet, "/api/builds/{buildID}/steps/{stepIndex}/logs/stream"}:              {domain.APITokenScopeBuildLogs},
		{nethttp.MethodPost, "/api/jobs/{jobID}/run"}:                                           {domain.APITokenScopeBuildRun},
		{nethttp.MethodPost, "/api/builds/{buildID}/rerun"}:                                     {domain.APITokenScopeBuildRun},
		{nethttp.MethodPost, "/api/builds/{buildID}/cancel"}:                                    {domain.APITokenScopeBuildCancel},
		{nethttp.MethodGet, "/api/artifacts"}:                                                   {domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/artifacts/catalog"}:                                           {domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/artifacts/{artifactID}"}:                                      {domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/artifacts/{artifactID}/version-tags"}:                         {domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/builds/{buildID}/artifacts"}:                                  {domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/builds/{buildID}/artifacts/{artifactID}/download"}:            {domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/jobs/{jobID}/version-tags"}:                                   {domain.APITokenScopeBuildRead, domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/managed-image-versions/{managedImageVersionID}/version-tags"}: {domain.APITokenScopeBuildRead, domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/builds/{buildID}/application-release"}:                        {domain.APITokenScopeBuildRead, domain.APITokenScopeArtifactRead},
		{nethttp.MethodGet, "/api/application-releases/{releaseID}"}:                            {domain.APITokenScopeBuildRead, domain.APITokenScopeArtifactRead},
		{nethttp.MethodPost, "/api/application-releases/{releaseID}/channels/stable"}:           {domain.APITokenScopeChannelPromote},
	} {
		policies[key] = []credentialRule{{principal: authorization.PrincipalKindHuman, credential: auth.CredentialHumanPAT, scopes: scopes}}
	}
	policies[operationKey{nethttp.MethodPost, "/api/jobs/{jobID}/version-tags"}] = []credentialRule{{
		principal: authorization.PrincipalKindHuman, credential: auth.CredentialHumanPAT, resolveVersionEffects: true,
	}}
	for method, patterns := range map[string][]string{
		nethttp.MethodGet: {
			"/health", "/healthz", "/auth/login", "/api/health", "/api/healthz",
			"/auth/login/{registrationID}", "/auth/callback/{registrationID}",
			"/api/auth/config", "/api/public/projects", "/api/public/projects/{slug}",
			"/api/public/projects/{slug}/builds", "/api/public/projects/{slug}/builds/{buildID}",
			"/api/admin/service-accounts", "/api/admin/service-accounts/{id}", "/api/admin/service-accounts/{id}/credentials",
			"/api/admin/audit-events", "/api/projects/{id}/audit-events",
			"/api/projects/{id}/scm/connections", "/api/projects/{id}/scm/connections/{connectionID}/repositories",
			"/api/admin/directory/mappings", "/api/admin/directory/mappings/{id}/status", "/api/admin/directory/provenance",
			"/api/workers", "/api/me/tokens", "/api/users/", "/api/users/{id}", "/api/users/{id}/memberships",
			"/api/users/{id}/oidc-approval", "/api/admin/oidc/registrations",
			"/api/me/slack-identity", "/api/me/notification-targets/email",
			"/api/me/notification-preferences/commit-author-failures", "/api/me/notification-preferences/commit-author-successes",
			"/api/settings/notifications/defaults", "/api/settings/integrations/slack",
			"/api/notification-targets/", "/api/notification-subscriptions/",
			"/api/settings/scm/github-apps/", "/api/settings/scm/github-apps/{registrationID}",
			"/api/settings/scm/connections/", "/api/settings/scm/connections/{connectionID}",
			"/api/settings/scm/connections/{connectionID}/project-grants",
			"/api/settings/scm/repositories/", "/api/settings/scm/repositories/{repositoryID}",
			"/api/projects/{id}/members", "/api/source-credentials/", "/api/source-credentials/{credentialID}",
		},
		nethttp.MethodPost: {
			"/api/admin/directory/mappings",
			"/auth/logout", "/api/dev/notifications/sample-build",
			"/api/events/push", "/api/webhooks/github/apps/{registrationID}",
			"/api/admin/service-accounts", "/api/admin/service-accounts/{id}/disable",
			"/api/admin/service-accounts/{id}/reactivate", "/api/admin/service-accounts/{id}/credentials",
			"/api/me/tokens", "/api/users/", "/api/users/{id}/disable", "/api/users/{id}/reactivate", "/api/me/slack-identity/resolve", "/api/me/slack-identity",
			"/api/me/notification-targets/email", "/api/settings/integrations/slack/test",
			"/api/notification-targets/", "/api/notification-subscriptions/", "/api/settings/scm/github-apps/",
			"/api/settings/scm/connections/github-app-installations", "/api/settings/scm/connections/{connectionID}/test",
			"/api/settings/scm/repositories/", "/api/settings/scm/repositories/{repositoryID}/refresh",
			"/api/builds/", "/api/builds/pipeline", "/api/builds/repo", "/api/builds/jobs/{jobID}/retry", "/api/builds/{buildID}/queue",
			"/api/builds/{buildID}/start", "/api/builds/{buildID}/complete", "/api/builds/{buildID}/fail",
			"/api/artifact-trigger-deliveries/{deliveryID}/retry", "/api/jobs/", "/api/projects/", "/api/source-credentials/",
		},
		nethttp.MethodPut: {
			"/api/users/{id}/oidc-approval",
			"/api/admin/service-accounts/{id}/projects/{projectID}", "/api/me/notification-targets/email",
			"/api/me/notification-preferences/commit-author-failures", "/api/me/notification-preferences/commit-author-successes",
			"/api/settings/notifications/defaults", "/api/settings/integrations/slack", "/api/jobs/{jobID}",
			"/api/settings/scm/connections/{connectionID}/project-grants/{projectID}",
			"/api/projects/{id}/members/{user_id}", "/api/source-credentials/{credentialID}",
		},
		nethttp.MethodPatch: {
			"/api/admin/directory/mappings/{id}",
			"/api/admin/service-accounts/{id}", "/api/users/{id}", "/api/me/slack-identity", "/api/settings/integrations/slack",
			"/api/notification-targets/{targetID}", "/api/notification-subscriptions/{subscriptionID}",
			"/api/settings/scm/connections/{connectionID}", "/api/projects/{id}", "/api/projects/{id}/members/{user_id}",
		},
		nethttp.MethodDelete: {
			"/api/users/{id}/oidc-approval",
			"/api/admin/directory/mappings/{id}",
			"/api/admin/service-accounts/{id}/projects/{projectID}", "/api/admin/service-accounts/{id}/credentials/{credentialID}",
			"/api/me/tokens/{token_id}", "/api/me/slack-identity", "/api/settings/integrations/slack",
			"/api/notification-targets/{targetID}", "/api/notification-subscriptions/{subscriptionID}",
			"/api/settings/scm/connections/{connectionID}/project-grants/{projectID}",
			"/api/projects/{id}", "/api/projects/{id}/members/{user_id}", "/api/source-credentials/{credentialID}",
		},
	} {
		for _, pattern := range patterns {
			key := operationKey{method, pattern}
			if _, alreadyDeclared := policies[key]; alreadyDeclared {
				panic("conflicting REST credential policy: " + method + " " + pattern)
			}
			policies[key] = nil
		}
	}
	return policies
}

var workspaceBearerOperations = map[operationKey]struct{}{
	{nethttp.MethodPost, "/api/internal/workspace-helper/capabilities"}:                {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/prepare"}:                     {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/publish"}:                     {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/cache/restore"}:               {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/cache/publish-claim"}:         {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/cache/publish-claim/release"}: {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/cache/save"}:                  {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/artifacts/plan"}:              {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/artifacts/upload"}:            {},
}

func humanBearerAttempt(r *nethttp.Request) bool {
	_, bearer := auth.BearerToken(r)
	_, machine := auth.MachineBearer(r)
	return bearer && !machine
}

func (router *operationRouter) patOperationKey(r *nethttp.Request) operationKey {
	key := operationKey{r.Method, router.Find(chi.NewRouteContext(), r.Method, r.URL.Path)}
	if key.method == nethttp.MethodGet {
		switch key.pattern {
		case "/api/projects", "/api/jobs", "/api/builds":
			key.pattern += "/"
		}
	}
	return key
}

func (router *operationRouter) logAccess(next nethttp.Handler) nethttp.Handler {
	ordinary := middleware.Logger(next)
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.URL.Path == "/auth/recovery" || strings.HasPrefix(r.URL.Path, "/auth/recovery/") {
			next.ServeHTTP(w, r)
			return
		}
		if !humanBearerAttempt(r) && r.URL.Path != "/auth/callback" && !strings.HasPrefix(r.URL.Path, "/auth/callback/") {
			ordinary.ServeHTTP(w, r)
			return
		}
		logRequest := r.Clone(r.Context())
		logRequest.Host = "[redacted]"
		logRequest.URL.RawQuery = ""
		logRequest.RequestURI = router.patOperationKey(r).pattern
		if logRequest.RequestURI == "" {
			logRequest.RequestURI = "/[unmatched]"
		}
		middleware.Logger(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, logged *nethttp.Request) {
			next.ServeHTTP(w, r.WithContext(logged.Context()))
		})).ServeHTTP(w, logRequest)
	})
}

func logPATDenial(ctx context.Context, operation, reason string, scope domain.APITokenScope) {
	slog.WarnContext(ctx, "REST credential authorization rejected", "credential_kind", auth.CredentialHumanPAT,
		"operation", operation, "reason", reason, "scope", scope, "request_id", middleware.GetReqID(ctx))
}

func (router *operationRouter) authorizePATDispatch(next nethttp.Handler) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		token, attempted := auth.BearerToken(r)
		if _, machine := auth.MachineBearer(r); machine || !attempted {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.RawPath != "" || path.Clean(r.URL.Path) != strings.TrimSuffix(r.URL.Path, "/") && r.URL.Path != "/" {
			w.Header().Set("Cache-Control", "no-store")
			writePATPolicyError(w, nethttp.StatusUnauthorized, "unauthorized", "invalid bearer route")
			return
		}
		key := router.patOperationKey(r)
		if _, workload := workspaceBearerOperations[key]; workload && token != "" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if router.authMiddleware == nil || token == "" {
			logPATDenial(r.Context(), key.pattern, "credential_unavailable", "")
			writePATPolicyError(w, nethttp.StatusUnauthorized, "unauthorized", "invalid api token or api token auth is not configured")
			return
		}
		router.authMiddleware(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, authenticated *nethttp.Request) {
			ctx := authenticated.Context()
			principal, principalErr := auth.PrincipalFromContext(ctx)
			if principalErr != nil || principal.APIToken == nil {
				logPATDenial(ctx, key.pattern, "invalid_principal", "")
				writePATPolicyError(w, nethttp.StatusUnauthorized, "unauthorized", "invalid api token")
				return
			}
			rule, declared := router.policies.rule(key, principal.Kind, auth.CredentialHumanPAT)
			if !declared {
				logPATDenial(ctx, key.pattern, "operation_not_allowed", "")
				writePATPolicyError(w, nethttp.StatusForbidden, "forbidden", "api token is not permitted on this operation")
				return
			}
			if scopeErr := (authorization.Authorizer{}).RequireCredentialScopes(principal, rule.scopes...); scopeErr != nil {
				var missing *authorization.MissingAPITokenScopeError
				if errors.As(scopeErr, &missing) {
					logPATDenial(ctx, key.pattern, "missing_token_scope", missing.Scope)
					writePATPolicyError(w, nethttp.StatusForbidden, "missing_token_scope", "api token does not have the required scope: "+string(missing.Scope))
				} else {
					writePATPolicyError(w, nethttp.StatusForbidden, "forbidden", "api token is not permitted on this operation")
				}
				return
			}
			if rule.resolveVersionEffects &&
				(authorization.Authorizer{}).RequireCredentialScopes(principal, domain.APITokenScopeVersionAssign) != nil &&
				(authorization.Authorizer{}).RequireCredentialScopes(principal, domain.APITokenScopeChannelPromote) != nil {
				logPATDenial(ctx, key.pattern, "missing_token_scope", "")
				writePATPolicyError(w, nethttp.StatusForbidden, "missing_token_scope", "version-tag writes require version:assign or channel:promote, depending on the effect")
				return
			}
			next.ServeHTTP(w, authenticated.WithContext(context.WithValue(ctx, authorizedPATDispatchKey{}, true)))
		})).ServeHTTP(w, r)
	})
}

func (router *operationRouter) authenticateInteractive(next nethttp.Handler) nethttp.Handler {
	protected := router.authMiddleware(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if method, _ := auth.CurrentAuthMethod(r.Context()); method == auth.MethodLocalRecovery {
			w.Header().Set("Cache-Control", "no-store")
			key := operationKey{r.Method, strings.TrimSuffix(router.Find(chi.NewRouteContext(), r.Method, r.URL.Path), "/")}
			if _, allowed := localRecoveryOperations[key]; !allowed || r.URL.RawPath != "" || path.Clean(r.URL.Path) != strings.TrimSuffix(r.URL.Path, "/") {
				writePATPolicyError(w, nethttp.StatusForbidden, "forbidden", "recovery session is not permitted on this operation")
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if authorized, _ := r.Context().Value(authorizedPATDispatchKey{}).(bool); authorized {
			next.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

var localRecoveryOperations = map[operationKey]struct{}{
	{nethttp.MethodGet, "/api/me"}:                                                                         {},
	{nethttp.MethodGet, "/api/users"}:                                                                      {},
	{nethttp.MethodPost, "/api/users"}:                                                                     {},
	{nethttp.MethodGet, "/api/users/{id}"}:                                                                 {},
	{nethttp.MethodPatch, "/api/users/{id}"}:                                                               {},
	{nethttp.MethodPost, "/api/users/{id}/disable"}:                                                        {},
	{nethttp.MethodPost, "/api/users/{id}/reactivate"}:                                                     {},
	{nethttp.MethodGet, "/api/admin/oidc/registrations"}:                                                   {},
	{nethttp.MethodGet, "/api/users/{id}/oidc-approval"}:                                                   {},
	{nethttp.MethodPut, "/api/users/{id}/oidc-approval"}:                                                   {},
	{nethttp.MethodDelete, "/api/users/{id}/oidc-approval"}:                                                {},
	{nethttp.MethodGet, "/api/admin/auth/providers"}:                                                       {},
	{nethttp.MethodPatch, "/api/admin/auth/providers"}:                                                     {},
	{nethttp.MethodGet, "/api/admin/auth/providers/revisions"}:                                             {},
	{nethttp.MethodPost, "/api/admin/auth/providers/verifications"}:                                        {},
	{nethttp.MethodGet, "/api/admin/auth/providers/verifications/{id}"}:                                    {},
	{nethttp.MethodPost, "/api/admin/auth/providers/verifications/{id}/providers/{provider_id}/authorize"}: {},
	{nethttp.MethodPost, "/auth/callback/{registrationID}"}:                                                {},
}

func writePATPolicyError(w nethttp.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(api.ErrorResponse{Error: api.ErrorBody{Code: code, Message: message}})
}

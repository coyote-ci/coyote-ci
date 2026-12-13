package http

import (
	"context"
	"encoding/json"
	"errors"
	nethttp "net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type authorizedPATDispatchKey struct{}

var patRESTPolicies = map[operationKey][]domain.APITokenScope{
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
}

var patEffectResolvedOperation = operationKey{nethttp.MethodPost, "/api/jobs/{jobID}/version-tags"}

var workspaceBearerOperations = map[operationKey]struct{}{
	{nethttp.MethodPost, "/api/internal/workspace-helper/prepare"}:                     {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/publish"}:                     {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/cache/restore"}:               {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/cache/publish-claim"}:         {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/cache/publish-claim/release"}: {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/cache/save"}:                  {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/artifacts/plan"}:              {},
	{nethttp.MethodPost, "/api/internal/workspace-helper/artifacts/upload"}:            {},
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
		key := operationKey{r.Method, router.Find(chi.NewRouteContext(), r.Method, r.URL.Path)}
		if _, workload := workspaceBearerOperations[key]; workload && token != "" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if router.authMiddleware == nil || token == "" {
			writePATPolicyError(w, nethttp.StatusUnauthorized, "unauthorized", "invalid api token or api token auth is not configured")
			return
		}
		router.authMiddleware(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, authenticated *nethttp.Request) {
			ctx := authenticated.Context()
			principal, principalErr := auth.PrincipalFromContext(ctx)
			if principalErr != nil || principal.APIToken == nil {
				writePATPolicyError(w, nethttp.StatusUnauthorized, "unauthorized", "invalid api token")
				return
			}
			scopes, declared := patRESTPolicies[key]
			if !declared && key != patEffectResolvedOperation {
				writePATPolicyError(w, nethttp.StatusForbidden, "forbidden", "api token is not permitted on this operation")
				return
			}
			if scopeErr := (authorization.Authorizer{}).RequireCredentialScopes(principal, scopes...); scopeErr != nil {
				var missing *authorization.MissingAPITokenScopeError
				if errors.As(scopeErr, &missing) {
					writePATPolicyError(w, nethttp.StatusForbidden, "missing_token_scope", "api token does not have the required scope: "+string(missing.Scope))
				} else {
					writePATPolicyError(w, nethttp.StatusForbidden, "forbidden", "api token is not permitted on this operation")
				}
				return
			}
			next.ServeHTTP(w, authenticated.WithContext(context.WithValue(ctx, authorizedPATDispatchKey{}, true)))
		})).ServeHTTP(w, r)
	})
}

func (router *operationRouter) authenticateInteractive(next nethttp.Handler) nethttp.Handler {
	protected := router.authMiddleware(next)
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if authorized, _ := r.Context().Value(authorizedPATDispatchKey{}).(bool); authorized {
			next.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func writePATPolicyError(w nethttp.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(api.ErrorResponse{Error: api.ErrorBody{Code: code, Message: message}})
}

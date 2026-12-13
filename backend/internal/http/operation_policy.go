package http

import (
	"context"
	"encoding/json"
	"errors"
	nethttp "net/http"
	"path"

	"github.com/go-chi/chi/v5"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type MachineCredentials interface {
	Authenticate(context.Context, string) (domain.ServiceAccountCredential, error)
	RecordUse(context.Context, domain.ServiceAccountCredential)
}

type operationKey struct{ method, pattern string }

type credentialRule struct {
	principal             authorization.PrincipalKind
	credential            auth.CredentialKind
	scopes                []domain.APITokenScope
	projectRole           domain.ProjectMemberRole
	resolveVersionEffects bool
}

type operationPolicies map[operationKey][]credentialRule

func (policies operationPolicies) rule(key operationKey, principal authorization.PrincipalKind, credential auth.CredentialKind) (credentialRule, bool) {
	for _, rule := range policies[key] {
		if rule.principal == principal && rule.credential == credential {
			return rule, true
		}
	}
	return credentialRule{}, false
}

func (policies operationPolicies) registerRead(router chi.Router, parent, pattern string, handler nethttp.HandlerFunc, scopes ...domain.APITokenScope) {
	key := operationKey{nethttp.MethodGet, parent + pattern}
	policies[key] = append(policies[key], credentialRule{
		principal: authorization.PrincipalKindServiceAccount, credential: auth.CredentialMachine,
		scopes: scopes, projectRole: domain.ProjectMemberRoleViewer,
	})
	router.Method(nethttp.MethodGet, pattern, nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if _, reserved := auth.MachineBearer(r); reserved {
			principal, principalErr := auth.PrincipalFromContext(r.Context())
			credential, found := auth.CurrentCredential(r.Context())
			if principalErr != nil || !found || chi.RouteContext(r.Context()).RoutePattern() != key.pattern {
				auth.RejectMachineBearer(w)
				return
			}
			for _, rule := range policies[key] {
				if rule.principal != principal.Kind || rule.credential != credential.Kind {
					continue
				}
				if scopeErr := (authorization.Authorizer{}).RequireCredentialScopes(principal, rule.scopes...); scopeErr != nil {
					var missing *authorization.MissingAPITokenScopeError
					if errors.As(scopeErr, &missing) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(nethttp.StatusForbidden)
						_ = json.NewEncoder(w).Encode(api.ErrorResponse{Error: api.ErrorBody{Code: "missing_token_scope", Message: "credential does not have the required scope: " + string(missing.Scope)}})
					} else {
						auth.RejectMachineBearer(w)
					}
					return
				}
				handler.ServeHTTP(w, r.WithContext(authorization.WithOperationProjectRole(r.Context(), rule.projectRole)))
				return
			}
			auth.RejectMachineBearer(w)
			return
		}
		handler.ServeHTTP(w, r)
	}))
}

type operationRouter struct {
	*chi.Mux
	policies       operationPolicies
	credentials    MachineCredentials
	authMiddleware func(nethttp.Handler) nethttp.Handler
}

func (router *operationRouter) authenticate(next nethttp.Handler) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		secret, reserved := auth.MachineBearer(r)
		if !reserved {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path {
			auth.RejectMachineBearer(w)
			return
		}
		pattern := router.Find(chi.NewRouteContext(), r.Method, r.URL.Path)
		if secret == "" || router.credentials == nil || !router.allowsMachine(operationKey{r.Method, pattern}) {
			auth.RejectMachineBearer(w)
			return
		}
		credential, err := router.credentials.Authenticate(r.Context(), secret)
		if err != nil {
			auth.WriteMachineAuthenticationError(w, err)
			return
		}
		ctx := auth.WithMachineCredential(r.Context(), credential, router.credentials.RecordUse)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (router *operationRouter) allowsMachine(key operationKey) bool {
	_, found := router.policies.rule(key, authorization.PrincipalKindServiceAccount, auth.CredentialMachine)
	return found
}

func IsolateRESTCredentials(router nethttp.Handler, serverMux *nethttp.ServeMux) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if _, reserved := auth.MachineBearer(r); reserved {
			router.ServeHTTP(w, r)
			return
		}
		if _, attempted := auth.BearerToken(r); attempted {
			if _, pattern := serverMux.Handler(r); pattern != "/" {
				w.Header().Set("Cache-Control", "no-store")
				nethttp.Error(w, "bearer credential is not accepted on this route", nethttp.StatusUnauthorized)
				return
			}
			router.ServeHTTP(w, r)
			return
		}
		serverMux.ServeHTTP(w, r)
	})
}

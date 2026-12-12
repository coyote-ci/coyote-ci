package http

import (
	"context"
	"encoding/json"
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
	principal   authorization.PrincipalKind
	credential  auth.CredentialKind
	scopes      []domain.APITokenScope
	projectRole domain.ProjectMemberRole
}

type operationPolicies map[operationKey][]credentialRule

func (policies operationPolicies) registerRead(router chi.Router, parent, pattern string, handler nethttp.HandlerFunc, scopes ...domain.APITokenScope) {
	key := operationKey{nethttp.MethodGet, parent + pattern}
	policies[key] = []credentialRule{{authorization.PrincipalKindServiceAccount, auth.CredentialMachine, scopes, domain.ProjectMemberRoleViewer}}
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
				for _, scope := range rule.scopes {
					if !domain.HasAPITokenScope(credential.Scopes, scope) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(nethttp.StatusForbidden)
						_ = json.NewEncoder(w).Encode(api.ErrorResponse{Error: api.ErrorBody{Code: "missing_token_scope", Message: "credential does not have the required scope: " + string(scope)}})
						return
					}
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
	policies    operationPolicies
	credentials MachineCredentials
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
	for _, rule := range router.policies[key] {
		if rule.principal == authorization.PrincipalKindServiceAccount && rule.credential == auth.CredentialMachine {
			return true
		}
	}
	return false
}

func IsolateMachineCredentials(router, serverMux nethttp.Handler) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if _, reserved := auth.MachineBearer(r); reserved {
			router.ServeHTTP(w, r)
			return
		}
		serverMux.ServeHTTP(w, r)
	})
}

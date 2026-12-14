package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type serviceAccountActorKey struct{}

type ServiceAccountHandler struct {
	accounts    *service.ServiceAccountService
	credentials *service.ServiceAccountCredentialService
	mode        auth.Mode
	origin      string
}

func NewServiceAccountHandler(accounts *service.ServiceAccountService, credentials *service.ServiceAccountCredentialService, mode auth.Mode, oidcRedirectURL string) *ServiceAccountHandler {
	return &ServiceAccountHandler{accounts: accounts, credentials: credentials, mode: mode, origin: oidcRequestOrigin(oidcRedirectURL)}
}

func oidcRequestOrigin(oidcRedirectURL string) string {
	var origin string
	if redirect, err := url.Parse(oidcRedirectURL); err == nil && redirect.Host != "" && redirect.User == nil &&
		(redirect.Scheme == "https" || redirect.Scheme == "http") {
		host := redirect.Host
		if (redirect.Scheme == "https" && redirect.Port() == "443") || (redirect.Scheme == "http" && redirect.Port() == "80") {
			host = redirect.Hostname()
			if redirect.Host[0] == '[' {
				host = "[" + host + "]"
			}
		}
		origin = (&url.URL{Scheme: redirect.Scheme, Host: host}).String()
	}
	return origin
}

// @Summary Issue a service account credential
// @Description Requires a same-origin OIDC administrator session. The plaintext secret is returned only once.
// @Tags service-accounts
// @Accept json
// @Produce json
// @Param id path string true "Service account UUID"
// @Param request body api.IssueServiceAccountCredentialRequest true "Credential request"
// @Success 201 {object} api.IssuedServiceAccountCredentialEnvelope
// @Header 201 {string} Cache-Control "no-store"
// @Failure 400,401,403,404,409,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id}/credentials [post]
func (handler *ServiceAccountHandler) IssueCredential(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	input, ok := decodeStrictJSONRequest[api.IssueServiceAccountCredentialRequest](w, r)
	if !ok {
		return
	}
	issued, err := handler.credentials.Issue(r.Context(), chi.URLParam(r, "id"), input.Name, input.Scopes, input.ExpiresAt, serviceAccountActor(r))
	if err != nil {
		writeServiceAccountError(w, r, err)
		return
	}
	writeDataJSON(w, http.StatusCreated, api.IssuedServiceAccountCredentialResponse{Credential: toServiceAccountCredentialResponse(issued.Credential), Secret: issued.Secret})
}

// @Summary List service account credentials without secrets
// @Tags service-accounts
// @Produce json
// @Param id path string true "Service account UUID"
// @Success 200 {object} api.ServiceAccountCredentialListEnvelope
// @Failure 400,401,403,404,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id}/credentials [get]
func (handler *ServiceAccountHandler) ListCredentials(w http.ResponseWriter, r *http.Request) {
	credentials, err := handler.credentials.List(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeServiceAccountError(w, r, err)
		return
	}
	listed := make([]api.ServiceAccountCredentialResponse, 0, len(credentials))
	for _, credential := range credentials {
		listed = append(listed, toServiceAccountCredentialResponse(credential))
	}
	writeDataJSON(w, http.StatusOK, api.ServiceAccountCredentialListResponse{Credentials: listed})
}

// @Summary Revoke a service account credential
// @Description Requires a same-origin OIDC administrator session. Revocation is permanent and idempotent.
// @Tags service-accounts
// @Param id path string true "Service account UUID"
// @Param credentialID path string true "Credential UUID"
// @Success 204
// @Failure 400,401,403,404,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id}/credentials/{credentialID} [delete]
func (handler *ServiceAccountHandler) RevokeCredential(w http.ResponseWriter, r *http.Request) {
	if err := handler.credentials.Revoke(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "credentialID"), serviceAccountActor(r)); err != nil {
		writeServiceAccountError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func toServiceAccountCredentialResponse(credential domain.ServiceAccountCredential) api.ServiceAccountCredentialResponse {
	scopes := make([]string, 0, len(credential.Scopes))
	for _, scope := range credential.Scopes {
		scopes = append(scopes, string(scope))
	}
	return api.ServiceAccountCredentialResponse{
		ID: credential.ID, ServiceAccountID: credential.ServiceAccountID, Name: credential.Name, Scopes: scopes,
		DisplayPrefix: credential.DisplayPrefix, IssuedByPrincipalID: credential.IssuedByPrincipalID,
		CreatedAt: credential.CreatedAt, ExpiresAt: credential.ExpiresAt, LastUsedAt: credential.LastUsedAt, RevokedAt: credential.RevokedAt,
	}
}
func RecordServiceAccountAdministration(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := middleware.GetReqID(r.Context())
		w.Header().Set("X-Request-ID", requestID)
		w.Header().Set("Cache-Control", "no-store")
		response := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		ctx := context.WithValue(r.Context(), serviceAccountActorKey{}, domain.AuditActor{RequestID: requestID})
		next.ServeHTTP(response, r.WithContext(ctx))
		var reason string
		switch response.Status() {
		case http.StatusBadRequest:
			reason = "invalid_request"
		case http.StatusUnauthorized:
			reason = "authentication_rejected"
		case http.StatusForbidden:
			reason = "authorization_or_origin_rejected"
		case http.StatusNotFound:
			reason = "target_not_found"
		case http.StatusConflict:
			reason = "conflict"
		case http.StatusServiceUnavailable:
			reason = "authentication_unavailable"
		case http.StatusInternalServerError:
			reason = "repository_failure"
		}
		if reason != "" {
			slog.WarnContext(ctx, "service account administration rejected", "reason", reason, "request_id", requestID)
		}
	})
}

func (handler *ServiceAccountHandler) RequireAdministrator(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handler.mode != auth.ModeOIDC {
			writeErrorJSON(w, http.StatusForbidden, "forbidden", "an OIDC administrator session is required")
			return
		}
		principal, principalErr := auth.PrincipalFromContext(r.Context())
		if principalErr != nil || uuid.Validate(principal.ID) != nil {
			writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		method, _ := auth.CurrentAuthMethod(r.Context())
		if method != auth.MethodOIDC || principal.APIToken != nil || !principal.IsGlobalAdmin() {
			writeErrorJSON(w, http.StatusForbidden, "forbidden", "an OIDC administrator session is required")
			return
		}
		if r.Method != http.MethodGet && !sameOrigin(r, handler.origin) {
			writeErrorJSON(w, http.StatusForbidden, "forbidden", "same-origin request required")
			return
		}
		actor := serviceAccountActor(r)
		actor = domain.HumanAuditActor(principal.ID, domain.AuditOriginOIDC, actor.RequestID)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), serviceAccountActorKey{}, actor)))
	})
}

func sameOrigin(r *http.Request, origin string) bool {
	origins, sites := r.Header.Values("Origin"), r.Header.Values("Sec-Fetch-Site")
	if origin == "" || len(origins) > 1 || len(sites) > 1 || (len(sites) == 1 && sites[0] != "same-origin") {
		return false
	}
	if len(origins) == 1 {
		return origins[0] == origin
	}
	return len(sites) == 1
}

// @Summary Create a service account
// @Description Requires an active human OIDC administrator session and a same-origin request.
// @Tags service-accounts
// @Accept json
// @Produce json
// @Param request body api.CreateServiceAccountRequest true "Service account"
// @Success 201 {object} api.ServiceAccountEnvelope
// @Failure 400,401,403,409,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts [post]
func (handler *ServiceAccountHandler) Create(w http.ResponseWriter, r *http.Request) {
	input, ok := decodeStrictJSONRequest[api.CreateServiceAccountRequest](w, r)
	if !ok {
		return
	}
	account, err := handler.accounts.Create(r.Context(), input.Slug, input.DisplayName, input.Description, serviceAccountActor(r))
	writeServiceAccount(w, r, account, err, http.StatusCreated)
}

// @Summary List service accounts
// @Description Requires an active human OIDC administrator session.
// @Tags service-accounts
// @Produce json
// @Success 200 {object} api.ServiceAccountListEnvelope
// @Failure 401,403,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts [get]
func (handler *ServiceAccountHandler) List(w http.ResponseWriter, r *http.Request) {
	accounts, err := handler.accounts.List(r.Context())
	if err != nil {
		writeServiceAccountError(w, r, err)
		return
	}
	responses := make([]api.ServiceAccountResponse, 0, len(accounts))
	for _, account := range accounts {
		responses = append(responses, toServiceAccountResponse(account))
	}
	writeDataJSON(w, http.StatusOK, api.ServiceAccountListResponse{ServiceAccounts: responses})
}

// @Summary Inspect a service account and its project grants
// @Description Requires an active human OIDC administrator session.
// @Tags service-accounts
// @Produce json
// @Param id path string true "Service account principal UUID"
// @Success 200 {object} api.ServiceAccountDetailEnvelope
// @Failure 400,401,403,404,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id} [get]
func (handler *ServiceAccountHandler) Get(w http.ResponseWriter, r *http.Request) {
	account, grants, err := handler.accounts.Inspect(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeServiceAccountError(w, r, err)
		return
	}
	response := api.ServiceAccountDetailResponse{
		ServiceAccountResponse: toServiceAccountResponse(account),
		ProjectGrants:          make([]api.ServiceAccountGrantResponse, 0, len(grants)),
	}
	for _, grant := range grants {
		response.ProjectGrants = append(response.ProjectGrants, toServiceAccountGrantResponse(grant))
	}
	writeDataJSON(w, http.StatusOK, response)
}

// @Summary Update service account metadata
// @Description Requires a same-origin OIDC administrator request. Only display_name and description may change; null clears description.
// @Tags service-accounts
// @Accept json
// @Produce json
// @Param id path string true "Service account principal UUID"
// @Param request body api.UpdateServiceAccountRequest true "Metadata patch"
// @Success 200 {object} api.ServiceAccountEnvelope
// @Failure 400,401,403,404,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id} [patch]
func (handler *ServiceAccountHandler) Update(w http.ResponseWriter, r *http.Request) {
	input, ok := decodeStrictJSONRequest[api.UpdateServiceAccountRequest](w, r)
	if !ok {
		return
	}
	if input.DisplayName.Set && input.DisplayName.Value == nil {
		writeServiceAccountError(w, r, service.ErrServiceAccountNameInvalid)
		return
	}
	account, err := handler.accounts.Update(r.Context(), chi.URLParam(r, "id"), domain.ServiceAccountPatch{
		DisplayName: input.DisplayName.Value, DescriptionSet: input.Description.Set, Description: input.Description.Value,
	}, serviceAccountActor(r))
	writeServiceAccount(w, r, account, err, http.StatusOK)
}

// @Summary Grant viewer access to a service account
// @Description Requires a same-origin OIDC administrator request. An existing viewer grant is unchanged.
// @Tags service-accounts
// @Accept json
// @Produce json
// @Param id path string true "Service account principal UUID"
// @Param projectID path string true "Project UUID"
// @Param request body api.GrantServiceAccountProjectRequest true "Viewer grant"
// @Success 200 {object} api.ServiceAccountGrantEnvelope
// @Failure 400,401,403,404,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id}/projects/{projectID} [put]
func (handler *ServiceAccountHandler) Grant(w http.ResponseWriter, r *http.Request) {
	input, ok := decodeStrictJSONRequest[api.GrantServiceAccountProjectRequest](w, r)
	if !ok {
		return
	}
	grant, err := handler.accounts.Grant(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "projectID"), input.Role, serviceAccountActor(r))
	if err != nil {
		writeServiceAccountError(w, r, err)
		return
	}
	writeDataJSON(w, http.StatusOK, toServiceAccountGrantResponse(grant))
}

// @Summary Remove a service account project grant
// @Description Requires a same-origin OIDC administrator request. An absent grant on an existing account is a no-op.
// @Tags service-accounts
// @Param id path string true "Service account principal UUID"
// @Param projectID path string true "Project UUID"
// @Success 204
// @Failure 400,401,403,404,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id}/projects/{projectID} [delete]
func (handler *ServiceAccountHandler) RemoveGrant(w http.ResponseWriter, r *http.Request) {
	if err := handler.accounts.RemoveGrant(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "projectID"), serviceAccountActor(r)); err != nil {
		writeServiceAccountError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// @Summary Disable a service account
// @Description Requires a same-origin OIDC administrator request. Retains project grants; repeating this request is a no-op.
// @Tags service-accounts
// @Produce json
// @Param id path string true "Service account principal UUID"
// @Success 200 {object} api.ServiceAccountEnvelope
// @Failure 400,401,403,404,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id}/disable [post]
func (handler *ServiceAccountHandler) Disable(w http.ResponseWriter, r *http.Request) {
	handler.setActive(w, r, false)
}

// @Summary Reactivate a service account
// @Description Requires a same-origin OIDC administrator request. Repeating this request is a no-op.
// @Tags service-accounts
// @Produce json
// @Param id path string true "Service account principal UUID"
// @Success 200 {object} api.ServiceAccountEnvelope
// @Failure 400,401,403,404,500,503 {object} api.ErrorResponse
// @Router /admin/service-accounts/{id}/reactivate [post]
func (handler *ServiceAccountHandler) Reactivate(w http.ResponseWriter, r *http.Request) {
	handler.setActive(w, r, true)
}

func (handler *ServiceAccountHandler) setActive(w http.ResponseWriter, r *http.Request, active bool) {
	account, err := handler.accounts.SetActive(r.Context(), chi.URLParam(r, "id"), active, serviceAccountActor(r))
	writeServiceAccount(w, r, account, err, http.StatusOK)
}

func serviceAccountActor(r *http.Request) domain.AuditActor {
	actor, _ := r.Context().Value(serviceAccountActorKey{}).(domain.AuditActor)
	return actor
}

func decodeStrictJSONRequest[T any](w http.ResponseWriter, r *http.Request) (*T, bool) {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var input *T
	if err := decoder.Decode(&input); err != nil || input == nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return nil, false
	}
	return input, true
}

func writeServiceAccount(w http.ResponseWriter, r *http.Request, account domain.ServiceAccount, err error, status int) {
	if err != nil {
		writeServiceAccountError(w, r, err)
		return
	}
	writeDataJSON(w, status, toServiceAccountResponse(account))
}

func writeServiceAccountError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, service.ErrServiceAccountIDInvalid), errors.Is(err, service.ErrServiceAccountProjectIDInvalid),
		errors.Is(err, service.ErrServiceAccountSlugInvalid), errors.Is(err, service.ErrServiceAccountNameInvalid),
		errors.Is(err, service.ErrServiceAccountDescriptionInvalid), errors.Is(err, service.ErrServiceAccountGrantRoleInvalid):
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, service.ErrMachineCredentialName), errors.Is(err, service.ErrMachineCredentialScopes), errors.Is(err, repository.ErrServiceAccountCredentialExpiration):
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, repository.ErrServiceAccountCredentialNotFound):
		writeErrorJSON(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, repository.ErrServiceAccountInactive), errors.Is(err, service.ErrMachineCredentialsDisabled):
		writeErrorJSON(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, repository.ErrServiceAccountNotFound), errors.Is(err, repository.ErrProjectNotFound):
		writeErrorJSON(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, repository.ErrServiceAccountSlugConflict):
		writeErrorJSON(w, http.StatusConflict, "conflict", err.Error())
	default:
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}

func toServiceAccountResponse(account domain.ServiceAccount) api.ServiceAccountResponse {
	return api.ServiceAccountResponse{
		ID: account.ID, Slug: account.Slug, DisplayName: account.DisplayName, Description: account.Description,
		Status: string(account.Status), CreatedByPrincipalID: account.CreatedByPrincipalID,
		CreatedAt: formatUserTime(account.CreatedAt), UpdatedAt: formatUserTime(account.UpdatedAt),
	}
}

func toServiceAccountGrantResponse(grant domain.ProjectMembership) api.ServiceAccountGrantResponse {
	return api.ServiceAccountGrantResponse{ProjectID: grant.ProjectID, Role: string(grant.Role),
		CreatedAt: formatUserTime(grant.CreatedAt), UpdatedAt: formatUserTime(grant.UpdatedAt)}
}

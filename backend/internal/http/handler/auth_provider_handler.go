package handler

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type AuthProviderHandler struct {
	admin     *service.AuthProviderAdministration
	login     *auth.OIDCLoginFlow
	publicURL string
}

func NewAuthProviderHandler(admin *service.AuthProviderAdministration, login *auth.OIDCLoginFlow, publicURL string) *AuthProviderHandler {
	return &AuthProviderHandler{admin: admin, login: login, publicURL: strings.TrimSuffix(publicURL, "/")}
}

// @Summary Read effective authentication provider configuration
// @Description Requires an active native OIDC or local recovery global administrator session. Returns nonsecret catalog metadata, policy mode, write capability, and revision (null if unpublished). Unavailable or invalid metadata returns 503, not an empty catalog.
// @Tags auth
// @Produce json
// @Success 200 {object} api.ManagedAuthProviderCatalogEnvelope
// @Failure 401,403,503 {object} api.ErrorResponse
// @Router /admin/auth/providers [get]
func (handler *AuthProviderHandler) Get(w http.ResponseWriter, r *http.Request) {
	result := api.ManagedAuthProviderCatalog{Providers: []api.ManagedAuthProvider{}, Owner: "deployment", Mode: "deployment"}
	if handler.admin != nil {
		catalog, err := handler.admin.Effective(r.Context())
		if err != nil {
			writeAuthProviderUnavailable(w)
			return
		}
		result.Providers = handler.viewProviders(catalog.Settings.Providers)
		result.Owner, result.Mode = string(catalog.Owner), catalog.Mode
		if catalog.Revision != 0 {
			result.Revision = &catalog.Revision
		}
		result.CanWrite, result.ActivationOnly = catalog.CanWrite, catalog.ActivationOnly
	} else if handler.login != nil {
		for _, provider := range handler.login.Providers() {
			registration, exists := handler.login.Registration(provider.ID)
			if exists {
				pin := registration.Pin()
				settings := domain.AuthProviderSettings{ID: provider.ID, Label: provider.Label, Kind: registration.Kind(), Issuer: pin.Issuer,
					GoogleHostedDomain: pin.HostedDomain, DirectoryTenantID: pin.DirectoryTenant}
				result.Providers = append(result.Providers, api.ManagedAuthProvider{AuthProviderSettings: settings})
			}
		}
	}
	if len(result.Providers) > 0 {
		result.DefaultID = result.Providers[0].ID
	}
	writeDataJSON(w, http.StatusOK, result)
}

func (handler *AuthProviderHandler) viewProviders(settings []domain.AuthProviderSettings) []api.ManagedAuthProvider {
	result := make([]api.ManagedAuthProvider, 0, len(settings))
	for _, provider := range settings {
		result = append(result, api.ManagedAuthProvider{AuthProviderSettings: provider, CallbackURL: handler.publicURL + "/auth/callback/" + provider.ID})
	}
	return result
}

// @Summary Read recent nonsecret authentication catalog history
// @Description Requires an active native OIDC or local recovery global administrator session. Returns at most 20 nonsecret historical application revisions, newest first.
// @Tags auth
// @Produce json
// @Param before query int false "Exclusive revision cursor"
// @Success 200 {object} api.ManagedAuthProviderHistoryEnvelope
// @Failure 400,401,403,503 {object} api.ErrorResponse
// @Router /admin/auth/providers/revisions [get]
func (handler *AuthProviderHandler) History(w http.ResponseWriter, r *http.Request) {
	var before int64
	if value := r.URL.Query().Get("before"); value != "" {
		revision, err := strconv.ParseInt(value, 10, 64)
		if err != nil || revision <= 0 {
			writeAuthProviderError(w, domain.ErrApplicationConfigurationInvalid)
			return
		}
		before = revision
	}
	result := []api.ManagedAuthProviderRevision{}
	if handler.admin != nil {
		history, err := handler.admin.History(r.Context(), before)
		if err != nil {
			writeAuthProviderUnavailable(w)
			return
		}
		for _, entry := range history {
			result = append(result, api.ManagedAuthProviderRevision{Revision: entry.Revision, CreatedAt: entry.CreatedAt, Providers: handler.viewProviders(entry.Settings.Providers)})
		}
	}
	writeDataJSON(w, http.StatusOK, result)
}

// @Summary Prepare an authentication provider verification
// @Description Requires an active native OIDC or local recovery global administrator session and same-origin evidence. Credentials are write-only. Staging does not publish.
// @Description Local recovery only accepts repair_catalog: a complete ordered catalog and replacement credential for every provider, plus the exact external administrator target. The target must be a separate active human global administrator and name a candidate registration and its exact issuer and subject. GitHub uses issuer urn:coyote:identity:github.com and a canonical positive decimal int64 account ID, not a username or email. Use the current server revision, or 0 if unpublished.
// @Tags auth
// @Accept json
// @Produce json
// @Param candidate body api.AuthProviderVerificationInput true "Immutable candidate operation"
// @Success 201 {object} api.AuthProviderVerificationEnvelope
// @Failure 400,401,403,404,409,503 {object} api.ErrorResponse
// @Router /admin/auth/providers/verifications [post]
func (handler *AuthProviderHandler) Create(w http.ResponseWriter, r *http.Request) {
	actor, ok := handler.actor(w, r)
	if !ok {
		return
	}
	var input api.AuthProviderVerificationInput
	if !decodeAuthProviderBody(w, r, &input) || input.ExpectedRevision == nil || *input.ExpectedRevision < 0 {
		writeAuthProviderError(w, domain.ErrApplicationConfigurationInvalid)
		return
	}
	request := service.AuthProviderVerificationRequest{Kind: input.Kind, ExpectedRevision: *input.ExpectedRevision,
		Providers: input.Providers, Provider: input.Provider, HistoricalRevision: input.HistoricalRevision, Replacements: make(map[string][]byte)}
	if input.Target != nil {
		if _, parseErr := authProviderVerificationID(input.Target.UserID); parseErr != nil {
			writeAuthProviderError(w, parseErr)
			return
		}
		request.RecoveryTarget = &domain.AuthProviderRecoveryTarget{ID: input.Target.UserID, RegistrationID: input.Target.RegistrationID,
			Issuer: input.Target.Issuer, Subject: input.Target.Subject}
	}
	defer func() {
		for _, value := range request.Replacements {
			clear(value)
		}
	}()
	for id, credential := range input.Credentials {
		switch {
		case credential.Action == "keep" && credential.ClientSecret == nil && candidateCredentialTarget(input, id):
		case credential.Action == "replace" && credential.ClientSecret != nil && candidateCredentialTarget(input, id):
			request.Replacements[id] = []byte(*credential.ClientSecret)
		default:
			writeAuthProviderError(w, domain.ErrApplicationConfigurationInvalid)
			return
		}
	}
	status, err := handler.admin.Create(r.Context(), actor, request)
	if err != nil {
		writeAuthProviderError(w, err)
		return
	}
	writeDataJSON(w, http.StatusCreated, verificationView(status))
}

func candidateCredentialTarget(input api.AuthProviderVerificationInput, id string) bool {
	switch input.Kind {
	case "upsert_provider":
		return input.Provider != nil && input.Provider.ID == id
	case "activate_catalog", "repair_catalog":
		for _, provider := range input.Providers {
			if provider.ID == id {
				return true
			}
		}
		return false
	case "restore_revision":
		return domain.ValidOIDCRegistrationID(id)
	default:
		return false
	}
}

// @Summary Start OAuth verification for a candidate provider
// @Description Requires the initiating native OIDC or local recovery administrator session and same-origin evidence. Sets a temporary browser binding, not a Coyote session. Continue in the same tab; the callback resumes using the opaque verification ID.
// @Tags auth
// @Produce json
// @Param id path string true "Verification ID"
// @Param provider_id path string true "Provider registration ID"
// @Success 200 {object} api.AuthProviderAuthorizationEnvelope
// @Failure 400,401,403,404,409,503 {object} api.ErrorResponse
// @Router /admin/auth/providers/verifications/{id}/providers/{provider_id}/authorize [post]
func (handler *AuthProviderHandler) Authorize(w http.ResponseWriter, r *http.Request) {
	actor, ok := handler.actor(w, r)
	if !ok {
		return
	}
	id, err := authProviderVerificationID(chi.URLParam(r, "id"))
	if err != nil {
		writeAuthProviderError(w, err)
		return
	}
	start, err := handler.admin.Authorize(r.Context(), actor, id, chi.URLParam(r, "provider_id"))
	if err != nil {
		writeAuthProviderError(w, err)
		return
	}
	cookie := candidateBindingCookie(start.State)
	cookie.Value, cookie.MaxAge = start.BrowserBinding, int(domain.OIDCLoginLifetime.Seconds())
	http.SetCookie(w, &cookie)
	writeDataJSON(w, http.StatusOK, api.AuthProviderAuthorization{URL: start.URL})
}

// @Summary Read authentication provider verification status
// @Description Only the initiating active native OIDC or local recovery administrator can read this temporary operation. Returns provider proof states, whether administrator matching is required and satisfied, and current publication eligibility; no tested identity or credentials are returned.
// @Tags auth
// @Produce json
// @Param id path string true "Verification ID"
// @Success 200 {object} api.AuthProviderVerificationEnvelope
// @Failure 400,401,403,404,409,503 {object} api.ErrorResponse
// @Router /admin/auth/providers/verifications/{id} [get]
func (handler *AuthProviderHandler) Status(w http.ResponseWriter, r *http.Request) {
	actor, ok := handler.actor(w, r)
	if !ok {
		return
	}
	id, err := authProviderVerificationID(chi.URLParam(r, "id"))
	if err != nil {
		writeAuthProviderError(w, err)
		return
	}
	status, err := handler.admin.Status(r.Context(), actor, id)
	if err != nil {
		writeAuthProviderError(w, err)
		return
	}
	writeDataJSON(w, http.StatusOK, verificationView(status))
}

// @Summary Publish a verified candidate, reorder, or retire an authentication provider
// @Description Requires an active native OIDC or local recovery global administrator session, same-origin evidence, and the expected catalog revision. The first provider is the default.
// @Description Local recovery only accepts publish_verified. Publication explicitly rechecks the revision, provider proofs, and exact external administrator eligibility. It does not enable ordinary OAuth or switch policy mode. The selected administrator completes binding at first ordinary sign-in after a coordinated operator rollout.
// @Tags auth
// @Accept json
// @Produce json
// @Param command body api.AuthProviderCommand true "Revision-checked catalog command"
// @Success 200 {object} api.ManagedAuthProviderCatalogEnvelope
// @Failure 400,401,403,409,503 {object} api.ErrorResponse
// @Router /admin/auth/providers [patch]
func (handler *AuthProviderHandler) Patch(w http.ResponseWriter, r *http.Request) {
	actor, ok := handler.actor(w, r)
	if !ok {
		return
	}
	var input api.AuthProviderCommand
	if !decodeAuthProviderBody(w, r, &input) || input.ExpectedRevision == nil || *input.ExpectedRevision < 0 {
		writeAuthProviderError(w, domain.ErrApplicationConfigurationInvalid)
		return
	}
	var err error
	if actor.RecoveryGeneration > 0 && input.Kind != "publish_verified" {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "recovery requires verified catalog publication")
		return
	}
	switch {
	case input.Kind == "publish_verified" && input.ProviderID == "" && len(input.ProviderIDs) == 0:
		id, parseErr := authProviderVerificationID(input.VerificationID)
		if parseErr != nil {
			writeAuthProviderError(w, parseErr)
			return
		}
		_, err = handler.admin.Publish(r.Context(), actor, id, *input.ExpectedRevision)
	case input.Kind == "reorder" && input.VerificationID == "" && input.ProviderID == "" && len(input.ProviderIDs) > 0:
		_, err = handler.admin.Arrange(r.Context(), actor, *input.ExpectedRevision, input.ProviderIDs, "")
	case input.Kind == "retire" && input.VerificationID == "" && input.ProviderID != "" && len(input.ProviderIDs) == 0:
		_, err = handler.admin.Arrange(r.Context(), actor, *input.ExpectedRevision, nil, input.ProviderID)
	default:
		err = domain.ErrApplicationConfigurationInvalid
	}
	if err != nil {
		writeAuthProviderError(w, err)
		return
	}
	handler.Get(w, r)
}

func (handler *AuthProviderHandler) Callback(w http.ResponseWriter, r *http.Request) {
	setOIDCBrowserHeaders(w)
	response, queryErr := url.ParseQuery(r.URL.RawQuery)
	states := response["state"]
	if queryErr != nil || len(states) != 1 {
		writeAuthProviderError(w, domain.ErrApplicationConfigurationInvalid)
		return
	}
	id, valid := auth.ParseAuthProviderVerificationState(states[0])
	if !valid {
		writeAuthProviderError(w, domain.ErrApplicationConfigurationInvalid)
		return
	}
	cookie := candidateBindingCookie(states[0])
	binding, err := r.Cookie(cookie.Name)
	if err != nil || !auth.ValidOIDCLoginToken(binding.Value) {
		writeAuthProviderError(w, domain.ErrApplicationConfigurationConflict)
		return
	}
	if r.Method == http.MethodGet {
		if handler.admin == nil {
			writeAuthProviderUnavailable(w)
			return
		}
		if checkErr := handler.admin.CheckCallback(r.Context(), id, chi.URLParam(r, "registrationID"), r.Host, r.URL.EscapedPath(), states[0], binding.Value); checkErr != nil {
			writeAuthProviderError(w, checkErr)
			return
		}
		writeAuthProviderCallbackRelay(w)
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "same-origin provider verification completion required")
		return
	}
	actor, ok := handler.actor(w, r)
	if !ok {
		return
	}
	cookie.MaxAge = -1
	http.SetCookie(w, &cookie)
	err = handler.admin.Complete(r.Context(), actor, id, chi.URLParam(r, "registrationID"), r.URL.EscapedPath(), states[0], binding.Value, response)
	if err != nil && !errors.Is(err, domain.ErrApplicationConfigurationInvalid) {
		writeAuthProviderError(w, err)
		return
	}
	http.Redirect(w, r, "/settings/authentication-providers#verification="+id.String(), http.StatusSeeOther)
}

func writeAuthProviderCallbackRelay(w http.ResponseWriter) {
	const script = "document.getElementById('complete').submit();"
	digest := sha256.Sum256([]byte(script))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(digest[:])+"'")
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, `<!doctype html><html lang="en"><meta charset="utf-8"><title>Complete provider verification</title>`+
		`<form id="complete" method="post"><button type="submit">Complete verification</button></form><script>`+script+`</script></html>`)
}

func candidateBindingCookie(state string) http.Cookie {
	digest := sha256.Sum256([]byte(state))
	return http.Cookie{Name: "__Host-coyote_provider_test_" + hex.EncodeToString(digest[:]), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

func (handler *AuthProviderHandler) actor(w http.ResponseWriter, r *http.Request) (domain.AuthProviderAdministrator, bool) {
	if handler.admin == nil {
		writeAuthProviderError(w, service.ErrApplicationConfigurationIneligible)
		return domain.AuthProviderAdministrator{}, false
	}
	user, found := auth.CurrentUser(r.Context())
	principal, err := auth.PrincipalFromContext(r.Context())
	if identity, recovery := domain.LocalRecoveryIdentityFromContext(r.Context()); recovery {
		if found && err == nil && principal.IsGlobalAdmin() && !hasBearerIdentity(r.Context()) &&
			user.ID == principal.ID && user.ID == identity.UserID && user.AuthGeneration == identity.AuthGeneration &&
			(r.Method == http.MethodGet || exactRecoveryOrigin(r, handler.publicURL)) {
			return domain.AuthProviderAdministrator{ID: identity.UserID, Generation: identity.AuthGeneration, RecoveryGeneration: identity.CredentialGeneration}, true
		}
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "an active same-origin recovery administrator session is required")
		return domain.AuthProviderAdministrator{}, false
	}
	if !found || err != nil || !principal.IsNativeOIDCSession() || !principal.IsGlobalAdmin() || hasBearerIdentity(r.Context()) || user.AuthGeneration <= 0 || user.ID != principal.ID {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "an active OIDC administrator session is required")
		return domain.AuthProviderAdministrator{}, false
	}
	return domain.AuthProviderAdministrator{ID: user.ID, Generation: user.AuthGeneration}, true
}

func decodeAuthProviderBody(w http.ResponseWriter, r *http.Request, input any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	return decoder.Decode(input) == nil && errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF)
}

func authProviderVerificationID(value string) (uuid.UUID, error) {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || id.String() != value {
		return uuid.Nil, domain.ErrApplicationConfigurationInvalid
	}
	return id, nil
}

func verificationView(status service.AuthProviderVerificationStatus) api.AuthProviderVerificationView {
	return api.AuthProviderVerificationView{ID: status.ID.String(), State: status.State, ExpectedRevision: status.ExpectedRevision,
		ExpiresAt: status.ExpiresAt, Providers: status.Providers, AdminMatchRequired: status.AdminMatchRequired,
		AdminMatchSatisfied: status.AdminMatchSatisfied, PublicationEligible: status.PublicationEligible}
}

func writeAuthProviderError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrApplicationConfigurationInvalid):
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid authentication provider operation or verification")
	case errors.Is(err, domain.ErrApplicationConfigurationNotFound):
		writeErrorJSON(w, http.StatusNotFound, "not_found", "authentication provider or verification not found")
	case errors.Is(err, domain.ErrApplicationConfigurationConflict):
		writeErrorJSON(w, http.StatusConflict, "auth_provider_conflict", "authentication configuration changed or verification is no longer usable")
	case errors.Is(err, service.ErrApplicationConfigurationIneligible):
		writeErrorJSON(w, http.StatusConflict, "auth_provider_read_only", "authentication configuration does not permit this operation")
	default:
		writeAuthProviderUnavailable(w)
	}
}

func writeAuthProviderUnavailable(w http.ResponseWriter) {
	writeErrorJSON(w, http.StatusServiceUnavailable, "unavailable", "authentication configuration unavailable")
}

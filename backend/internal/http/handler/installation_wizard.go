package handler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

const InstallationStatusPath = "/api/setup/status"

type InstallationWizardHandler struct {
	session     *InstallationSetupHandler
	wizard      *service.InstallationWizard
	fingerprint string
	probe       func(context.Context) error
	preflight   func(context.Context, domain.OIDCRegistrationPin) error
}

func NewInstallationWizardHandler(session *InstallationSetupHandler, wizard *service.InstallationWizard, fingerprint string,
	probe func(context.Context) error, preflight func(context.Context, domain.OIDCRegistrationPin) error) *InstallationWizardHandler {
	return &InstallationWizardHandler{session: session, wizard: wizard, fingerprint: fingerprint, probe: probe, preflight: preflight}
}

func (handler *InstallationWizardHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	setOIDCBrowserHeaders(response)
	if request.Host != handler.session.host {
		http.Error(response, "forbidden", http.StatusForbidden)
		return
	}
	if request.URL.Path == InstallationSetupPath {
		handler.session.ServeHTTP(response, request)
		return
	}
	path := request.URL.Path
	if registration, callback := strings.CutPrefix(path, "/auth/callback/"); callback && request.Method == http.MethodGet &&
		request.URL.RawPath == "" && domain.ValidOIDCRegistrationID(registration) && len(request.URL.RawQuery) <= 8192 {
		values, queryErr := url.ParseQuery(request.URL.RawQuery)
		if state := values["state"]; queryErr == nil && len(state) == 1 {
			if _, ok := auth.ParseAuthProviderVerificationState(state[0]); ok {
				writeSetupCallbackRelay(response)
				return
			}
		}
		writeSetupError(response, service.ErrInstallationSetupCredential)
		return
	}
	method := http.MethodPost
	switch path {
	case "/api/setup/progress":
		method = http.MethodGet
	case "/api/setup/provider":
		method = http.MethodPut
	case "/api/setup/storage/validate", "/api/setup/provider/authorize", "/api/setup/provider/finalize", "/api/setup/complete":
	default:
		writeSetupError(response, service.ErrInstallationSetupUnavailable)
		return
	}
	if request.URL.RawPath != "" || request.URL.RawQuery != "" || request.URL.ForceQuery {
		writeSetupWizardError(response, domain.ErrApplicationConfigurationInvalid)
		return
	}
	if request.Method != method {
		response.Header().Set("Allow", method)
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if method != http.MethodGet {
		if origins := request.Header.Values("Origin"); len(origins) != 1 || origins[0] != handler.session.origin {
			http.Error(response, "forbidden", http.StatusForbidden)
			return
		}
	}
	cookies := request.CookiesNamed(setupCookieName)
	if len(cookies) != 1 {
		writeSetupError(response, service.ErrInstallationSetupCredential)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 30*time.Second)
	defer cancel()
	if dispatchErr := handler.dispatch(ctx, response, request, cookies[0].Value); dispatchErr != nil {
		writeSetupWizardError(response, dispatchErr)
	}
}

type setupProviderRequest struct {
	Revision   int64                       `json:"revision"`
	Provider   domain.AuthProviderSettings `json:"provider"`
	Credential string                      `json:"credential"`
}

type setupRevisionRequest struct {
	Revision int64 `json:"revision"`
}

type setupCallbackRequest struct {
	Registration string `json:"registration_id"`
	Query        string `json:"query"`
}

type setupCompleteRequest struct {
	Revision    int64   `json:"revision"`
	Email       string  `json:"email"`
	DisplayName *string `json:"display_name"`
}

func (handler *InstallationWizardHandler) dispatch(ctx context.Context, response http.ResponseWriter, request *http.Request, token string) error {
	switch request.URL.Path {
	case "/api/setup/progress":
		return handler.progress(ctx, response, token)
	case "/api/setup/storage/validate":
		return handler.validateStorage(ctx, response, token)
	case "/api/setup/provider":
		return handler.saveProvider(ctx, response, request, token)
	case "/api/setup/provider/authorize":
		return handler.authorizeProvider(ctx, response, request, token)
	case "/api/setup/provider/finalize":
		return handler.finalizeProvider(ctx, response, request, token)
	case "/api/setup/complete":
		return handler.complete(ctx, response, request, token)
	}
	return service.ErrInstallationSetupUnavailable
}

// @Summary Read installation wizard progress
// @Tags installation
// @Produce json
// @Success 200 {object} service.InstallationWizardStatus
// @Failure 401 {string} string
// @Failure 403 {string} string
// @Failure 503 {string} string
// @Router /setup/progress [get]
func (handler *InstallationWizardHandler) progress(ctx context.Context, response http.ResponseWriter, token string) error {
	status, err := handler.wizard.Status(ctx, token, handler.fingerprint)
	if err != nil {
		return err
	}
	writeInstallationJSON(response, status)
	return nil
}

// @Summary Probe deployment-configured artifact storage
// @Tags installation
// @Success 204
// @Failure 401 {string} string
// @Failure 403 {string} string
// @Failure 409 {string} string
// @Failure 503 {string} string
// @Router /setup/storage/validate [post]
func (handler *InstallationWizardHandler) validateStorage(ctx context.Context, response http.ResponseWriter, token string) error {
	if err := handler.wizard.ValidateStorage(ctx, token, handler.fingerprint, handler.probe); err != nil {
		return err
	}
	response.WriteHeader(http.StatusNoContent)
	return nil
}

// @Summary Replace the single provider draft
// @Tags installation
// @Accept json
// @Produce json
// @Param request body setupProviderRequest true "Expected revision, provider settings, and credential"
// @Success 200 {object} setupRevisionRequest
// @Failure 400 {string} string
// @Failure 401 {string} string
// @Failure 403 {string} string
// @Failure 409 {string} string
// @Failure 503 {string} string
// @Router /setup/provider [put]
func (handler *InstallationWizardHandler) saveProvider(ctx context.Context, response http.ResponseWriter, request *http.Request, token string) error {
	var body setupProviderRequest
	if !readSetupJSON(response, request, &body) {
		return domain.ErrApplicationConfigurationInvalid
	}
	credential := []byte(body.Credential)
	defer clear(credential)
	revision, err := handler.wizard.SaveProvider(ctx, token, body.Revision, body.Provider, credential)
	if err != nil {
		return err
	}
	writeInstallationJSON(response, setupRevisionRequest{Revision: revision})
	return nil
}

type setupAuthorizationResponse struct {
	AuthorizationURL string `json:"authorization_url"`
}

// @Summary Start external provider verification
// @Tags installation
// @Accept json
// @Produce json
// @Param request body setupRevisionRequest true "Expected draft revision"
// @Success 200 {object} setupAuthorizationResponse
// @Failure 400 {string} string
// @Failure 401 {string} string
// @Failure 403 {string} string
// @Failure 409 {string} string
// @Failure 503 {string} string
// @Router /setup/provider/authorize [post]
func (handler *InstallationWizardHandler) authorizeProvider(ctx context.Context, response http.ResponseWriter, request *http.Request, token string) error {
	var body setupRevisionRequest
	if !readSetupJSON(response, request, &body) {
		return domain.ErrApplicationConfigurationInvalid
	}
	location, err := handler.wizard.AuthorizeProvider(ctx, token, body.Revision)
	if err != nil {
		return err
	}
	writeInstallationJSON(response, setupAuthorizationResponse{AuthorizationURL: location})
	return nil
}

// @Summary Finalize provider proof from the same-origin callback relay
// @Tags installation
// @Accept json
// @Param request body setupCallbackRequest true "Registration ID and callback query"
// @Success 204
// @Failure 400 {string} string
// @Failure 401 {string} string
// @Failure 403 {string} string
// @Failure 409 {string} string
// @Failure 503 {string} string
// @Router /setup/provider/finalize [post]
func (handler *InstallationWizardHandler) finalizeProvider(ctx context.Context, response http.ResponseWriter, request *http.Request, token string) error {
	var body setupCallbackRequest
	if !readSetupJSON(response, request, &body) || !domain.ValidOIDCRegistrationID(body.Registration) || len(body.Query) > 8192 {
		return domain.ErrApplicationConfigurationInvalid
	}
	values, err := url.ParseQuery(body.Query)
	if err != nil || len(values["state"]) != 1 || len(values["code"]) > 1 || len(values["error"]) > 1 {
		return domain.ErrApplicationConfigurationInvalid
	}
	draft, ok := auth.ParseAuthProviderVerificationState(values.Get("state"))
	if !ok {
		return domain.ErrApplicationConfigurationInvalid
	}
	if err = handler.wizard.FinalizeProvider(ctx, token, draft, handler.session.publicURL+"/auth/callback/"+body.Registration, values); err != nil {
		return err
	}
	response.WriteHeader(http.StatusNoContent)
	return nil
}

// @Summary Publish setup and finish the installation
// @Description The administrator is bound to the verified issuer and subject. The supplied email is unverified profile metadata. On a lost response, query /setup/status rather than replaying completion.
// @Tags installation
// @Accept json
// @Param request body setupCompleteRequest true "Expected revision and administrator profile"
// @Success 204
// @Failure 400 {string} string
// @Failure 401 {string} string
// @Failure 403 {string} string
// @Failure 409 {string} string
// @Failure 503 {string} string
// @Router /setup/complete [post]
func (handler *InstallationWizardHandler) complete(ctx context.Context, response http.ResponseWriter, request *http.Request, token string) error {
	var body setupCompleteRequest
	if !readSetupJSON(response, request, &body) || (body.DisplayName != nil && len(*body.DisplayName) > 256) {
		return domain.ErrApplicationConfigurationInvalid
	}
	if err := handler.wizard.Complete(ctx, token, body.Revision, handler.fingerprint, body.Email, body.DisplayName, handler.preflight); err != nil {
		return err
	}
	http.SetCookie(response, &http.Cookie{Name: setupCookieName, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	response.WriteHeader(http.StatusNoContent)
	return nil
}

func readSetupJSON(response http.ResponseWriter, request *http.Request, target any) bool {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(response, request.Body, 16<<10))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil && decoder.Decode(new(any)) == io.EOF
}

func writeInstallationJSON(response http.ResponseWriter, value any) {
	response.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(response).Encode(value)
}

func writeSetupWizardError(response http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInstallationWizardSession):
		writeSetupError(response, service.ErrInstallationSetupCredential)
	case errors.Is(err, domain.ErrApplicationConfigurationInvalid):
		http.Error(response, "invalid installation setup request", http.StatusBadRequest)
	case errors.Is(err, domain.ErrApplicationConfigurationConflict):
		http.Error(response, "installation setup prerequisites changed", http.StatusConflict)
	default:
		writeSetupError(response, err)
	}
}

func writeSetupCallbackRelay(response http.ResponseWriter) {
	const script = `const query=location.search.slice(1);const registration_id=location.pathname.split('/').pop();history.replaceState(null,'',location.pathname);fetch('/api/setup/provider/finalize',{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify({registration_id,query})}).then(r=>document.body.textContent=r.ok?'Provider verified. You can close this tab.':'Provider verification failed.').catch(()=>document.body.textContent='Provider verification failed.');`
	digest := sha256.Sum256([]byte(script))
	response.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; connect-src 'self'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(digest[:])+"'")
	response.Header().Set("Referrer-Policy", "no-referrer")
	response.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(response, `<!doctype html><meta charset="utf-8"><title>Installation provider verification</title><body>Verifying provider<script>`+script+`</script></body>`)
}

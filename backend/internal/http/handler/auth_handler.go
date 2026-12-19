package handler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
)

type AuthHandler struct {
	authenticator      auth.OIDCAuthenticator
	loginFlow          durableOIDCLoginFlow
	sessions           auth.SessionManager
	users              *service.UserService
	postLoginRedirect  string
	postLogoutRedirect string
}

type durableOIDCLoginFlow interface {
	Begin(context.Context, string) (auth.OIDCLoginStart, error)
	CompleteWithRevision(context.Context, string, string, url.Values) (auth.ExternalIdentityEvidence, [32]byte, error)
	SecureCookies() bool
}

type AuthHandlerConfig struct {
	PostLoginRedirectURL  string
	PostLogoutRedirectURL string
}

func NewAuthHandler(authenticator auth.OIDCAuthenticator, sessions auth.SessionManager, users *service.UserService, cfg AuthHandlerConfig) *AuthHandler {
	postLoginRedirect := strings.TrimSpace(cfg.PostLoginRedirectURL)
	if postLoginRedirect == "" {
		postLoginRedirect = "/"
	}
	postLogoutRedirect := strings.TrimSpace(cfg.PostLogoutRedirectURL)
	if postLogoutRedirect == "" {
		postLogoutRedirect = "/"
	}
	return &AuthHandler{
		authenticator:      authenticator,
		sessions:           sessions,
		users:              users,
		postLoginRedirect:  postLoginRedirect,
		postLogoutRedirect: postLogoutRedirect,
	}
}

func NewDurableAuthHandler(flow durableOIDCLoginFlow, sessions auth.SessionManager, users *service.UserService, cfg AuthHandlerConfig) *AuthHandler {
	handler := NewAuthHandler(nil, sessions, users, cfg)
	handler.loginFlow = flow
	return handler
}

func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	setOIDCBrowserHeaders(w)
	if h.loginFlow != nil {
		attempt, err := h.loginFlow.Begin(r.Context(), r.URL.EscapedPath())
		if err != nil {
			writeOIDCLoginError(w, err)
			return
		}
		cookie := h.oidcBindingCookie(attempt.State)
		cookie.Value = attempt.BrowserBinding
		cookie.MaxAge = int(domain.OIDCLoginLifetime.Seconds())
		http.SetCookie(w, &cookie)
		http.Redirect(w, r, attempt.URL, http.StatusFound)
		return
	}
	if h.authenticator == nil || h.sessions == nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "oidc auth is not configured")
		return
	}
	state, stateErr := randomURLToken()
	if stateErr != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "unable to create login state")
		return
	}
	nonce, nonceErr := randomURLToken()
	if nonceErr != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "unable to create login nonce")
		return
	}
	if sessionErr := h.sessions.CreateAuthRequest(w, state, nonce); sessionErr != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "unable to start login")
		return
	}
	http.Redirect(w, r, h.authenticator.AuthCodeURL(state, nonce), http.StatusFound)
}

func (h *AuthHandler) Callback(w http.ResponseWriter, r *http.Request) {
	setOIDCBrowserHeaders(w)
	query, queryErr := url.ParseQuery(r.URL.RawQuery)
	if queryErr != nil || auth.IsAuthProviderVerificationCallback(query) {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid authentication provider verification callback")
		return
	}
	if h.loginFlow != nil {
		h.completeDurableLogin(w, r)
		return
	}
	if h.authenticator == nil || h.sessions == nil || h.users == nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "oidc auth is not configured")
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if state == "" || code == "" {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "state and code are required")
		return
	}
	nonce, nonceErr := h.sessions.VerifyAuthRequest(w, r, state)
	if nonceErr != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid oidc state")
		return
	}
	identity, exchangeErr := h.authenticator.Exchange(r.Context(), code, nonce)
	if exchangeErr != nil {
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "oidc login failed")
		return
	}
	h.createOIDCSession(w, r, identity)
}

func (h *AuthHandler) completeDurableLogin(w http.ResponseWriter, r *http.Request) {
	response, err := url.ParseQuery(r.URL.RawQuery)
	state := response.Get("state")
	if err != nil || !auth.ValidOIDCLoginToken(state) {
		writeOIDCLoginError(w, auth.ErrOIDCInvalidCallback)
		return
	}
	cookie := h.oidcBindingCookie(state)
	binding, cookieErr := r.Cookie(cookie.Name)
	if cookieErr != nil {
		writeOIDCLoginError(w, auth.ErrOIDCInvalidCallback)
		return
	}
	identity, revision, completeErr := h.loginFlow.CompleteWithRevision(r.Context(), r.URL.EscapedPath(), binding.Value, response)
	if completeErr != nil {
		// A crossed callback must not clear the cookie for the correct provider.
		if errors.Is(completeErr, auth.ErrOIDCLoginFailed) {
			cookie.MaxAge = -1
			http.SetCookie(w, &cookie)
		}
		writeOIDCLoginError(w, completeErr)
		return
	}
	cookie.MaxAge = -1
	http.SetCookie(w, &cookie)
	h.createOIDCSession(w, r, identity, revision)
}

func (h *AuthHandler) oidcBindingCookie(state string) http.Cookie {
	name := "coyote_oidc_" + state
	secure := h.loginFlow.SecureCookies()
	if secure {
		name = "__Host-" + name
	}
	return http.Cookie{Name: name, Path: "/", Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

func setOIDCBrowserHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func writeOIDCLoginError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrOIDCProviderUnavailable):
		writeErrorJSON(w, http.StatusNotFound, "not_found", "oidc provider unavailable")
	case errors.Is(err, auth.ErrOIDCInvalidCallback):
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid oidc callback")
	case errors.Is(err, auth.ErrOIDCLoginFailed):
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "oidc login failed")
	default:
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "unable to process oidc login")
	}
}

func (h *AuthHandler) createOIDCSession(w http.ResponseWriter, r *http.Request, identity auth.OIDCIdentity, revisions ...[32]byte) {
	requestID := uuid.NewString()
	w.Header().Set("X-Request-ID", requestID)
	ctx := domain.WithAuditRequestID(r.Context(), requestID)
	var revision [32]byte
	if len(revisions) != 0 {
		revision = revisions[0]
	}
	user, resolveErr := h.users.AdmitOIDCUser(ctx, domain.AuthProviderAdmission{Revision: revision, Issuer: identity.Issuer, Subject: identity.Subject,
		Email: identity.Email, DisplayName: identity.DisplayName, OIDC: identity.Admission})
	if resolveErr != nil {
		if errors.Is(resolveErr, domain.ErrApplicationConfigurationConflict) {
			writeOIDCLoginError(w, auth.ErrOIDCInvalidCallback)
			return
		}
		status := http.StatusInternalServerError
		code := "internal_error"
		message := "internal server error"
		if service.IsHumanIdentityRejection(resolveErr) {
			status = http.StatusForbidden
			code = "invite_only"
			message = "sign-in is invite-only"
		}
		writeErrorJSON(w, status, code, message)
		return
	}
	if sessionErr := h.sessions.CreateSession(w, user.ID, user.AuthGeneration); sessionErr != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "unable to create session")
		return
	}
	http.Redirect(w, r, h.postLoginRedirect, http.StatusFound)
}

func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	if !requireInteractiveAuthorization(w, r, "this operation requires interactive authorization") {
		return
	}
	if h.sessions != nil {
		h.sessions.ClearSession(w)
	}
	if wantsHTMLRedirect(r) {
		http.Redirect(w, r, h.postLogoutRedirect, http.StatusFound)
		return
	}
	writeDataJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func randomURLToken() (string, error) {
	buf := make([]byte, 32)
	if _, readErr := rand.Read(buf); readErr != nil {
		return "", readErr
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func wantsHTMLRedirect(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	return strings.Contains(accept, "text/html") && !strings.Contains(accept, "application/json")
}

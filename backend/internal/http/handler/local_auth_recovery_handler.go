package handler

import (
	"context"
	"crypto/subtle"
	"html/template"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

const localRecoveryCSRFCookie = "__Host-coyote_recovery_csrf"
const localRecoveryLoginPath = "/auth/recovery/login"

var localRecoveryForm = template.Must(template.New("recovery-login").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Coyote CI recovery sign-in</title><h1>Recovery sign-in</h1>
{{if .Failed}}<p role="alert">Unable to sign in.</p>{{end}}
<form method="post" action="/auth/recovery/login">
<input name="csrf" type="hidden" value="{{.CSRF}}">
<label>Username <input name="username" autocomplete="username" maxlength="64" required></label>
<label>Password <input name="password" type="password" autocomplete="current-password" maxlength="1024" required></label>
<button type="submit">Sign in</button></form></html>`))

type localRecoveryLogin interface {
	Login(context.Context, string, []byte, string) (domain.LocalRecoverySessionIdentity, error)
}

type LocalAuthRecoveryHandler struct {
	login    localRecoveryLogin
	sessions *auth.CookieSessionManager
	origin   string
	host     string
}

func NewLocalAuthRecoveryHandler(login localRecoveryLogin, sessions *auth.CookieSessionManager, origin string) (*LocalAuthRecoveryHandler, error) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || origin != "https://"+parsed.Host {
		return nil, domain.ErrLocalRecoveryState
	}
	return &LocalAuthRecoveryHandler{login: login, sessions: sessions, origin: origin, host: parsed.Host}, nil
}

func (handler *LocalAuthRecoveryHandler) Login(w http.ResponseWriter, r *http.Request) {
	setOIDCBrowserHeaders(w)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	if r.Host != handler.host || r.URL.EscapedPath() != localRecoveryLoginPath || r.URL.RawQuery != "" {
		http.Error(w, "Unable to sign in.", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodGet {
		handler.form(w, http.StatusOK)
		return
	}
	mediaType, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if !handler.sameOriginPOST(r) || mediaErr != nil || mediaType != "application/x-www-form-urlencoded" {
		http.Error(w, "Unable to sign in.", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if parseErr := r.ParseForm(); parseErr != nil || len(r.PostForm) != 3 || len(r.PostForm["username"]) != 1 || len(r.PostForm["password"]) != 1 || len(r.PostForm["csrf"]) != 1 {
		http.Error(w, "Unable to sign in.", http.StatusBadRequest)
		return
	}
	csrf := r.PostForm.Get("csrf")
	cookie, cookieErr := r.Cookie(localRecoveryCSRFCookie)
	if cookieErr != nil || !auth.ValidOIDCLoginToken(csrf) || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(csrf)) != 1 {
		http.Error(w, "Unable to sign in.", http.StatusForbidden)
		return
	}
	username := r.PostForm.Get("username")
	password := []byte(r.PostForm.Get("password"))
	defer clear(password)
	if len(username) == 0 || len(username) > 64 || strings.IndexByte(username, 0) >= 0 || len(password) < auth.MinRecoveryPasswordBytes || len(password) > auth.MaxRecoveryPasswordBytes {
		handler.form(w, http.StatusUnauthorized)
		return
	}
	requestID, err := uuid.NewRandom()
	if err != nil {
		http.Error(w, "Unable to sign in.", http.StatusServiceUnavailable)
		return
	}
	identity, err := handler.login.Login(r.Context(), username, password, requestID.String())
	if err != nil {
		handler.form(w, http.StatusUnauthorized)
		return
	}
	if cookieErr := handler.sessions.CreateRecoverySession(r.Context(), w, identity); cookieErr != nil {
		http.Error(w, "Unable to sign in.", http.StatusServiceUnavailable)
		return
	}
	http.SetCookie(w, handler.csrfCookie("", -1))
	http.Redirect(w, r, "/settings/authentication-providers", http.StatusSeeOther)
}

func (handler *LocalAuthRecoveryHandler) Logout(w http.ResponseWriter, r *http.Request) {
	setOIDCBrowserHeaders(w)
	if !handler.sameOriginPOST(r) {
		http.Error(w, "Unable to sign out.", http.StatusForbidden)
		return
	}
	handler.sessions.ClearSession(w)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (handler *LocalAuthRecoveryHandler) ManagedLogout(w http.ResponseWriter, r *http.Request) {
	setOIDCBrowserHeaders(w)
	if !handler.sameOriginPOST(r) {
		http.Error(w, "Unable to sign out.", http.StatusForbidden)
		return
	}
	handler.sessions.ClearSession(w)
	if wantsHTMLRedirect(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	writeDataJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (handler *LocalAuthRecoveryHandler) sameOriginPOST(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	return r.Method == http.MethodPost && r.Host == handler.host && len(origins) == 1 && origins[0] == handler.origin
}

func (handler *LocalAuthRecoveryHandler) form(w http.ResponseWriter, status int) {
	token, err := randomURLToken()
	if err != nil {
		http.Error(w, "Unable to sign in.", http.StatusServiceUnavailable)
		return
	}
	http.SetCookie(w, handler.csrfCookie(token, 600))
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = localRecoveryForm.Execute(w, struct {
		CSRF   string
		Failed bool
	}{token, status != http.StatusOK})
}

func (*LocalAuthRecoveryHandler) csrfCookie(value string, age int) *http.Cookie {
	return &http.Cookie{Name: localRecoveryCSRFCookie, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}
}

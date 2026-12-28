package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestInstallationManagedAuthRoutes(t *testing.T) {
	const origin = "https://coyote.example.test"
	const verification = "/auth/callback/test?state=coyote-verify.4d4a074b-7334-495f-84bc-3fa0c436940d.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	userRepo := memory.NewUserRepository()
	users := service.NewUserService(userRepo)
	user, err := userRepo.Create(t.Context(), domain.User{ID: "operator", Email: "operator@example.test", GlobalRole: domain.GlobalRoleUser})
	if err != nil {
		t.Fatal(err)
	}
	tokens := service.NewAPITokenService(memory.NewAPITokenRepository(userRepo), userRepo)
	token, err := tokens.CreateAPIToken(t.Context(), service.CreateAPITokenInput{UserID: user.ID, Name: "fixture", Scopes: []string{string(domain.APITokenScopeBuildRead)}})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "managed fixture", Secure: true})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := handler.NewLocalAuthRecoveryHandler(nil, sessions, origin)
	if err != nil {
		t.Fatal(err)
	}
	var lifecycle service.NativeAuthLifecycle
	var reads int
	router := NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
		&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "fixture",
		WithAuthHandler(&handler.AuthHandler{}), WithLocalAuthRecoveryHandler(recovery),
		WithAuthProviderHandler(handler.NewAuthProviderHandler(nil, origin)),
		WithUserHandler(handler.NewUserHandler(users, auth.ModeOIDC)),
		WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions, APITokens: tokens}, users)),
		WithManagedNativeAuth(func(context.Context) service.NativeAuthLifecycle { reads++; return lifecycle }))
	for _, test := range []struct {
		name, method, path, body string
		state                    domain.InstallationLifecycleState
		status, reads            int
	}{
		{"unclassified config", "GET", "/api/auth/config", `"login_url":null`, domain.InstallationUnclassified, 200, 1},
		{"commissioned config", "GET", "/api/auth/config", `"login_url":null`, domain.InstallationCommissioned, 200, 1},
		{"commissioned no login", "GET", "/auth/login", "", domain.InstallationCommissioned, 404, 1},
		{"commissioned no recovery", "GET", "/auth/recovery/login", "", domain.InstallationCommissioned, 404, 1},
		{"initialized config", "GET", "/api/auth/config", `"login_url":"/auth/login"`, domain.InstallationInitialized, 200, 1},
		{"initialized ordinary handler", "GET", "/auth/login/test", "oidc auth is not configured", domain.InstallationInitialized, 500, 1},
		{"initialized no recovery", "GET", "/auth/recovery/login", "", domain.InstallationInitialized, 404, 1},
		{"recovery config", "GET", "/api/auth/config", `"login_url":"/auth/recovery/login"`, domain.InstallationRecovering, 200, 1},
		{"recovery no ordinary callback", "GET", "/auth/callback/test", "", domain.InstallationRecovering, 404, 1},
		{"recovery verification get relay", "GET", verification, "", domain.InstallationRecovering, 409, 1},
		{"verification post requires admin", "POST", verification, "", domain.InstallationInitialized, 401, 1},
		{"commissioned denies verification relay", "GET", verification, "", domain.InstallationCommissioned, 503, 1},
		{"blocked config", "GET", "/api/auth/config", "unavailable", domain.InstallationBlocked, 503, 1},
		{"blocked login", "GET", "/auth/login", "unavailable", domain.InstallationBlocked, 503, 1},
		{"blocked browser identity", "GET", "/api/me", "unavailable", domain.InstallationBlocked, 503, 1},
		{"health independent", "GET", "/health", "", domain.InstallationBlocked, 200, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			intent := domain.InstallationIntentNormal
			if test.state == domain.InstallationRecovering {
				intent = domain.InstallationIntentRecovery
			}
			lifecycle = service.NativeAuthLifecycle{Policy: domain.InstallationLifecyclePolicy{
				Mode: domain.InstallationLifecycleManaged, Epoch: 7, Intent: intent,
			}, State: test.state}
			reads = 0
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(test.method, origin+test.path, nil))
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.body) || reads != test.reads {
				t.Fatalf("status=%d reads=%d body=%s", response.Code, reads, response.Body)
			}
		})
	}
	lifecycle = service.NativeAuthLifecycle{Policy: domain.InstallationLifecyclePolicy{
		Mode: domain.InstallationLifecycleManaged, Epoch: 7, Intent: domain.InstallationIntentNormal,
	}, State: domain.InstallationInitialized}
	issued := httptest.NewRecorder()
	if issueErr := sessions.CreateOIDCSession(service.WithNativeAuthLifecycle(t.Context(), lifecycle), issued, user.ID, user.AuthGeneration); issueErr != nil {
		t.Fatal(issueErr)
	}
	for _, test := range []struct {
		state  domain.InstallationLifecycleState
		intent domain.InstallationIntent
		bearer bool
		status int
		method string
		reads  int
	}{
		{domain.InstallationInitialized, domain.InstallationIntentNormal, false, 200, "oidc", 1},
		{domain.InstallationRecovering, domain.InstallationIntentRecovery, false, 401, "", 1},
		{domain.InstallationRecovering, domain.InstallationIntentRecovery, true, 200, "api_token", 0},
		{domain.InstallationBlocked, domain.InstallationIntentNormal, true, 200, "api_token", 0},
	} {
		lifecycle.State, lifecycle.Policy.Intent = test.state, test.intent
		request := httptest.NewRequest("GET", origin+"/api/me", nil)
		request.AddCookie(issued.Result().Cookies()[0])
		if test.bearer {
			request.Header.Set("Authorization", "Bearer "+token.PlaintextToken)
		}
		reads = 0
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != test.status || reads != test.reads || (test.method != "" &&
			(!strings.Contains(response.Body.String(), `"auth_method":"`+test.method+`"`) || !strings.Contains(response.Body.String(), user.Email))) {
			t.Fatalf("state=%v bearer=%t status=%d reads=%d body=%s", test.state, test.bearer, response.Code, reads, response.Body)
		}
	}
	for _, test := range []struct {
		origin, accept string
		status         int
	}{
		{"https://elsewhere.test", "", 403}, {origin, "application/json", 200}, {origin, "text/html", 303},
	} {
		reads = 0
		request := httptest.NewRequest("POST", origin+"/auth/logout", nil)
		request.Header.Set("Origin", test.origin)
		request.Header.Set("Accept", test.accept)
		request.AddCookie(&http.Cookie{Name: "coyote_session", Value: "stale"})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != test.status || reads != 0 {
			t.Fatalf("logout: status=%d reads=%d body=%s", response.Code, reads, response.Body)
		}
		cookies := response.Result().Cookies()
		if test.status != 403 && (len(cookies) != 1 || cookies[0].MaxAge >= 0) {
			t.Fatalf("stale cookie not cleared: %v", cookies)
		}
	}
}

func TestAuthProviderRouterAdministratorBoundary(t *testing.T) {
	const origin = "https://coyote.example.test"
	const root = "/api/admin/auth/providers"
	const candidate = "/auth/callback/test?state=coyote-verify.4d4a074b-7334-495f-84bc-3fa0c436940d." +
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&code=opaque-code"
	users := service.NewUserService(memory.NewUserRepository())
	create := func(role domain.GlobalRole) domain.User {
		t.Helper()
		user, createErr := users.CreateUser(t.Context(), service.CreateUserInput{Email: string(role) + "@example.test", GlobalRole: string(role)})
		if createErr != nil {
			t.Fatal(createErr)
		}
		return user
	}
	admin := create(domain.GlobalRoleAdmin)
	member := create(domain.GlobalRoleUser)
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test fixture"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, method, path, requestOrigin, bearer, body, contains string
		actor                                                     domain.User
		mode                                                      auth.Mode
		status                                                    int
	}{
		{name: "anonymous", method: "GET", path: root, status: 401},
		{name: "non-global admin", method: "GET", path: root, actor: member, status: 403},
		{name: "header identity", method: "GET", path: root, actor: admin, mode: auth.ModeHeader, status: 403},
		{name: "human bearer", method: "GET", path: root, actor: admin, bearer: "coyote_pat_example", status: 401},
		{name: "machine bearer", method: "GET", path: root, actor: admin, bearer: "coyote_sa_example", status: 401},
		{name: "unavailable catalog", method: "GET", path: root, actor: admin, status: 503, contains: `"code":"unavailable"`},
		{name: "unavailable catalog trailing slash", method: "GET", path: root + "/", actor: admin, status: 503, contains: `"code":"unavailable"`},
		{name: "missing origin", method: "PATCH", path: root, actor: admin, status: 403},
		{name: "foreign origin", method: "POST", path: root + "/verifications", actor: admin, requestOrigin: "https://elsewhere.test", status: 403},
		{name: "unknown publication field", method: "PATCH", path: root, actor: admin, requestOrigin: origin, body: `{"kind":"publish_verified","expected_revision":1,"client_secret":"input-only"}`, status: 400},
		{name: "keep with secret", method: "POST", path: root + "/verifications", actor: admin, requestOrigin: origin, body: `{"kind":"upsert_provider","expected_revision":1,"provider":{"id":"test"},"credentials":{"test":{"action":"keep","client_secret":"input-only"}}}`, status: 400},
		{name: "anonymous completion", method: "POST", path: candidate, status: 401},
		{name: "member completion", method: "POST", path: candidate, actor: member, status: 403},
		{name: "missing candidate browser binding", method: "GET", path: candidate, actor: admin, status: 409},
		{name: "duplicate callback state", method: "GET", path: candidate + "&state=normal", actor: admin, status: 400},
		{name: "malformed callback query", method: "GET", path: candidate + "&unexpected=%", actor: admin, status: 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			mode := test.mode
			if mode == "" {
				mode = auth.ModeOIDC
			}
			var administration *service.AuthProviderAdministration
			if test.method != "GET" || strings.HasPrefix(test.path, "/auth/") {
				administration = service.NewAuthProviderAdministration(nil, nil, service.AuthProviderVerificationOAuth{}, "deployment", origin)
			}
			router := NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
				&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "fixture",
				WithAuthHandler(&handler.AuthHandler{}),
				WithAuthProviderHandler(handler.NewAuthProviderHandler(administration, origin)),
				WithUserHandler(handler.NewUserHandler(users, mode).WithAdministration(nil, origin)),
				WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: mode, Sessions: sessions}, users)))
			request := httptest.NewRequest(test.method, origin+test.path, strings.NewReader(test.body))
			if test.actor.ID != "" {
				cookie := httptest.NewRecorder()
				if sessionErr := sessions.CreateSession(cookie, test.actor.ID, test.actor.AuthGeneration); sessionErr != nil {
					t.Fatal(sessionErr)
				}
				request.AddCookie(cookie.Result().Cookies()[0])
				request.Header.Set("X-Coyote-User-Email", test.actor.Email)
			}
			if test.bearer != "" {
				request.Header.Set("Authorization", "Bearer "+test.bearer)
			}
			if test.requestOrigin != "" {
				request.Header.Set("Origin", test.requestOrigin)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if body := response.Body.String(); response.Code != test.status || !strings.Contains(body, test.contains) || strings.Contains(body, "input-only") || strings.Contains(body, "opaque-code") {
				t.Fatalf("got %d %s, want %d containing %q", response.Code, body, test.status, test.contains)
			}
			if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Set-Cookie") != "" {
				t.Fatalf("unexpected response headers: %v", response.Header())
			}
			if strings.HasPrefix(test.path, "/auth/") && response.Header().Get("Referrer-Policy") != "no-referrer" {
				t.Fatalf("callback did not suppress referrers: %v", response.Header())
			}
		})
	}
}

package http

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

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

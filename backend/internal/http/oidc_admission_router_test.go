package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestOIDCApprovalRESTAdministratorBoundaries(t *testing.T) {
	const origin = "https://coyote.example.test"
	const issuer = "https://issuer.example.test"
	repo := memory.NewUserRepository()
	registration, err := auth.NewOIDCRegistration(auth.OIDCRegistrationConfig{ID: "work", IssuerURL: issuer})
	if err != nil {
		t.Fatal(err)
	}
	if pinErr := repo.PinOIDCRegistration(t.Context(), registration.Pin()); pinErr != nil {
		t.Fatal(pinErr)
	}
	users := service.NewUserService(repo).WithOIDCAdmission(repo, registration.ValidateApproval)
	create := func(email string, role domain.GlobalRole) domain.User {
		t.Helper()
		user, createErr := users.CreateUser(t.Context(), service.CreateUserInput{Email: email, GlobalRole: string(role)})
		if createErr != nil {
			t.Fatal(createErr)
		}
		return user
	}
	admin := create("admin@example.test", domain.GlobalRoleAdmin)
	member := create("member@example.test", domain.GlobalRoleUser)
	inactive := create("inactive@example.test", domain.GlobalRoleAdmin)
	if _, disableErr := repo.SetHumanStatus(t.Context(), inactive.ID, domain.PrincipalStatusInactive, domain.AuditActor{}, time.Now()); disableErr != nil {
		t.Fatal(disableErr)
	}
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test fixture"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/users/" + member.ID + "/oidc-approval"
	const body = `{"registration_id":"work","tenant":"https://issuer.example.test","method":"exact_subject","issuer":"https://issuer.example.test","subject":"test-subject"}`
	for _, test := range []struct {
		name, method, origin, bearer string
		actor                        domain.User
		mode                         auth.Mode
		status                       int
		contains                     string
	}{
		{name: "anonymous", method: http.MethodGet, mode: auth.ModeOIDC, status: 401},
		{name: "inactive admin", method: http.MethodGet, actor: inactive, mode: auth.ModeOIDC, status: 401},
		{name: "regular human", method: http.MethodGet, actor: member, mode: auth.ModeOIDC, status: 403},
		{name: "trusted header", method: http.MethodGet, actor: admin, mode: auth.ModeHeader, status: 403},
		{name: "PAT", method: http.MethodPut, actor: admin, mode: auth.ModeOIDC, bearer: "coyote_pat_example", origin: origin, status: 401},
		{name: "machine", method: http.MethodDelete, actor: admin, mode: auth.ModeOIDC, bearer: "coyote_sa_example", origin: origin, status: 401},
		{name: "missing origin", method: http.MethodPut, actor: admin, mode: auth.ModeOIDC, status: 403},
		{name: "foreign origin", method: http.MethodDelete, actor: admin, mode: auth.ModeOIDC, origin: "https://other.example.test", status: 403},
		{name: "initially no approval", method: http.MethodGet, actor: admin, mode: auth.ModeOIDC, status: 200, contains: `"approval":null`},
		{name: "approve", method: http.MethodPut, actor: admin, mode: auth.ModeOIDC, origin: origin, status: 204},
		{name: "inspect", method: http.MethodGet, actor: admin, mode: auth.ModeOIDC, status: 200, contains: `"subject":"test-subject"`},
		{name: "revoke", method: http.MethodDelete, actor: admin, mode: auth.ModeOIDC, origin: origin, status: 204},
		{name: "revoked approval hidden", method: http.MethodGet, actor: admin, mode: auth.ModeOIDC, status: 200, contains: `"approval":null`},
	} {
		t.Run(test.name, func(t *testing.T) {
			router := NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
				&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "fixture",
				WithUserHandler(handler.NewUserHandler(users, test.mode).WithAdministration(nil, origin)),
				WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: test.mode, Sessions: sessions}, users)))
			request := httptest.NewRequest(test.method, path, strings.NewReader(body))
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
			if test.origin != "" {
				request.Header.Set("Origin", test.origin)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.contains) {
				t.Fatalf("got %d %s, want %d containing %q", response.Code, response.Body, test.status, test.contains)
			}
		})
	}
}

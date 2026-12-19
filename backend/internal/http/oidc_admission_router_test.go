package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type browserOIDCLoginStore struct{ auth.OIDCLoginStore }

func (browserOIDCLoginStore) Create(context.Context, domain.OIDCLoginCorrelation, domain.OIDCLoginSecrets) error {
	return nil
}

func TestOIDCSelectionCookiesAndSessionAfterProviderRetirement(t *testing.T) {
	const origin = "https://ci.example.test"
	outbound := auth.OIDCOutboundPolicy{}
	retiring := domain.AuthProviderSettings{ID: "github", Label: "GitHub", Kind: auth.ProviderKindGitHub, ClientID: "private-client-id"}
	remaining := domain.AuthProviderSettings{ID: "remaining", Label: "Label remaining", Kind: auth.ProviderKindOIDC, Issuer: "https://id.example.test", ClientID: "private-client-id"}
	profiles := memory.NewUserRepository()
	users := service.NewUserService(profiles)
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test fixture"})
	if err != nil {
		t.Fatal(err)
	}
	admin, createErr := users.CreateUser(t.Context(), service.CreateUserInput{Email: "admin@example.test", GlobalRole: "admin"})
	if createErr != nil {
		t.Fatal(createErr)
	}
	pins, registrationErr := auth.CatalogOIDCPins(domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{retiring}}, origin, outbound)
	if registrationErr != nil {
		t.Fatal(registrationErr)
	}
	pin := pins[0]
	if pinErr := profiles.PinOIDCRegistration(t.Context(), pin); pinErr != nil {
		t.Fatal(pinErr)
	}
	approval := domain.OIDCApproval{OIDCAuthority: pin.OIDCAuthority, Method: domain.OIDCExactSubject, Issuer: pin.Issuer, Subject: "123"}
	if approveErr := profiles.SetOIDCApproval(t.Context(), admin.ID, &approval, domain.AuditActor{}, time.Now()); approveErr != nil {
		t.Fatal(approveErr)
	}
	if _, resolveErr := users.ResolveOIDCUser(t.Context(), pin.Issuer, approval.Subject, "", nil, domain.OIDCAdmission{OIDCAuthority: pin.OIDCAuthority, TenantVerified: true}); resolveErr != nil {
		t.Fatal(resolveErr)
	}
	session := httptest.NewRecorder()
	if sessionErr := sessions.CreateSession(session, admin.ID, admin.AuthGeneration); sessionErr != nil {
		t.Fatal(sessionErr)
	}
	newRouter := func(providers ...domain.AuthProviderSettings) http.Handler {
		t.Helper()
		credentials := make(map[string][]byte, len(providers))
		for _, provider := range providers {
			credentials[domain.AuthProviderCredentialSlot(provider.ID)] = []byte("private-client-secret")
		}
		configs, registrations, flowErr := auth.CatalogOIDCProviders(domain.AuthProviderCatalog{Providers: providers}, credentials, origin, outbound)
		if flowErr != nil {
			t.Fatal(flowErr)
		}
		flow := auth.NewDynamicOIDCLoginFlow(origin, func(context.Context) (*auth.OIDCLoginFlow, error) {
			return auth.NewCatalogOIDCLoginFlow(configs, registrations, [32]byte{byte(len(providers))}, browserOIDCLoginStore{}, outbound), nil
		})
		return NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
			&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "fixture",
			WithUserHandler(handler.NewUserHandler(users, auth.ModeOIDC).WithAdministration(nil, origin).WithOIDCLogin(flow)),
			WithAuthHandler(handler.NewDurableAuthHandler(flow, sessions, users, handler.AuthHandlerConfig{})),
			WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions}, users)))
	}
	get := func(router http.Handler, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, origin+path, nil)
		for _, cookie := range cookies {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	before, after := newRouter(retiring, remaining), newRouter(remaining)
	start := func(path string) (*http.Cookie, string) {
		t.Helper()
		response := get(before, path)
		location, parseErr := url.Parse(response.Header().Get("Location"))
		cookies := response.Result().Cookies()
		if response.Code != http.StatusFound || parseErr != nil || len(cookies) != 1 {
			t.Fatalf("unexpected login result: %d, %v", response.Code, parseErr)
		}
		cookie := cookies[0]
		state := location.Query().Get("state")
		if cookie.Name != "__Host-coyote_oidc_"+state || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
			t.Fatal("browser binding cookie is not isolated by attempt and host")
		}
		return cookie, state
	}
	first, firstState := start("/auth/login")
	second, _ := start("/auth/login/github")
	if first.Name == second.Name || first.Value == second.Value {
		t.Fatal("parallel attempts share browser bindings")
	}
	if response := get(after, "/auth/login/github"); response.Code != http.StatusNotFound {
		t.Fatal("retired registration still starts login")
	}
	if response := get(after, "/auth/callback/github?state="+firstState+"&code=old", first); response.Code != http.StatusNotFound {
		t.Fatal("retired registration still accepts callbacks")
	}
	config := get(after, "/api/auth/config")
	var public struct {
		Data struct {
			Providers []map[string]string `json:"providers"`
		} `json:"data"`
	}
	if decodeErr := json.Unmarshal(config.Body.Bytes(), &public); decodeErr != nil || config.Code != http.StatusOK ||
		!reflect.DeepEqual(public.Data.Providers, []map[string]string{
			{"id": "remaining", "label": "Label remaining", "login_url": "/auth/login/remaining"},
		}) {
		t.Fatalf("unexpected public provider response: %s (%v)", config.Body, decodeErr)
	}
	const onboarding = "/api/admin/oidc/registrations"
	if response := get(after, onboarding); response.Code != http.StatusUnauthorized {
		t.Fatal("onboarding registration details are public")
	}
	adminResponse := get(after, onboarding, session.Result().Cookies()[0])
	if adminResponse.Code != http.StatusOK || strings.Contains(adminResponse.Body.String(), `"id":"github"`) ||
		!strings.Contains(adminResponse.Body.String(), `"id":"remaining","kind":"oidc"`) || !strings.Contains(adminResponse.Body.String(), `"approval_methods":["exact_subject"]`) ||
		strings.Contains(adminResponse.Body.String(), "private-client") {
		t.Fatalf("retired provider invalidated the local admin session or unsafe response: %d %s", adminResponse.Code, adminResponse.Body)
	}
}

func TestOIDCApprovalRESTAdministratorBoundaries(t *testing.T) {
	const origin = "https://coyote.example.test"
	repo := memory.NewUserRepository()
	registrations, err := auth.ValidateOIDCProviders([]auth.OIDCProviderConfig{{Kind: auth.ProviderKindGitHub, Label: "GitHub", OIDCConfig: auth.OIDCConfig{
		Registration: auth.OIDCRegistrationConfig{ID: "github"}, ClientID: "private-client", ClientSecret: "private-secret", RedirectURL: origin + "/auth/callback/github",
	}}}, origin)
	if err != nil {
		t.Fatal(err)
	}
	registration := registrations[0]
	if pinErr := repo.PinOIDCRegistration(t.Context(), registration.Pin()); pinErr != nil {
		t.Fatal(pinErr)
	}
	users := service.NewUserService(repo)
	users.WithCatalogOIDCAdmission(repo, func(ctx context.Context, id string, approval domain.OIDCApproval, actor domain.AuditActor, now time.Time) error {
		if !registration.ValidateApproval(approval) {
			return service.ErrInvalidOIDCApproval
		}
		return repo.SetOIDCApproval(ctx, id, &approval, actor, now)
	}, nil)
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
	const body = `{"registration_id":"github","tenant":"urn:coyote:identity:github.com","method":"exact_subject","issuer":"urn:coyote:identity:github.com","subject":"123"}`
	for _, test := range []struct {
		name, method, origin, bearer string
		actor                        domain.User
		mode                         auth.Mode
		status                       int
		contains                     string
		requestBody                  string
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
		{name: "reject malformed GitHub subject", method: http.MethodPut, actor: admin, mode: auth.ModeOIDC, origin: origin, status: 400, requestBody: strings.Replace(body, `"123"`, `"0123"`, 1)},
		{name: "reject overridden GitHub issuer", method: http.MethodPut, actor: admin, mode: auth.ModeOIDC, origin: origin, status: 400, requestBody: strings.Replace(body, `"issuer":"urn:coyote:identity:github.com"`, `"issuer":"https://accounts.google.com"`, 1)},
		{name: "reject GitHub verified email", method: http.MethodPut, actor: admin, mode: auth.ModeOIDC, origin: origin, status: 400, requestBody: `{"registration_id":"github","tenant":"urn:coyote:identity:github.com","method":"verified_email"}`},
		{name: "approve", method: http.MethodPut, actor: admin, mode: auth.ModeOIDC, origin: origin, status: 204},
		{name: "inspect", method: http.MethodGet, actor: admin, mode: auth.ModeOIDC, status: 200, contains: `"subject":"123"`},
		{name: "revoke", method: http.MethodDelete, actor: admin, mode: auth.ModeOIDC, origin: origin, status: 204},
		{name: "revoked approval hidden", method: http.MethodGet, actor: admin, mode: auth.ModeOIDC, status: 200, contains: `"approval":null`},
	} {
		t.Run(test.name, func(t *testing.T) {
			router := NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
				&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "fixture",
				WithUserHandler(handler.NewUserHandler(users, test.mode).WithAdministration(nil, origin)),
				WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: test.mode, Sessions: sessions}, users)))
			requestBody := test.requestBody
			if requestBody == "" {
				requestBody = body
			}
			request := httptest.NewRequest(test.method, path, strings.NewReader(requestBody))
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

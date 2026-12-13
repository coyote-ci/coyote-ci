package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	repositorymemory "github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

const accountRoute = "/api/admin/service-accounts"
const accountTestOrigin = "https://coyote.example.test"

func TestMachineCredentialNeverFallsBackToHumanAuthentication(t *testing.T) {
	fixture := newServiceAccountRouterFixture(t)
	const machine = "Bearer coyote_sa_not-a-credential"
	pat := "Bearer " + fixture.adminPAT
	for _, test := range []struct {
		name      string
		mode      auth.Mode
		cookie    *http.Cookie
		header    string
		control   []string
		ambiguous [][]string
	}{
		{"OIDC session", auth.ModeOIDC, fixture.adminCookie, "", nil, [][]string{{machine}, {`Bearer "coyote_sa_invalid"`}, {"Bearer coyote_sa_"}}},
		{"PAT and OIDC session", auth.ModeOIDC, fixture.adminCookie, "", []string{pat}, [][]string{{pat, machine}, {machine, pat}, {pat + ", " + machine}, {machine, machine}}},
		{"trusted header", auth.ModeHeader, nil, fixture.admin.Email, nil, [][]string{{machine}, {"Basic coyote_sa_invalid"}, {"coyote_sa_invalid"}}},
		{"auth disabled", auth.ModeDisabled, nil, "", nil, [][]string{{machine}, {pat, machine}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			middleware := auth.Middleware(auth.MiddlewareConfig{Mode: test.mode, Sessions: fixture.sessions, APITokens: fixture.tokens}, fixture.users)
			router := NewRouter(nil, nil, nil, nil, nil, nil, nil, "", WithAuthMiddleware(middleware), WithUserHandler(handler.NewUserHandler(fixture.users, test.mode)))
			request := func(path string, authorization []string, want int) {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if test.cookie != nil {
					req.AddCookie(test.cookie)
				}
				if test.header != "" {
					req.Header.Set("X-Coyote-User-Email", test.header)
				}
				for _, value := range authorization {
					req.Header.Add("Authorization", value)
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, req)
				if response.Code != want || want == http.StatusUnauthorized && response.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("got status %d, want %d: %s", response.Code, want, response.Body)
				}
			}
			path := "/api/me"
			if test.mode == auth.ModeDisabled {
				path = "/health"
			}
			request(path, test.control, http.StatusOK)
			for _, headers := range test.ambiguous {
				request(path, headers, http.StatusUnauthorized)
			}
		})
	}
}

func TestServiceAccountRouterRequestCorrelation(t *testing.T) {
	var access, rejected bytes.Buffer
	originalAccess, originalSlog := middleware.DefaultLogger, slog.Default()
	t.Cleanup(func() {
		middleware.DefaultLogger = originalAccess
		slog.SetDefault(originalSlog)
	})
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{Logger: log.New(&access, "", 0), NoColor: true})
	slog.SetDefault(slog.New(slog.NewJSONHandler(&rejected, nil)))
	fixture := newServiceAccountRouterFixture(t)
	router := fixture.router(auth.ModeOIDC, false)
	const callerID = "untrusted-correlation"
	request := func(method, path string, authenticated bool, wantStatus int) string {
		t.Helper()
		access.Reset()
		req := httptest.NewRequest(method, path, strings.NewReader(`{"slug":"website","display_name":"Website"}`))
		req.Header.Set("X-Request-ID", callerID)
		req.Header.Set("Origin", accountTestOrigin)
		if authenticated {
			req.AddCookie(fixture.adminCookie)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != wantStatus {
			t.Fatalf("status %d, want %d: %s", response.Code, wantStatus, response.Body)
		}
		if path == "/health" {
			if !strings.Contains(access.String(), callerID) {
				t.Fatalf("non-admin access log changed: %s", &access)
			}
			return ""
		}
		requestID := response.Header().Get("X-Request-ID")
		if uuid.Validate(requestID) != nil || !strings.Contains(access.String(), requestID) || strings.Contains(access.String(), callerID) {
			t.Fatalf("response and access log do not share a trusted UUID: %q, %s", requestID, &access)
		}
		return requestID
	}
	createdID := request(http.MethodPost, accountRoute, true, http.StatusCreated)
	if fixture.repo.actor.RequestID != createdID {
		t.Fatalf("audit request ID %q does not match access log and response %q", fixture.repo.actor.RequestID, createdID)
	}
	deniedID := request(http.MethodPost, accountRoute+"/"+uuid.NewString()+"/disable", false, http.StatusUnauthorized)
	var denial struct {
		RequestID string `json:"request_id"`
		Reason    string `json:"reason"`
	}
	if err := json.Unmarshal(rejected.Bytes(), &denial); err != nil || denial.RequestID != deniedID || deniedID == createdID || denial.Reason != "authentication_rejected" {
		t.Fatalf("rejection log does not match access log and response: %s (%v)", &rejected, err)
	}
	request(http.MethodGet, "/health", false, http.StatusOK)
}

func TestServiceAccountRouterRequiresAnOIDCAdministrator(t *testing.T) {
	fixture := newServiceAccountRouterFixture(t)
	item := accountRoute + "/" + uuid.NewString()
	type route struct{ method, path string }
	for _, operation := range []route{
		{http.MethodGet, accountRoute}, {http.MethodPost, accountRoute},
		{http.MethodGet, item}, {http.MethodPatch, item},
		{http.MethodPut, item + "/projects/" + uuid.NewString()}, {http.MethodDelete, item + "/projects/" + uuid.NewString()},
		{http.MethodPost, item + "/disable"}, {http.MethodPost, item + "/reactivate"},
		{http.MethodPost, item + "/credentials"}, {http.MethodGet, item + "/credentials"},
		{http.MethodDelete, item + "/credentials/" + uuid.NewString()},
	} {
		for _, test := range []struct {
			name     string
			mode     auth.Mode
			cookie   *http.Cookie
			bearer   string
			header   string
			bareUser bool
			status   int
		}{
			{name: "no session", mode: auth.ModeOIDC, status: http.StatusUnauthorized},
			{name: "invalid session", mode: auth.ModeOIDC, cookie: fixture.invalidCookie, status: http.StatusUnauthorized},
			{name: "non-admin session", mode: auth.ModeOIDC, cookie: fixture.viewerCookie, status: http.StatusForbidden},
			{name: "admin PAT", mode: auth.ModeOIDC, cookie: fixture.adminCookie, bearer: fixture.adminPAT, status: http.StatusForbidden},
			{name: "machine bearer", mode: auth.ModeOIDC, cookie: fixture.adminCookie, bearer: "coyote_sa_not-a-pat", status: http.StatusUnauthorized},
			{name: "header admin", mode: auth.ModeHeader, header: fixture.admin.Email, status: http.StatusForbidden},
			{name: "auth disabled", mode: auth.ModeDisabled, status: http.StatusForbidden},
			{name: "bare user", mode: auth.ModeOIDC, bareUser: true, status: http.StatusUnauthorized},
		} {
			t.Run(operation.method+" "+operation.path+" "+test.name, func(t *testing.T) {
				request := httptest.NewRequest(operation.method, operation.path, nil)
				request.Header.Set("Origin", accountTestOrigin)
				if test.header != "" {
					request.Header.Set("X-Coyote-User-Email", test.header)
				}
				if test.cookie != nil {
					request.AddCookie(test.cookie)
				}
				if test.bearer != "" {
					request.Header.Set("Authorization", "Bearer "+test.bearer)
				}
				response := httptest.NewRecorder()
				fixture.router(test.mode, test.bareUser).ServeHTTP(response, request)
				if response.Code != test.status || uuid.Validate(response.Header().Get("X-Request-ID")) != nil {
					t.Fatalf("status %d, want %d: %s", response.Code, test.status, response.Body)
				}
			})
		}
	}
	if fixture.repo.calls != 0 {
		t.Fatalf("rejected requests reached the repository: %d", fixture.repo.calls)
	}
}

func TestServiceAccountRouterCSRFAndManagement(t *testing.T) {
	fixture := newServiceAccountRouterFixture(t)
	router := fixture.router(auth.ModeOIDC, false)
	request := func(method, path, payload string, origin, fetchSite string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.AddCookie(fixture.adminCookie)
		req.Header.Set("X-Request-ID", "untrusted-correlation")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if fetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != status || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, response.Code, status, response.Body)
		}
		return response
	}
	item := accountRoute + "/" + uuid.NewString()
	projectID := uuid.NewString()
	for _, operation := range []struct{ method, path string }{
		{http.MethodPost, accountRoute}, {http.MethodPatch, item},
		{http.MethodPut, item + "/projects/" + projectID}, {http.MethodDelete, item + "/projects/" + projectID},
		{http.MethodPost, item + "/disable"}, {http.MethodPost, item + "/reactivate"},
	} {
		request(operation.method, operation.path, "", "", "", http.StatusForbidden)
		request(operation.method, operation.path, "", "https://other.example.test", "same-origin", http.StatusForbidden)
		request(operation.method, operation.path, "", accountTestOrigin, "same-site", http.StatusForbidden)
	}
	if fixture.repo.calls != 0 {
		t.Fatalf("CSRF-rejected requests reached the repository: %d", fixture.repo.calls)
	}
	request(http.MethodGet, accountRoute, "", "", "", http.StatusOK)
	for _, badJSON := range []string{`null`, `{`, `{} {}`, `{"slug":"website","display_name":"Website","actor_id":"injected"}`} {
		request(http.MethodPost, accountRoute, badJSON, accountTestOrigin, "", http.StatusBadRequest)
	}
	created := request(http.MethodPost, accountRoute, `{"slug":"website","display_name":" Website ","description":"Initial"}`, accountTestOrigin, "", http.StatusCreated)
	var account api.ServiceAccountEnvelope
	if err := json.Unmarshal(created.Body.Bytes(), &account); err != nil || account.Data.Slug != "website" || account.Data.DisplayName != "Website" ||
		account.Data.CreatedByPrincipalID != fixture.admin.ID || account.Data.Status != "active" ||
		fixture.repo.actor.PrincipalID != fixture.admin.ID || fixture.repo.actor.RequestID != created.Header().Get("X-Request-ID") ||
		fixture.repo.actor.RequestID == "untrusted-correlation" {
		t.Fatalf("invalid account or audit attribution: %+v, %+v, %v", account, fixture.repo.actor, err)
	}
	request(http.MethodPost, accountRoute, `{"slug":"website","display_name":"Duplicate"}`, accountTestOrigin, "", http.StatusConflict)
	request(http.MethodGet, item, "", "", "", http.StatusNotFound)
	item = accountRoute + "/" + account.Data.ID
	for _, badPatch := range []string{`{"slug":"changed"}`, `{"status":"inactive"}`, `{"global_role":"admin"}`, `{"kind":"human"}`, `{"display_name":null}`} {
		request(http.MethodPatch, item, badPatch, accountTestOrigin, "", http.StatusBadRequest)
	}
	request(http.MethodPatch, item, `{"display_name":"New name","description":null}`, "", "same-origin", http.StatusOK)
	project := item + "/projects/" + projectID
	for _, role := range []string{"owner", "maintainer", ""} {
		request(http.MethodPut, project, `{"role":"`+role+`"}`, accountTestOrigin, "same-origin", http.StatusBadRequest)
	}
	request(http.MethodPut, project, `{"role":"viewer"}`, accountTestOrigin, "same-origin", http.StatusOK)
	request(http.MethodPost, item+"/disable", "", accountTestOrigin, "same-origin", http.StatusOK)
	detail := request(http.MethodGet, item, "", "", "", http.StatusOK)
	var inspected api.ServiceAccountDetailEnvelope
	if err := json.Unmarshal(detail.Body.Bytes(), &inspected); err != nil || inspected.Data.Status != "inactive" ||
		inspected.Data.DisplayName != "New name" || inspected.Data.Description != nil || len(inspected.Data.ProjectGrants) != 1 ||
		inspected.Data.ProjectGrants[0].ProjectID != projectID || inspected.Data.ProjectGrants[0].Role != "viewer" ||
		strings.Contains(detail.Body.String(), `"user_id"`) || strings.Contains(detail.Body.String(), `"email"`) {
		t.Fatalf("unexpected inspection: %s (%v)", detail.Body, err)
	}
	request(http.MethodPost, item+"/reactivate", "", accountTestOrigin, "same-origin", http.StatusOK)
	request(http.MethodDelete, project, "", accountTestOrigin, "same-origin", http.StatusNoContent)
	fixture.repo.failure = errors.New("untrusted repository details")
	failed := request(http.MethodGet, accountRoute, "", "", "", http.StatusInternalServerError)
	if strings.Contains(failed.Body.String(), fixture.repo.failure.Error()) {
		t.Fatal("internal repository error surfaced in response")
	}
}

type serviceAccountRouterFixture struct {
	admin                                    domain.User
	adminCookie, viewerCookie, invalidCookie *http.Cookie
	adminPAT                                 string
	sessions                                 *auth.CookieSessionManager
	tokens                                   *service.APITokenService
	users                                    *service.UserService
	repo                                     *serviceAccountRouterRepository
}

func newServiceAccountRouterFixture(t *testing.T) serviceAccountRouterFixture {
	t.Helper()
	userRepo := repositorymemory.NewUserRepository()
	users := service.NewUserService(userRepo)
	admin, err := users.CreateUser(t.Context(), service.CreateUserInput{Email: "admin@example.test", GlobalRole: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := users.CreateUser(t.Context(), service.CreateUserInput{Email: "viewer@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "service-account-session-test-secret", Secure: true})
	if err != nil {
		t.Fatal(err)
	}
	cookie := func(userID string) *http.Cookie {
		response := httptest.NewRecorder()
		if sessionErr := sessions.CreateSession(response, userID, 1); sessionErr != nil {
			t.Fatal(sessionErr)
		}
		return response.Result().Cookies()[0]
	}
	tokens := service.NewAPITokenService(repositorymemory.NewAPITokenRepository(userRepo), userRepo)
	pat, err := tokens.CreateAPIToken(t.Context(), service.CreateAPITokenInput{UserID: admin.ID, Name: "Read PAT", Scopes: []string{"build:read"}})
	if err != nil {
		t.Fatal(err)
	}
	return serviceAccountRouterFixture{
		admin: admin, adminCookie: cookie(admin.ID), viewerCookie: cookie(viewer.ID), invalidCookie: cookie(uuid.NewString()),
		adminPAT: pat.PlaintextToken, sessions: sessions, tokens: tokens, users: users, repo: &serviceAccountRouterRepository{},
	}
}

func (fixture serviceAccountRouterFixture) router(mode auth.Mode, bareUser bool) http.Handler {
	return fixture.routerWithCredentials(mode, bareUser, nil)
}

func (fixture serviceAccountRouterFixture) routerWithCredentials(mode auth.Mode, bareUser bool, credentials *service.ServiceAccountCredentialService) http.Handler {
	middleware := auth.Middleware(auth.MiddlewareConfig{Mode: mode, Sessions: fixture.sessions, APITokens: fixture.tokens}, fixture.users)
	if bareUser {
		middleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), fixture.admin)))
			})
		}
	}
	return NewRouter(nil, nil, nil, nil, nil, nil, nil, "", WithAuthMiddleware(middleware),
		WithServiceAccountHandler(handler.NewServiceAccountHandler(service.NewServiceAccountService(fixture.repo), credentials, mode, accountTestOrigin+"/auth/callback")))
}

type credentialAdminRepository struct {
	repository.ServiceAccountCredentialRepository
	credential domain.ServiceAccountCredential
	hash       string
	actor      domain.AuditActor
}

func (repo *credentialAdminRepository) IssueCredential(_ context.Context, credential domain.ServiceAccountCredential, hash string, actor domain.AuditActor) (domain.ServiceAccountCredential, error) {
	repo.credential, repo.hash, repo.actor = credential, hash, actor
	return credential, nil
}

func (repo *credentialAdminRepository) ListCredentials(_ context.Context, accountID string) ([]domain.ServiceAccountCredential, error) {
	if repo.credential.ServiceAccountID != accountID {
		return nil, repository.ErrServiceAccountNotFound
	}
	return []domain.ServiceAccountCredential{repo.credential}, nil
}

func (repo *credentialAdminRepository) RevokeCredential(_ context.Context, accountID, credentialID string, _ domain.AuditActor) error {
	if repo.credential.ServiceAccountID != accountID || repo.credential.ID != credentialID {
		return repository.ErrServiceAccountCredentialNotFound
	}
	if repo.credential.RevokedAt == nil {
		now := time.Now().UTC()
		repo.credential.RevokedAt = &now
	}
	return nil
}

func TestServiceAccountCredentialAdminLifecycle(t *testing.T) {
	fixture := newServiceAccountRouterFixture(t)
	repo := &credentialAdminRepository{}
	enabled := fixture.routerWithCredentials(auth.ModeOIDC, false, service.NewServiceAccountCredentialService(repo, true, time.Hour, 2*time.Hour))
	disabled := fixture.routerWithCredentials(auth.ModeOIDC, false, service.NewServiceAccountCredentialService(repo, false, time.Hour, 2*time.Hour))
	accountID := uuid.NewString()
	path := accountRoute + "/" + accountID + "/credentials"
	const input = `{"name":"deployment","scopes":["build:read","artifact:read"]}`
	request := func(router http.Handler, method, path, body, origin string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(fixture.adminCookie)
		req.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != status || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, response.Code, status, response.Body)
		}
		return response
	}
	request(enabled, http.MethodPost, path, input, "https://foreign.example.test", http.StatusForbidden)
	request(disabled, http.MethodPost, path, input, accountTestOrigin, http.StatusConflict)
	if repo.credential.ID != "" {
		t.Fatal("rejected issuance reached repository")
	}
	issued := request(enabled, http.MethodPost, path, input, accountTestOrigin, http.StatusCreated)
	var response struct {
		Data struct{ Secret string }
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &response); err != nil || !strings.HasPrefix(response.Data.Secret, domain.ServiceAccountCredentialPrefix) || repo.hash != service.HashAPIToken(response.Data.Secret) || repo.actor.PrincipalID != fixture.admin.ID || repo.actor.RequestID != issued.Header().Get("X-Request-ID") {
		t.Fatal("issuance missing one-time secret or trusted audit attribution")
	}
	list := request(disabled, http.MethodGet, path, "", "", http.StatusOK)
	if !strings.Contains(list.Body.String(), repo.credential.ID) || strings.Contains(list.Body.String(), response.Data.Secret) || strings.Contains(list.Body.String(), repo.hash) {
		t.Fatal("list is missing metadata or exposes secret material")
	}
	item := path + "/" + repo.credential.ID
	request(disabled, http.MethodDelete, item, "", "https://foreign.example.test", http.StatusForbidden)
	request(disabled, http.MethodDelete, accountRoute+"/"+uuid.NewString()+"/credentials/"+repo.credential.ID, "", accountTestOrigin, http.StatusNotFound)
	for range 2 {
		request(disabled, http.MethodDelete, item, "", accountTestOrigin, http.StatusNoContent)
	}
	if repo.credential.RevokedAt == nil {
		t.Fatal("disabled instance did not revoke credential")
	}
}

type serviceAccountRouterRepository struct {
	calls   int
	account domain.ServiceAccount
	actor   domain.AuditActor
	grants  []domain.ProjectMembership
	failure error
}

func (repo *serviceAccountRouterRepository) Create(_ context.Context, account domain.ServiceAccount, actor domain.AuditActor) (domain.ServiceAccount, error) {
	repo.calls++
	if repo.account.ID != "" {
		return domain.ServiceAccount{}, repository.ErrServiceAccountSlugConflict
	}
	account.CreatedByPrincipalID, account.Status = actor.PrincipalID, domain.PrincipalStatusActive
	repo.account, repo.actor = account, actor
	return account, nil
}

func (repo *serviceAccountRouterRepository) Get(_ context.Context, id string) (domain.ServiceAccount, error) {
	repo.calls++
	if id != repo.account.ID {
		return domain.ServiceAccount{}, repository.ErrServiceAccountNotFound
	}
	return repo.account, nil
}

func (repo *serviceAccountRouterRepository) List(_ context.Context) ([]domain.ServiceAccount, error) {
	repo.calls++
	if repo.failure != nil || repo.account.ID == "" {
		return nil, repo.failure
	}
	return []domain.ServiceAccount{repo.account}, nil
}

func (repo *serviceAccountRouterRepository) ListGrants(_ context.Context, _ string) ([]domain.ProjectMembership, error) {
	repo.calls++
	return repo.grants, nil
}

func (repo *serviceAccountRouterRepository) Update(_ context.Context, _ string, patch domain.ServiceAccountPatch, _ domain.AuditActor, _ time.Time) (domain.ServiceAccount, error) {
	repo.calls++
	repo.account.DisplayName, repo.account.Description = *patch.DisplayName, patch.Description
	return repo.account, nil
}

func (repo *serviceAccountRouterRepository) SetActive(_ context.Context, _ string, active bool, _ domain.AuditActor, _ time.Time) (domain.ServiceAccount, error) {
	repo.calls++
	repo.account.Status = domain.PrincipalStatusInactive
	if active {
		repo.account.Status = domain.PrincipalStatusActive
	}
	return repo.account, nil
}

func (repo *serviceAccountRouterRepository) GrantViewer(_ context.Context, id string, projectID string, _ domain.AuditActor, now time.Time) (domain.ProjectMembership, error) {
	repo.calls++
	grant := domain.ProjectMembership{ProjectID: projectID, PrincipalID: id, Role: domain.ProjectMemberRoleViewer, CreatedAt: now, UpdatedAt: now}
	repo.grants = []domain.ProjectMembership{grant}
	return grant, nil
}

func (repo *serviceAccountRouterRepository) RemoveGrant(_ context.Context, _ string, _ string, _ domain.AuditActor, _ time.Time) error {
	repo.calls++
	repo.grants = nil
	return nil
}

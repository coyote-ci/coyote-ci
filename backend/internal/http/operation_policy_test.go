package http

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type recordingMachineAuthenticator struct {
	calls int
}

func (authenticator *recordingMachineAuthenticator) Authenticate(context.Context, string) (domain.ServiceAccountCredential, error) {
	authenticator.calls++
	return domain.ServiceAccountCredential{}, service.ErrMachineCredentialInvalid
}

func (authenticator *recordingMachineAuthenticator) RecordUse(context.Context, domain.ServiceAccountCredential) {
	panic("denied request recorded credential use")
}

func TestMachineOperationRouteInventory(t *testing.T) {
	expected := map[operationKey][]domain.APITokenScope{
		{http.MethodGet, "/api/projects/{id}"}:                                    {domain.APITokenScopeBuildRead},
		{http.MethodGet, "/api/jobs/{jobID}"}:                                     {domain.APITokenScopeBuildRead},
		{http.MethodGet, "/api/jobs/{jobID}/version-tags"}:                        {domain.APITokenScopeBuildRead, domain.APITokenScopeArtifactRead},
		{http.MethodGet, "/api/artifacts/{artifactID}"}:                           {domain.APITokenScopeArtifactRead},
		{http.MethodGet, "/api/builds/{buildID}"}:                                 {domain.APITokenScopeBuildRead},
		{http.MethodGet, "/api/builds/{buildID}/artifacts/{artifactID}/download"}: {domain.APITokenScopeArtifactRead},
	}
	authenticator := &recordingMachineAuthenticator{}
	router, ok := NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
		&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "test-secret",
		WithMachineCredentials(authenticator), WithAuthHandler(&handler.AuthHandler{}), WithUserHandler(&handler.UserHandler{}),
		WithServiceAccountHandler(&handler.ServiceAccountHandler{}), WithNotificationHandler(handler.NewNotificationHandler(&fakeSampleBuildEmailSender{})),
		WithServerInfoHandler(&handler.ServerInfoHandler{}), WithAPITokenHandler(&handler.APITokenHandler{}),
		WithProjectMembershipHandler(&handler.ProjectMembershipHandler{}), WithWorkerHandler(&handler.WorkerHandler{}),
		WithWorkspaceHelperHandler(&handler.WorkspaceHelperHandler{}), WithSCMHandler(&handler.SCMHandler{}),
		WithPublicHandler(&handler.PublicHandler{}), WithApplicationReleaseHandler(&handler.ApplicationReleaseHandler{})).(*operationRouter)
	if !ok {
		t.Fatal("expected a router with operation policies")
	}
	actual := make(map[operationKey][]domain.APITokenScope)
	for key, rules := range router.policies {
		if router.allowsMachine(key) {
			if len(rules) != 1 || rules[0].projectRole != domain.ProjectMemberRoleViewer {
				t.Fatalf("unexpected rules for %+v: %+v", key, rules)
			}
			actual[key] = rules[0].scopes
		}
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("machine route matrix mismatch:\ngot  %v\nwant %v", actual, expected)
	}
	serverMux := http.NewServeMux()
	serverMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(299) })
	mux := IsolateRESTCredentials(router, serverMux)
	assertRejected := func(method, path string, wantAuth bool) {
		t.Helper()
		before := authenticator.calls
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer coyote_sa_"+strings.Repeat("a", 43))
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		if response.Code != http.StatusUnauthorized || response.Header().Get("Cache-Control") != "no-store" || (authenticator.calls > before) != wantAuth {
			t.Errorf("%s %s: status=%d auth=%t want auth=%t", method, path, response.Code, authenticator.calls > before, wantAuth)
		}
	}
	parameter := regexp.MustCompile(`\{[^}]+\}|\*`)
	seen := make(map[operationKey]bool)
	if walkErr := chi.Walk(router, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		key := operationKey{method, pattern}
		_, allowed := expected[key]
		seen[key] = true
		assertRejected(method, parameter.ReplaceAllString(pattern, "11111111-1111-4111-8111-111111111111"), allowed)
		return nil
	}); walkErr != nil {
		t.Fatal(walkErr)
	}
	for key := range expected {
		if !seen[key] {
			t.Errorf("missing actual registration for %+v", key)
		}
	}
	t.Run("human PAT operation coverage", func(t *testing.T) {
		for key := range patRESTPolicies {
			if !seen[key] {
				t.Errorf("PAT operation is not mounted: %+v", key)
			}
		}
		if !seen[patEffectResolvedOperation] {
			t.Errorf("effect-resolved PAT operation is not mounted: %+v", patEffectResolvedOperation)
		}
		for key := range workspaceBearerOperations {
			if !seen[key] {
				t.Errorf("independent bearer operation is not mounted: %+v", key)
			}
		}
		authCalls := 0
		router.authMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authCalls++
				user := domain.User{
					ID: "human-1", Email: "operator@example.test", GlobalRole: domain.GlobalRoleUser,
					PrincipalID: "human-1", PrincipalKind: domain.PrincipalKindHuman, PrincipalStatus: domain.PrincipalStatusActive,
				}
				ctx, identityErr := auth.WithValidatedHuman(r.Context(), user, user.ID)
				if identityErr != nil {
					t.Fatal(identityErr)
				}
				ctx = auth.WithAuthMethod(ctx, auth.MethodAPIToken)
				next.ServeHTTP(w, r.WithContext(auth.WithAuthenticatedAPIToken(ctx, "pat-id", nil)))
			})
		}
		guard := router.authorizePATDispatch(router.authenticateInteractive(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})))
		for key := range seen {
			if _, workspace := workspaceBearerOperations[key]; workspace || key == patEffectResolvedOperation {
				continue
			}
			request := httptest.NewRequest(key.method, parameter.ReplaceAllString(key.pattern, "11111111-1111-4111-8111-111111111111"), nil)
			request.Header.Set("Authorization", "Bearer coyote_test")
			response := httptest.NewRecorder()
			before := authCalls
			guard.ServeHTTP(response, request)
			want := http.StatusForbidden
			if key == (operationKey{http.MethodGet, "/api/me"}) || key == (operationKey{http.MethodGet, "/api/info"}) {
				want = http.StatusNoContent
			}
			if response.Code != want || authCalls != before+1 {
				t.Errorf("%s %s: status=%d want=%d, auth calls=%d want=1", key.method, key.pattern, response.Code, want, authCalls-before)
			}
		}
	})
	for _, test := range []operationKey{
		{http.MethodGet, "/readyz"}, {http.MethodGet, "/swagger/index.html"}, {http.MethodPost, "/mcp"},
		{http.MethodGet, "/api/jobs/%31"}, {http.MethodGet, "/api/jobs/../jobs/1"}, {http.MethodGet, "/api/jobs/1/"},
		{http.MethodGet, "/api//jobs/1"}, {http.MethodGet, "/api/jobs/1/unknown"}, {http.MethodHead, "/api/jobs/1"},
		{http.MethodOptions, "/api/jobs/1"}, {http.MethodTrace, "/api/jobs/1"},
	} {
		t.Run(fmt.Sprintf("%s %s", test.method, test.pattern), func(t *testing.T) { assertRejected(test.method, test.pattern, false) })
	}
	plain := httptest.NewRecorder()
	mux.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if plain.Code != 299 {
		t.Fatalf("ordinary request did not reach outer mux: %d", plain.Code)
	}
}

func TestRESTCredentialIsolationAtServerMounts(t *testing.T) {
	serverMux := http.NewServeMux()
	serverMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(299) })
	for _, mount := range []string{"/debug/vars", "/swagger/", "/readyz", "/api/readyz"} {
		serverMux.HandleFunc(mount, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(298) })
	}
	router := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(297) })
	boundary := IsolateRESTCredentials(router, serverMux)
	for _, test := range []struct {
		path   string
		header string
		status int
	}{
		{path: "/debug/vars", status: 298},
		{path: "/swagger/index.html", status: 298},
		{path: "/readyz", status: 298},
		{path: "/api/readyz", status: 298},
		{path: "/debug/vars", header: "Bearer invalid", status: http.StatusUnauthorized},
		{path: "/swagger/index.html", header: "Bearer invalid", status: http.StatusUnauthorized},
		{path: "/swagger", header: "Bearer invalid", status: http.StatusUnauthorized},
		{path: "/readyz", header: "Bearer", status: http.StatusUnauthorized},
		{path: "/api/readyz", header: "Bearer invalid, Bearer other", status: http.StatusUnauthorized},
		{path: "/api/me", header: "Bearer invalid", status: 297},
	} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		request.Header.Set("Authorization", test.header)
		response := httptest.NewRecorder()
		boundary.ServeHTTP(response, request)
		if response.Code != test.status || (test.status == http.StatusUnauthorized && response.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("%s: status=%d, want %d", test.path, response.Code, test.status)
		}
	}
}

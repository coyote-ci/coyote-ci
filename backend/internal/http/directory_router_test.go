package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type directoryRouterUsers map[string]domain.User

func (users directoryRouterUsers) GetUser(_ context.Context, id string) (domain.User, error) {
	return users[id], nil
}

func (users directoryRouterUsers) ResolveHeaderUser(_ context.Context, email string, _ *string) (domain.User, error) {
	for _, user := range users {
		if user.Email == email {
			return user, nil
		}
	}
	return domain.User{}, repository.ErrUserNotFound
}

type directoryRouterStore struct {
	service.DirectoryAdministrationStore
	mapping domain.DirectoryMapping
	updates int
}

func (store *directoryRouterStore) ListDirectoryMappings(context.Context, domain.DirectoryScope, string, int) ([]domain.DirectoryMapping, error) {
	return []domain.DirectoryMapping{store.mapping}, nil
}

func (store *directoryRouterStore) ChangeMappingRole(_ context.Context, scope domain.DirectoryScope, id string, revision int64, role domain.ProjectMemberRole, actor domain.AuditActor, _ time.Time) (domain.DirectoryMapping, error) {
	store.updates++
	if id != store.mapping.ID || scope != store.mapping.DirectoryScope || revision != store.mapping.Revision {
		return domain.DirectoryMapping{}, repository.ErrDirectoryMappingRevision
	}
	if actor.Origin != domain.AuditOriginOIDC || uuid.Validate(actor.PrincipalID) != nil || uuid.Validate(actor.RequestID) != nil {
		panic("missing native audit actor")
	}
	store.mapping.Role = role
	store.mapping.Revision++
	return store.mapping, nil
}

func TestDirectoryRESTAdministratorBoundaries(t *testing.T) {
	const origin = "https://coyote.example.test"
	const mappings = "/api/admin/directory/mappings"
	adminID, userID, disabledID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	users := directoryRouterUsers{}
	for id, role := range map[string]domain.GlobalRole{adminID: domain.GlobalRoleAdmin, userID: domain.GlobalRoleUser, disabledID: domain.GlobalRoleAdmin} {
		status := domain.PrincipalStatusActive
		if id == disabledID {
			status = domain.PrincipalStatusInactive
		}
		users[id] = domain.User{ID: id, PrincipalID: id, PrincipalKind: domain.PrincipalKindHuman, PrincipalStatus: status,
			GlobalRole: role, Email: id + "@example.test", AuthGeneration: 1}
	}
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test fixture"})
	if err != nil {
		t.Fatal(err)
	}
	scope := domain.DirectoryScope{Provider: "google_workspace", RegistrationID: "private-registration", TenantID: "private-tenant"}
	store := &directoryRouterStore{mapping: domain.DirectoryMapping{ID: uuid.NewString(), DirectoryScope: scope, GroupID: "groupid",
		ProjectID: uuid.NewString(), Role: domain.ProjectMemberRoleViewer, Revision: 1}}
	admin := service.NewDirectoryAdministration(nil, store, scope, nil, time.Minute)
	newRouter := func(mode auth.Mode) http.Handler {
		return NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
			&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "fixture",
			WithDirectoryHandler(handler.NewDirectoryHandler(admin, origin+"/auth/callback")),
			WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: mode, Sessions: sessions}, users)))
	}
	for _, test := range []struct {
		name, method, id, origin, bearer string
		mode                             auth.Mode
		status                           int
	}{
		{"missing session", http.MethodGet, "", "", "", auth.ModeOIDC, 401},
		{"disabled administrator", http.MethodGet, disabledID, "", "", auth.ModeOIDC, 401},
		{"non-administrator", http.MethodGet, userID, "", "", auth.ModeOIDC, 403},
		{"trusted header", http.MethodGet, adminID, "", "", auth.ModeHeader, 403},
		{"auth disabled", http.MethodGet, adminID, "", "", auth.ModeDisabled, 401},
		{"PAT", http.MethodGet, adminID, "", "coyote_pat_example", auth.ModeOIDC, 401},
		{"machine", http.MethodGet, adminID, "", "coyote_sa_example", auth.ModeOIDC, 401},
		{"list", http.MethodGet, adminID, "", "", auth.ModeOIDC, 200},
		{"cross origin", http.MethodPatch, adminID, "https://other.example.test", "", auth.ModeOIDC, 403},
		{"missing origin", http.MethodPatch, adminID, "", "", auth.ModeOIDC, 403},
		{"same-origin update", http.MethodPatch, adminID, origin, "", auth.ModeOIDC, 200},
		{"stale revision", http.MethodPatch, adminID, origin, "", auth.ModeOIDC, 409},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := mappings
			if test.method == http.MethodPatch {
				path += "/" + store.mapping.ID
			}
			request := httptest.NewRequest(test.method, path, strings.NewReader(`{"role":"maintainer","revision":1}`))
			if test.id != "" {
				cookie := httptest.NewRecorder()
				if createErr := sessions.CreateSession(cookie, test.id, 1); createErr != nil {
					t.Fatal(createErr)
				}
				request.AddCookie(cookie.Result().Cookies()[0])
				request.Header.Set("X-Coyote-User-Email", users[test.id].Email)
			}
			if test.origin != "" {
				request.Header.Set("Origin", test.origin)
			}
			if test.bearer != "" {
				request.Header.Set("Authorization", "Bearer "+test.bearer)
			}
			response := httptest.NewRecorder()
			newRouter(test.mode).ServeHTTP(response, request)
			if response.Code != test.status || strings.Contains(response.Body.String(), "private-") {
				t.Fatalf("unexpected response: %d %s", response.Code, response.Body.String())
			}
		})
	}
	if store.updates != 2 || store.mapping.Role != domain.ProjectMemberRoleMaintainer {
		t.Fatalf("unexpected mapping changes: updates=%d, role=%s", store.updates, store.mapping.Role)
	}
}

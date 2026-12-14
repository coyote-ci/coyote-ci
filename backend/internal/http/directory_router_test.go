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
	mapping domain.DirectoryMapping
	updates int
	deleted bool
}

type directoryRouterManual struct {
	repository.ProjectMembershipRepository
}

func (directoryRouterManual) Get(_ context.Context, projectID, principalID string) (domain.ProjectMembership, error) {
	return domain.ProjectMembership{ProjectID: projectID, PrincipalID: principalID, Role: domain.ProjectMemberRoleViewer}, nil
}

func (store *directoryRouterStore) ListDirectoryMappings(context.Context, domain.DirectoryScope, string, int) ([]domain.DirectoryMapping, error) {
	return []domain.DirectoryMapping{store.mapping}, nil
}

func (store *directoryRouterStore) CreateMapping(_ context.Context, mapping domain.DirectoryMapping, _ domain.AuditActor, _ time.Time) (domain.DirectoryMapping, error) {
	if mapping.GroupID == store.mapping.GroupID {
		return domain.DirectoryMapping{}, repository.ErrDirectoryMappingConflict
	}
	if mapping.ProjectID != store.mapping.ProjectID {
		return domain.DirectoryMapping{}, repository.ErrProjectNotFound
	}
	mapping.ID, mapping.Revision = uuid.NewString(), 1
	return mapping, nil
}

func (store *directoryRouterStore) DeleteMapping(_ context.Context, scope domain.DirectoryScope, id string, revision int64, _ domain.AuditActor, _ time.Time) error {
	if store.deleted || scope != store.mapping.DirectoryScope || id != store.mapping.ID || revision != store.mapping.Revision {
		return repository.ErrDirectoryMappingRevision
	}
	store.deleted = true
	return nil
}

func (store *directoryRouterStore) GetDirectoryStatus(_ context.Context, scope domain.DirectoryScope, _ []string, id, principalID string, stale time.Duration) (domain.DirectoryStatus, error) {
	if store.deleted || scope != store.mapping.DirectoryScope || id != store.mapping.ID || stale != time.Minute || uuid.Validate(principalID) != nil {
		return domain.DirectoryStatus{}, repository.ErrDirectoryMappingNotFound
	}
	observed := time.Unix(10, 0).UTC()
	return domain.DirectoryStatus{State: "stale", ObservedAt: &observed}, nil
}

func (store *directoryRouterStore) DirectoryRoleProvenance(_ context.Context, scope domain.DirectoryScope, _ []string, projectID, principalID string) (domain.ProjectMemberRole, error) {
	if store.deleted || scope != store.mapping.DirectoryScope || projectID != store.mapping.ProjectID || uuid.Validate(principalID) != nil {
		return "", nil
	}
	return store.mapping.Role, nil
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
	manual := service.NewProjectMembershipService(nil, directoryRouterManual{})
	admin := service.NewDirectoryAdministration(manual, store, scope, nil, time.Minute)
	newRouter := func(mode auth.Mode, admin *service.DirectoryAdministration) http.Handler {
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
			newRouter(test.mode, admin).ServeHTTP(response, request)
			if response.Code != test.status || strings.Contains(response.Body.String(), "private-") {
				t.Fatalf("unexpected response: %d %s", response.Code, response.Body.String())
			}
		})
	}
	if store.updates != 2 || store.mapping.Role != domain.ProjectMemberRoleMaintainer {
		t.Fatalf("unexpected mapping changes: updates=%d, role=%s", store.updates, store.mapping.Role)
	}

	createBody := func(projectID, groupID string) string {
		return `{"project_id":"` + projectID + `","group_id":"` + groupID + `","role":"viewer"}`
	}
	current := mappings + "/" + store.mapping.ID
	statusPath := current + "/status?principal_id=" + userID
	provenance := "/api/admin/directory/provenance?project_id=" + store.mapping.ProjectID + "&principal_id=" + userID
	activeRouter := newRouter(auth.ModeOIDC, admin)
	disabledRouter := newRouter(auth.ModeOIDC, service.NewDirectoryAdministration(manual, nil, domain.DirectoryScope{}, nil, 0))
	for _, test := range []struct {
		name, method, path, body, contains string
		status                             int
		disabled                           bool
	}{
		{"create", http.MethodPost, mappings, createBody(store.mapping.ProjectID, "newgroup"), `"revision":1`, 201, false},
		{"duplicate", http.MethodPost, mappings, createBody(store.mapping.ProjectID, "groupid"), `"code":"mapping_conflict"`, 409, false},
		{"invalid project", http.MethodPost, mappings, createBody("invalid", "groupid"), `canonical UUID`, 400, false},
		{"unknown project", http.MethodPost, mappings, createBody(uuid.NewString(), "newgroup"), `"code":"not_found"`, 404, false},
		{"email instead of group ID", http.MethodPost, mappings, createBody(store.mapping.ProjectID, "group@example.test"), `"code":"invalid_request"`, 400, false},
		{"owner role", http.MethodPatch, current, `{"role":"owner","revision":2}`, `"code":"invalid_request"`, 400, false},
		{"status", http.MethodGet, statusPath, "", `"observed_at":"1970-01-01T00:00:10Z"`, 200, false},
		{"provenance", http.MethodGet, provenance, "", `"manual_role":"viewer","directory_role":"maintainer"`, 200, false},
		{"missing revision", http.MethodDelete, current, "", `"code":"invalid_request"`, 400, false},
		{"zero revision", http.MethodDelete, current + "?revision=0", "", `"code":"invalid_request"`, 400, false},
		{"stale delete", http.MethodDelete, current + "?revision=1", "", `"code":"mapping_conflict"`, 409, false},
		{"delete", http.MethodDelete, current + "?revision=2", "", "", 204, false},
		{"deleted status", http.MethodGet, statusPath, "", `"code":"not_found"`, 404, false},
		{"disabled list", http.MethodGet, mappings, "", `"enabled":false,"mappings":[]`, 200, true},
		{"disabled status", http.MethodGet, statusPath, "", `"state":"disabled"`, 200, true},
		{"disabled provenance", http.MethodGet, provenance, "", `"enabled":false,"manual_role":"viewer"}`, 200, true},
		{"disabled create", http.MethodPost, mappings, createBody(store.mapping.ProjectID, "newgroup"), `"code":"directory_disabled"`, 503, true},
		{"disabled update", http.MethodPatch, current, `{"role":"viewer","revision":2}`, `"code":"directory_disabled"`, 503, true},
		{"disabled delete", http.MethodDelete, current + "?revision=2", "", `"code":"directory_disabled"`, 503, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			request.Header.Set("Origin", origin)
			cookie := httptest.NewRecorder()
			if createErr := sessions.CreateSession(cookie, adminID, 1); createErr != nil {
				t.Fatal(createErr)
			}
			request.AddCookie(cookie.Result().Cookies()[0])
			response := httptest.NewRecorder()
			router := activeRouter
			if test.disabled {
				router = disabledRouter
			}
			router.ServeHTTP(response, request)
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.contains) || strings.Contains(response.Body.String(), "private-") {
				t.Fatalf("unexpected response: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

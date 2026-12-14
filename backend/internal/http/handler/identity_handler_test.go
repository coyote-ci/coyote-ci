package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestUserHandler_HeaderModeAuthorization(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	handler := NewUserHandler(userService, auth.ModeHeader)

	nonAdmin := domain.User{ID: "user-1", Email: "user@example.com", GlobalRole: domain.GlobalRoleUser}
	admin := domain.User{ID: "admin-1", Email: "admin@example.com", GlobalRole: domain.GlobalRoleAdmin}

	forbiddenReq := httptest.NewRequest(http.MethodGet, "/users", nil).WithContext(withTestUser(context.Background(), nonAdmin))
	forbiddenRes := httptest.NewRecorder()
	handler.ListUsers(forbiddenRes, forbiddenReq)
	if forbiddenRes.Code != http.StatusForbidden {
		t.Fatalf("expected non-admin status %d, got %d", http.StatusForbidden, forbiddenRes.Code)
	}

	allowedReq := httptest.NewRequest(http.MethodGet, "/users", nil).WithContext(withTestUser(context.Background(), admin))
	allowedRes := httptest.NewRecorder()
	handler.ListUsers(allowedRes, allowedReq)
	if allowedRes.Code != http.StatusOK {
		t.Fatalf("expected admin status %d, got %d", http.StatusOK, allowedRes.Code)
	}
}

func TestProjectMembershipHandler_HeaderModeAuthorization(t *testing.T) {
	ctx := context.Background()
	projectRepo := memory.NewProjectRepository(memory.NewJobRepository())
	userRepo := memory.NewUserRepository()
	membershipRepo := memory.NewProjectMembershipRepository(projectRepo, userRepo)
	membershipService := service.NewProjectMembershipService(projectRepo, membershipRepo)
	handler := NewProjectMembershipHandler(membershipService, auth.ModeHeader)
	now := time.Now().UTC()

	project, err := projectRepo.Create(ctx, domain.Project{ID: "project-1", Name: "Platform", Slug: "platform", CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("create project failed: %v", err)
	}
	owner, err := userRepo.Create(ctx, domain.User{ID: "owner-1", Email: "owner@example.com", GlobalRole: domain.GlobalRoleUser, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("create owner failed: %v", err)
	}
	viewer, err := userRepo.Create(ctx, domain.User{ID: "viewer-1", Email: "viewer@example.com", GlobalRole: domain.GlobalRoleUser, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("create viewer failed: %v", err)
	}
	target, err := userRepo.Create(ctx, domain.User{ID: "target-1", Email: "target@example.com", GlobalRole: domain.GlobalRoleUser, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("create target failed: %v", err)
	}
	if _, err := membershipService.UpsertProjectMembership(ctx, service.UpsertProjectMembershipInput{ProjectID: project.ID, PrincipalID: owner.ID, Role: "owner"}); err != nil {
		t.Fatalf("create owner membership failed: %v", err)
	}
	if _, err := membershipService.UpsertProjectMembership(ctx, service.UpsertProjectMembershipInput{ProjectID: project.ID, PrincipalID: viewer.ID, Role: "viewer"}); err != nil {
		t.Fatalf("create viewer membership failed: %v", err)
	}

	viewerReq := addURLParams(httptest.NewRequest(http.MethodPut, "/projects/project-1/members/target-1", bytes.NewBufferString(`{"role":"viewer"}`)), map[string]string{"id": project.ID, "user_id": target.ID})
	viewerReq = viewerReq.WithContext(withTestUser(viewerReq.Context(), viewer))
	viewerRes := httptest.NewRecorder()
	handler.UpsertProjectMember(viewerRes, viewerReq)
	if viewerRes.Code != http.StatusForbidden {
		t.Fatalf("expected viewer status %d, got %d", http.StatusForbidden, viewerRes.Code)
	}

	viewerListReq := addURLParams(httptest.NewRequest(http.MethodGet, "/projects/project-1/members", nil), map[string]string{"id": project.ID})
	viewerListReq = viewerListReq.WithContext(withTestUser(viewerListReq.Context(), viewer))
	viewerListRes := httptest.NewRecorder()
	handler.ListProjectMembers(viewerListRes, viewerListReq)
	if viewerListRes.Code != http.StatusOK {
		t.Fatalf("expected viewer list status %d, got %d body=%s", http.StatusOK, viewerListRes.Code, viewerListRes.Body.String())
	}

	nonMember := domain.User{ID: "outsider-1", Email: "outsider@example.com", GlobalRole: domain.GlobalRoleUser}
	nonMemberListReq := addURLParams(httptest.NewRequest(http.MethodGet, "/projects/project-1/members", nil), map[string]string{"id": project.ID})
	nonMemberListReq = nonMemberListReq.WithContext(withTestUser(nonMemberListReq.Context(), nonMember))
	nonMemberListRes := httptest.NewRecorder()
	handler.ListProjectMembers(nonMemberListRes, nonMemberListReq)
	if nonMemberListRes.Code != http.StatusForbidden {
		t.Fatalf("expected non-member list status %d, got %d", http.StatusForbidden, nonMemberListRes.Code)
	}

	ownerReq := addURLParams(httptest.NewRequest(http.MethodPut, "/projects/project-1/members/target-1", bytes.NewBufferString(`{"role":"maintainer"}`)), map[string]string{"id": project.ID, "user_id": target.ID})
	ownerReq = ownerReq.WithContext(withTestUser(ownerReq.Context(), owner))
	ownerRes := httptest.NewRecorder()
	handler.UpsertProjectMember(ownerRes, ownerReq)
	if ownerRes.Code != http.StatusOK {
		t.Fatalf("expected owner status %d, got %d body=%s", http.StatusOK, ownerRes.Code, ownerRes.Body.String())
	}

	ownerListReq := addURLParams(httptest.NewRequest(http.MethodGet, "/projects/project-1/members", nil), map[string]string{"id": project.ID})
	ownerListReq = ownerListReq.WithContext(withTestUser(ownerListReq.Context(), owner))
	ownerListRes := httptest.NewRecorder()
	handler.ListProjectMembers(ownerListRes, ownerListReq)
	if ownerListRes.Code != http.StatusOK {
		t.Fatalf("expected owner list status %d, got %d body=%s", http.StatusOK, ownerListRes.Code, ownerListRes.Body.String())
	}
}

type membershipDirectoryRoles struct {
	*service.ProjectMembershipService
	roles map[string]domain.ProjectMemberRole
}

func (lookup membershipDirectoryRoles) DirectoryProjectRoles(context.Context, string, int64, []string) (map[string]domain.ProjectMemberRole, error) {
	return lookup.roles, nil
}

func TestProjectMembershipHandler_DirectoryRoles(t *testing.T) {
	ctx := context.Background()
	projectRepo := memory.NewProjectRepository(memory.NewJobRepository())
	userRepo := memory.NewUserRepository()
	memberships := service.NewProjectMembershipService(projectRepo, memory.NewProjectMembershipRepository(projectRepo, userRepo))
	now := time.Now().UTC()
	project, err := projectRepo.Create(ctx, domain.Project{ID: "project-1", Name: "Platform", Slug: "platform", CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	owner, createErr := userRepo.Create(ctx, domain.User{ID: "owner-1", Email: "owner@example.com", GlobalRole: domain.GlobalRoleUser})
	if createErr != nil {
		t.Fatal(createErr)
	}
	caller, createErr := userRepo.Create(ctx, domain.User{ID: "caller-1", Email: "caller@example.com", GlobalRole: domain.GlobalRoleUser})
	if createErr != nil {
		t.Fatal(createErr)
	}
	if _, upsertErr := memberships.UpsertProjectMembership(ctx, service.UpsertProjectMembershipInput{ProjectID: project.ID, PrincipalID: owner.ID, Role: "owner"}); upsertErr != nil {
		t.Fatal(upsertErr)
	}
	sessions, sessionErr := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test fixture"})
	if sessionErr != nil {
		t.Fatal(sessionErr)
	}
	cookie := httptest.NewRecorder()
	if cookieErr := sessions.CreateSession(cookie, caller.ID, caller.AuthGeneration); cookieErr != nil {
		t.Fatal(cookieErr)
	}
	middleware := auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions}, service.NewUserService(userRepo))
	for _, role := range []domain.ProjectMemberRole{domain.ProjectMemberRoleViewer, domain.ProjectMemberRoleMaintainer} {
		t.Run(string(role), func(t *testing.T) {
			lookup := membershipDirectoryRoles{ProjectMembershipService: memberships, roles: map[string]domain.ProjectMemberRole{project.ID: role}}
			handler := NewProjectMembershipHandler(memberships, auth.ModeOIDC).WithProjectRoleLookup(lookup)
			listReq := addURLParams(httptest.NewRequest(http.MethodGet, "/projects/project-1/members", nil), map[string]string{"id": project.ID})
			listReq.AddCookie(cookie.Result().Cookies()[0])
			listRes := httptest.NewRecorder()
			middleware(http.HandlerFunc(handler.ListProjectMembers)).ServeHTTP(listRes, listReq)
			body := listRes.Body.String()
			if listRes.Code != http.StatusOK || !strings.Contains(body, owner.Email) || strings.Contains(body, caller.Email) {
				t.Fatalf("expected only manual members, got %d %s", listRes.Code, body)
			}

			writeReq := addURLParams(httptest.NewRequest(http.MethodPut, "/projects/project-1/members/owner-1", strings.NewReader(`{"role":"viewer"}`)),
				map[string]string{"id": project.ID, "user_id": owner.ID})
			writeReq.AddCookie(cookie.Result().Cookies()[0])
			writeRes := httptest.NewRecorder()
			middleware(http.HandlerFunc(handler.UpsertProjectMember)).ServeHTTP(writeRes, writeReq)
			if writeRes.Code != http.StatusForbidden {
				t.Fatalf("expected directory role to be denied membership writes, got %d %s", writeRes.Code, writeRes.Body.String())
			}
		})
	}
}

func TestProjectMembershipHandler_MissingProjectErrors(t *testing.T) {
	ctx := context.Background()
	projectRepo := memory.NewProjectRepository(memory.NewJobRepository())
	userRepo := memory.NewUserRepository()
	membershipRepo := memory.NewProjectMembershipRepository(projectRepo, userRepo)
	membershipService := service.NewProjectMembershipService(projectRepo, membershipRepo)
	handler := NewProjectMembershipHandler(membershipService, auth.ModeHeader)
	now := time.Now().UTC()

	admin, err := userRepo.Create(ctx, domain.User{ID: "admin-1", Email: "admin@example.com", GlobalRole: domain.GlobalRoleAdmin, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("create admin failed: %v", err)
	}

	listReq := addURLParams(httptest.NewRequest(http.MethodGet, "/projects/missing/members", nil), map[string]string{"id": "missing"})
	listReq = listReq.WithContext(withTestUser(listReq.Context(), admin))
	listRes := httptest.NewRecorder()
	handler.ListProjectMembers(listRes, listReq)
	if listRes.Code != http.StatusNotFound {
		t.Fatalf("expected list status %d, got %d body=%s", http.StatusNotFound, listRes.Code, listRes.Body.String())
	}
	if !strings.Contains(listRes.Body.String(), "project not found") {
		t.Fatalf("expected project-not-found body, got %s", listRes.Body.String())
	}

	upsertReq := addURLParams(httptest.NewRequest(http.MethodPut, "/projects/missing/members/admin-1", bytes.NewBufferString(`{"role":"viewer"}`)), map[string]string{"id": "missing", "user_id": admin.ID})
	upsertReq = upsertReq.WithContext(withTestUser(upsertReq.Context(), admin))
	upsertRes := httptest.NewRecorder()
	handler.UpsertProjectMember(upsertRes, upsertReq)
	if upsertRes.Code != http.StatusNotFound {
		t.Fatalf("expected upsert status %d, got %d body=%s", http.StatusNotFound, upsertRes.Code, upsertRes.Body.String())
	}
}

func addURLParams(req *http.Request, params map[string]string) *http.Request {
	rctx := chi.NewRouteContext()
	for key, value := range params {
		rctx.URLParams.Add(key, value)
	}
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	return req.WithContext(ctx)
}

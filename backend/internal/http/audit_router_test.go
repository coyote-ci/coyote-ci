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
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type auditRouterReader struct {
	project   string
	projectID string
}

func (reader *auditRouterReader) ListProject(_ context.Context, project string, _ repository.AuditQuery) ([]repository.ProjectAuditRecord, error) {
	reader.project = project
	if project != reader.projectID {
		return nil, repository.ErrProjectNotFound
	}
	return []repository.ProjectAuditRecord{{AuditPosition: repository.AuditPosition{ID: uuid.NewString(), OccurredAt: time.Now()},
		ProjectID: project, Operation: domain.AuditProjectUpdate, Target: domain.AuditTarget{Kind: domain.AuditTargetProject, ID: project},
		ProjectUpdate: domain.ProjectUpdateAuditMetadata{VisibilityChanged: true}}}, nil
}

func (*auditRouterReader) ListSystem(context.Context, repository.AuditQuery) ([]repository.SystemAuditRecord, error) {
	return []repository.SystemAuditRecord{{Operation: domain.AuditProjectDelete, Metadata: []byte(`{}`), Outcome: "success"}}, nil
}

type auditRouterOwner struct{ owner, project string }

func (fixture auditRouterOwner) GetProjectMembership(_ context.Context, project, owner string) (domain.ProjectMembership, error) {
	if fixture.project != project || fixture.owner != owner {
		return domain.ProjectMembership{}, repository.ErrProjectMembershipNotFound
	}
	return domain.ProjectMembership{ProjectID: project, PrincipalID: owner, Role: domain.ProjectMemberRoleOwner}, nil
}

func TestAuditRESTBoundaries(t *testing.T) {
	project, otherProject, adminID, ownerID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	reader := &auditRouterReader{projectID: project}
	key, err := service.DeriveAuditCursorKey(strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	authorizer := authorization.NewAuthorizer(false, auditRouterOwner{owner: ownerID, project: project})
	audit, err := service.NewAuditService(reader, authorizer, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		mode  auth.Mode
		audit *service.AuditService
	}{
		{"header", auth.ModeHeader, audit},
		{"header without signing key", auth.ModeHeader, service.NewUnavailableAuditService(authorizer)},
		{"oidc", auth.ModeOIDC, audit},
		{"disabled", auth.ModeDisabled, audit},
	} {
		t.Run(test.name, func(t *testing.T) {
			mode := test.mode
			machine := &recordingMachineAuthenticator{}
			identity := func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := r.Context()
					id, role := ownerID, domain.GlobalRoleUser
					switch r.Header.Get("X-Test-Actor") {
					case "admin":
						id, role = adminID, domain.GlobalRoleAdmin
					case "owner":
					default:
						next.ServeHTTP(w, r)
						return
					}
					user := domain.User{ID: id, PrincipalID: id, PrincipalKind: domain.PrincipalKindHuman,
						PrincipalStatus: domain.PrincipalStatusActive, GlobalRole: role}
					verified, identityErr := auth.WithValidatedHuman(ctx, user, id)
					if identityErr != nil {
						t.Fatal(identityErr)
					}
					method := auth.MethodHeader
					if mode == auth.ModeOIDC {
						method = auth.MethodOIDC
					}
					next.ServeHTTP(w, r.WithContext(auth.WithAuthMethod(verified, method)))
				})
			}
			router := NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
				&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "test-secret",
				WithAuditHandler(handler.NewAuditHandler(test.audit, mode)), WithAuthMiddleware(identity), WithMachineCredentials(machine))
			get := func(path, actor, token string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodGet, path, nil)
				request.Header.Set("X-Test-Actor", actor)
				if token != "" {
					request.Header.Set("Authorization", "Bearer "+token)
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				return response
			}
			systemPath, projectPath := "/api/admin/audit-events", "/api/projects/"+project+"/audit-events"
			for _, path := range []string{systemPath, projectPath} {
				for _, token := range []string{"coyote_pat_example", "coyote_sa_example"} {
					if response := get(path, "admin", token); response.Code < 400 {
						t.Fatalf("credential accepted at %s: %d", path, response.Code)
					}
				}
				if mode == auth.ModeDisabled {
					if response := get(path, "admin", ""); response.Code != http.StatusForbidden {
						t.Fatalf("disabled read at %s: %d", path, response.Code)
					}
				} else if response := get(path, "", ""); response.Code != http.StatusUnauthorized {
					t.Fatalf("unauthenticated read at %s: %d", path, response.Code)
				}
			}
			if mode == auth.ModeDisabled {
				return
			}
			if response := get(systemPath, "owner", ""); response.Code != http.StatusForbidden {
				t.Fatalf("owner system read: %d", response.Code)
			}
			if test.audit != audit {
				for path, actor := range map[string]string{systemPath: "admin", projectPath: "owner"} {
					if response := get(path, actor, ""); response.Code != http.StatusServiceUnavailable {
						t.Fatalf("authorized unconfigured read at %s: %d %s", path, response.Code, response.Body)
					}
				}
				if response := get("/api/projects/"+otherProject+"/audit-events", "owner", ""); response.Code != http.StatusForbidden {
					t.Fatalf("cross-project unconfigured read: %d %s", response.Code, response.Body)
				}
				return
			}
			if response := get(systemPath, "admin", ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"operation":"project.delete"`) {
				t.Fatalf("admin system read: %d %s", response.Code, response.Body)
			}
			if response := get(projectPath, "owner", ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"visibility_changed":true`) ||
				strings.Contains(response.Body.String(), `"metadata"`) || reader.project != project {
				t.Fatalf("owner project read: %d %s", response.Code, response.Body)
			}
			if response := get("/api/projects/"+otherProject+"/audit-events", "owner", ""); response.Code != http.StatusForbidden || reader.project != project {
				t.Fatalf("cross-project read: %d %s", response.Code, response.Body)
			}
			if response := get(projectPath+"?limit=1&limit=2", "owner", ""); response.Code != http.StatusBadRequest {
				t.Fatalf("ambiguous query: %d", response.Code)
			}
		})
	}
}

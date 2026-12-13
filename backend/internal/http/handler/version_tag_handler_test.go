package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	repositorymemory "github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	artifactsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/artifact"
	versiontagsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/versiontag"
)

const versionTagTestJobID = "11111111-1111-1111-1111-111111111111"
const versionTagTestArtifactID = "22222222-2222-2222-2222-222222222222"
const versionTagTestImageVersionID = "33333333-3333-3333-3333-333333333333"

func newDisabledVersionTagHandler(t *testing.T, versions *versiontagsvc.Service, images managedImageVersionProjectLookup, producer domain.Build) *VersionTagHandler {
	t.Helper()
	jobRepo := repositorymemory.NewJobRepository()
	if _, createErr := jobRepo.Create(context.Background(), domain.Job{ID: versionTagTestJobID, ProjectID: producer.ProjectID}); createErr != nil {
		t.Fatal(createErr)
	}
	catalog := &fakeArtifactCatalogRepo{record: domain.ArtifactRecord{Build: producer}}
	if producer.ID == "" {
		catalog.err = repository.ErrArtifactNotFound
	}
	return NewVersionTagHandler(versions, service.NewJobService(jobRepo, nil), artifactsvc.NewService(catalog), images)
}

func TestVersionTagHandler_CreateAndList(t *testing.T) {
	repo := repositorymemory.NewVersionTagRepository()
	jobID := versionTagTestJobID
	buildID := "build-1"
	producer := domain.Build{ID: buildID, ProjectID: "project-1", JobID: &jobID}
	repo.SeedBuilds(producer)
	repo.SeedArtifacts(domain.BuildArtifact{ID: versionTagTestArtifactID, BuildID: buildID})
	repo.SeedManagedImages(domain.ManagedImage{ID: "image-1", ProjectID: "project-1", Name: "go"})
	repo.SeedManagedImageVersions(domain.ManagedImageVersion{ID: versionTagTestImageVersionID, ManagedImageID: "image-1"})
	h := newDisabledVersionTagHandler(t, versiontagsvc.NewService(repo), repo, producer)

	createReq := httptest.NewRequest(http.MethodPost, "/jobs/"+jobID+"/version-tags", bytes.NewBufferString(`{"kind":"version","version":"1.2.3","artifact_ids":["`+versionTagTestArtifactID+`"],"managed_image_version_ids":["`+versionTagTestImageVersionID+`"]}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("jobID", jobID)
	createReq = createReq.WithContext(context.WithValue(createReq.Context(), chi.RouteCtxKey, rctx))
	createRes := httptest.NewRecorder()
	h.CreateJobVersionTags(createRes, createReq)
	if createRes.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRes.Code, createRes.Body.String())
	}
	createData := decodeDataMap(t, createRes)
	tags, ok := createData["tags"].([]any)
	if !ok || len(tags) != 2 {
		t.Fatalf("expected 2 created tags, got %v", createData["tags"])
	}
	firstTag, ok := tags[0].(map[string]any)
	if !ok || firstTag["kind"] != "version" {
		t.Fatalf("expected created tag kind version, got %v", tags[0])
	}

	listReq := httptest.NewRequest(http.MethodGet, "/artifacts/"+versionTagTestArtifactID+"/version-tags", nil)
	rctx = chi.NewRouteContext()
	rctx.URLParams.Add("artifactID", versionTagTestArtifactID)
	listReq = listReq.WithContext(context.WithValue(listReq.Context(), chi.RouteCtxKey, rctx))
	listRes := httptest.NewRecorder()
	h.ListArtifactVersionTags(listRes, listReq)
	if listRes.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", listRes.Code)
	}
	listData := decodeDataMap(t, listRes)
	artifactTags, ok := listData["tags"].([]any)
	if !ok || len(artifactTags) != 1 {
		t.Fatalf("expected 1 artifact tag, got %v", listData["tags"])
	}
}

func TestVersionTagHandler_PATRequiresScopeForResolvedEffect(t *testing.T) {
	for _, test := range []struct {
		name, kind, version string
		scope               domain.APITokenScope
		status              int
	}{
		{"run cannot assign", "version", "1.2.3", domain.APITokenScopeBuildRun, http.StatusForbidden},
		{"assign can assign", "version", "1.2.3", domain.APITokenScopeVersionAssign, http.StatusCreated},
		{"promote cannot assign", "version", "prod", domain.APITokenScopeChannelPromote, http.StatusForbidden},
		{"assign cannot promote inferred channel", "", "prod", domain.APITokenScopeVersionAssign, http.StatusForbidden},
		{"promote can move inferred channel", "", "prod", domain.APITokenScopeChannelPromote, http.StatusCreated},
	} {
		t.Run(test.name, func(t *testing.T) {
			jobID := versionTagTestJobID
			producer := domain.Build{ID: "build-1", ProjectID: "project-1", JobID: &jobID}
			labels := repositorymemory.NewArtifactLabelRepository()
			labels.SeedBuilds(producer)
			labels.SeedArtifacts(domain.BuildArtifact{ID: versionTagTestArtifactID, BuildID: producer.ID})
			h := newDisabledVersionTagHandler(t, versiontagsvc.NewService(nil).WithArtifactLabels(labels), nil, producer)
			body := `{"kind":"` + test.kind + `","version":"` + test.version + `","artifact_ids":["` + versionTagTestArtifactID + `"]}`
			request := addURLParam(httptest.NewRequest(http.MethodPost, "/jobs/"+jobID+"/version-tags", strings.NewReader(body)), "jobID", jobID)
			request = withScopedAPIToken(request, domain.User{ID: "user-1"}, test.scope)
			response := httptest.NewRecorder()
			h.CreateJobVersionTags(response, request)
			if response.Code != test.status {
				t.Fatalf("status=%d want=%d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
}

func TestVersionTagHandler_ManagedImageReadRequiresBothPATScopes(t *testing.T) {
	repo := repositorymemory.NewVersionTagRepository()
	repo.SeedManagedImages(domain.ManagedImage{ID: "image-1", ProjectID: "project-1", Name: "go"})
	repo.SeedManagedImageVersions(domain.ManagedImageVersion{ID: versionTagTestImageVersionID, ManagedImageID: "image-1"})
	h := newDisabledVersionTagHandler(t, versiontagsvc.NewService(repo), repo, domain.Build{ProjectID: "project-1"})
	for _, test := range []struct {
		name   string
		scopes []domain.APITokenScope
		status int
	}{
		{"build only", []domain.APITokenScope{domain.APITokenScopeBuildRead}, http.StatusForbidden},
		{"artifact only", []domain.APITokenScope{domain.APITokenScopeArtifactRead}, http.StatusForbidden},
		{"both", []domain.APITokenScope{domain.APITokenScopeBuildRead, domain.APITokenScopeArtifactRead}, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := addURLParam(httptest.NewRequest(http.MethodGet, "/managed-image-versions/"+versionTagTestImageVersionID+"/version-tags", nil), "managedImageVersionID", versionTagTestImageVersionID)
			request = withScopedAPIToken(request, domain.User{ID: "user-1"}, test.scopes...)
			response := httptest.NewRecorder()
			h.ListManagedImageVersionTags(response, request)
			if response.Code != test.status {
				t.Fatalf("status=%d want=%d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
}

func TestVersionTagHandler_CreateConflict(t *testing.T) {
	repo := repositorymemory.NewVersionTagRepository()
	jobID := versionTagTestJobID
	buildID := "build-1"
	producer := domain.Build{ID: buildID, ProjectID: "project-1", JobID: &jobID}
	repo.SeedBuilds(producer)
	repo.SeedArtifacts(domain.BuildArtifact{ID: versionTagTestArtifactID, BuildID: buildID})
	versions := versiontagsvc.NewService(repo)
	_, _ = versions.CreateVersionTags(context.Background(), jobID, versiontagsvc.CreateVersionTagsInput{Kind: "version", Version: "1.2.3", ArtifactIDs: []string{versionTagTestArtifactID}})
	h := newDisabledVersionTagHandler(t, versions, repo, producer)

	req := httptest.NewRequest(http.MethodPost, "/jobs/"+jobID+"/version-tags", bytes.NewBufferString(`{"kind":"version","version":"1.2.3","artifact_ids":["`+versionTagTestArtifactID+`"]}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("jobID", jobID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	res := httptest.NewRecorder()
	h.CreateJobVersionTags(res, req)
	if res.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", res.Code)
	}
}

func TestVersionTagHandler_CreateNotFound(t *testing.T) {
	repo := repositorymemory.NewVersionTagRepository()
	h := newDisabledVersionTagHandler(t, versiontagsvc.NewService(repo), repo, domain.Build{})

	req := httptest.NewRequest(http.MethodPost, "/jobs/"+versionTagTestJobID+"/version-tags", bytes.NewBufferString(`{"kind":"version","version":"1.2.3","artifact_ids":["`+versionTagTestArtifactID+`"]}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("jobID", versionTagTestJobID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	res := httptest.NewRecorder()
	h.CreateJobVersionTags(res, req)

	if res.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", res.Code, res.Body.String())
	}
}

func TestVersionTagHandler_CreateRejectsJoblessArtifactInSameProject(t *testing.T) {
	repo := repositorymemory.NewVersionTagRepository()
	versions := versiontagsvc.NewService(repo)
	producer := domain.Build{ID: "build-1", ProjectID: "project-1"}
	h := newDisabledVersionTagHandler(t, versions, repo, producer)
	req := httptest.NewRequest(http.MethodPost, "/jobs/"+versionTagTestJobID+"/version-tags", strings.NewReader(`{"version":"v1","artifact_ids":[" ","`+versionTagTestArtifactID+`"]}`))
	route := chi.NewRouteContext()
	route.URLParams.Add("jobID", versionTagTestJobID)
	res := httptest.NewRecorder()
	h.CreateJobVersionTags(res, req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route)))
	if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), repository.ErrVersionTagTargetJobMismatch.Error()) {
		t.Fatalf("expected a job mismatch conflict, got %d: %s", res.Code, res.Body.String())
	}
}

func TestVersionTagHandler_Create_DefaultsUnknownOmittedKindToVersion(t *testing.T) {
	artifactRepo := repositorymemory.NewArtifactLabelRepository()
	jobID := versionTagTestJobID
	buildID := "build-1"
	producer := domain.Build{ID: buildID, ProjectID: "project-1", JobID: &jobID}
	artifactRepo.SeedBuilds(producer)
	artifactRepo.SeedArtifacts(domain.BuildArtifact{ID: versionTagTestArtifactID, BuildID: buildID, LogicalPath: "packages/pkg-a.tgz"})
	h := newDisabledVersionTagHandler(t, versiontagsvc.NewService(nil).WithArtifactLabels(artifactRepo), nil, producer)

	req := httptest.NewRequest(http.MethodPost, "/jobs/"+jobID+"/version-tags", bytes.NewBufferString(`{"version":"release-42","artifact_ids":["`+versionTagTestArtifactID+`"]}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("jobID", jobID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	res := httptest.NewRecorder()
	h.CreateJobVersionTags(res, req)

	if res.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", res.Code, res.Body.String())
	}
	data := decodeDataMap(t, res)
	tags, ok := data["tags"].([]any)
	if !ok || len(tags) != 1 {
		t.Fatalf("expected 1 created tag, got %v", data["tags"])
	}
	firstTag, ok := tags[0].(map[string]any)
	if !ok || firstTag["kind"] != "version" {
		t.Fatalf("expected inferred version kind, got %v", tags[0])
	}
}

func TestVersionTagHandler_Create_ArtifactChannelsRequireArtifactLabelRepository(t *testing.T) {
	repo := repositorymemory.NewVersionTagRepository()
	jobID := versionTagTestJobID
	buildID := "build-1"
	producer := domain.Build{ID: buildID, ProjectID: "project-1", JobID: &jobID}
	repo.SeedBuilds(producer)
	repo.SeedArtifacts(domain.BuildArtifact{ID: versionTagTestArtifactID, BuildID: buildID})
	h := newDisabledVersionTagHandler(t, versiontagsvc.NewService(repo), repo, producer)

	req := httptest.NewRequest(http.MethodPost, "/jobs/"+jobID+"/version-tags", bytes.NewBufferString(`{"kind":"channel","version":"prod","artifact_ids":["`+versionTagTestArtifactID+`"]}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("jobID", jobID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	res := httptest.NewRecorder()
	h.CreateJobVersionTags(res, req)

	if res.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), "artifact channel labels require artifact label repository") {
		t.Fatalf("expected specific artifact channel error, got %s", res.Body.String())
	}
}

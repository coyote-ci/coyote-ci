package http

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	repositorymemory "github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	artifactsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/artifact"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
	versiontagsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/versiontag"
)

type machineRouteCredentials struct {
	repository.ServiceAccountCredentialRepository
	byHash  map[string]domain.ServiceAccountCredential
	broken  string
	touches atomic.Int64
}

func (repo *machineRouteCredentials) ResolveCredential(_ context.Context, hash string) (domain.ServiceAccountCredential, error) {
	if hash == repo.broken {
		return domain.ServiceAccountCredential{}, errors.New("credential database unavailable")
	}
	if credential, exists := repo.byHash[hash]; exists {
		return credential, nil
	}
	return domain.ServiceAccountCredential{}, repository.ErrServiceAccountCredentialNotFound
}

func (repo *machineRouteCredentials) TouchCredentialLastUsed(context.Context, string, string) error {
	repo.touches.Add(1)
	return errors.New("telemetry database unavailable")
}

type machineRouteGrants struct {
	projectID string
	byAccount map[string]domain.ProjectMemberRole
}

func (grants machineRouteGrants) GetProjectMembership(_ context.Context, projectID, accountID string) (domain.ProjectMembership, error) {
	role, exists := grants.byAccount[accountID]
	if !exists || projectID != grants.projectID {
		return domain.ProjectMembership{}, repository.ErrProjectMembershipNotFound
	}
	return domain.ProjectMembership{ProjectID: projectID, PrincipalID: accountID, Role: role}, nil
}

type machineRouteJobs struct {
	*repositorymemory.JobRepository
}

func (repo machineRouteJobs) GetByID(ctx context.Context, id string) (domain.Job, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return domain.Job{}, repository.ErrJobNotFound
	}
	return repo.JobRepository.GetByID(ctx, parsed.String())
}

type machineRouteTags struct {
	repository.VersionTagRepository
	tags         []domain.VersionTag
	queriedJobID string
}

func (repo *machineRouteTags) ListByJobIDAndVersion(_ context.Context, jobID string, _ string) ([]domain.VersionTag, error) {
	repo.queriedJobID = jobID
	return repo.tags, nil
}

func (repo *machineRouteTags) ListByArtifactID(context.Context, string) ([]domain.VersionTag, error) {
	return repo.tags, nil
}

func TestMachineOperationWebsiteRoutes(t *testing.T) {
	ctx := context.Background()
	jobID := "abcdef01-2345-4678-89ab-cdef01234567"
	projectID, foreignProjectID, buildID, artifactID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	otherBuildID, foreignArtifactID, foreignJobID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	const sensitive = "fixture-not-for-machine-output"
	const content = "representative website artifact bytes\n"
	const repositoryURL = "https://github.com/coyote-ci/coyote-ci.github.io"
	urlWithSecrets := "https://fixture:" + sensitive + "@github.com/coyote-ci/coyote-ci.github.io?token=" + sensitive + "#" + sensitive
	commit := strings.Repeat("a", 40)
	checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	secretText, pipelinePath := sensitive, ".coyote/pipeline.yml"
	buildRepo := repositorymemory.NewBuildRepository()
	jobRepo := repositorymemory.NewJobRepository()
	projectRepo := repositorymemory.NewProjectRepository(jobRepo)
	artifactRepo := repositorymemory.NewArtifactRepository()
	store := artifact.NewFilesystemStore(t.TempDir())
	now := time.Now().UTC()
	for _, id := range []string{projectID, foreignProjectID} {
		if _, createErr := projectRepo.Create(ctx, domain.Project{ID: id, Name: "website", Slug: id}); createErr != nil {
			t.Fatal(createErr)
		}
	}
	if _, createErr := jobRepo.Create(ctx, domain.Job{ID: jobID, ProjectID: projectID, Name: "website", RepositoryURL: urlWithSecrets, PipelineYAML: sensitive, PipelinePath: &pipelinePath, CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	_, err := buildRepo.CreateQueuedBuild(ctx, domain.Build{ID: buildID, ProjectID: projectID, JobID: &jobID, Status: domain.BuildStatusSuccess, CreatedAt: now, FinishedAt: &now, PipelinePath: &pipelinePath, PipelineConfigYAML: &secretText, SourceAuthorEmail: &secretText, ErrorMessage: &secretText, Source: domain.NewSourceSpec(urlWithSecrets, "refs/heads/main", commit), SourceSHA: &commit}, []domain.BuildStep{{ID: uuid.NewString(), Name: sensitive, Status: domain.BuildStepStatusRunning}})
	if err != nil {
		t.Fatal(err)
	}
	build, err := buildRepo.UpdateStatus(ctx, buildID, domain.BuildStatusSuccess, &secretText)
	if err != nil {
		t.Fatal(err)
	}
	if _, createErr := buildRepo.Create(ctx, domain.Build{ID: otherBuildID, ProjectID: projectID, Status: domain.BuildStatusSuccess, CreatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	foreignBuild, err := buildRepo.Create(ctx, domain.Build{ID: uuid.NewString(), ProjectID: foreignProjectID, JobID: &foreignJobID, Status: domain.BuildStatusSuccess, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	item := domain.BuildArtifact{ID: artifactID, BuildID: buildID, LogicalPath: "website.tar.gz", StorageKey: "website.tar.gz", StorageProvider: domain.StorageProviderFilesystem, SizeBytes: int64(len(content)), ChecksumSHA256: &checksum, CreatedAt: now}
	item, err = artifactRepo.Create(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	if _, saveErr := store.Save(ctx, item.StorageKey, strings.NewReader(content)); saveErr != nil {
		t.Fatal(saveErr)
	}
	foreignItem := item
	foreignItem.ID, foreignItem.BuildID = foreignArtifactID, foreignBuild.ID
	wrongTarget := uuid.NewString()
	version := domain.VersionTag{ID: uuid.NewString(), JobID: jobID, Kind: domain.VersionTagKindVersion, Version: "v1", TargetType: domain.VersionTagTargetArtifact, ArtifactID: &artifactID}
	foreignTag, channel, image := version, version, version
	foreignTag.JobID, foreignTag.ArtifactID = foreignJobID, &foreignArtifactID
	channel.Kind, channel.ArtifactID = domain.VersionTagKindChannel, &wrongTarget
	image.TargetType, image.ArtifactID, image.ManagedImageVersionID = domain.VersionTagTargetManagedImageVersion, nil, &wrongTarget
	tagRepo := &machineRouteTags{tags: []domain.VersionTag{version, foreignTag, channel, image}}
	versionService := versiontagsvc.NewService(tagRepo)
	buildService := buildsvc.NewBuildService(buildRepo, nil, nil)
	buildService.SetArtifactPersistence(artifactRepo, artifact.NewStoreResolver(domain.StorageProviderFilesystem, map[domain.StorageProvider]artifact.Store{domain.StorageProviderFilesystem: store}), "")
	jobService := service.NewJobService(machineRouteJobs{jobRepo}, buildService).WithProjectRepository(projectRepo)
	projectService := service.NewProjectService(projectRepo)
	catalog := &routeArtifactRepo{records: []domain.ArtifactRecord{{Artifact: item, Build: build}, {Artifact: foreignItem, Build: foreignBuild}}}
	artifactService := artifactsvc.NewService(catalog)
	buildHandler, jobHandler := handler.NewBuildHandler(buildService), handler.NewJobHandler(jobService)
	projectHandler, artifactHandler := handler.NewProjectHandler(projectService, jobService), handler.NewArtifactHandler(artifactService)
	artifactHandler.SetVersionTagService(versionService)
	versionHandler := handler.NewVersionTagHandler(versionService, jobService, artifactService, nil)
	credentialRepo := &machineRouteCredentials{byHash: make(map[string]domain.ServiceAccountCredential)}
	grants := machineRouteGrants{projectID: projectID, byAccount: make(map[string]domain.ProjectMemberRole)}
	both := []domain.APITokenScope{domain.APITokenScopeArtifactRead, domain.APITokenScopeBuildRead}
	issue := func(character string, scopes []domain.APITokenScope, role domain.ProjectMemberRole, revoked bool) string {
		token := domain.ServiceAccountCredentialPrefix + strings.Repeat(character, 42) + "A"
		credential := domain.ServiceAccountCredential{ID: uuid.NewString(), ServiceAccountID: uuid.NewString(), Scopes: scopes, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
		if revoked {
			credential.RevokedAt = &now
		}
		credentialRepo.byHash[service.HashAPIToken(token)] = credential
		if role != "" {
			grants.byAccount[credential.ServiceAccountID] = role
		}
		return token
	}
	viewer := domain.ProjectMemberRoleViewer
	allowed := issue("A", both, viewer, false)
	buildOnly, artifactOnly := issue("B", both[1:], viewer, false), issue("C", both[:1], viewer, false)
	noGrant, owner := issue("D", both, "", false), issue("E", both, domain.ProjectMemberRoleOwner, false)
	revoked, broken := issue("F", both, viewer, true), issue("G", both, viewer, false)
	credentialRepo.broken = service.HashAPIToken(broken)
	credentials := service.NewServiceAccountCredentialService(credentialRepo, true, time.Hour, time.Hour)
	for _, setter := range []func(auth.Mode, auth.ProjectRoleLookup){buildHandler.SetAuthorization, jobHandler.SetAuthorization, projectHandler.SetAuthorization, artifactHandler.SetAuthorization, versionHandler.SetAuthorization} {
		setter(auth.ModeHeader, grants)
	}
	var lifecycleReads atomic.Int64
	newRouter := func(mode auth.Mode, credentials MachineCredentials) http.Handler {
		return NewRouter(buildHandler, artifactHandler, jobHandler, projectHandler, versionHandler, nil, &handler.EventHandler{}, "test-secret",
			WithMachineCredentials(credentials), WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: mode}, nil)),
			WithManagedNativeAuth(func(context.Context) service.NativeAuthLifecycle {
				lifecycleReads.Add(1)
				return service.NativeAuthLifecycle{State: domain.InstallationBlocked}
			}))
	}
	router := newRouter(auth.ModeHeader, credentials)
	project, job := "/api/projects/"+projectID, "/api/jobs/"+jobID
	buildPath, artifactPath := "/api/builds/"+buildID, "/api/artifacts/"+artifactID
	download := buildPath + "/artifacts/" + artifactID + "/download"
	request := func(target, token string, status int) string {
		t.Helper()
		before := credentialRepo.touches.Load()
		beforeLifecycle := lifecycleReads.Load()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Coyote-User-Email", "trusted@example.test")
		req.AddCookie(&http.Cookie{Name: "coyote_session", Value: "human-session"})
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if lifecycleReads.Load() != beforeLifecycle {
			t.Fatalf("machine request consulted the browser lifecycle resolver: %s", target)
		}
		wantTouches := int64(0)
		if status == 200 {
			wantTouches = 1
		}
		if resp.Code != status || credentialRepo.touches.Load()-before != wantTouches {
			t.Fatalf("%s: status=%d want=%d, touches=%d, body=%s", target, resp.Code, status, credentialRepo.touches.Load()-before, resp.Body.String())
		}
		return resp.Body.String()
	}
	t.Run("uppercase job UUID", func(t *testing.T) {
		body := request("/api/jobs/"+strings.ToUpper(jobID)+"/version-tags?version=v1", allowed, http.StatusOK)
		if !strings.Contains(body, artifactID) || tagRepo.queriedJobID != jobID {
			t.Fatalf("expected the artifact binding and canonical query job ID %q, got query %q and body %s", jobID, tagRepo.queriedJobID, body)
		}
	})
	for _, test := range []struct{ path, missing, contains string }{
		{project, artifactOnly, projectID}, {job, artifactOnly, repositoryURL}, {job + "/version-tags?version=v1", artifactOnly, artifactID},
		{artifactPath, buildOnly, checksum}, {buildPath, artifactOnly, commit}, {download, buildOnly, content},
	} {
		actual := request(test.path, allowed, http.StatusOK)
		if !strings.Contains(actual, test.contains) || strings.Contains(actual, sensitive) || strings.Contains(actual, foreignArtifactID) || strings.Contains(actual, wrongTarget) || strings.Contains(actual, "managed_image_version") {
			t.Fatalf("unsafe or incomplete machine response: %s: %s", test.path, actual)
		}
		request(test.path, test.missing, http.StatusForbidden)
		request(test.path, noGrant, http.StatusForbidden)
		request(test.path, owner, http.StatusForbidden)
	}
	request(job+"/version-tags?version=v1", buildOnly, http.StatusForbidden)
	request("/api/artifacts/"+foreignArtifactID, allowed, http.StatusForbidden)
	request("/api/builds/"+otherBuildID+"/artifacts/"+artifactID+"/download", allowed, http.StatusNotFound)
	request(project, revoked, http.StatusUnauthorized)
	request(project, broken, http.StatusServiceUnavailable)
	enabledRouter := router
	router = newRouter(auth.ModeDisabled, credentials)
	request(project, allowed, http.StatusUnauthorized)
	router = newRouter(auth.ModeHeader, service.NewServiceAccountCredentialService(credentialRepo, false, time.Hour, time.Hour))
	request(project, allowed, http.StatusUnauthorized)
	router = enabledRouter

	t.Run("actual website verifier", func(t *testing.T) {
		verifier := os.Getenv("COYOTE_WEBSITE_VERIFIER_SCRIPT")
		if verifier == "" {
			t.Skip("set COYOTE_WEBSITE_VERIFIER_SCRIPT to the read-only website verifier path")
		}
		server := httptest.NewServer(router)
		defer server.Close()
		const driver = `
import pathlib, runpy, sys
verifier, local, project, foreign, job, build, mismatch, artifact, good, read, nogrant, revoked, destination = sys.argv[1:]
module = runpy.run_path(verifier)
def client(token):
    result = module['Coyote']('https://fixture.invalid', token)
    result.origin = local
    return result
def resolve(token, owner):
    return module['resolve_artifact'](client(token), owner, job, 'v1', 'a' * 40)
def denied(expected, check):
    try:
        check()
    except module['VerificationError'] as error:
        assert expected in str(error), str(error)
    else:
        raise AssertionError('verification unexpectedly succeeded')
record = resolve(good, project)
assert record.build_id == build and record.artifact_id == artifact
client(good).download(record, pathlib.Path(destination))
assert pathlib.Path(destination).read_bytes() == b'representative website artifact bytes\n'
denied('HTTP 403', lambda: resolve(read, project))
denied('HTTP 403', lambda: resolve(nogrant, project))
denied('HTTP 403', lambda: resolve(good, foreign))
denied('HTTP 401', lambda: resolve(revoked, project))
denied('HTTP 404', lambda: client(good).download(record._replace(build_id=mismatch), pathlib.Path(destination + '.mismatch')))
`
		command := exec.Command("python3", "-B", "-c", driver, verifier, server.URL, projectID, foreignProjectID, jobID, buildID, otherBuildID, artifactID, allowed, buildOnly, noGrant, revoked, t.TempDir()+"/artifact")
		if output, runErr := command.CombinedOutput(); runErr != nil {
			t.Fatalf("website verifier: %v\n%s", runErr, output)
		}
	})
}

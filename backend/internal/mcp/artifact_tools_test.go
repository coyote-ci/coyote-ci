package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	artifactsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/artifact"
	versiontagsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/versiontag"
)

type mcpArtifactRepo struct {
	record domain.ArtifactRecord
	older  *domain.ArtifactRecord
}

func (r mcpArtifactRepo) Browse(context.Context, repository.BrowseArtifactsParams) ([]domain.ArtifactRecord, error) {
	return []domain.ArtifactRecord{r.record}, nil
}

func TestMapArtifactToolErrorNormalizesUnauthorizedLookup(t *testing.T) {
	for _, err := range []error{repository.ErrArtifactNotFound, authorization.ErrForbidden, authorization.ErrUnauthenticated} {
		result := mapArtifactToolError(err)
		if !result.IsError || toolResultText(result) != "not_found" {
			t.Fatalf("expected safe not_found for %v, got %+v", err, result)
		}
	}
	scopeErr := &authorization.MissingAPITokenScopeError{}
	if result := mapArtifactToolError(scopeErr); !result.IsError || toolResultText(result) != "missing_token_scope" {
		t.Fatalf("expected missing scope result, got %+v", result)
	}
	if result := mapArtifactToolError(errors.New("database unavailable")); !result.IsError || toolResultText(result) != "internal_error" {
		t.Fatalf("expected safe internal error, got %+v", result)
	}
}
func (r mcpArtifactRepo) ListCatalog(_ context.Context, params repository.ArtifactCatalogParams) ([]domain.ArtifactRecord, error) {
	records := []domain.ArtifactRecord{r.record}
	if r.older != nil {
		records = append(records, *r.older)
	}
	start := min(params.Offset, len(records))
	return records[start:min(start+params.Limit, len(records))], nil
}

func TestAuthenticatedMCPArtifactPagination(t *testing.T) {
	fixture := newAuthenticatedMCPFixture(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	build := domain.Build{ID: "build-2", BuildNumber: 43, ProjectID: fixture.build.ProjectID, CreatedAt: now, CommitSHA: stringPointer("0123456789abcdef0123456789abcdef01234567")}
	record := domain.ArtifactRecord{
		Artifact: domain.BuildArtifact{ID: "artifact-1", BuildID: build.ID, Name: "app", LogicalPath: "dist/app.tgz", SizeBytes: 12, CreatedAt: now},
		Build:    build,
		Step:     &domain.BuildStep{StepIndex: 2, Name: "package"},
	}
	older := record
	older.Artifact.ID = "artifact-0"
	older.Artifact.CreatedAt = now.Add(-time.Hour)
	artifactID := record.Artifact.ID
	tags := mcpVersionTagRepo{tags: []domain.VersionTag{
		{ArtifactID: &artifactID, Kind: domain.VersionTagKindVersion, Version: "1.0.0"},
		{ArtifactID: &artifactID, Kind: domain.VersionTagKindChannel, Version: "stable"},
	}}
	reader := artifactsvc.NewAuthorizedReader(artifactsvc.NewService(mcpArtifactRepo{record: record, older: &older}), versiontagsvc.NewService(tags), fixture.authorizer)
	handler, handlerErr := NewAuthenticatedHandler(testConfig(), nil, testImplementation(), Dependencies{APITokens: fixture.apiTokens, BuildReader: fixture.reader, ArtifactReader: reader})
	if handlerErr != nil {
		t.Fatal(handlerErr)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	connect := func(token string) *sdkmcp.ClientSession {
		session := connectMCPClient(t, server.URL+Path, fixture.tokens[token])
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	call := func(session *sdkmcp.ClientSession, name string, args map[string]any, output any, errorCode string) {
		t.Helper()
		result, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		if callErr != nil || result.IsError != (errorCode != "") {
			t.Fatalf("%s: %v (%v)", name, result, callErr)
		}
		if errorCode != "" {
			if toolResultText(result) != errorCode {
				t.Fatalf("%s: got %q, want %q", name, toolResultText(result), errorCode)
			}
			return
		}
		payload, marshalErr := json.Marshal(result.StructuredContent)
		if marshalErr != nil {
			t.Fatalf("%s: encode structured content: %v", name, marshalErr)
		}
		if decodeErr := json.Unmarshal(payload, output); decodeErr != nil {
			t.Fatalf("%s: decode structured content: %v", name, decodeErr)
		}
	}
	viewer := connect("viewer_artifacts")
	args := map[string]any{"project_id": build.ProjectID, "limit": 1}
	var first ListArtifactVersionsOutput
	call(viewer, ListArtifactVersionsToolName, args, &first, "")
	if first.NextOffset == nil || *first.NextOffset != 1 || len(first.Artifacts) != 1 || first.Artifacts[0].ArtifactID != artifactID {
		t.Fatalf("unexpected first page: %v", first)
	}
	args["offset"] = *first.NextOffset
	var last ListArtifactVersionsOutput
	call(viewer, ListArtifactVersionsToolName, args, &last, "")
	if last.NextOffset != nil || len(last.Artifacts) != 1 || last.Artifacts[0].ArtifactID != older.Artifact.ID {
		t.Fatalf("unexpected last page: %v", last)
	}
	lookup := map[string]any{"artifact_id": artifactID}
	var version ArtifactVersionOutput
	call(viewer, GetArtifactVersionToolName, lookup, &version, "")
	if version.ProducingBuildID != build.ID || len(version.VersionLabels) != 1 || version.VersionLabels[0] != "1.0.0" ||
		len(version.CurrentChannels) != 1 || version.CurrentChannels[0] != "stable" {
		t.Fatalf("unexpected artifact version: %v", version)
	}
	var provenance ArtifactProvenanceOutput
	call(viewer, GetVersionProvenanceToolName, lookup, &provenance, "")
	if provenance.BuildID != build.ID || provenance.StepIndex == nil || *provenance.StepIndex != 2 ||
		provenance.CommitSHA == nil || *provenance.CommitSHA != *build.CommitSHA {
		t.Fatalf("unexpected provenance: %v", provenance)
	}
	call(connect("outsider_artifacts"), GetArtifactVersionToolName, lookup, nil, "not_found")
	call(connect("viewer"), ListArtifactVersionsToolName, args, nil, "missing_token_scope")
}
func (r mcpArtifactRepo) GetCatalogByID(_ context.Context, id string) (domain.ArtifactRecord, error) {
	if id != r.record.Artifact.ID {
		return domain.ArtifactRecord{}, repository.ErrArtifactNotFound
	}
	return r.record, nil
}

type mcpVersionTagRepo struct{ tags []domain.VersionTag }

func (r mcpVersionTagRepo) ListByArtifactID(_ context.Context, id string) ([]domain.VersionTag, error) {
	return r.ListByArtifactIDs(context.Background(), []string{id})
}
func (r mcpVersionTagRepo) ListByArtifactIDs(_ context.Context, ids []string) ([]domain.VersionTag, error) {
	out := []domain.VersionTag{}
	for _, tag := range r.tags {
		for _, id := range ids {
			if tag.ArtifactID != nil && *tag.ArtifactID == id {
				out = append(out, tag)
			}
		}
	}
	return out, nil
}
func (mcpVersionTagRepo) ListByManagedImageVersionID(context.Context, string) ([]domain.VersionTag, error) {
	return nil, nil
}
func (mcpVersionTagRepo) ListByJobID(context.Context, string) ([]domain.VersionTag, error) {
	return nil, nil
}
func (mcpVersionTagRepo) CreateForTargets(context.Context, repository.CreateVersionTagsParams) ([]domain.VersionTag, error) {
	return nil, nil
}
func (mcpVersionTagRepo) ListByJobIDAndVersion(context.Context, string, string) ([]domain.VersionTag, error) {
	return nil, nil
}

func TestArtifactToolsReturnSafeAuthorizedMetadata(t *testing.T) {
	now := time.Now().UTC()
	id := "artifact-1"
	step := &domain.BuildStep{StepIndex: 2, Name: "package"}
	record := domain.ArtifactRecord{Artifact: domain.BuildArtifact{ID: id, BuildID: "build-1", Name: "app", LogicalPath: "dist/app.tgz", StorageKey: "private/key", SizeBytes: 12, CreatedAt: now}, Build: domain.Build{ID: "build-1", ProjectID: "project-1", CommitSHA: stringPointer("abc"), CreatedAt: now}, Step: step}
	reader := artifactsvc.NewAuthorizedReader(artifactsvc.NewService(mcpArtifactRepo{record: record}), versiontagsvc.NewService(mcpVersionTagRepo{tags: []domain.VersionTag{{ArtifactID: &id, Kind: domain.VersionTagKindVersion, Version: "1.0.0"}, {ArtifactID: &id, Kind: domain.VersionTagKindChannel, Version: "stable"}}}), authorization.NewAuthorizer(true, nil))
	tools := artifactTools{reader: reader}
	ctx := context.WithValue(context.Background(), principalContextKey{}, authorization.Principal{})

	_, list, listErr := tools.list(ctx, nil, ListArtifactVersionsInput{ProjectID: "project-1"})
	if listErr != nil || len(list.Artifacts) != 1 || list.Artifacts[0].LogicalPath != "dist/app.tgz" || len(list.Artifacts[0].VersionLabels) != 1 || len(list.Artifacts[0].CurrentChannels) != 1 {
		t.Fatalf("unexpected list result=%+v err=%v", list, listErr)
	}
	_, get, getErr := tools.get(ctx, nil, GetArtifactVersionInput{ArtifactID: id})
	if getErr != nil || get.ArtifactID != id || get.LogicalPath != "dist/app.tgz" {
		t.Fatalf("unexpected get result=%+v err=%v", get, getErr)
	}
	_, provenance, provenanceErr := tools.provenance(ctx, nil, GetArtifactVersionInput{ArtifactID: id})
	if provenanceErr != nil || provenance.StepIndex == nil || *provenance.StepIndex != 2 || provenance.CommitSHA == nil || *provenance.CommitSHA != "abc" {
		t.Fatalf("unexpected provenance=%+v err=%v", provenance, provenanceErr)
	}
	if get.ProducingBuildID == "" || get.LogicalPath == "private/key" {
		t.Fatalf("unsafe artifact output: %+v", get)
	}
}

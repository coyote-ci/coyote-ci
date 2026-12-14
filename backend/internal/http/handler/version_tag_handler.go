package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	artifactsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/artifact"
	versiontagsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/versiontag"
)

type managedImageVersionProjectLookup interface {
	GetManagedImageVersionProjectID(context.Context, string) (string, error)
}

type VersionTagHandler struct {
	service      *versiontagsvc.Service
	authMode     auth.Mode
	projectRoles auth.ProjectRoleLookup
	jobs         *service.JobService
	artifacts    *artifactsvc.Service
	images       managedImageVersionProjectLookup
}

func NewVersionTagHandler(service *versiontagsvc.Service, jobs *service.JobService, artifacts *artifactsvc.Service, images managedImageVersionProjectLookup) *VersionTagHandler {
	return &VersionTagHandler{service: service, jobs: jobs, artifacts: artifacts, images: images}
}

func (h *VersionTagHandler) SetAuthorization(mode auth.Mode, roles auth.ProjectRoleLookup) {
	h.authMode = normalizedAuthMode(mode)
	h.projectRoles = roles
}

// ListArtifactVersionTags godoc
// @Summary List artifact version tags
// @Description Returns immutable versions and current channel bindings for one artifact. Requires project viewer access or higher, or global admin; API tokens also require artifact:read.
// @Tags version-tags
// @Produce json
// @Param artifactID path string true "Artifact ID"
// @Success 200 {object} api.DataResponse
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /artifacts/{artifactID}/version-tags [get]
func (h *VersionTagHandler) ListArtifactVersionTags(w http.ResponseWriter, r *http.Request) {
	artifactID := strings.TrimSpace(chi.URLParam(r, "artifactID"))
	if artifactID == "" {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "artifact id is required")
		return
	}
	if !requireAPITokenScope(w, r, domain.APITokenScopeArtifactRead) {
		return
	}
	if normalizedAuthMode(h.authMode) != auth.ModeDisabled {
		build, ok := h.loadArtifactBuild(w, r, artifactID)
		if !ok || !authorizeProject(w, r, h.authMode, h.projectRoles, build.ProjectID, auth.CanReadProjectResources, "project membership is required") {
			return
		}
	}
	tags, err := h.service.ListArtifactTags(r.Context(), artifactID)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeDataJSON(w, http.StatusOK, api.ArtifactVersionTagsResponse{ArtifactID: artifactID, Tags: toVersionTagResponses(tags)})
}

// ListManagedImageVersionTags godoc
// @Summary List managed image version tags
// @Description Returns immutable version tags for one managed image version. Requires project viewer access or higher, or global admin; personal API tokens also require build:read and artifact:read.
// @Tags version-tags
// @Produce json
// @Param managedImageVersionID path string true "Managed image version ID"
// @Success 200 {object} api.DataResponse
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /managed-image-versions/{managedImageVersionID}/version-tags [get]
func (h *VersionTagHandler) ListManagedImageVersionTags(w http.ResponseWriter, r *http.Request) {
	managedImageVersionID := strings.TrimSpace(chi.URLParam(r, "managedImageVersionID"))
	if managedImageVersionID == "" {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "managed image version id is required")
		return
	}
	if !requireAPITokenScope(w, r, domain.APITokenScopeBuildRead) || !requireAPITokenScope(w, r, domain.APITokenScopeArtifactRead) {
		return
	}
	if normalizedAuthMode(h.authMode) != auth.ModeDisabled {
		projectID, ok := h.loadManagedImageProject(w, r, managedImageVersionID)
		if !ok || !authorizeProject(w, r, h.authMode, h.projectRoles, projectID, auth.CanReadProjectResources, "project membership is required") {
			return
		}
	}
	tags, err := h.service.ListManagedImageVersionTags(r.Context(), managedImageVersionID)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeDataJSON(w, http.StatusOK, api.ManagedImageVersionTagsResponse{ManagedImageVersionID: managedImageVersionID, Tags: toVersionTagResponses(tags)})
}

// CreateJobVersionTags godoc
// @Summary Assign versions or artifact channels for job targets
// @Description Assigns immutable versions to artifacts or managed image versions, or assigns or moves artifact channels. Requires project maintainer, owner, or global admin. Personal API tokens require version:assign for immutable versions or channel:promote for channels, based on the resolved kind.
// @Tags version-tags
// @Accept json
// @Produce json
// @Param jobID path string true "Job ID"
// @Param request body api.VersionTagCreateRequest true "Version tag create request"
// @Success 201 {object} api.DataResponse
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /jobs/{jobID}/version-tags [post]
func (h *VersionTagHandler) CreateJobVersionTags(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(chi.URLParam(r, "jobID"))
	if jobID == "" {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "job id is required")
		return
	}
	var req api.VersionTagCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	job, ok := h.loadJob(w, r, jobID)
	if !ok || !authorizeProject(w, r, h.authMode, h.projectRoles, job.ProjectID, auth.CanManageProjectJobs, "project owner or maintainer is required") {
		return
	}
	if !h.validateTargets(w, r, job, req) {
		return
	}
	if _, isPAT := auth.CurrentAuthenticatedAPIToken(r.Context()); isPAT {
		kind, kindErr := versiontagsvc.ResolveKind(req.Kind, req.Version)
		if kindErr != nil {
			h.writeServiceError(w, kindErr)
			return
		}
		switch kind {
		case domain.VersionTagKindVersion:
			if !requireAPITokenScope(w, r, domain.APITokenScopeVersionAssign) {
				return
			}
		case domain.VersionTagKindChannel:
			if !requireAPITokenScope(w, r, domain.APITokenScopeChannelPromote) {
				return
			}
		default:
			writeErrorJSON(w, http.StatusForbidden, "forbidden", "version effect is not permitted")
			return
		}
		req.Kind = string(kind)
	}
	tags, err := h.service.CreateOperatorVersionTags(requestAuditContext(w, r, h.authMode), jobID, versiontagsvc.CreateVersionTagsInput{
		Kind:                   req.Kind,
		Version:                req.Version,
		ArtifactIDs:            req.ArtifactIDs,
		ManagedImageVersionIDs: req.ManagedImageVersionIDs,
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeDataJSON(w, http.StatusCreated, api.JobVersionTagsResponse{JobID: jobID, Version: strings.TrimSpace(req.Version), Tags: toVersionTagResponses(tags)})
}

// ListJobVersionTags godoc
// @Summary Query job version tags by label
// @Description Returns tags matching the label. Human clients can see artifact versions, artifact channels, and managed image version tags; human API tokens also require artifact:read and build:read. Service account bearers require both scopes and an exact viewer grant on the job's project and receive only immutable artifact version bindings for that job.
// @Tags version-tags
// @Produce json
// @Param jobID path string true "Job ID"
// @Param version query string true "Version"
// @Success 200 {object} api.DataResponse
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /jobs/{jobID}/version-tags [get]
func (h *VersionTagHandler) ListJobVersionTags(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(chi.URLParam(r, "jobID"))
	if jobID == "" {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "job id is required")
		return
	}
	if !requireAPITokenScope(w, r, domain.APITokenScopeArtifactRead) || !requireAPITokenScope(w, r, domain.APITokenScopeBuildRead) {
		return
	}
	isMachine := auth.IsMachine(r.Context())
	lookupJobID := jobID
	if normalizedAuthMode(h.authMode) != auth.ModeDisabled {
		job, ok := h.loadJob(w, r, jobID)
		if !ok || !authorizeProject(w, r, h.authMode, h.projectRoles, job.ProjectID, auth.CanReadProjectResources, "project membership is required") {
			return
		}
		if isMachine {
			lookupJobID = job.ID
		}
	}
	version := r.URL.Query().Get("version")
	tags, err := h.service.ListJobVersionTags(r.Context(), lookupJobID, version)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	if isMachine {
		tags = machineArtifactVersionTags(tags, lookupJobID, "")
		auth.RecordMachineCredentialUse(r.Context())
	}
	writeDataJSON(w, http.StatusOK, api.JobVersionTagsResponse{JobID: jobID, Version: strings.TrimSpace(version), Tags: toVersionTagResponses(tags)})
}

func machineArtifactVersionTags(tags []domain.VersionTag, jobID, artifactID string) []domain.VersionTag {
	filtered := make([]domain.VersionTag, 0, len(tags))
	if jobID == "" {
		return filtered
	}
	for _, tag := range tags {
		if tag.JobID == jobID && tag.Kind == domain.VersionTagKindVersion && tag.TargetType == domain.VersionTagTargetArtifact &&
			tag.ArtifactID != nil && *tag.ArtifactID != "" && tag.ManagedImageVersionID == nil && (artifactID == "" || *tag.ArtifactID == artifactID) {
			filtered = append(filtered, tag)
		}
	}
	return filtered
}

func (h *VersionTagHandler) loadJob(w http.ResponseWriter, r *http.Request, jobID string) (domain.Job, bool) {
	if _, parseErr := uuid.Parse(jobID); parseErr != nil {
		h.writeServiceError(w, service.ErrJobNotFound)
		return domain.Job{}, false
	}
	if h.jobs == nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return domain.Job{}, false
	}
	job, err := h.jobs.GetJob(r.Context(), jobID)
	if err != nil {
		h.writeServiceError(w, err)
		return domain.Job{}, false
	}
	return job, true
}

func (h *VersionTagHandler) loadArtifactBuild(w http.ResponseWriter, r *http.Request, artifactID string) (domain.Build, bool) {
	if _, parseErr := uuid.Parse(artifactID); parseErr != nil {
		h.writeServiceError(w, repository.ErrVersionTagTargetNotFound)
		return domain.Build{}, false
	}
	if h.artifacts == nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return domain.Build{}, false
	}
	record, err := h.artifacts.GetArtifact(r.Context(), artifactID)
	if err != nil {
		h.writeServiceError(w, err)
		return domain.Build{}, false
	}
	return record.Build, true
}

func (h *VersionTagHandler) loadManagedImageProject(w http.ResponseWriter, r *http.Request, versionID string) (string, bool) {
	if _, parseErr := uuid.Parse(versionID); parseErr != nil {
		h.writeServiceError(w, repository.ErrVersionTagTargetNotFound)
		return "", false
	}
	if h.images == nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return "", false
	}
	projectID, err := h.images.GetManagedImageVersionProjectID(r.Context(), versionID)
	if err != nil {
		h.writeServiceError(w, err)
		return "", false
	}
	return projectID, true
}

func (h *VersionTagHandler) validateTargets(w http.ResponseWriter, r *http.Request, job domain.Job, req api.VersionTagCreateRequest) bool {
	for _, rawID := range req.ArtifactIDs {
		artifactID := strings.TrimSpace(rawID)
		if artifactID == "" {
			continue
		}
		build, ok := h.loadArtifactBuild(w, r, artifactID)
		if !ok {
			return false
		}
		if build.ProjectID != job.ProjectID {
			h.writeServiceError(w, repository.ErrVersionTagTargetNotFound)
			return false
		}
		if build.JobID == nil || *build.JobID != job.ID {
			h.writeServiceError(w, repository.ErrVersionTagTargetJobMismatch)
			return false
		}
	}
	for _, rawID := range req.ManagedImageVersionIDs {
		versionID := strings.TrimSpace(rawID)
		if versionID == "" {
			continue
		}
		projectID, ok := h.loadManagedImageProject(w, r, versionID)
		if !ok {
			return false
		}
		if projectID != job.ProjectID {
			h.writeServiceError(w, repository.ErrVersionTagTargetNotFound)
			return false
		}
	}
	return true
}

func (h *VersionTagHandler) writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, versiontagsvc.ErrJobIDRequired),
		errors.Is(err, versiontagsvc.ErrVersionRequired),
		errors.Is(err, versiontagsvc.ErrTargetRequired),
		errors.Is(err, versiontagsvc.ErrVersionTagKindInvalid),
		errors.Is(err, versiontagsvc.ErrArtifactChannelsRequireArtifactLabelRepository),
		errors.Is(err, versiontagsvc.ErrManagedImageVersionChannelsUnsupported),
		errors.Is(err, versiontagsvc.ErrVersionTooLong),
		errors.Is(err, versiontagsvc.ErrVersionContainsControlChars):
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, versiontagsvc.ErrVersionTagRepositoryNotConfigured):
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
	case errors.Is(err, service.ErrJobNotFound):
		writeErrorJSON(w, http.StatusNotFound, "not_found", "job not found")
	case errors.Is(err, repository.ErrVersionTagTargetNotFound), errors.Is(err, repository.ErrArtifactNotFound):
		writeErrorJSON(w, http.StatusNotFound, "not_found", "version tag target not found")
	case errors.Is(err, repository.ErrVersionTagTargetJobMismatch), errors.Is(err, repository.ErrVersionTagConflict):
		writeErrorJSON(w, http.StatusConflict, "conflict", err.Error())
	default:
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}

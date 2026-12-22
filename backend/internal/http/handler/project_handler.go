package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/githubapp"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type ProjectHandler struct {
	projects     *service.ProjectService
	jobs         *service.JobService
	scmDiscovery projectSCMDiscovery
	authMode     auth.Mode
	projectRoles auth.ProjectRoleLookup
}

func NewProjectHandler(projects *service.ProjectService, jobs *service.JobService) *ProjectHandler {
	return &ProjectHandler{projects: projects, jobs: jobs}
}

func (h *ProjectHandler) SetAuthorization(mode auth.Mode, projectRoles auth.ProjectRoleLookup) {
	h.authMode = mode
	h.projectRoles = projectRoles
}

type projectSCMDiscovery interface {
	ListProjectConnections(context.Context, string, int, int) ([]domain.SCMConnection, bool, error)
	ListProjectRepositories(context.Context, string, string, int, int) ([]githubapp.Repository, bool, error)
}

func (h *ProjectHandler) SetSCMDiscovery(discovery projectSCMDiscovery) {
	h.scmDiscovery = discovery
}

// ListSCMConnections godoc
// @Summary List a project's granted SCM connections
// @Tags projects
// @Produce json
// @Param id path string true "Project ID"
// @Param page query int false "Page" default(1) minimum(1)
// @Param per_page query int false "Page size" default(30) minimum(1) maximum(100)
// @Success 200 {object} api.SCMDiscoveryConnectionsEnvelope
// @Failure 400,401,403,500 {object} api.ErrorResponse
// @Router /projects/{id}/scm/connections [get]
func (h *ProjectHandler) ListSCMConnections(w http.ResponseWriter, r *http.Request) {
	projectID, page, perPage, ok := h.projectSCMRequest(w, r)
	if !ok {
		return
	}
	connections, more, err := h.scmDiscovery.ListProjectConnections(r.Context(), projectID, page, perPage)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	items := make([]api.SCMDiscoveryConnection, 0, len(connections))
	for _, connection := range connections {
		items = append(items, api.SCMDiscoveryConnection{ConnectionID: connection.ID, DisplayName: connection.DisplayName, Provider: string(connection.Provider), WebBaseURL: connection.WebBaseURL})
	}
	writeDataJSON(w, http.StatusOK, api.SCMDiscoveryPage[api.SCMDiscoveryConnection]{Items: items, NextPage: scmNextPage(page, more)})
}

// ListSCMRepositories godoc
// @Summary List repositories accessible to a project's granted SCM connection
// @Tags projects
// @Produce json
// @Param id path string true "Project ID"
// @Param connectionID path string true "SCM connection ID"
// @Param page query int false "Page" default(1) minimum(1)
// @Param per_page query int false "Page size" default(30) minimum(1) maximum(100)
// @Success 200 {object} api.SCMDiscoveryRepositoriesEnvelope
// @Failure 400,401,403,429,500,502,503 {object} api.ErrorResponse
// @Router /projects/{id}/scm/connections/{connectionID}/repositories [get]
func (h *ProjectHandler) ListSCMRepositories(w http.ResponseWriter, r *http.Request) {
	projectID, page, perPage, ok := h.projectSCMRequest(w, r)
	if !ok {
		return
	}
	connectionID, err := uuid.Parse(chi.URLParam(r, "connectionID"))
	if err != nil {
		writeSCMAdmissionError(w, repository.ErrSCMProjectAccessDenied)
		return
	}
	repositories, more, err := h.scmDiscovery.ListProjectRepositories(r.Context(), projectID, connectionID.String(), page, perPage)
	if err != nil {
		if !writeSCMAdmissionError(w, err) && !writeProjectSCMProviderError(w, err) {
			writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		}
		return
	}
	if !authorizeProject(w, r, h.authMode, h.projectRoles, projectID, auth.CanManageProjectJobs, "project owner or maintainer is required") {
		return
	}
	items := make([]api.SCMDiscoveryRepository, 0, len(repositories))
	for _, item := range repositories {
		items = append(items, api.SCMDiscoveryRepository{
			ConnectionID: connectionID.String(), ProviderRepositoryID: item.ID, Owner: item.Owner, Name: item.Name,
			FullName: item.FullName, WebURL: item.WebURL, DefaultBranch: item.DefaultBranch, Private: item.Private,
			Archived: item.Archived, Disabled: item.Disabled,
		})
	}
	writeDataJSON(w, http.StatusOK, api.SCMDiscoveryPage[api.SCMDiscoveryRepository]{Items: items, NextPage: scmNextPage(page, more)})
}

func (h *ProjectHandler) projectSCMRequest(w http.ResponseWriter, r *http.Request) (string, int, int, bool) {
	if !requireInteractiveAuthorization(w, r, "this operation requires interactive authorization") {
		return "", 0, 0, false
	}
	projectID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeSCMAdmissionError(w, repository.ErrSCMProjectAccessDenied)
		return "", 0, 0, false
	}
	if !authorizeProject(w, r, h.authMode, h.projectRoles, projectID.String(), auth.CanManageProjectJobs, "project owner or maintainer is required") {
		return "", 0, 0, false
	}
	page, validPage := scmPageParam(r, "page", 1, (1<<31)-2)
	perPage, validSize := scmPageParam(r, "per_page", 30, 100)
	if !validPage || !validSize {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "page must be a positive integer and per_page must be between 1 and 100")
		return "", 0, 0, false
	}
	if h.scmDiscovery == nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return "", 0, 0, false
	}
	return projectID.String(), page, perPage, true
}

func scmPageParam(r *http.Request, name string, fallback, maximum int) (int, bool) {
	values, present := r.URL.Query()[name]
	if !present {
		return fallback, true
	}
	if len(values) != 1 {
		return 0, false
	}
	value, err := strconv.Atoi(values[0])
	return value, err == nil && value > 0 && value <= maximum
}

func scmNextPage(page int, more bool) *int {
	if !more {
		return nil
	}
	next := page + 1
	return &next
}

func writeProjectSCMProviderError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, service.ErrSCMGitHubRateLimited):
		writeErrorJSON(w, http.StatusTooManyRequests, "scm_provider_rate_limited", "SCM provider rate limit reached; retry later")
	case errors.Is(err, service.ErrSCMGitHubProviderUnavailable), errors.Is(err, service.ErrSCMGitHubPrivateKeyResolveFailed), errors.Is(err, context.DeadlineExceeded):
		writeErrorJSON(w, http.StatusServiceUnavailable, "scm_provider_unavailable", "SCM provider unavailable; retry later")
	case errors.Is(err, service.ErrSCMGitHubProviderMalformedResponse):
		writeErrorJSON(w, http.StatusBadGateway, "scm_provider_invalid_response", "SCM provider returned an invalid response")
	default:
		return false
	}
	return true
}

// ListProjects godoc
// @Summary List projects
// @Description Lists projects. Personal API tokens require project:read and are limited to projects the owner can read.
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Tags projects
// @Produce json
// @Success 200 {object} api.ProjectListEnvelope
// @Failure 500 {object} api.ErrorResponse
// @Router /projects [get]
func (h *ProjectHandler) ListProjects(w http.ResponseWriter, r *http.Request) {
	if !requireAPITokenScope(w, r, domain.APITokenScopeProjectRead) {
		return
	}
	projects, err := h.projects.ListProjects(r.Context())
	if err != nil {
		h.writeProjectError(w, err)
		return
	}
	projects, err = h.filterProjectsForRead(r.Context(), projects)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	responses := make([]api.ProjectResponse, 0, len(projects))
	for _, project := range projects {
		responses = append(responses, toProjectResponse(project))
	}
	writeDataJSON(w, http.StatusOK, api.ProjectListResponse{Projects: responses})
}

// CreateProject godoc
// @Summary Create project
// @Description Creates a new project.
// @Tags projects
// @Accept json
// @Produce json
// @Param request body api.CreateProjectRequest true "Project create request"
// @Success 201 {object} api.ProjectEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /projects [post]
func (h *ProjectHandler) CreateProject(w http.ResponseWriter, r *http.Request) {
	if !authorizeGlobalAdmin(w, r, h.authMode, "global admin is required") {
		return
	}

	var req api.CreateProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}

	project, err := h.projects.CreateProject(r.Context(), service.CreateProjectInput{
		Name:        req.Name,
		Slug:        req.Slug,
		Description: req.Description,
		IsPublic:    req.IsPublic,
		AuditActor:  requestAuditActor(w, r, normalizedAuthMode(h.authMode)),
	})
	if err != nil {
		h.writeProjectError(w, err)
		return
	}

	writeDataJSON(w, http.StatusCreated, toProjectResponse(project))
}

// GetProject godoc
// @Summary Get project
// @Description Returns one project. Personal API tokens require project:read and project access. Service account bearers require build:read and an exact viewer grant on the resolved project.
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Tags projects
// @Produce json
// @Param id path string true "Project ID"
// @Success 200 {object} api.ProjectEnvelope
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /projects/{id} [get]
func (h *ProjectHandler) GetProject(w http.ResponseWriter, r *http.Request) {
	if !requireAPITokenScope(w, r, domain.APITokenScopeProjectRead) {
		return
	}
	selector := strings.TrimSpace(chi.URLParam(r, "id"))
	project, err := h.resolveProjectSelector(r.Context(), selector)
	if err != nil {
		h.writeProjectError(w, err)
		return
	}
	if !authorizeProject(w, r, h.authMode, h.projectRoles, project.ID, auth.CanReadProject, "project membership is required") {
		return
	}
	auth.RecordMachineCredentialUse(r.Context())
	writeDataJSON(w, http.StatusOK, toProjectResponse(project))
}

// UpdateProject godoc
// @Summary Update project
// @Description Updates project metadata.
// @Tags projects
// @Accept json
// @Produce json
// @Param id path string true "Project ID"
// @Param request body api.UpdateProjectRequest true "Project update request"
// @Success 200 {object} api.ProjectEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /projects/{id} [patch]
func (h *ProjectHandler) UpdateProject(w http.ResponseWriter, r *http.Request) {
	if !requireInteractiveAuthorization(w, r, "this operation requires interactive authorization") {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if !authorizeProject(w, r, h.authMode, h.projectRoles, id, auth.CanUpdateProject, "project owner is required") {
		return
	}
	var req api.UpdateProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}

	updated, err := h.projects.UpdateProject(r.Context(), id, service.UpdateProjectInput{
		Name:        req.Name,
		Slug:        req.Slug,
		Description: service.OptionalStringPatch{Set: req.Description.Set, Value: req.Description.Value},
		IsPublic:    req.IsPublic,
		AuditActor:  requestAuditActor(w, r, normalizedAuthMode(h.authMode)),
	})
	if err != nil {
		h.writeProjectError(w, err)
		return
	}

	writeDataJSON(w, http.StatusOK, toProjectResponse(updated))
}

// DeleteProject godoc
// @Summary Delete project
// @Description Deletes a project when it has no jobs.
// @Tags projects
// @Param id path string true "Project ID"
// @Success 204
// @Failure 404 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /projects/{id} [delete]
func (h *ProjectHandler) DeleteProject(w http.ResponseWriter, r *http.Request) {
	if !authorizeGlobalAdmin(w, r, h.authMode, "global admin is required") {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if err := h.projects.DeleteProjectAudited(r.Context(), id, requestAuditActor(w, r, normalizedAuthMode(h.authMode))); err != nil {
		h.writeProjectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListProjectJobs godoc
// @Summary List project jobs
// @Description Lists jobs for one project. Personal API tokens require project:read and receive saved-job metadata only.
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Tags projects
// @Produce json
// @Param id path string true "Project ID"
// @Success 200 {object} api.JobListEnvelope
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /projects/{id}/jobs [get]
func (h *ProjectHandler) ListProjectJobs(w http.ResponseWriter, r *http.Request) {
	if !requireAPITokenScope(w, r, domain.APITokenScopeProjectRead) {
		return
	}
	project, err := h.resolveProjectSelector(r.Context(), strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		h.writeProjectError(w, err)
		return
	}
	if !authorizeProject(w, r, h.authMode, h.projectRoles, project.ID, auth.CanReadProjectResources, "project membership is required") {
		return
	}
	jobs, err := h.jobs.ListJobsByProject(r.Context(), project.ID)
	if err != nil {
		h.writeProjectError(w, err)
		return
	}
	if writePATJobList(w, r, jobs) {
		return
	}

	responses, err := jobResponsesWithRegisteredRepositories(r.Context(), h.jobs, jobs)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	writeDataJSON(w, http.StatusOK, api.JobListResponse{Jobs: responses})
}

func (h *ProjectHandler) resolveProjectSelector(ctx context.Context, selector string) (domain.Project, error) {
	trimmedSelector := strings.TrimSpace(selector)
	if _, err := uuid.Parse(trimmedSelector); err == nil {
		project, projectErr := h.projects.GetProject(ctx, trimmedSelector)
		if projectErr == nil {
			return project, nil
		}
		if !errors.Is(projectErr, repository.ErrProjectNotFound) {
			return domain.Project{}, projectErr
		}
	}
	return h.projects.GetProjectBySlug(ctx, trimmedSelector)
}

func (h *ProjectHandler) filterProjectsForRead(ctx context.Context, projects []domain.Project) ([]domain.Project, error) {
	if normalizedAuthMode(h.authMode) == auth.ModeDisabled {
		return projects, nil
	}
	projectIDs := make([]string, 0, len(projects))
	for _, project := range projects {
		projectIDs = append(projectIDs, project.ID)
	}
	allowedProjects, err := allowedProjectsForUser(ctx, h.authMode, h.projectRoles, projectIDs, domain.ProjectMemberRoleViewer)
	if err != nil {
		return nil, err
	}
	filtered := make([]domain.Project, 0, len(projects))
	for _, project := range projects {
		if _, ok := allowedProjects[project.ID]; ok {
			filtered = append(filtered, project)
		}
	}
	return filtered, nil
}

func (h *ProjectHandler) writeProjectError(w http.ResponseWriter, err error) {
	if errors.Is(err, repository.ErrProjectNotFound) {
		writeErrorJSON(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if errors.Is(err, repository.ErrProjectHasJobs) ||
		errors.Is(err, repository.ErrProjectSlugConflict) ||
		errors.Is(err, service.ErrDefaultProjectDeleteForbidden) {
		writeErrorJSON(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if errors.Is(err, service.ErrProjectIDRequired) ||
		errors.Is(err, service.ErrProjectNameRequired) ||
		errors.Is(err, service.ErrProjectSlugRequired) ||
		errors.Is(err, service.ErrProjectSlugInvalid) {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
}

func toProjectResponse(project domain.Project) api.ProjectResponse {
	return api.ProjectResponse{
		ID:          project.ID,
		Name:        project.Name,
		Slug:        project.Slug,
		Description: project.Description,
		IsPublic:    project.IsPublic,
		CreatedAt:   project.CreatedAt.Format(time.RFC3339),
		UpdatedAt:   project.UpdatedAt.Format(time.RFC3339),
	}
}

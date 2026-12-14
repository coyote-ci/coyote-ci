package handler

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type DirectoryHandler struct {
	admin  *service.DirectoryAdministration
	origin string
}

func NewDirectoryHandler(admin *service.DirectoryAdministration, redirectURL string) *DirectoryHandler {
	return &DirectoryHandler{admin: admin, origin: oidcRequestOrigin(redirectURL)}
}

func (handler *DirectoryHandler) RequireAdministrator(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		principal, err := auth.PrincipalFromContext(r.Context())
		if err != nil {
			writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if !principal.IsNativeOIDCSession() || !principal.IsGlobalAdmin() {
			writeErrorJSON(w, http.StatusForbidden, "forbidden", "an OIDC administrator session is required")
			return
		}
		if r.Method != http.MethodGet && !sameOrigin(r, handler.origin) {
			writeErrorJSON(w, http.StatusForbidden, "forbidden", "same-origin request required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type DirectoryMappingResponse struct {
	ID        string                   `json:"id"`
	ProjectID string                   `json:"project_id"`
	GroupID   string                   `json:"group_id"`
	Role      domain.ProjectMemberRole `json:"role"`
	Revision  int64                    `json:"revision"`
}

type DirectoryMappingEnvelope struct {
	Data DirectoryMappingResponse `json:"data"`
}

type DirectoryMappingsResponse struct {
	Enabled   bool                       `json:"enabled"`
	Mappings  []DirectoryMappingResponse `json:"mappings"`
	NextAfter string                     `json:"next_after,omitempty"`
}

type CreateDirectoryMappingRequest struct {
	ProjectID string                   `json:"project_id"`
	GroupID   string                   `json:"group_id"`
	Role      domain.ProjectMemberRole `json:"role" enums:"viewer,maintainer"`
}

type UpdateDirectoryMappingRequest struct {
	Role     domain.ProjectMemberRole `json:"role" enums:"viewer,maintainer"`
	Revision int64                    `json:"revision" minimum:"1"`
}

type DirectoryStatusResponse struct {
	State         string     `json:"state" enums:"disabled,ineligible,unconfirmed,invalidated,expired,stale,fresh"`
	ObservedAt    *time.Time `json:"observed_at,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	InProgress    bool       `json:"in_progress"`
}

type DirectoryProvenanceResponse struct {
	Enabled       bool                     `json:"enabled"`
	ManualRole    domain.ProjectMemberRole `json:"manual_role,omitempty"`
	DirectoryRole domain.ProjectMemberRole `json:"directory_role,omitempty"`
}

// @Summary List directory mappings in the active registration
// @Tags directory
// @Produce json
// @Param after query string false "Pagination cursor (next_after from the previous page)"
// @Success 200 {object} DirectoryMappingsResponse
// @Failure 400,401,403,500 {object} api.ErrorResponse
// @Router /admin/directory/mappings [get]
func (handler *DirectoryHandler) List(w http.ResponseWriter, r *http.Request) {
	after := r.URL.Query().Get("after")
	if after == "" {
		after = uuid.Nil.String()
	}
	id, ok := parseDirectoryID(w, after)
	if !ok {
		return
	}
	mappings, next, err := handler.admin.List(r.Context(), id)
	if !writeDirectoryError(w, err) {
		return
	}
	result := DirectoryMappingsResponse{Enabled: handler.admin.Enabled(), Mappings: make([]DirectoryMappingResponse, 0, len(mappings)), NextAfter: next}
	for _, mapping := range mappings {
		result.Mappings = append(result.Mappings, directoryMappingResponse(mapping))
	}
	writeJSON(w, http.StatusOK, result)
}

// @Summary Create a directory mapping
// @Description Requires an active native OIDC administrator session and a same-origin request.
// @Tags directory
// @Accept json
// @Produce json
// @Param request body CreateDirectoryMappingRequest true "Mapping with an immutable group ID"
// @Success 201 {object} DirectoryMappingEnvelope
// @Failure 400,401,403,404,409,500,503 {object} api.ErrorResponse
// @Router /admin/directory/mappings [post]
func (handler *DirectoryHandler) Create(w http.ResponseWriter, r *http.Request) {
	input, ok := decodeStrictJSONRequest[CreateDirectoryMappingRequest](w, r)
	if !ok {
		return
	}
	projectID, valid := parseDirectoryID(w, input.ProjectID)
	if !valid {
		return
	}
	mapping, err := handler.admin.Create(r.Context(), projectID, input.GroupID, input.Role, directoryActor(r))
	if writeDirectoryError(w, err) {
		writeDataJSON(w, http.StatusCreated, directoryMappingResponse(mapping))
	}
}

// @Summary Change a directory mapping role
// @Description Requires a same-origin administrator request and the current mapping revision.
// @Tags directory
// @Accept json
// @Produce json
// @Param id path string true "Mapping ID"
// @Param request body UpdateDirectoryMappingRequest true "Role and expected revision"
// @Success 200 {object} DirectoryMappingEnvelope
// @Failure 400,401,403,409,500,503 {object} api.ErrorResponse
// @Router /admin/directory/mappings/{id} [patch]
func (handler *DirectoryHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, ok := parseDirectoryID(w, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	input, valid := decodeStrictJSONRequest[UpdateDirectoryMappingRequest](w, r)
	if !valid {
		return
	}
	mapping, err := handler.admin.Update(r.Context(), id, input.Revision, input.Role, directoryActor(r))
	if writeDirectoryError(w, err) {
		writeDataJSON(w, http.StatusOK, directoryMappingResponse(mapping))
	}
}

// @Summary Delete a directory mapping
// @Description Requires a same-origin administrator request and the current mapping revision.
// @Tags directory
// @Param id path string true "Mapping ID"
// @Param revision query int true "Expected revision"
// @Success 204
// @Failure 400,401,403,409,500,503 {object} api.ErrorResponse
// @Router /admin/directory/mappings/{id} [delete]
func (handler *DirectoryHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, ok := parseDirectoryID(w, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	revision, parseErr := strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
	if parseErr != nil {
		writeDirectoryError(w, service.ErrInvalidDirectoryMapping)
		return
	}
	if writeDirectoryError(w, handler.admin.Delete(r.Context(), id, revision, directoryActor(r))) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary Inspect freshness for a mapping and a single principal
// @Tags directory
// @Produce json
// @Param id path string true "Mapping ID"
// @Param principal_id query string true "Local principal ID"
// @Success 200 {object} DirectoryStatusResponse
// @Failure 400,401,403,404,500 {object} api.ErrorResponse
// @Router /admin/directory/mappings/{id}/status [get]
func (handler *DirectoryHandler) Status(w http.ResponseWriter, r *http.Request) {
	id, ok := parseDirectoryID(w, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	principalID, valid := parseDirectoryID(w, r.URL.Query().Get("principal_id"))
	if !valid {
		return
	}
	status, err := handler.admin.Status(r.Context(), id, principalID)
	if writeDirectoryError(w, err) {
		writeJSON(w, http.StatusOK, DirectoryStatusResponse{State: status.State, ObservedAt: status.ObservedAt, ExpiresAt: status.ExpiresAt,
			NextAttemptAt: status.NextAttemptAt, InProgress: status.InProgress})
	}
}

// @Summary Inspect manual and native OIDC directory project roles
// @Description Reports the independent grants, not global administrator access or public visibility.
// @Tags directory
// @Produce json
// @Param project_id query string true "Project ID"
// @Param principal_id query string true "Local principal ID"
// @Success 200 {object} DirectoryProvenanceResponse
// @Failure 400,401,403,500 {object} api.ErrorResponse
// @Router /admin/directory/provenance [get]
func (handler *DirectoryHandler) Provenance(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseDirectoryID(w, r.URL.Query().Get("project_id"))
	if !ok {
		return
	}
	principalID, valid := parseDirectoryID(w, r.URL.Query().Get("principal_id"))
	if !valid {
		return
	}
	manual, directory, err := handler.admin.Provenance(r.Context(), projectID, principalID)
	if writeDirectoryError(w, err) {
		writeJSON(w, http.StatusOK, DirectoryProvenanceResponse{Enabled: handler.admin.Enabled(), ManualRole: manual, DirectoryRole: directory})
	}
}

func directoryMappingResponse(mapping domain.DirectoryMapping) DirectoryMappingResponse {
	return DirectoryMappingResponse{ID: mapping.ID, ProjectID: mapping.ProjectID, GroupID: mapping.GroupID, Role: mapping.Role, Revision: mapping.Revision}
}

func directoryActor(r *http.Request) domain.AuditActor {
	principal, _ := auth.PrincipalFromContext(r.Context())
	return domain.HumanAuditActor(principal.ID, domain.AuditOriginOIDC, domain.AuditRequestID(r.Context()))
}

func parseDirectoryID(w http.ResponseWriter, value string) (string, bool) {
	id, err := uuid.Parse(value)
	if err != nil || id.String() != value {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "expected a canonical UUID")
		return "", false
	}
	return value, true
}

func writeDirectoryError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, service.ErrInvalidDirectoryMapping):
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid mapping role, group ID, or revision")
	case errors.Is(err, repository.ErrDirectoryMappingConflict):
		writeErrorJSON(w, http.StatusConflict, "mapping_conflict", "directory mapping already exists")
	case errors.Is(err, repository.ErrDirectoryMappingRevision):
		writeErrorJSON(w, http.StatusConflict, "mapping_conflict", "directory mapping does not exist at the expected revision")
	case errors.Is(err, repository.ErrDirectoryMappingNotFound), errors.Is(err, repository.ErrProjectNotFound):
		writeErrorJSON(w, http.StatusNotFound, "not_found", "mapping or project not found")
	case errors.Is(err, service.ErrDirectoryDisabled):
		writeErrorJSON(w, http.StatusServiceUnavailable, "directory_disabled", "directory integration is disabled")
	default:
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "directory operation failed")
	}
	return false
}

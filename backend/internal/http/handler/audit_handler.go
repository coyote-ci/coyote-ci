package handler

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type AuditHandler struct {
	audit *service.AuditService
	mode  auth.Mode
}

func NewAuditHandler(audit *service.AuditService, mode auth.Mode) *AuditHandler {
	return &AuditHandler{audit: audit, mode: mode}
}

// ListSystem godoc
// @Summary List system audit events
// @Description Requires an interactive human global administrator. Bearer credentials are not accepted.
// @Tags audit
// @Produce json
// @Param from query string false "Inclusive RFC3339 start time"
// @Param until query string false "Exclusive RFC3339 end time"
// @Param operation query string false "Exact operation"
// @Param outcome query string false "Exact outcome"
// @Param actor_id query string false "Actor principal UUID"
// @Param target_id query string false "Resource UUID"
// @Param limit query int false "Page size, 1 to 100 (default 50)"
// @Param cursor query string false "Opaque continuation with unchanged filters"
// @Success 200 {object} api.SystemAuditEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Failure 503 {object} api.ErrorResponse
// @Router /admin/audit-events [get]
func (h *AuditHandler) ListSystem(w http.ResponseWriter, r *http.Request) {
	principal, origin, ok := h.interactive(w, r)
	if !ok {
		return
	}
	options, err := parseAuditListOptions(r.URL.RawQuery)
	if err != nil {
		writeAuditReadError(w, err)
		return
	}
	page, err := h.audit.ListSystem(r.Context(), principal, origin, options)
	if err != nil {
		writeAuditReadError(w, err)
		return
	}
	response := api.SystemAuditPageResponse{Events: make([]api.SystemAuditEventResponse, 0, len(page.Records)), NextCursor: page.NextCursor}
	for _, row := range page.Records {
		response.Events = append(response.Events, api.SystemAuditEventResponse{ID: row.ID, OccurredAt: row.OccurredAt,
			ProjectID: row.ProjectID, Operation: row.Operation, Target: auditTargetResponse(row.Target),
			Actor: api.AuditActorResponse{Kind: row.Actor.Kind, Origin: row.Actor.Origin, PrincipalID: row.Actor.PrincipalID,
				CredentialID: row.Actor.CredentialID}, RequestID: row.Actor.RequestID,
			Outcome: row.Outcome, Audience: row.Audience, Metadata: row.Metadata})
	}
	writeDataJSON(w, http.StatusOK, response)
}

// ListProject godoc
// @Summary List project audit events
// @Description Requires interactive human project ownership or global administration. Deleted projects are not available here.
// @Tags audit
// @Produce json
// @Param id path string true "Project UUID"
// @Param from query string false "Inclusive RFC3339 start time"
// @Param until query string false "Exclusive RFC3339 end time"
// @Param operation query string false "Exact operation"
// @Param outcome query string false "Exact outcome"
// @Param actor_id query string false "Actor principal UUID"
// @Param target_id query string false "Resource UUID"
// @Param limit query int false "Page size, 1 to 100 (default 50)"
// @Param cursor query string false "Opaque continuation with unchanged filters"
// @Success 200 {object} api.ProjectAuditEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Failure 503 {object} api.ErrorResponse
// @Router /projects/{id}/audit-events [get]
func (h *AuditHandler) ListProject(w http.ResponseWriter, r *http.Request) {
	principal, origin, ok := h.interactive(w, r)
	if !ok {
		return
	}
	options, err := parseAuditListOptions(r.URL.RawQuery)
	if err != nil {
		writeAuditReadError(w, err)
		return
	}
	page, err := h.audit.ListProject(r.Context(), principal, origin, chi.URLParam(r, "id"), options)
	if err != nil {
		writeAuditReadError(w, err)
		return
	}
	response := api.ProjectAuditPageResponse{Events: make([]api.ProjectAuditEventResponse, 0, len(page.Records)), NextCursor: page.NextCursor}
	for _, row := range page.Records {
		event := api.ProjectAuditEventResponse{ID: row.ID, OccurredAt: row.OccurredAt, ProjectID: row.ProjectID,
			Operation: row.Operation, Target: auditTargetResponse(row.Target), ActorPrincipalID: row.ActorPrincipalID}
		if row.Membership != (domain.MembershipAuditMetadata{}) {
			event.Membership = &row.Membership
		}
		if row.ProjectUpdate != (domain.ProjectUpdateAuditMetadata{}) {
			event.ProjectUpdate = &row.ProjectUpdate
		}
		response.Events = append(response.Events, event)
	}
	writeDataJSON(w, http.StatusOK, response)
}

func (h *AuditHandler) interactive(w http.ResponseWriter, r *http.Request) (authorization.Principal, domain.AuditOrigin, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if h.mode == auth.ModeDisabled || hasBearerIdentity(r.Context()) {
		writeAuditReadError(w, authorization.ErrForbidden)
		return authorization.Principal{}, "", false
	}
	principal, err := auth.PrincipalFromContext(r.Context())
	if err != nil {
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return authorization.Principal{}, "", false
	}
	method, _ := auth.CurrentAuthMethod(r.Context())
	origin := interactiveAuditOrigin(method)
	if origin == "" || principal.Kind != authorization.PrincipalKindHuman || h.audit == nil {
		writeAuditReadError(w, authorization.ErrForbidden)
		return authorization.Principal{}, "", false
	}
	return principal, origin, true
}

func parseAuditListOptions(raw string) (service.AuditListOptions, error) {
	options := service.AuditListOptions{}
	if len(raw) > 4096 {
		return options, service.ErrInvalidAuditQuery
	}
	query, err := url.ParseQuery(raw)
	if err != nil {
		return options, service.ErrInvalidAuditQuery
	}
	for key, values := range query {
		if len(values) != 1 || values[0] == "" {
			return options, service.ErrInvalidAuditQuery
		}
		value := values[0]
		switch key {
		case "from":
			options.Filters.From, err = time.Parse(time.RFC3339Nano, value)
		case "until":
			options.Filters.Until, err = time.Parse(time.RFC3339Nano, value)
		case "limit":
			options.Limit, err = strconv.Atoi(value)
			if options.Limit < 1 {
				err = service.ErrInvalidAuditQuery
			}
		case "operation":
			options.Filters.Operation = domain.AuditOperation(value)
		case "outcome":
			options.Filters.Outcome = value
		case "actor_id":
			options.Filters.ActorID = value
		case "target_id":
			options.Filters.TargetID = value
		case "cursor":
			options.Cursor = value
		default:
			err = service.ErrInvalidAuditQuery
		}
		if err != nil {
			return options, service.ErrInvalidAuditQuery
		}
	}
	return options, nil
}

func auditTargetResponse(target domain.AuditTarget) api.AuditTargetResponse {
	return api.AuditTargetResponse{Kind: target.Kind, ID: target.ID, PrincipalID: target.PrincipalID}
}

func writeAuditReadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, authorization.ErrForbidden):
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "audit read access denied")
	case errors.Is(err, service.ErrInvalidAuditQuery):
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid audit query")
	case errors.Is(err, repository.ErrProjectNotFound):
		writeErrorJSON(w, http.StatusNotFound, "not_found", "project not found")
	case errors.Is(err, service.ErrAuditReadsUnavailable):
		writeErrorJSON(w, http.StatusServiceUnavailable, "audit_reads_unavailable", "audit reads unavailable")
	default:
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}

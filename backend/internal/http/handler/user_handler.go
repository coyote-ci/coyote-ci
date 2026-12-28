package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type UserHandler struct {
	localRecoveryLogin bool
	users              *service.UserService
	memberships        *service.ProjectMembershipService
	authMode           auth.Mode
	publicOrigin       string
	oidcLogin          *auth.OIDCLoginFlow
}

func NewUserHandler(users *service.UserService, authMode auth.Mode) *UserHandler {
	return &UserHandler{users: users, authMode: authMode}
}

func (h *UserHandler) WithAdministration(memberships *service.ProjectMembershipService, publicURL string) *UserHandler {
	h.memberships = memberships
	h.publicOrigin = browserPublicOrigin(publicURL)
	return h
}

func (h *UserHandler) WithLocalRecoveryLogin() {
	h.localRecoveryLogin = true
}

func (h *UserHandler) WithOIDCLogin(flow *auth.OIDCLoginFlow) *UserHandler {
	h.oidcLogin = flow
	return h
}

// ListUsers godoc
// @Summary List users
// @Description Lists Coyote users. Local recovery sessions may inspect human profiles but not project memberships or persistent credentials.
// @Tags users
// @Produce json
// @Param status query string false "Human principal status" Enums(active, inactive)
// @Success 200 {object} api.UserListEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /users [get]
func (h *UserHandler) ListUsers(w http.ResponseWriter, r *http.Request) {
	if !h.canManageUsers(r) {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "global admin is required")
		return
	}

	var status domain.PrincipalStatus
	if values, supplied := r.URL.Query()["status"]; supplied {
		if len(values) != 1 || (values[0] != string(domain.PrincipalStatusActive) && values[0] != string(domain.PrincipalStatusInactive)) {
			writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "status must be active or inactive")
			return
		}
		status = domain.PrincipalStatus(values[0])
	}
	users, err := h.users.ListUsers(r.Context())
	if err != nil {
		h.writeUserError(w, err)
		return
	}
	responses := make([]api.UserResponse, 0, len(users))
	for _, user := range users {
		if status == "" || user.PrincipalStatus == status {
			responses = append(responses, toUserResponse(user))
		}
	}
	writeDataJSON(w, http.StatusOK, api.UserListResponse{Users: responses})
}

// CreateUser godoc
// @Summary Create user
// @Description Creates a user without storing credentials. Local recovery may only create a separate human global administrator and requires an exact same-origin browser request.
// @Tags users
// @Accept json
// @Produce json
// @Param request body api.CreateUserRequest true "User create request"
// @Success 201 {object} api.UserEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /users [post]
func (h *UserHandler) CreateUser(w http.ResponseWriter, r *http.Request) {
	if !h.canManageUsers(r) {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "global admin is required")
		return
	}
	if rejectCrossOriginMutation(w, r, h.publicOrigin) {
		return
	}

	req, ok := decodeStrictJSONRequest[api.CreateUserRequest](w, r)
	if !ok {
		return
	}
	user, err := h.users.CreateUser(r.Context(), service.CreateUserInput{
		Email:       req.Email,
		DisplayName: req.DisplayName,
		GlobalRole:  req.GlobalRole,
		AuditActor:  h.administratorAuditActor(w, r),
	})
	if err != nil {
		h.writeUserError(w, err)
		return
	}
	writeDataJSON(w, http.StatusCreated, toUserResponse(user))
}

// GetUser godoc
// @Summary Get user
// @Description Returns one user.
// @Tags users
// @Produce json
// @Param id path string true "User ID"
// @Success 200 {object} api.UserEnvelope
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /users/{id} [get]
func (h *UserHandler) GetUser(w http.ResponseWriter, r *http.Request) {
	if !h.canManageUsers(r) {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "global admin is required")
		return
	}

	user, err := h.users.GetUser(r.Context(), strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		h.writeUserError(w, err)
		return
	}
	writeDataJSON(w, http.StatusOK, toUserResponse(user))
}

// UpdateUser godoc
// @Summary Update user
// @Description Updates display name and global role. The provisioning email cannot be changed. Local recovery can repair a separate human administrator or promote a human to global administrator, with exact same-origin evidence. The local recovery principal cannot be changed through this operation.
// @Tags users
// @Accept json
// @Produce json
// @Param id path string true "User ID"
// @Param request body api.UpdateUserRequest true "User update request"
// @Success 200 {object} api.UserEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse "Last active human administrator"
// @Failure 500 {object} api.ErrorResponse
// @Router /users/{id} [patch]
func (h *UserHandler) UpdateUser(w http.ResponseWriter, r *http.Request) {
	if !h.canManageUsers(r) {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "global admin is required")
		return
	}
	if rejectCrossOriginMutation(w, r, h.publicOrigin) {
		return
	}

	req, ok := decodeStrictJSONRequest[api.UpdateUserRequest](w, r)
	if !ok {
		return
	}
	user, err := h.users.UpdateUser(r.Context(), strings.TrimSpace(chi.URLParam(r, "id")), service.UpdateUserInput{
		DisplayName: service.OptionalStringPatch{Set: req.DisplayName.Set, Value: req.DisplayName.Value},
		GlobalRole:  req.GlobalRole,
		AuditActor:  h.administratorAuditActor(w, r),
	})
	if err != nil {
		h.writeUserError(w, err)
		return
	}
	writeDataJSON(w, http.StatusOK, toUserResponse(user))
}

// @Summary Disable a human user
// @Description Disables access and revokes personal credentials without deleting the user. Requires an authenticated human administrator and a same-origin browser request. Local recovery is limited to eligible separate human global administrators.
// @Tags users
// @Produce json
// @Param id path string true "User ID"
// @Success 200 {object} api.UserEnvelope
// @Failure 400,401,403,404,409,500 {object} api.ErrorResponse
// @Router /users/{id}/disable [post]
func (h *UserHandler) DisableUser(w http.ResponseWriter, r *http.Request) {
	h.setHumanStatus(w, r, domain.PrincipalStatusInactive)
}

// @Summary Reactivate a human user
// @Description Restores access without restoring revoked credentials or previous sessions. Requires an authenticated human administrator and a same-origin browser request. Local recovery is limited to eligible separate human global administrators.
// @Tags users
// @Produce json
// @Param id path string true "User ID"
// @Success 200 {object} api.UserEnvelope
// @Failure 400,401,403,404,500 {object} api.ErrorResponse
// @Router /users/{id}/reactivate [post]
func (h *UserHandler) ReactivateUser(w http.ResponseWriter, r *http.Request) {
	h.setHumanStatus(w, r, domain.PrincipalStatusActive)
}

func (h *UserHandler) setHumanStatus(w http.ResponseWriter, r *http.Request, status domain.PrincipalStatus) {
	if !h.requireHumanAdministrator(w, r) || rejectCrossOriginMutation(w, r, h.publicOrigin) {
		return
	}
	if r.Body != nil {
		var body [1]byte
		if _, readErr := io.ReadFull(r.Body, body[:]); readErr != io.EOF {
			writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "request body is not supported")
			return
		}
	}
	user, err := h.users.SetHumanStatus(r.Context(), chi.URLParam(r, "id"), status, *h.administratorAuditActor(w, r))
	if err != nil {
		h.writeUserError(w, err)
		return
	}
	writeDataJSON(w, http.StatusOK, toUserResponse(user))
}

// @Summary List a human user's retained project memberships
// @Tags users
// @Produce json
// @Param id path string true "User ID"
// @Success 200 {object} api.ProjectMembershipListEnvelope
// @Failure 401,403,404,500 {object} api.ErrorResponse
// @Router /users/{id}/memberships [get]
func (h *UserHandler) ListMemberships(w http.ResponseWriter, r *http.Request) {
	if !h.requireHumanAdministrator(w, r) {
		return
	}
	user, err := h.users.GetUser(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeUserError(w, err)
		return
	}
	members, err := h.memberships.ListProjectMembershipsByPrincipal(r.Context(), user.PrincipalID)
	if err != nil {
		h.writeUserError(w, err)
		return
	}
	responses := make([]api.ProjectMembershipResponse, 0, len(members))
	for _, member := range members {
		responses = append(responses, toProjectMembershipResponse(member))
	}
	writeDataJSON(w, http.StatusOK, api.ProjectMembershipListResponse{Members: responses})
}

func (h *UserHandler) requireHumanAdministrator(w http.ResponseWriter, r *http.Request) bool {
	principal, principalErr := auth.PrincipalFromContext(r.Context())
	if h.authMode == auth.ModeDisabled || hasBearerIdentity(r.Context()) {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "active human administrator required")
		return false
	}
	if principalErr != nil || uuid.Validate(principal.ID) != nil {
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return false
	}
	method, _ := auth.CurrentAuthMethod(r.Context())
	if !principal.IsGlobalAdmin() || (method != auth.MethodOIDC && method != auth.MethodHeader && method != auth.MethodLocalRecovery) {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "active human administrator required")
		return false
	}
	if method == auth.MethodLocalRecovery && r.Method != http.MethodGet && !exactRecoveryOrigin(r, h.publicOrigin) {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "same-origin recovery request required")
		return false
	}
	return true
}

// GetMe godoc
// @Summary Get current user
// @Description Returns the resolved request identity, or a synthetic disabled-mode user. Valid personal API tokens need no resource scope for this diagnostic. Local recovery sessions report auth_method local_recovery, distinct from native oidc sessions. Recovery credential metadata is not returned.
// @Tags users
// @Produce json
// @Success 200 {object} api.MeEnvelope
// @Failure 401 {object} api.ErrorResponse
// @Router /me [get]
func (h *UserHandler) GetMe(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.CurrentUser(r.Context())
	if !ok {
		user = auth.DisabledModeUser()
	}
	authMethod := ""
	if method, ok := auth.CurrentAuthMethod(r.Context()); ok {
		authMethod = string(method)
	}
	writeDataJSON(w, http.StatusOK, api.MeResponse{AuthMode: string(h.authMode), AuthMethod: authMethod, EmailVerified: nil, User: toUserResponse(user)})
}

// @Summary Get public browser authentication configuration
// @Tags auth
// @Produce json
// @Success 200 {object} api.AuthConfigEnvelope
// @Failure 503 {object} api.ErrorResponse
// @Router /auth/config [get]
func (h *UserHandler) GetAuthConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	response := api.AuthConfigResponse{AuthMode: string(h.authMode)}
	recoveryLogin := h.localRecoveryLogin
	if lifecycle, managed := service.NativeAuthLifecycleFromContext(r.Context()); managed {
		recoveryLogin = lifecycle.Allows(domain.InstallationIntentRecovery)
		if !recoveryLogin && !lifecycle.Allows(domain.InstallationIntentNormal) {
			if lifecycle.State == domain.InstallationUnclassified || lifecycle.State == domain.InstallationCommissioned {
				writeDataJSON(w, http.StatusOK, response)
			} else {
				writeErrorJSON(w, http.StatusServiceUnavailable, "unavailable", "authentication configuration unavailable")
			}
			return
		}
	}
	if recoveryLogin {
		url := localRecoveryLoginPath
		response.LoginURL = &url
		writeDataJSON(w, http.StatusOK, response)
		return
	}
	if h.authMode == auth.ModeOIDC {
		url := "/auth/login"
		response.LoginURL = &url
		if h.oidcLogin != nil {
			snapshot, err := h.oidcLogin.Snapshot(r.Context())
			if err != nil {
				writeErrorJSON(w, http.StatusServiceUnavailable, "unavailable", "authentication configuration unavailable")
				return
			}
			for _, provider := range snapshot.Providers() {
				response.Providers = append(response.Providers, api.AuthProvider{ID: provider.ID, Label: provider.Label, LoginURL: provider.LoginURL})
			}
		}
	}
	writeDataJSON(w, http.StatusOK, response)
}

func (h *UserHandler) canManageUsers(r *http.Request) bool {
	if hasBearerIdentity(r.Context()) {
		return false
	}
	principal, _ := auth.PrincipalFromContext(r.Context())
	return auth.CanManageUsers(h.authMode, principal)
}

func (h *UserHandler) administratorAuditActor(w http.ResponseWriter, r *http.Request) *domain.AuditActor {
	actor := requestAuditActor(w, r, h.authMode)
	return &actor
}

func requestAuditActor(w http.ResponseWriter, r *http.Request, mode auth.Mode) domain.AuditActor {
	requestID := middleware.GetReqID(r.Context())
	w.Header().Set("X-Request-ID", requestID)
	if mode == auth.ModeDisabled {
		return domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: requestID}
	}
	principal, _ := auth.PrincipalFromContext(r.Context())
	method, _ := auth.CurrentAuthMethod(r.Context())
	if method == auth.MethodAPIToken {
		credential, found := auth.CurrentCredential(r.Context())
		if found && credential.Kind == auth.CredentialHumanPAT && principal.APIToken != nil && principal.APIToken.ID == credential.ID {
			actor := domain.HumanAuditActor(principal.ID, domain.AuditOriginHumanPAT, requestID)
			actor.CredentialID = credential.ID
			return actor
		}
	}
	return domain.HumanAuditActor(principal.ID, interactiveAuditOrigin(method), requestID)
}

func requestAuditContext(w http.ResponseWriter, r *http.Request, mode auth.Mode) context.Context {
	return domain.WithAuditActor(r.Context(), requestAuditActor(w, r, normalizedAuthMode(mode)))
}

func interactiveAuditOrigin(method auth.Method) domain.AuditOrigin {
	switch method {
	case auth.MethodOIDC:
		return domain.AuditOriginOIDC
	case auth.MethodLocalRecovery:
		return domain.AuditOriginLocalRecovery
	case auth.MethodHeader:
		return domain.AuditOriginTrustedHeader
	}
	return ""
}

func (h *UserHandler) writeUserError(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrLocalRecoveryState) {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "recovery session is not permitted on this operation")
		return
	}
	if errors.Is(err, repository.ErrRecoveryAdministratorProtected) {
		writeErrorJSON(w, http.StatusConflict, "conflict", "The designated recovery administrator cannot be demoted or disabled.")
		return
	}
	if errors.Is(err, repository.ErrLastActiveHumanAdministrator) {
		writeErrorJSON(w, http.StatusConflict, "conflict", "Promote another active human administrator before removing this one.")
		return
	}
	if errors.Is(err, repository.ErrUserNotFound) {
		writeErrorJSON(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if errors.Is(err, repository.ErrUserEmailConflict) {
		writeErrorJSON(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if errors.Is(err, service.ErrUserEmailRequired) || errors.Is(err, service.ErrUserGlobalRoleInvalid) {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
}

func toUserResponse(user domain.User) api.UserResponse {
	return api.UserResponse{
		ID:          user.ID,
		Email:       user.Email,
		DisplayName: user.DisplayName,
		GlobalRole:  string(user.GlobalRole),
		Status:      string(user.PrincipalStatus),
		CreatedAt:   formatUserTime(user.CreatedAt),
		UpdatedAt:   formatUserTime(user.UpdatedAt),
	}
}

func formatUserTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.Format(time.RFC3339)
}

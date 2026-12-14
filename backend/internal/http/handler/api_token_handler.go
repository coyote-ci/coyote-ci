package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type APITokenHandler struct {
	tokens       *service.APITokenService
	publicOrigin string
}

func NewAPITokenHandler(tokens *service.APITokenService) *APITokenHandler {
	return &APITokenHandler{tokens: tokens}
}

func (h *APITokenHandler) WithPublicOrigin(publicURL string) *APITokenHandler {
	h.publicOrigin = browserPublicOrigin(publicURL)
	return h
}

func browserPublicOrigin(publicURL string) string {
	if parsed, parseErr := url.Parse(publicURL); parseErr == nil && parsed.User == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https") {
		host := parsed.Host
		if (parsed.Scheme == "https" && parsed.Port() == "443") || (parsed.Scheme == "http" && parsed.Port() == "80") {
			host = parsed.Hostname()
			if strings.HasPrefix(parsed.Host, "[") {
				host = "[" + host + "]"
			}
		}
		return parsed.Scheme + "://" + host
	}
	return ""
}

// ListMyTokens godoc
// @Summary List my API tokens
// @Description Lists API token metadata for the interactive user. Bearer credentials cannot manage personal API tokens.
// @Tags users
// @Produce json
// @Success 200 {object} api.APITokenListEnvelope
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /me/tokens [get]
func (h *APITokenHandler) ListMyTokens(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.CurrentUser(r.Context())
	if !ok {
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if rejectAPITokenManagement(w, r) {
		return
	}
	tokens, err := h.tokens.ListAPITokens(r.Context(), user.ID)
	if err != nil {
		h.writeAPITokenError(w, err)
		return
	}
	responses := make([]api.APITokenResponse, 0, len(tokens))
	for _, token := range tokens {
		responses = append(responses, toAPITokenResponse(token))
	}
	writeDataJSON(w, http.StatusOK, api.APITokenListResponse{Tokens: responses})
}

// CreateMyToken godoc
// @Summary Create my API token
// @Description Creates a user-owned API token with an explicit nonempty scope list. Requires interactive authorization and same-origin evidence for OIDC cookie requests. Returns the raw token only once.
// @Tags users
// @Accept json
// @Produce json
// @Param request body api.CreateAPITokenRequest true "API token create request"
// @Success 201 {object} api.APITokenEnvelope
// @Header 201 {string} Cache-Control "no-store"
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /me/tokens [post]
func (h *APITokenHandler) CreateMyToken(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.CurrentUser(r.Context())
	if !ok {
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if rejectAPITokenManagement(w, r) {
		return
	}
	if h.rejectCrossOriginMutation(w, r) {
		return
	}
	var req api.CreateAPITokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	expiresAt, parseErr := parseOptionalAPITokenTime(req.ExpiresAt)
	if parseErr != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", parseErr.Error())
		return
	}
	created, err := h.tokens.CreateAPIToken(r.Context(), service.CreateAPITokenInput{
		UserID:     user.ID,
		Name:       req.Name,
		ExpiresAt:  expiresAt,
		Scopes:     req.Scopes,
		AuditActor: patAuditActor(w, r, user.ID),
	})
	if err != nil {
		h.writeAPITokenError(w, err)
		return
	}
	response := api.CreatedAPITokenResponse{APITokenResponse: toAPITokenResponse(created.Token), Token: created.PlaintextToken}
	w.Header().Set("Cache-Control", "no-store")
	writeDataJSON(w, http.StatusCreated, response)
}

// RevokeMyToken godoc
// @Summary Revoke my API token
// @Description Revokes one API token owned by the interactive user. OIDC cookie requests require same-origin evidence.
// @Tags users
// @Param token_id path string true "API token ID"
// @Success 204
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /me/tokens/{token_id} [delete]
func (h *APITokenHandler) RevokeMyToken(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.CurrentUser(r.Context())
	if !ok {
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if rejectAPITokenManagement(w, r) {
		return
	}
	if h.rejectCrossOriginMutation(w, r) {
		return
	}
	if err := h.tokens.RevokeAPIToken(r.Context(), user.ID, strings.TrimSpace(chi.URLParam(r, "token_id")), patAuditActor(w, r, user.ID)); err != nil {
		h.writeAPITokenError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func patAuditActor(w http.ResponseWriter, r *http.Request, userID string) *domain.AuditActor {
	method, _ := auth.CurrentAuthMethod(r.Context())
	if method != auth.MethodHeader && method != auth.MethodOIDC {
		return nil
	}
	requestID := middleware.GetReqID(r.Context())
	if requestID != "" {
		w.Header().Set("X-Request-ID", requestID)
	}
	actor := domain.HumanAuditActor(userID, interactiveAuditOrigin(method), requestID)
	return &actor
}

func (h *APITokenHandler) rejectCrossOriginMutation(w http.ResponseWriter, r *http.Request) bool {
	return rejectCrossOriginMutation(w, r, h.publicOrigin)
}

func rejectCrossOriginMutation(w http.ResponseWriter, r *http.Request, publicOrigin string) bool {
	origins, sites := r.Header.Values("Origin"), r.Header.Values("Sec-Fetch-Site")
	method, _ := auth.CurrentAuthMethod(r.Context())
	expected := publicOrigin
	if expected == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		expected = scheme + "://" + r.Host
	}
	if len(origins) > 1 || len(sites) > 1 ||
		(method == auth.MethodOIDC && len(origins) == 0 && len(sites) == 0) ||
		(len(origins) == 1 && !strings.EqualFold(origins[0], expected)) ||
		(len(sites) == 1 && sites[0] != "same-origin") {
		writeErrorJSON(w, http.StatusForbidden, "forbidden", "same-origin request required")
		return true
	}
	return false
}

func rejectAPITokenManagement(w http.ResponseWriter, r *http.Request) bool {
	return !requireInteractiveAuthorization(w, r, "api tokens cannot manage api tokens")
}

func (h *APITokenHandler) writeAPITokenError(w http.ResponseWriter, err error) {
	if errors.Is(err, repository.ErrAPITokenNotFound) || errors.Is(err, repository.ErrUserNotFound) {
		writeErrorJSON(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if errors.Is(err, service.ErrAPITokenNameRequired) || errors.Is(err, service.ErrAPITokenExpirationInvalid) || errors.Is(err, domain.ErrUnknownAPITokenScope) || errors.Is(err, domain.ErrAPITokenScopesRequired) {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
}

func parseOptionalAPITokenTime(value *string) (*time.Time, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*value))
	if err != nil {
		return nil, errors.New("expires_at must be an RFC3339 timestamp")
	}
	parsed = parsed.UTC()
	return &parsed, nil
}

func toAPITokenResponse(token domain.APIToken) api.APITokenResponse {
	return api.APITokenResponse{
		ID:          token.ID,
		Name:        token.Name,
		Scopes:      toAPITokenScopeStrings(token.Scopes),
		TokenPrefix: token.TokenPrefix,
		ExpiresAt:   formatOptionalAPITokenTime(token.ExpiresAt),
		LastUsedAt:  formatOptionalAPITokenTime(token.LastUsedAt),
		CreatedAt:   formatUserTime(token.CreatedAt),
		RevokedAt:   formatOptionalAPITokenTime(token.RevokedAt),
	}
}

func toAPITokenScopeStrings(scopes []domain.APITokenScope) []string {
	if len(scopes) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		out = append(out, string(scope))
	}
	return out
}

func formatOptionalAPITokenTime(value *time.Time) string {
	if value == nil || value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

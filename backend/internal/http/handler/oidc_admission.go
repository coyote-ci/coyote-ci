package handler

import (
	"errors"
	"net/http"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/go-chi/chi/v5"
)

func (h *UserHandler) RequireOIDCApprovalAdministrator(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		principal, principalErr := auth.PrincipalFromContext(r.Context())
		if principalErr != nil {
			writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		_, recovery := domain.LocalRecoveryIdentityFromContext(r.Context())
		if h.authMode != auth.ModeOIDC || hasBearerIdentity(r.Context()) || (!principal.IsNativeOIDCSession() && !recovery) || !principal.IsGlobalAdmin() {
			writeErrorJSON(w, http.StatusForbidden, "forbidden", "an OIDC administrator session is required")
			return
		}
		if r.Method != http.MethodGet && ((!recovery && !sameOrigin(r, h.publicOrigin)) || (recovery && !exactRecoveryOrigin(r, h.publicOrigin))) {
			writeErrorJSON(w, http.StatusForbidden, "forbidden", "same-origin request required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func exactRecoveryOrigin(r *http.Request, origin string) bool {
	return origin == "https://"+r.Host && len(r.Header.Values("Origin")) == 1 && sameOrigin(r, origin)
}

// @Summary List active sign-in registrations for onboarding
// @Description Requires an active native OIDC or local recovery global administrator session. Returns provider kind, authority and first-binding methods, not OAuth credentials. Recovery returns existing durable registration pins and exact_subject only.
// @Tags users
// @Produce json
// @Success 200 {object} api.OIDCOnboardingRegistrationsEnvelope
// @Failure 401,403,503 {object} api.ErrorResponse
// @Router /admin/oidc/registrations [get]
func (h *UserHandler) ListOIDCRegistrations(w http.ResponseWriter, r *http.Request) {
	registrations := make([]api.OIDCOnboardingRegistration, 0)
	if _, recovery := domain.LocalRecoveryIdentityFromContext(r.Context()); recovery {
		pins, err := h.users.RecoveryOIDCRegistrationPins(r.Context())
		if err != nil {
			writeErrorJSON(w, http.StatusServiceUnavailable, "unavailable", "authentication registrations unavailable")
			return
		}
		for _, pin := range pins {
			kind := "oidc"
			switch pin.Issuer {
			case "https://accounts.google.com":
				kind = "google"
			case "urn:coyote:identity:github.com":
				kind = "github"
			}
			registrations = append(registrations, api.OIDCOnboardingRegistration{ID: pin.RegistrationID, Kind: kind, Label: pin.RegistrationID,
				Issuer: pin.Issuer, Tenant: pin.Tenant, ApprovalMethods: []string{string(domain.OIDCExactSubject)}})
		}
		writeDataJSON(w, http.StatusOK, registrations)
		return
	}
	if h.oidcLogin != nil {
		snapshot, err := h.oidcLogin.Snapshot(r.Context())
		if err != nil {
			writeErrorJSON(w, http.StatusServiceUnavailable, "unavailable", "authentication configuration unavailable")
			return
		}
		for _, provider := range snapshot.Providers() {
			registration, _ := snapshot.Registration(provider.ID)
			pin := registration.Pin()
			methods := []string{string(domain.OIDCExactSubject)}
			if registration.ValidateApproval(domain.OIDCApproval{OIDCAuthority: pin.OIDCAuthority, Method: domain.OIDCVerifiedEmail}) {
				methods = append(methods, string(domain.OIDCVerifiedEmail))
			}
			registrations = append(registrations, api.OIDCOnboardingRegistration{ID: provider.ID, Kind: registration.Kind(), Label: provider.Label,
				Issuer: pin.Issuer, Tenant: pin.Tenant, ApprovalMethods: methods})
		}
	}
	writeDataJSON(w, http.StatusOK, registrations)
}

// @Summary Inspect a human's pending OIDC first-binding approval
// @Description Requires an active native OIDC or local recovery global administrator session. Returns a null approval if none is pending.
// @Tags users
// @Produce json
// @Param id path string true "Human user ID"
// @Success 200 {object} api.OIDCFirstBindingApprovalEnvelope
// @Failure 401,403,404,500 {object} api.ErrorResponse
// @Router /users/{id}/oidc-approval [get]
func (h *UserHandler) GetOIDCApproval(w http.ResponseWriter, r *http.Request) {
	approval, err := h.users.OIDCApproval(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeUserError(w, err)
		return
	}
	response := api.OIDCFirstBindingApprovalResponse{}
	if approval != nil {
		response.Approval = &api.OIDCFirstBindingApproval{RegistrationID: approval.RegistrationID, Tenant: approval.Tenant,
			Method: string(approval.Method), Issuer: approval.Issuer, Subject: approval.Subject}
	}
	writeDataJSON(w, http.StatusOK, response)
}

// @Summary Authorize a human's first OIDC binding
// @Description Requires an active native OIDC or local recovery global administrator session and same-origin evidence. In recovery, approve only a separate active human global administrator with exact_subject against an existing durable pin. Revoke a conflicting pending approval before replacing it.
// @Description GitHub supports exact_subject only, with the fixed urn:coyote:identity:github.com issuer and tenant and a canonical positive decimal int64 subject.
// @Tags users
// @Accept json
// @Produce json
// @Param id path string true "Human user ID"
// @Param approval body api.OIDCFirstBindingApproval true "Approval for the active registration and tenant"
// @Success 204
// @Failure 400,401,403,404,409,500 {object} api.ErrorResponse
// @Router /users/{id}/oidc-approval [put]
func (h *UserHandler) SetOIDCApproval(w http.ResponseWriter, r *http.Request) {
	request, ok := decodeStrictJSONRequest[api.OIDCFirstBindingApproval](w, r)
	if !ok {
		return
	}
	h.mutateOIDCApproval(w, r, &domain.OIDCApproval{OIDCAuthority: domain.OIDCAuthority{RegistrationID: request.RegistrationID,
		Tenant: request.Tenant}, Method: domain.OIDCApprovalMethod(request.Method), Issuer: request.Issuer, Subject: request.Subject})
}

// @Summary Revoke a pending OIDC first-binding approval
// @Description Requires an active native OIDC or local recovery global administrator session and same-origin evidence. In recovery, revoke only exact_subject approvals for separate human global administrators against existing durable pins. Does not remove existing bindings.
// @Tags users
// @Produce json
// @Param id path string true "Human user ID"
// @Success 204
// @Failure 401,403,404,500 {object} api.ErrorResponse
// @Router /users/{id}/oidc-approval [delete]
func (h *UserHandler) RevokeOIDCApproval(w http.ResponseWriter, r *http.Request) {
	h.mutateOIDCApproval(w, r, nil)
}

func (h *UserHandler) mutateOIDCApproval(w http.ResponseWriter, r *http.Request, approval *domain.OIDCApproval) {
	err := h.users.SetOIDCApproval(r.Context(), chi.URLParam(r, "id"), approval, requestAuditActor(w, r, h.authMode))
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, service.ErrInvalidOIDCApproval):
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, repository.ErrOIDCAlreadyBound), errors.Is(err, repository.ErrOIDCApprovalConflict), errors.Is(err, repository.ErrInactiveHumanIdentity):
		writeErrorJSON(w, http.StatusConflict, "conflict", err.Error())
	default:
		h.writeUserError(w, err)
	}
}

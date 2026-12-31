package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type executionEvidenceAuthority interface {
	Exchange(context.Context, string, string, string, domain.WorkspaceHelperRole, bool) (string, error)
	GrantLaunch(context.Context, string, string) (domain.ExecutionLaunchGrant, error)
	ReportObservation(context.Context, string, domain.ExecutionEvidenceFact) error
}

type ExecutionEvidenceHandler struct {
	Authority executionEvidenceAuthority
}

func (h ExecutionEvidenceHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.TLS == nil || !request.TLS.HandshakeComplete {
		writeEvidenceError(writer, http.StatusForbidden, "https_required", "")
		return
	}
	if request.Method != http.MethodPost || h.Authority == nil {
		http.NotFound(writer, request)
		return
	}
	token, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" || len(token) > 8192 {
		writeEvidenceError(writer, http.StatusUnauthorized, "authorization_required", "")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, executionprotocol.MaxPayload))
	decoder.DisallowUnknownFields()
	ctx := request.Context()
	var err error
	switch request.URL.Path {
	case executionprotocol.ExchangePath:
		var payload executionprotocol.ExchangeRequest
		if err = decodeEvidenceRequest(decoder, &payload); err == nil {
			var capability string
			capability, err = h.Authority.Exchange(ctx, token, payload.ExecutionJobID, payload.PodUID, payload.Role, payload.RenewObservation)
			if err == nil {
				writeEvidenceJSON(writer, http.StatusOK, executionprotocol.ExchangeResponse{Capability: capability})
			}
		}
	case executionprotocol.LaunchPath:
		var payload executionprotocol.LaunchRequest
		if err = decodeEvidenceRequest(decoder, &payload); err == nil {
			var grant domain.ExecutionLaunchGrant
			grant, err = h.Authority.GrantLaunch(ctx, token, payload.RequestID)
			if err == nil {
				writeEvidenceJSON(writer, http.StatusOK, grant)
			}
		}
	case executionprotocol.ObservePath:
		var payload domain.ExecutionEvidenceFact
		if err = decodeEvidenceRequest(decoder, &payload); err == nil {
			err = h.Authority.ReportObservation(ctx, token, payload)
			if err == nil {
				writer.WriteHeader(http.StatusNoContent)
			}
		}
	default:
		http.NotFound(writer, request)
		return
	}
	if err != nil {
		reportEvidenceError(writer, err)
	}
}

func decodeEvidenceRequest(decoder *json.Decoder, pointer any) error {
	if err := decoder.Decode(pointer); err != nil || !errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
		return repository.ErrExecutionEvidenceInvalid
	}
	return nil
}

func reportEvidenceError(writer http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, repository.ErrWorkloadLeaseTransition), errors.Is(err, repository.ErrExecutionLaunchStaleClaim):
		writeEvidenceError(writer, http.StatusTooEarly, "execution_claim_transition", "")
	case errors.Is(err, service.ErrResourceEvidenceUnavailable):
		writeEvidenceError(writer, http.StatusTooEarly, "runtime_evidence_unavailable", "")
	case errors.Is(err, service.ErrEvidenceIsolation), errors.Is(err, service.ErrResourceMismatch):
		writeEvidenceError(writer, http.StatusForbidden, "incompatible_workload", err.Error())
	case errors.Is(err, service.ErrEvidenceCapabilityExpired):
		writeEvidenceError(writer, http.StatusUnauthorized, executionprotocol.CapabilityExpiredCode, "")
	case errors.Is(err, service.ErrWorkspaceHelperUnauthorized), errors.Is(err, repository.ErrWorkloadDenied), errors.Is(err, repository.ErrExecutionEvidenceInactive),
		errors.Is(err, repository.ErrExecutionEvidenceNotFound), errors.Is(err, repository.ErrExecutionJobNotFound):
		writeEvidenceError(writer, http.StatusUnauthorized, "workload_rejected", "")
	case errors.Is(err, repository.ErrExecutionEvidenceInvalid):
		writeEvidenceError(writer, http.StatusBadRequest, "invalid_evidence", "")
	case errors.Is(err, repository.ErrExecutionEvidenceConflict), errors.Is(err, repository.ErrExecutionEvidencePrerequisite):
		writeEvidenceError(writer, http.StatusConflict, "evidence_conflict", "")
	default:
		writeEvidenceError(writer, http.StatusServiceUnavailable, "evidence_unavailable", "")
	}
}

func writeEvidenceError(writer http.ResponseWriter, status int, code, message string) {
	writeEvidenceJSON(writer, status, struct {
		Code    string `json:"code"`
		Message string `json:"message,omitempty"`
	}{Code: code, Message: message})
}

func writeEvidenceJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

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
	Authority              executionEvidenceAuthority
	Workspace              executionWorkspaceAuthority
	Cache                  executionCacheAuthority
	Artifacts              executionArtifactAuthority
	ArtifactMaxUploadBytes int64
	CacheMaxUploadBytes    int64
}

type executionArtifactAuthority interface {
	FreezePlan(context.Context, string) (domain.ExecutionArtifactPlan, error)
	BeginScope(context.Context, string, domain.ExecutionArtifactScopeRequest) (domain.ExecutionArtifactScope, error)
	AdmitUpload(context.Context, string, domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error)
	ReadAck(context.Context, string, domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error)
	Upload(context.Context, string, domain.ExecutionArtifactUpload, io.Reader) (domain.ExecutionArtifactAck, error)
	SealScope(context.Context, string, domain.ExecutionArtifactSeal) error
	FailScope(context.Context, string, domain.ExecutionArtifactScopeRef) error
}

type executionWorkspaceAuthority interface {
	OpenPreparation(context.Context, string) (service.WorkspacePreparePayload, error)
	ReadPublication(context.Context, string, string) (domain.WorkspaceRevision, error)
	Publish(context.Context, string, string, io.Reader) (domain.WorkspaceRevision, error)
}

type executionCacheAuthority interface {
	Restore(context.Context, string, string, string) (service.WorkspaceHelperCachePayload, bool, error)
	ReadPublication(context.Context, string, repository.ExecutionCachePublication) (domain.ExecutionEvidenceFact, error)
	Publish(context.Context, string, repository.ExecutionCachePublication, int64, io.Reader) (domain.ExecutionEvidenceFact, error)
	ReportOperation(context.Context, string, domain.ExecutionEvidenceFact) error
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
	switch request.URL.Path {
	case executionprotocol.WorkspacePreparePath, executionprotocol.WorkspacePublishPath, executionprotocol.WorkspaceReceiptPath,
		executionprotocol.CacheRestorePath, executionprotocol.CacheSavePath, executionprotocol.CacheReceiptPath, executionprotocol.ArtifactUploadPath:
		h.serveTransfer(writer, request, token)
		return
	case executionprotocol.ArtifactPlanPath, executionprotocol.ArtifactScopePath, executionprotocol.ArtifactAdmitPath,
		executionprotocol.ArtifactAckPath, executionprotocol.ArtifactSealPath, executionprotocol.ArtifactFailPath:
		if h.Artifacts == nil {
			http.NotFound(writer, request)
			return
		}
		h.serveArtifactControl(writer, request, token)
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
	case executionprotocol.OperationPath:
		var payload domain.ExecutionEvidenceFact
		if err = decodeEvidenceRequest(decoder, &payload); err == nil {
			authority, supported := h.Authority.(interface {
				ReportOperation(context.Context, string, domain.ExecutionEvidenceFact) error
			})
			if payload.Operation == domain.EvidenceCacheRestore || payload.Operation == domain.EvidenceCacheSave {
				authority, supported = h.Cache, h.Cache != nil
			}
			if !supported {
				http.NotFound(writer, request)
				return
			}
			err = authority.ReportOperation(ctx, token, payload)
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

func (h ExecutionEvidenceHandler) serveTransfer(writer http.ResponseWriter, request *http.Request, token string) {
	ctx, cancel := context.WithTimeout(request.Context(), executionprotocol.TransferLimit)
	defer cancel()
	deadline, _ := ctx.Deadline()
	controller := http.NewResponseController(writer)
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)
	defer func() {
		_ = controller.SetReadDeadline(time.Time{})
		_ = controller.SetWriteDeadline(time.Time{})
	}()
	switch request.URL.Path {
	case executionprotocol.ArtifactUploadPath:
		if h.Artifacts == nil {
			http.NotFound(writer, request)
			return
		}
		h.serveArtifactUpload(ctx, writer, request, token)
	case executionprotocol.CacheRestorePath, executionprotocol.CacheSavePath, executionprotocol.CacheReceiptPath:
		if h.Cache == nil {
			http.NotFound(writer, request)
			return
		}
		h.serveCache(ctx, writer, request, token)
	default:
		if h.Workspace == nil {
			http.NotFound(writer, request)
			return
		}
		h.serveWorkspace(ctx, writer, request, token)
	}
}

func (h ExecutionEvidenceHandler) serveArtifactControl(writer http.ResponseWriter, request *http.Request, token string) {
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, executionprotocol.MaxArtifactMetadata))
	decoder.DisallowUnknownFields()
	ctx := request.Context()
	var err error
	var response any
	switch request.URL.Path {
	case executionprotocol.ArtifactPlanPath:
		if err = decodeEvidenceRequest(decoder, &struct{}{}); err == nil {
			response, err = h.Artifacts.FreezePlan(ctx, token)
		}
	case executionprotocol.ArtifactScopePath:
		var payload domain.ExecutionArtifactScopeRequest
		if err = decodeEvidenceRequest(decoder, &payload); err == nil {
			var scope domain.ExecutionArtifactScope
			scope, err = h.Artifacts.BeginScope(ctx, token, payload)
			if err == nil {
				scope.Declarations = nil
				var encoded []byte
				encoded, err = json.Marshal(scope)
				if err == nil {
					if len(encoded) >= executionprotocol.MaxArtifactScope {
						err = repository.ErrExecutionArtifactScopeTooLarge
					} else {
						response = json.RawMessage(encoded)
					}
				}
			}
		}
	case executionprotocol.ArtifactAdmitPath, executionprotocol.ArtifactAckPath:
		var payload domain.ExecutionArtifactUpload
		if err = decodeEvidenceRequest(decoder, &payload); err == nil {
			if request.URL.Path == executionprotocol.ArtifactAckPath {
				response, err = h.Artifacts.ReadAck(ctx, token, payload)
			} else {
				_, err = h.Artifacts.AdmitUpload(ctx, token, payload)
			}
		}
	case executionprotocol.ArtifactSealPath:
		var payload domain.ExecutionArtifactSeal
		if err = decodeEvidenceRequest(decoder, &payload); err == nil {
			err = h.Artifacts.SealScope(ctx, token, payload)
		}
	case executionprotocol.ArtifactFailPath:
		var payload domain.ExecutionArtifactScopeRef
		if err = decodeEvidenceRequest(decoder, &payload); err == nil {
			err = h.Artifacts.FailScope(ctx, token, payload)
		}
	}
	if err != nil {
		reportEvidenceError(writer, err)
	} else if response == nil {
		writer.WriteHeader(http.StatusNoContent)
	} else {
		writeEvidenceJSON(writer, http.StatusOK, response)
	}
}

func (h ExecutionEvidenceHandler) serveArtifactUpload(ctx context.Context, writer http.ResponseWriter, request *http.Request, token string) {
	var payload domain.ExecutionArtifactUpload
	header := request.Header.Get(executionprotocol.ArtifactUploadHeader)
	decoder := json.NewDecoder(strings.NewReader(header))
	decoder.DisallowUnknownFields()
	if len(header) > executionprotocol.MaxArtifactMetadata || decodeEvidenceRequest(decoder, &payload) != nil {
		reportEvidenceError(writer, repository.ErrExecutionEvidenceInvalid)
		return
	}
	if !limitEvidenceUpload(writer, request, payload.Size, h.ArtifactMaxUploadBytes) {
		return
	}
	if request.ContentLength >= 0 && request.ContentLength != payload.Size {
		reportEvidenceError(writer, repository.ErrExecutionEvidenceInvalid)
		return
	}
	ack, err := h.Artifacts.Upload(ctx, token, payload, request.Body)
	if err != nil {
		reportEvidenceError(writer, err)
		return
	}
	writeEvidenceJSON(writer, http.StatusOK, ack)
}

func (h ExecutionEvidenceHandler) serveWorkspace(ctx context.Context, writer http.ResponseWriter, request *http.Request, token string) {
	if request.URL.Path == executionprotocol.WorkspacePreparePath {
		payload, err := h.Workspace.OpenPreparation(ctx, token)
		if err != nil {
			reportEvidenceError(writer, err)
			return
		}
		writeEvidenceArchive(writer, payload.Archive, payload.Publication)
		return
	}
	digest := request.Header.Get(executionprotocol.UploadDigestHeader)
	var revision domain.WorkspaceRevision
	var err error
	if request.URL.Path == executionprotocol.WorkspaceReceiptPath {
		revision, err = h.Workspace.ReadPublication(ctx, token, digest)
	} else {
		revision, err = h.Workspace.Publish(ctx, token, digest, request.Body)
	}
	if err != nil {
		reportEvidenceError(writer, err)
		return
	}
	writeEvidenceJSON(writer, http.StatusOK, revision)
}

func (h ExecutionEvidenceHandler) serveCache(ctx context.Context, writer http.ResponseWriter, request *http.Request, token string) {
	var payload executionprotocol.CacheRequest
	header := request.Header.Get(executionprotocol.CacheRequestHeader)
	if len(header) > executionprotocol.MaxPayload || json.Unmarshal([]byte(header), &payload) != nil {
		reportEvidenceError(writer, repository.ErrExecutionEvidenceInvalid)
		return
	}
	if request.URL.Path == executionprotocol.CacheRestorePath {
		archive, found, err := h.Cache.Restore(ctx, token, payload.Component, payload.Key)
		if err != nil {
			reportEvidenceError(writer, err)
			return
		}
		if !found {
			writeEvidenceError(writer, http.StatusNotFound, "cache_miss", "")
			return
		}
		writeEvidenceArchive(writer, archive.Archive, archive.Publication)
		return
	}
	publication := repository.ExecutionCachePublication{CacheClaim: domain.CachePublishClaim{Preset: payload.Component, CacheKey: payload.Key, ClaimToken: payload.PublicationID}, UploadDigest: payload.Digest}
	var fact domain.ExecutionEvidenceFact
	var err error
	if request.URL.Path == executionprotocol.CacheReceiptPath {
		fact, err = h.Cache.ReadPublication(ctx, token, publication)
	} else {
		if !limitEvidenceUpload(writer, request, payload.Size, h.CacheMaxUploadBytes) {
			return
		}
		fact, err = h.Cache.Publish(ctx, token, publication, payload.Size, request.Body)
	}
	if err != nil {
		reportEvidenceError(writer, err)
		return
	}
	writeEvidenceJSON(writer, http.StatusOK, fact)
}

func limitEvidenceUpload(writer http.ResponseWriter, request *http.Request, declaredSize, maxBytes int64) bool {
	if maxBytes > 0 {
		if declaredSize > maxBytes || request.ContentLength > maxBytes {
			reportEvidenceError(writer, &http.MaxBytesError{Limit: maxBytes})
			return false
		}
		request.Body = http.MaxBytesReader(writer, request.Body, maxBytes)
	}
	return true
}

func writeEvidenceArchive(writer http.ResponseWriter, archive io.ReadCloser, publication domain.WorkspaceRevisionPublication) {
	defer func() { _ = archive.Close() }()
	metadata, err := json.Marshal(publication)
	if err != nil || len(metadata) > executionprotocol.MaxPayload {
		reportEvidenceError(writer, service.ErrWorkspacePrepareRevisionIncomplete)
		return
	}
	writer.Header().Set(executionprotocol.ArchiveMetadataHeader, string(metadata))
	writer.Header().Set("Content-Type", "application/octet-stream")
	writer.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(writer, archive)
}

func decodeEvidenceRequest(decoder *json.Decoder, pointer any) error {
	if err := decoder.Decode(pointer); err != nil || !errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
		return repository.ErrExecutionEvidenceInvalid
	}
	return nil
}

func reportEvidenceError(writer http.ResponseWriter, err error) {
	var sizeErr *http.MaxBytesError
	switch {
	case errors.As(err, &sizeErr):
		writeEvidenceError(writer, http.StatusRequestEntityTooLarge, "upload_too_large", "")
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
	case errors.Is(err, repository.ErrWorkspaceRevisionNotFound), errors.Is(err, repository.ErrCacheEntryNotFound), errors.Is(err, repository.ErrArtifactNotFound):
		writeEvidenceError(writer, http.StatusNotFound, "publication_not_recorded", "")
	case errors.Is(err, service.ErrWorkspacePublishArchiveTooLarge):
		writeEvidenceError(writer, http.StatusRequestEntityTooLarge, "archive_limit", "")
	case errors.Is(err, repository.ErrExecutionArtifactScopeTooLarge):
		writeEvidenceError(writer, http.StatusRequestEntityTooLarge, "artifact_scope_too_large", err.Error())
	case errors.Is(err, repository.ErrExecutionEvidenceInvalid), errors.Is(err, service.ErrWorkspacePublishInvalidArchive), errors.Is(err, service.ErrWorkspaceHelperCacheInvalidInput):
		writeEvidenceError(writer, http.StatusBadRequest, "invalid_evidence", "")
	case errors.Is(err, repository.ErrExecutionEvidenceConflict), errors.Is(err, repository.ErrExecutionEvidencePrerequisite), errors.Is(err, repository.ErrWorkspaceRevisionConflict):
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

package handler

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type evidenceHTTPAuthority struct{ writeErr error }

func (evidenceHTTPAuthority) Exchange(_ context.Context, token, job, pod string, role domain.WorkspaceHelperRole, renewObservation bool) (string, error) {
	launch := role == domain.WorkspaceHelperRoleEvidenceLaunch && !renewObservation
	renewal := role == domain.WorkspaceHelperRoleEvidenceObserve && renewObservation
	if token != "projected" || job != "job" || pod != "pod" || (!launch && !renewal) {
		return "", service.ErrWorkspaceHelperUnauthorized
	}
	return "capability", nil
}

func (evidenceHTTPAuthority) GrantLaunch(_ context.Context, token, requestID string) (domain.ExecutionLaunchGrant, error) {
	if token != "capability" {
		return domain.ExecutionLaunchGrant{}, repository.ErrWorkloadDenied
	}
	return domain.ExecutionLaunchGrant{RequestID: requestID, RuntimeInstanceID: "runtime", AuthorizedAt: time.Now().UTC()}, nil
}

func (authority evidenceHTTPAuthority) ReportObservation(context.Context, string, domain.ExecutionEvidenceFact) error {
	return authority.writeErr
}

func TestExecutionEvidenceHTTPSContract(t *testing.T) {
	var redirectHits atomic.Int32
	redirect := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirectHits.Add(1) }))
	defer redirect.Close()
	authority := ExecutionEvidenceHandler{Authority: evidenceHTTPAuthority{}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") == "Bearer redirect" {
			http.Redirect(writer, request, redirect.URL, http.StatusTemporaryRedirect)
			return
		}
		if request.Header.Get("Authorization") == "Bearer expired" {
			ExecutionEvidenceHandler{Authority: evidenceHTTPAuthority{writeErr: service.ErrEvidenceCapabilityExpired}}.ServeHTTP(writer, request)
			return
		}
		authority.ServeHTTP(writer, request)
	}))
	defer server.Close()
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := executionprotocol.NewClient(server.URL, root)
	if err != nil {
		t.Fatal(err)
	}
	request := executionprotocol.ExchangeRequest{ExecutionJobID: "job", PodUID: "pod", Role: domain.WorkspaceHelperRoleEvidenceLaunch}
	capability, err := client.Exchange(t.Context(), "projected", request)
	if err != nil || capability != "capability" {
		t.Fatalf("exchange: %v", err)
	}
	renewal := executionprotocol.ExchangeRequest{ExecutionJobID: "job", PodUID: "pod", Role: domain.WorkspaceHelperRoleEvidenceObserve, RenewObservation: true}
	if renewed, renewErr := client.Exchange(t.Context(), "projected", renewal); renewErr != nil || renewed != "capability" {
		t.Fatalf("observer renewal: %v", renewErr)
	}
	if _, launchErr := client.Launch(t.Context(), capability, executionprotocol.LaunchRequest{RequestID: "request"}); launchErr != nil {
		t.Fatal(launchErr)
	}
	fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: time.Now().UTC()}
	if observeErr := client.Observe(t.Context(), capability, fact); observeErr != nil {
		t.Fatal(observeErr)
	}
	var expired *executionprotocol.StatusError
	if observeErr := client.Observe(t.Context(), "expired", fact); !errors.As(observeErr, &expired) || expired.Status != http.StatusUnauthorized || expired.Code != executionprotocol.CapabilityExpiredCode {
		t.Fatalf("expected an explicit expired capability response, got %v", observeErr)
	}
	if _, redirectErr := client.Exchange(t.Context(), "redirect", request); redirectErr == nil || redirectHits.Load() != 0 {
		t.Fatal("client followed a credential-bearing redirect")
	}
	unchecked, err := executionprotocol.NewClient(server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, untrustedErr := unchecked.Exchange(t.Context(), "projected", request); untrustedErr == nil {
		t.Fatal("client accepted an untrusted certificate")
	}
	wrongHost, err := executionprotocol.NewClient(strings.Replace(server.URL, "127.0.0.1", "localhost", 1), root)
	if err != nil {
		t.Fatal(err)
	}
	var hostnameErr x509.HostnameError
	if _, hostErr := wrongHost.Exchange(t.Context(), "projected", request); !errors.As(hostErr, &hostnameErr) {
		t.Fatalf("expected certificate hostname rejection, got %v", hostErr)
	}
	for _, origin := range []string{redirect.URL, "https://user@localhost", "https://localhost/path", "https://localhost?x=y"} {
		if _, originErr := executionprotocol.NewClient(origin, root); originErr == nil {
			t.Fatalf("accepted unsafe origin %q", origin)
		}
	}
	if _, rootErr := executionprotocol.NewClient(server.URL, []byte("not a CA")); rootErr == nil {
		t.Fatal("accepted invalid trust bundle")
	}
}

func TestExecutionEvidenceHTTPDoesNotAcknowledgeFailedWrites(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		body   string
		secure bool
		err    error
		status int
	}{
		{"plaintext", `{}`, false, nil, http.StatusForbidden},
		{"client authority assertion", `{"claim_token":"forged"}`, true, nil, http.StatusBadRequest},
		{"trailing object", `{} {}`, true, nil, http.StatusBadRequest},
		{"lost claim", `{}`, true, repository.ErrWorkloadLeaseTransition, http.StatusTooEarly},
		{"commit failure", `{}`, true, errors.New("commit failed"), http.StatusServiceUnavailable},
		{"conflict", `{}`, true, repository.ErrExecutionEvidenceConflict, http.StatusConflict},
		{"drift", `{}`, true, service.ErrEvidenceIsolation, http.StatusForbidden},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, executionprotocol.ObservePath, strings.NewReader(scenario.body))
			request.Header.Set("Authorization", "Bearer capability")
			request.Header.Set("X-Forwarded-Proto", "https")
			if scenario.secure {
				request.TLS = &tls.ConnectionState{HandshakeComplete: true}
			}
			response := httptest.NewRecorder()
			ExecutionEvidenceHandler{Authority: evidenceHTTPAuthority{writeErr: scenario.err}}.ServeHTTP(response, request)
			if response.Code != scenario.status {
				t.Fatalf("got %d, want %d: %s", response.Code, scenario.status, response.Body.String())
			}
		})
	}
}

type evidenceTransferHTTPAuthority struct{ evidenceHTTPAuthority }

func (evidenceTransferHTTPAuthority) ReportOperation(_ context.Context, token string, _ domain.ExecutionEvidenceFact) error {
	if token != "workspace" {
		return repository.ErrWorkloadDenied
	}
	return nil
}

type evidenceWorkspaceHTTP struct{}

func (evidenceWorkspaceHTTP) OpenPreparation(_ context.Context, token string) (service.WorkspacePreparePayload, error) {
	if token != "workspace" {
		return service.WorkspacePreparePayload{}, repository.ErrWorkloadDenied
	}
	archive, publication := httpEvidenceArchive()
	return service.WorkspacePreparePayload{Archive: archive, Publication: publication}, nil
}

func (evidenceWorkspaceHTTP) ReadPublication(_ context.Context, _ string, digest string) (domain.WorkspaceRevision, error) {
	if digest != strings.Repeat("a", 64) {
		return domain.WorkspaceRevision{}, repository.ErrWorkspaceRevisionNotFound
	}
	return domain.WorkspaceRevision{ID: "published"}, nil
}

func (stub evidenceWorkspaceHTTP) Publish(ctx context.Context, token, digest string, archive io.Reader) (domain.WorkspaceRevision, error) {
	if content, err := io.ReadAll(archive); err != nil || string(content) != "archive" {
		return domain.WorkspaceRevision{}, service.ErrWorkspacePublishInvalidArchive
	}
	return stub.ReadPublication(ctx, token, digest)
}

type evidenceCacheHTTP struct{}

func (evidenceCacheHTTP) Restore(_ context.Context, token, component, key string) (service.WorkspaceHelperCachePayload, bool, error) {
	if token != "cache" {
		return service.WorkspaceHelperCachePayload{}, false, repository.ErrWorkloadDenied
	}
	if component != "node" || key == "missing" {
		return service.WorkspaceHelperCachePayload{}, false, nil
	}
	archive, publication := httpEvidenceArchive()
	return service.WorkspaceHelperCachePayload{Archive: archive, Publication: publication}, true, nil
}

func (evidenceCacheHTTP) ReadPublication(_ context.Context, _ string, publication repository.ExecutionCachePublication) (domain.ExecutionEvidenceFact, error) {
	claim := publication.CacheClaim
	if claim.ClaimToken == "missing" {
		return domain.ExecutionEvidenceFact{}, repository.ErrCacheEntryNotFound
	}
	return domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheSave, Outcome: domain.EvidenceSucceeded, ObservedAt: time.Now().UTC(),
		Component: claim.Preset, CacheKey: claim.CacheKey, CacheClaimDigest: domain.ExecutionJobClaimDigest(claim.ClaimToken), InputDigest: publication.UploadDigest}, nil
}

func (stub evidenceCacheHTTP) Publish(ctx context.Context, token string, publication repository.ExecutionCachePublication, size int64, archive io.Reader) (domain.ExecutionEvidenceFact, error) {
	if content, err := io.ReadAll(archive); err != nil || int64(len(content)) != size || string(content) != "archive" {
		return domain.ExecutionEvidenceFact{}, service.ErrWorkspaceHelperCacheInvalidInput
	}
	return stub.ReadPublication(ctx, token, publication)
}

func (evidenceCacheHTTP) ReportOperation(_ context.Context, token string, _ domain.ExecutionEvidenceFact) error {
	if token != "cache" {
		return repository.ErrWorkloadDenied
	}
	return nil
}

func httpEvidenceArchive() (io.ReadCloser, domain.WorkspaceRevisionPublication) {
	size := int64(len("archive"))
	return io.NopCloser(strings.NewReader("archive")), domain.WorkspaceRevisionPublication{ContentDigest: "sha256:" + strings.Repeat("a", 64), SizeBytes: &size}
}

func TestExecutionEvidenceDetachedTransferHTTPS(t *testing.T) {
	server := httptest.NewTLSServer(ExecutionEvidenceHandler{Authority: evidenceTransferHTTPAuthority{}, Workspace: evidenceWorkspaceHTTP{}, Cache: evidenceCacheHTTP{}})
	defer server.Close()
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := executionprotocol.NewClient(server.URL, root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	digest := strings.Repeat("a", 64)
	checkArchive := func(response *http.Response, requestErr error) {
		t.Helper()
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		defer func() { _ = response.Body.Close() }()
		contents, readErr := io.ReadAll(response.Body)
		if readErr != nil || string(contents) != "archive" || !strings.Contains(response.Header.Get(executionprotocol.ArchiveMetadataHeader), digest) {
			t.Fatalf("unexpected archive: headers=%v, contents=%q, err=%v", response.Header, contents, readErr)
		}
	}
	checkArchive(client.OpenWorkspacePreparation(ctx, "workspace"))
	if _, deniedErr := client.OpenWorkspacePreparation(ctx, "legacy"); deniedErr == nil {
		t.Fatal("legacy token accepted for workspace preparation")
	}
	for _, body := range []io.Reader{strings.NewReader("archive"), nil} {
		if revision, callErr := client.WorkspacePublication(ctx, "workspace", digest, body); callErr != nil || revision.ID != "published" {
			t.Fatalf("workspace publication: %+v, %v", revision, callErr)
		}
	}
	missingWorkspace, missingErr := client.WorkspacePublication(ctx, "workspace", "unknown", nil)
	requireEvidenceHTTPStatus(t, missingErr, http.StatusNotFound, "publication_not_recorded")
	if missingWorkspace.ID != "" {
		t.Fatal("unrecorded workspace returned a revision")
	}
	request := executionprotocol.CacheRequest{Component: "node", Key: "node:" + digest, PublicationID: "request", Digest: digest, Size: int64(len("archive"))}
	checkArchive(client.OpenCacheRestore(ctx, "cache", request))
	_, cacheMiss := client.OpenCacheRestore(ctx, "cache", executionprotocol.CacheRequest{Component: "node", Key: "missing"})
	requireEvidenceHTTPStatus(t, cacheMiss, http.StatusNotFound, "cache_miss")
	_, cacheDenied := client.OpenCacheRestore(ctx, "legacy", request)
	requireEvidenceHTTPStatus(t, cacheDenied, http.StatusUnauthorized, "workload_rejected")
	for _, body := range []io.Reader{strings.NewReader("archive"), nil} {
		if fact, callErr := client.CachePublication(ctx, "cache", request, body); callErr != nil || fact.Outcome != domain.EvidenceSucceeded {
			t.Fatalf("cache publication: %+v, %v", fact, callErr)
		}
	}
	request.PublicationID = "missing"
	_, missingCache := client.CachePublication(ctx, "cache", request, nil)
	requireEvidenceHTTPStatus(t, missingCache, http.StatusNotFound, "publication_not_recorded")
	for _, operation := range []domain.ExecutionEvidenceOperation{domain.EvidenceWorkspacePrepare, domain.EvidenceCacheRestore} {
		token := "workspace"
		if operation == domain.EvidenceCacheRestore {
			token = "cache"
		}
		fact := domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: operation, Outcome: domain.EvidenceSucceeded, ObservedAt: time.Now().UTC()}
		if reportErr := client.ReportOperation(ctx, token, fact); reportErr != nil {
			t.Fatalf("operation %s routed to the wrong authority: %v", operation, reportErr)
		}
	}
	for _, path := range []string{executionprotocol.WorkspacePublishPath, executionprotocol.CacheSavePath, executionprotocol.OperationPath} {
		request := httptest.NewRequest(http.MethodPost, "https://test"+path, strings.NewReader(`{"operation":"cache_save"}`))
		request.Header.Set("Authorization", "Bearer capability")
		request.TLS.HandshakeComplete = true
		response := httptest.NewRecorder()
		ExecutionEvidenceHandler{Authority: evidenceHTTPAuthority{}}.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("unwired path %s returned %d", path, response.Code)
		}
	}
	malformed := httptest.NewRequest(http.MethodPost, "https://test"+executionprotocol.CacheSavePath, nil)
	malformed.Header.Set("Authorization", "Bearer cache")
	malformed.Header.Set(executionprotocol.CacheRequestHeader, "not JSON")
	malformed.TLS.HandshakeComplete = true
	response := httptest.NewRecorder()
	ExecutionEvidenceHandler{Authority: evidenceHTTPAuthority{}, Cache: evidenceCacheHTTP{}}.ServeHTTP(response, malformed)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("malformed transfer returned %d", response.Code)
	}
}

func requireEvidenceHTTPStatus(t *testing.T, err error, code int, detail string) {
	t.Helper()
	var status *executionprotocol.StatusError
	if !errors.As(err, &status) || status.Status != code || status.Code != detail {
		t.Fatalf("want HTTP %d %s, got %v", code, detail, err)
	}
}

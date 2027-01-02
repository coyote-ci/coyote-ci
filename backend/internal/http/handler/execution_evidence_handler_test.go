package handler

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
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

type evidenceArtifactHTTP struct{}

func (evidenceArtifactHTTP) FreezePlan(_ context.Context, token string) (domain.ExecutionArtifactPlan, error) {
	if token == "oversized" {
		return domain.ExecutionArtifactPlan{}, repository.ErrExecutionArtifactScopeTooLarge
	}
	if token != "artifact" {
		return domain.ExecutionArtifactPlan{}, repository.ErrWorkloadDenied
	}
	return domain.ExecutionArtifactPlan{Digest: strings.Repeat("a", 64), ScopeCount: 1}, nil
}

func (evidenceArtifactHTTP) BeginScope(_ context.Context, token string, request domain.ExecutionArtifactScopeRequest) (domain.ExecutionArtifactScope, error) {
	pattern := "out/*"
	if token == "oversized" {
		pattern = strings.Repeat("a", executionprotocol.MaxArtifactScope)
	}
	return domain.ExecutionArtifactScope{ExecutionArtifactScopeRequest: request, ExecutionArtifactDefinition: domain.ExecutionArtifactDefinition{
		Patterns: []string{pattern}, Declarations: []domain.ArtifactDeclaration{{Path: pattern, Name: "server-only"}},
	}}, nil
}

func (evidenceArtifactHTTP) AdmitUpload(_ context.Context, _ string, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	if !upload.ExecutionArtifactEntry.Valid() || !upload.ExecutionArtifactScopeRef.Valid() {
		return domain.ExecutionArtifactAck{}, repository.ErrExecutionEvidenceInvalid
	}
	return domain.ExecutionArtifactAck{}, nil
}

func (evidenceArtifactHTTP) ReadAck(_ context.Context, _ string, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	if upload.LogicalPath == "out/missing" {
		return domain.ExecutionArtifactAck{}, repository.ErrArtifactNotFound
	}
	return domain.ExecutionArtifactAck{ExecutionArtifactUpload: upload, ArtifactID: "historical-id"}, nil
}

func (authority evidenceArtifactHTTP) Upload(ctx context.Context, token string, upload domain.ExecutionArtifactUpload, source io.Reader) (domain.ExecutionArtifactAck, error) {
	data, err := io.ReadAll(source)
	if err != nil || int64(len(data)) != upload.Size || (len(data) > 0 && string(data) != "data") {
		return domain.ExecutionArtifactAck{}, repository.ErrExecutionEvidenceInvalid
	}
	return authority.ReadAck(ctx, token, upload)
}

func (evidenceArtifactHTTP) SealScope(_ context.Context, _ string, seal domain.ExecutionArtifactSeal) error {
	if !seal.Valid() || seal.Count != 2 {
		return repository.ErrExecutionEvidenceInvalid
	}
	return nil
}

func (evidenceArtifactHTTP) FailScope(_ context.Context, _ string, ref domain.ExecutionArtifactScopeRef) error {
	if !ref.Valid() {
		return repository.ErrExecutionEvidenceInvalid
	}
	return nil
}

func TestExecutionArtifactHTTPSContract(t *testing.T) {
	handler := ExecutionEvidenceHandler{Authority: evidenceHTTPAuthority{}, Artifacts: evidenceArtifactHTTP{}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") == "Bearer oversized-peer" {
			_, _ = io.WriteString(writer, `{"patterns":["`+strings.Repeat("a", executionprotocol.MaxArtifactScope)+`"]}`)
			return
		}
		handler.ServeHTTP(writer, request)
	}))
	defer server.Close()
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := executionprotocol.NewClient(server.URL, root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	plan, err := client.ArtifactPlan(ctx, "artifact")
	if err != nil || plan.ScopeCount != 1 {
		t.Fatalf("artifact plan: %+v %v", plan, err)
	}
	if _, deniedErr := client.ArtifactPlan(ctx, "legacy"); deniedErr == nil {
		t.Fatal("legacy token accepted for artifact collection")
	}
	request := domain.ExecutionArtifactScopeRequest{PlanDigest: plan.Digest}
	scope, err := client.ArtifactScope(ctx, "artifact", request)
	if err != nil || scope.ExecutionArtifactScopeRequest != request || len(scope.Patterns) != 1 || len(scope.Declarations) != 0 {
		t.Fatalf("unexpected scanner scope: %+v %v", scope, err)
	}
	_, freezeErr := client.ArtifactPlan(ctx, "oversized")
	requireEvidenceHTTPStatus(t, freezeErr, http.StatusRequestEntityTooLarge, "artifact_scope_too_large")
	_, oversizedErr := client.ArtifactScope(ctx, "oversized", request)
	requireEvidenceHTTPStatus(t, oversizedErr, http.StatusRequestEntityTooLarge, "artifact_scope_too_large")
	if _, scopeErr := client.ArtifactScope(ctx, "oversized-peer", request); scopeErr == nil {
		t.Fatal("oversized scope accepted from peer")
	}
	ref := domain.ExecutionArtifactScopeRef{PlanDigest: plan.Digest, ScopeKey: "build"}
	for ordinal, body := range []string{"", "data"} {
		upload := domain.ExecutionArtifactUpload{ExecutionArtifactScopeRef: ref, ExecutionArtifactEntry: domain.ExecutionArtifactEntry{
			Ordinal: int64(ordinal), LogicalPath: "out/file", Checksum: strings.Repeat("b", 64), Size: int64(len(body)),
		}}
		if admitErr := client.ArtifactAdmit(ctx, "artifact", upload); admitErr != nil {
			t.Fatal(admitErr)
		}
		ack, uploadErr := client.ArtifactUpload(ctx, "artifact", upload, strings.NewReader(body))
		recovered, readErr := client.ArtifactAck(ctx, "artifact", upload)
		if uploadErr != nil || readErr != nil || ack != recovered || ack.ExecutionArtifactUpload != upload || ack.ArtifactID == "" {
			t.Fatalf("upload/recovery failed: %+v %+v %v %v", ack, recovered, uploadErr, readErr)
		}
		upload.LogicalPath = "out/missing"
		_, missingErr := client.ArtifactAck(ctx, "artifact", upload)
		requireEvidenceHTTPStatus(t, missingErr, http.StatusNotFound, "publication_not_recorded")
	}
	if sealErr := client.ArtifactSeal(ctx, "artifact", domain.ExecutionArtifactSeal{ExecutionArtifactScopeRef: ref, ExecutionArtifactSummary: domain.ExecutionArtifactSummary{Count: 2}}); sealErr != nil {
		t.Fatal(sealErr)
	}
	if failErr := client.ArtifactFail(ctx, "artifact", ref); failErr != nil {
		t.Fatal(failErr)
	}
}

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

type evidenceUploadRecorder struct {
	evidenceArtifactHTTP
	evidenceCacheHTTP
	calls        atomic.Int32
	publications atomic.Int32
}

func (recorder *evidenceUploadRecorder) consume(size int64, source io.Reader) error {
	recorder.calls.Add(1)
	read, err := io.Copy(io.Discard, io.LimitReader(source, size+1))
	if err != nil {
		return err
	}
	if read != size {
		return repository.ErrExecutionEvidenceInvalid
	}
	recorder.publications.Add(1)
	return nil
}

func (recorder *evidenceUploadRecorder) Upload(_ context.Context, _ string, upload domain.ExecutionArtifactUpload, source io.Reader) (domain.ExecutionArtifactAck, error) {
	return domain.ExecutionArtifactAck{}, recorder.consume(upload.Size, source)
}

func (recorder *evidenceUploadRecorder) Publish(_ context.Context, _ string, _ repository.ExecutionCachePublication, size int64, source io.Reader) (domain.ExecutionEvidenceFact, error) {
	return domain.ExecutionEvidenceFact{}, recorder.consume(size, source)
}

func TestExecutionEvidenceHTTPSUploadLimits(t *testing.T) {
	for _, endpoint := range []struct {
		name, path, header string
		metadata           func(int64) any
	}{
		{"artifact", executionprotocol.ArtifactUploadPath, executionprotocol.ArtifactUploadHeader, func(size int64) any { return domain.ExecutionArtifactUpload{Size: size} }},
		{"cache", executionprotocol.CacheSavePath, executionprotocol.CacheRequestHeader, func(size int64) any { return executionprotocol.CacheRequest{Size: size} }},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			for _, test := range []struct {
				name, body          string
				declared            int64
				chunked             bool
				status              int
				calls, publications int32
			}{
				{"known length over limit", "abcde", 4, false, http.StatusRequestEntityTooLarge, 0, 0},
				{"streamed declaration over limit", "abcde", 5, true, http.StatusRequestEntityTooLarge, 0, 0},
				{"streamed body over limit", "abcde", 4, true, http.StatusRequestEntityTooLarge, 1, 0},
				{"streamed body at limit", "abcd", 4, true, http.StatusOK, 1, 1},
			} {
				t.Run(test.name, func(t *testing.T) {
					recorder := &evidenceUploadRecorder{}
					server := httptest.NewTLSServer(ExecutionEvidenceHandler{Authority: evidenceHTTPAuthority{}, Artifacts: recorder, Cache: recorder, ArtifactMaxUploadBytes: 4, CacheMaxUploadBytes: 4})
					defer server.Close()
					var body io.Reader = strings.NewReader(test.body)
					if test.chunked {
						body = io.NopCloser(body)
					}
					request, err := http.NewRequest(http.MethodPost, server.URL+endpoint.path, body)
					if err != nil {
						t.Fatal(err)
					}
					metadata, marshalErr := json.Marshal(endpoint.metadata(test.declared))
					if marshalErr != nil {
						t.Fatal(marshalErr)
					}
					request.Header.Set(endpoint.header, string(metadata))
					request.Header.Set("Authorization", "Bearer capability")
					response, err := server.Client().Do(request)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = response.Body.Close() }()
					if response.StatusCode != test.status || recorder.calls.Load() != test.calls || recorder.publications.Load() != test.publications {
						t.Fatalf("status=%d calls=%d publications=%d; want %d, %d, %d", response.StatusCode, recorder.calls.Load(), recorder.publications.Load(), test.status, test.calls, test.publications)
					}
				})
			}
		})
	}
}

func requireEvidenceHTTPStatus(t *testing.T, err error, code int, detail string) {
	t.Helper()
	var status *executionprotocol.StatusError
	if !errors.As(err, &status) || status.Status != code || status.Code != detail {
		t.Fatalf("want HTTP %d %s, got %v", code, detail, err)
	}
}

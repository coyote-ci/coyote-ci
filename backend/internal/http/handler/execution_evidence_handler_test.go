package handler

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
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

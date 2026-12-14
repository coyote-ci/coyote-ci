package googledirectory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

type fixtureTokenSource func() (*oauth2.Token, error)

func (source fixtureTokenSource) Token() (*oauth2.Token, error) { return source() }

func TestGoogleDirectoryCredentialCancellation(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	transport := delegatedTransport{gate: make(chan struct{}, 1), tokens: fixtureTokenSource(func() (*oauth2.Token, error) {
		close(entered)
		<-release
		return nil, errors.New("credential failure")
	})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		_, err := transport.token(ctx)
		returned <- err
	}()
	<-entered
	cancel()
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatalf("token wait did not cancel: %v", err)
	}
	if _, err := transport.token(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("another token wait did not cancel: %v", err)
	}
}

func TestGoogleDirectoryDelegatedCredentialExchange(t *testing.T) {
	const account = "directory@example.test"
	const admin = "admin@example.test"
	credentialsPath := filepath.Join(t.TempDir(), "adc.json")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentialsPath)
	const directoryURL = "https://admin.googleapis.com/admin/directory/v1/users"
	defaultTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = defaultTransport })
	var requests []string
	http.DefaultTransport = fixtureTransport(func(request *http.Request) (*http.Response, error) {
		var stage, body string
		switch request.URL.Host {
		case "iamcredentials.googleapis.com":
			stage, body = "sign", `{"signedJwt":"fixture-assertion"}`
			var envelope struct{ Payload string }
			var claims struct{ Sub, Iss, Scope string }
			if decodeErr := json.NewDecoder(request.Body).Decode(&envelope); decodeErr != nil {
				return nil, decodeErr
			}
			const scopes = "https://www.googleapis.com/auth/admin.directory.user.readonly https://www.googleapis.com/auth/admin.directory.group.readonly"
			if decodeErr := json.Unmarshal([]byte(envelope.Payload), &claims); decodeErr != nil || claims.Sub != admin || claims.Iss != account || claims.Scope != scopes {
				return nil, fmt.Errorf("unexpected delegated claims: %+v, %v", claims, decodeErr)
			}
			if request.Header.Get("Authorization") != "Bearer adc-fixture" || !strings.HasSuffix(request.URL.Path, "/"+account+":signJwt") {
				return nil, errors.New("IAM signing did not use workload credentials and the configured account")
			}
		case "oauth2.googleapis.com":
			if parseErr := request.ParseForm(); parseErr != nil {
				return nil, parseErr
			}
			switch request.Form.Get("grant_type") {
			case "refresh_token":
				stage, body = "adc", `{"access_token":"adc-fixture","token_type":"Bearer","expires_in":3600}`
			case "assertion":
				if request.Form.Get("assertion") != "fixture-assertion" || request.Header.Get("Authorization") != "" {
					return nil, errors.New("OAuth exchange did not use the signed assertion alone")
				}
				stage, body = "exchange", `{"access_token":"directory-fixture","token_type":"Bearer","expires_in":3600}`
			default:
				return nil, errors.New("unexpected OAuth grant type")
			}
		case "admin.googleapis.com":
			if request.URL.String() != directoryURL || request.Header.Get("Authorization") != "Bearer directory-fixture" {
				return nil, errors.New("directory request did not use the delegated credential")
			}
			stage, body = "directory", `{}`
		default:
			return nil, fmt.Errorf("unexpected fixture host %q", request.URL.Host)
		}
		requests = append(requests, stage)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if _, err := DelegatedHTTPClient(t.Context(), account, admin); err == nil || !strings.Contains(err.Error(), "requires Application Default Credentials") {
		t.Fatalf("missing ADC should fail locally, got %v", err)
	}
	const adc = `{"type":"authorized_user","client_id":"fixture","client_secret":"fixture","refresh_token":"fixture"}`
	if writeErr := os.WriteFile(credentialsPath, []byte(adc), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, err := DelegatedHTTPClient(t.Context(), "", admin); err == nil || !strings.Contains(err.Error(), "could not configure") {
		t.Fatalf("missing service account should fail locally, got %v", err)
	}
	client, err := DelegatedHTTPClient(t.Context(), account, admin)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		request, requestErr := http.NewRequestWithContext(t.Context(), http.MethodGet, directoryURL, nil)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		response, doErr := client.Do(request)
		if doErr != nil {
			t.Fatal(doErr)
		}
		if closeErr := response.Body.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if request.Header.Get("Authorization") != "" {
			t.Fatal("delegated client mutated the caller's request")
		}
	}
	if got := strings.Join(requests, ","); got != "adc,sign,exchange,directory,directory" {
		t.Fatalf("unexpected exchange or token reuse: %s", got)
	}
}

func TestGoogleDirectoryCredentialFailuresDoNotSendRequests(t *testing.T) {
	unavailable := errors.New("provider response must not be disclosed")
	transport := delegatedTransport{gate: make(chan struct{}, 1), tokens: fixtureTokenSource(func() (*oauth2.Token, error) {
		return nil, unavailable
	})}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://untrusted.example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, transportErr := transport.RoundTrip(request); transportErr == nil || transportErr.Error() != "delegated Google Workspace token unavailable" {
		t.Fatalf("expected sanitized token error, got %v", transportErr)
	}
	credentials := credentialTransport{iam: fixtureTransport(func(*http.Request) (*http.Response, error) {
		t.Error("untrusted host reached the IAM transport")
		return nil, unavailable
	})}
	if _, transportErr := credentials.RoundTrip(request); transportErr == nil || transportErr.Error() != "unexpected Google Workspace credential endpoint" {
		t.Fatalf("expected untrusted credential endpoint rejection, got %v", transportErr)
	}
}

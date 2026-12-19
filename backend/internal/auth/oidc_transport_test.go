package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

type oidcTestRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip oidcTestRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return roundTrip(req)
}

func TestOIDCOutboundOrigins(t *testing.T) {
	policy := OIDCOutboundPolicy{ExtraOrigins: []string{"https://Keys.Example:443/"}}
	client, allowed, err := policy.client(googleOIDCIssuer)
	if err != nil {
		t.Fatal(err)
	}
	bounded, ok := client.Transport.(oidcBoundedTransport)
	if !ok {
		t.Fatal("OIDC client is missing the outbound policy wrapper")
	}
	transport, ok := bounded.next.(*http.Transport)
	if !ok {
		t.Fatal("OIDC client is missing the direct HTTP transport")
	}
	if transport.Proxy != nil || transport.TLSClientConfig != nil || client.Timeout == 0 || transport.MaxResponseHeaderBytes == 0 ||
		!errors.Is(client.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
		t.Fatal("OIDC client must use bounded, verified direct connections without redirects")
	}
	for endpoint, want := range map[string]bool{
		"https://accounts.google.com/.well-known/openid-configuration": true,
		"https://oauth2.googleapis.com/token":                          true, "https://www.googleapis.com/oauth2/v3/certs": true,
		"https://keys.example/jwks": true, "https://keys.example:8443/jwks": false,
		"http://keys.example/jwks": false, "https://other.example/jwks": false,
		"https://user@keys.example/jwks": false, "https://keys.example./jwks": false,
		"https://keys.example/jwks#fragment": false,
	} {
		if allowed(endpoint) != want {
			t.Errorf("unexpected origin decision for %q", endpoint)
		}
	}
	for _, invalid := range []string{"http://invalid.example", "https://invalid.example/full-path", "https://invalid.example/?query"} {
		if err := (OIDCOutboundPolicy{ExtraOrigins: []string{invalid}}).ValidateIssuer(googleOIDCIssuer); !errors.Is(err, errOIDCOutbound) {
			t.Errorf("invalid extra origin accepted: %q", invalid)
		}
	}
}

func TestOIDCOutboundDialUsesOneValidatedResolution(t *testing.T) {
	for _, candidate := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.1", "100.64.0.1", "192.0.2.1", "198.19.0.1", "::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "2001:db8::1", "fe80::1%test"} {
		if oidcPublicIP(netip.MustParseAddr(candidate)) {
			t.Errorf("nonpublic address accepted: %s", candidate)
		}
	}
	for _, mixed := range []bool{false, true} {
		var lookups, dials int
		dial := newOIDCDialer(func(_ context.Context, _, host string) ([]netip.Addr, error) {
			lookups++
			if host != "issuer.example" {
				t.Fatalf("wrong DNS name: %s", host)
			}
			addresses := []netip.Addr{netip.MustParseAddr("::ffff:8.8.8.8"), netip.MustParseAddr("2606:4700::1111")}
			if mixed {
				addresses = append(addresses, netip.MustParseAddr("127.0.0.1"))
			}
			return addresses, nil
		}, func(_ context.Context, _, address string) (net.Conn, error) {
			dials++
			if address != "8.8.8.8:443" {
				t.Fatalf("dial did not use validated literal: %s", address)
			}
			local, peer := net.Pipe()
			_ = peer.Close()
			return local, nil
		})
		connection, err := dial(t.Context(), "tcp", "issuer.example:443")
		if mixed {
			if !errors.Is(err, errOIDCOutbound) || dials != 0 {
				t.Fatalf("mixed results reached dial: dials=%d err=%v", dials, err)
			}
		} else if err != nil || dials != 1 {
			t.Fatalf("public lookup failed: dials=%d err=%v", dials, err)
		} else {
			_ = connection.Close()
		}
		if lookups != 1 {
			t.Fatalf("lookups=%d, want one", lookups)
		}
	}
}

func TestOIDCOutboundBoundsResponse(t *testing.T) {
	for _, test := range []struct {
		name                    string
		status, length, actual  int
		requestError, readError bool
	}{
		{name: "redirect", status: http.StatusFound, requestError: true},
		{name: "oversize header", status: http.StatusOK, length: oidcResponseLimit + 1, requestError: true},
		{name: "oversize stream", status: http.StatusOK, length: -1, actual: oidcResponseLimit + 1, readError: true},
		{name: "exact limit", status: http.StatusOK, length: -1, actual: oidcResponseLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := oidcBoundedTransport{allowed: func(string) bool { return true }, next: oidcTestRoundTripper(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: test.status, ContentLength: int64(test.length), Body: io.NopCloser(strings.NewReader(strings.Repeat("x", test.actual)))}, nil
			})}
			response, err := transport.RoundTrip(httptest.NewRequest(http.MethodGet, "https://issuer.example/keys", nil))
			if test.requestError {
				if !errors.Is(err, errOIDCOutbound) {
					t.Fatalf("expected rejected response, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			if _, readErr := io.Copy(io.Discard, response.Body); errors.Is(readErr, errOIDCOutbound) != test.readError {
				t.Fatalf("unexpected body result: %v", readErr)
			}
		})
	}
	for _, rejectBeforeNetwork := range []bool{true, false} {
		transport := oidcBoundedTransport{allowed: func(string) bool { return !rejectBeforeNetwork }, next: oidcTestRoundTripper(func(*http.Request) (*http.Response, error) {
			if rejectBeforeNetwork {
				t.Fatal("disallowed endpoint reached network")
			}
			return nil, errors.New("synthetic sensitive transport error")
		})}
		if _, err := transport.RoundTrip(httptest.NewRequest(http.MethodGet, "https://issuer.example/token", nil)); err != errOIDCOutbound {
			t.Fatal("transport failure was not sanitized")
		}
	}
}

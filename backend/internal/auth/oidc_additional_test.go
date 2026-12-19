package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

func TestNewOIDCAuthenticator_RequiresCompleteConfig(t *testing.T) {
	_, err := newOIDCAuthenticator(context.Background(), OIDCConfig{}, OIDCOutboundPolicy{})
	if err == nil || err.Error() != "OIDC issuer, client ID, client secret, and callback URL are required" {
		t.Fatalf("expected validation error, got %v", err)
	}
}

func newTestOIDCAuthenticator(ctx context.Context, cfg OIDCConfig) (*CoreOSOIDCAuthenticator, error) {
	return discoverOIDCAuthenticator(ctx, cfg, func(string) (*http.Client, func(string) bool, error) {
		client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		return client, func(string) bool { return true }, nil
	})
}

func TestDefaultOIDCScopes(t *testing.T) {
	defaults := DefaultOIDCScopes()
	if !reflect.DeepEqual(defaults, []string{"openid", "email", "profile"}) {
		t.Fatalf("unexpected default scopes: %v", defaults)
	}
}

func TestCoreOSOIDCAuthenticator_AuthorizationURLIncludesNonce(t *testing.T) {
	authenticator := &CoreOSOIDCAuthenticator{
		oauthConfig: oauth2.Config{
			ClientID:    "client-id",
			RedirectURL: "https://coyote.example.com/auth/callback/test",
			Endpoint: oauth2.Endpoint{
				AuthURL: "https://issuer.example.com/auth",
			},
			Scopes: DefaultOIDCScopes(),
		},
	}

	rawURL := authenticator.AuthorizationURL("state-1", "nonce-1", "verifier-1")
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse auth code url failed: %v", err)
	}
	query := parsed.Query()
	if got := query.Get("state"); got != "state-1" {
		t.Fatalf("expected state, got %q", got)
	}
	if got := query.Get("nonce"); got != "nonce-1" {
		t.Fatalf("expected nonce, got %q", got)
	}
	if got := query.Get("client_id"); got != "client-id" {
		t.Fatalf("expected client id, got %q", got)
	}
	if got := query.Get("scope"); got != "openid email profile" {
		t.Fatalf("expected default scopes, got %q", got)
	}
}

func TestCoreOSOIDCAuthenticator_Exchange(t *testing.T) {
	issuer, closeServer := newTestOIDCProvider(t, true, nil)
	defer closeServer()

	authenticator, err := newTestOIDCAuthenticator(context.Background(), OIDCConfig{
		Registration: OIDCRegistrationConfig{ID: "test-provider", IssuerURL: issuer},
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		RedirectURL:  "https://coyote.example.com/auth/callback",
	})
	if err != nil {
		t.Fatalf("create oidc authenticator failed: %v", err)
	}

	identity, err := authenticator.ExchangeAuthorizationCode(context.Background(), "code-1", "nonce-1", "verifier-1")
	if err != nil {
		t.Fatalf("exchange failed: %v", err)
	}
	if identity.Email != "user@example.com" {
		t.Fatalf("expected email user@example.com, got %q", identity.Email)
	}
	if identity.Admission.RegistrationID != "test-provider" || identity.Admission.Tenant != issuer || identity.Issuer != issuer || identity.Subject != "user-1" || !identity.Admission.TenantVerified || identity.Admission.EmailVerified {
		t.Fatal("verified identity did not use the configured registration")
	}
	if identity.DisplayName == nil || *identity.DisplayName != "OIDC User" {
		t.Fatalf("expected display name OIDC User, got %v", identity.DisplayName)
	}
}

func TestCoreOSOIDCAuthenticator_GoogleFirstBinding(t *testing.T) {
	registration, err := NewOIDCRegistration(OIDCRegistrationConfig{ID: "workspace", IssuerURL: googleOIDCIssuer, GoogleHostedDomain: "example.com"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, issuer string
		hostedDomain any
		allowed      bool
	}{
		{name: "workspace", issuer: googleOIDCIssuer, hostedDomain: "example.com", allowed: true},
		{name: "legacy issuer", issuer: "accounts.google.com", hostedDomain: "example.com", allowed: true},
		{name: "consumer", issuer: googleOIDCIssuer},
		{name: "different workspace", issuer: googleOIDCIssuer, hostedDomain: "other.example.com"},
		{name: "malformed claim", issuer: googleOIDCIssuer, hostedDomain: []string{"example.com"}},
		{name: "different issuer", issuer: "https://issuer.example", hostedDomain: "example.com"},
	} {
		t.Run(test.name, func(t *testing.T) {
			serverURL, stop := newTestOIDCProvider(t, true, func(claims map[string]any) {
				claims["iss"] = test.issuer
				if test.hostedDomain != nil {
					claims["hd"] = test.hostedDomain
				}
			})
			defer stop()
			authenticator := CoreOSOIDCAuthenticator{
				oauthConfig: oauth2.Config{ClientID: "client-id", Endpoint: oauth2.Endpoint{TokenURL: serverURL + "/token"}},
				verifier: oidc.NewVerifier(googleOIDCIssuer, oidc.NewRemoteKeySet(t.Context(), serverURL+"/keys"),
					&oidc.Config{ClientID: "client-id"}),
				registration: registration,
			}
			identity, exchangeErr := authenticator.ExchangeAuthorizationCode(t.Context(), "code-1", "nonce-1", "verifier-1")
			if !registration.acceptsIssuer(test.issuer) {
				if exchangeErr == nil {
					t.Fatal("accepted an unregistered token issuer")
				}
				return
			}
			if exchangeErr != nil || identity.Issuer != test.issuer || identity.Admission.RegistrationID != "workspace" || identity.Admission.Tenant != "example.com" || identity.Admission.TenantVerified != test.allowed {
				t.Fatalf("unexpected identity or first-bind decision: %+v, %v", identity, exchangeErr)
			}
		})
	}
}

func TestCoreOSOIDCAuthenticator_ExchangeRequiresIDToken(t *testing.T) {
	issuer, closeServer := newTestOIDCProvider(t, false, nil)
	defer closeServer()

	authenticator, err := newTestOIDCAuthenticator(context.Background(), OIDCConfig{
		Registration: OIDCRegistrationConfig{IssuerURL: issuer},
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		RedirectURL:  "https://coyote.example.com/auth/callback",
	})
	if err != nil {
		t.Fatalf("create oidc authenticator failed: %v", err)
	}

	_, err = authenticator.ExchangeAuthorizationCode(context.Background(), "code-1", "nonce-1", "verifier-1")
	if err == nil || !strings.Contains(err.Error(), "id_token") {
		t.Fatalf("expected missing id_token error, got %v", err)
	}
}

func newTestOIDCProvider(t *testing.T, includeIDToken bool, adjustClaims func(map[string]any)) (string, func()) {
	t.Helper()
	return newTestOIDCProtocolProvider(t, includeIDToken, adjustClaims, nil)
}

func newTestOIDCProtocolProvider(t *testing.T, includeIDToken bool, adjustClaims func(map[string]any), authorizeToken func(*http.Request, map[string]any) bool) (string, func()) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key failed: %v", err)
	}
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			writeJSON(t, w, map[string]any{
				"issuer":                 serverURL,
				"authorization_endpoint": serverURL + "/auth",
				"token_endpoint":         serverURL + "/token",
				"jwks_uri":               serverURL + "/keys",
				"authorization_response_iss_parameter_supported": authorizeToken != nil,
			})
		case "/keys":
			writeJSON(t, w, map[string]any{
				"keys": []map[string]any{{
					"kty": "RSA",
					"kid": "test-key",
					"alg": "RS256",
					"use": "sig",
					"n":   base64.RawURLEncoding.EncodeToString(privateKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(privateKey.E)).Bytes()),
				}},
			})
		case "/token":
			response := map[string]any{
				"access_token": "access-token",
				"token_type":   "Bearer",
			}
			if includeIDToken {
				claims := map[string]any{
					"iss":            serverURL,
					"sub":            "user-1",
					"aud":            "client-id",
					"exp":            time.Now().Add(time.Hour).Unix(),
					"iat":            time.Now().Add(-time.Minute).Unix(),
					"nonce":          "nonce-1",
					"email":          "user@example.com",
					"email_verified": true,
					"name":           "OIDC User",
				}
				if adjustClaims != nil {
					adjustClaims(claims)
				}
				if authorizeToken != nil && !authorizeToken(r, claims) {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(t, w, map[string]string{"error": "invalid_grant"})
					return
				}
				response["id_token"] = signIDToken(t, privateKey, claims)
			}
			writeJSON(t, w, response)
		default:
			http.NotFound(w, r)
		}
	}))
	serverURL = server.URL
	return server.URL, server.Close
}

func signIDToken(t *testing.T, privateKey *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]string{"alg": "RS256", "kid": "test-key", "typ": "JWT"})
	if err != nil {
		t.Fatalf("marshal header failed: %v", err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims failed: %v", err)
	}
	encodedHeader := base64.RawURLEncoding.EncodeToString(header)
	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)
	unsigned := encodedHeader + "." + encodedPayload
	hash := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, hash[:])
	if err != nil {
		t.Fatalf("sign jwt failed: %v", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		http.Error(w, fmt.Sprintf("encode json failed: %v", err), http.StatusInternalServerError)
	}
}

package auth

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"golang.org/x/oauth2"
)

type githubTestTransport func(*http.Request) (*http.Response, error)

func (transport githubTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func githubTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func githubTestProvider(secret, callback string, authority domain.OIDCAuthority) *githubOAuthProvider {
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return newGitHubOAuthProvider("client", secret, callback, authority, client)
}

func TestGitHubOAuthProof(t *testing.T) {
	const callback = "https://ci.example/auth/callback/github"
	authority := domain.OIDCAuthority{RegistrationID: "github", Tenant: githubIdentityNamespace}
	provider := githubTestProvider("test-secret", callback, authority)
	verifier := oauth2.GenerateVerifier()
	authorization, err := url.Parse(provider.AuthorizationURL("state", "unused", verifier))
	if err != nil {
		t.Fatal(err)
	}
	query := authorization.Query()
	if authorization.Scheme+"://"+authorization.Host+authorization.Path != githubAuthorizationURL || query.Get("state") != "state" ||
		query.Get("redirect_uri") != callback || query.Get("code_challenge_method") != "S256" ||
		query.Get("code_challenge") != oauth2.S256ChallengeFromVerifier(verifier) || query.Has("nonce") || query.Has("scope") {
		t.Fatalf("unexpected authorization URL: %s", authorization)
	}
	requests := 0
	profile := `"login":"before","email":"before@example.org"`
	provider.client.Transport = githubTestTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		switch request.URL.String() {
		case githubTokenURL:
			if request.Method != http.MethodPost || request.FormValue("client_id") != "client" || request.FormValue("client_secret") != "test-secret" ||
				request.FormValue("code") != "test-code" || request.FormValue("code_verifier") != verifier || request.FormValue("redirect_uri") != callback {
				t.Fatal("unexpected token request")
			}
			return githubTestResponse(http.StatusOK, `{"access_token":"test-token","token_type":"bearer","scope":"","refresh_token":"ignored"}`), nil
		case githubUserURL:
			if request.Method != http.MethodGet || request.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatal("unexpected user request")
			}
			return githubTestResponse(http.StatusOK, `{"id":9223372036854775807,"type":"User",`+profile+`}`), nil
		default:
			t.Fatal("unexpected GitHub endpoint")
			return nil, nil
		}
	})
	proof, err := provider.ExchangeAuthorizationCode(t.Context(), "test-code", "", verifier)
	if err != nil || requests != 2 || proof.Issuer != githubIdentityNamespace || proof.Subject != "9223372036854775807" ||
		proof.Email != "" || proof.DisplayName != nil || proof.Admission.EmailVerified || !proof.Admission.TenantVerified || proof.Admission.OIDCAuthority != authority {
		t.Fatalf("unexpected verified identity: %+v, %v", proof, err)
	}
	profile = `"login":"after","email":null`
	updated, updateErr := provider.ExchangeAuthorizationCode(t.Context(), "test-code", "", verifier)
	if updateErr != nil || updated != proof || requests != 4 {
		t.Fatalf("renamed account changed its proof: %+v, %v", updated, updateErr)
	}
}

func TestGitHubOAuthRejectsUnsafeUpstream(t *testing.T) {
	const validToken = `{"access_token":"private-token","token_type":"bearer","scope":""}`
	const validUser = `{"type":"User","id":1}`
	for _, test := range []struct {
		name, token, user       string
		tokenStatus, userStatus int
	}{
		{name: "token HTTP failure", tokenStatus: 500, token: "private-response"},
		{name: "OAuth error", token: `{"error":"private-response"}`},
		{name: "incorrect token type", token: `{"access_token":"private-token","token_type":"basic","scope":""}`},
		{name: "scoped token", token: `{"access_token":"private-token","token_type":"bearer","scope":"repo"}`},
		{name: "missing scopes evidence", token: `{"access_token":"private-token","token_type":"bearer"}`},
		{name: "oversized token", token: strings.Repeat(" ", githubResponseLimit) + validToken},
		{name: "token redirect", tokenStatus: 307},
		{name: "user HTTP failure", token: validToken, userStatus: 403, user: "private-response"},
		{name: "user redirect", token: validToken, userStatus: 302},
		{name: "oversized user", token: validToken, user: validUser + strings.Repeat(" ", githubResponseLimit)},
		{name: "non-human", token: validToken, user: `{"id":1,"type":"Bot"}`},
		{name: "missing ID", token: validToken, user: `{"type":"User"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := githubTestProvider("private-secret", "https://ci.example/auth/callback/github", domain.OIDCAuthority{})
			provider.client.Transport = githubTestTransport(func(request *http.Request) (*http.Response, error) {
				status, body := test.tokenStatus, test.token
				switch request.URL.String() {
				case githubTokenURL:
				case githubUserURL:
					if test.token != validToken {
						t.Fatal("requested a user after rejecting the token")
					}
					status, body = test.userStatus, test.user
				default:
					t.Fatal("followed a backchannel redirect")
				}
				if status == 0 {
					status = http.StatusOK
				}
				response := githubTestResponse(status, body)
				response.Header.Set("Location", "https://redirect.example/")
				return response, nil
			})
			proof, err := provider.ExchangeAuthorizationCode(t.Context(), "private-code", "", "verifier")
			if err == nil || strings.Contains(err.Error(), "private-") || proof != (ExternalIdentityEvidence{}) {
				t.Fatalf("upstream failure was accepted or not sanitized: %+v, %v", proof, err)
			}
		})
	}
	for _, id := range []string{`"1"`, `null`, `0`, `-1`, `01`, `1.0`, `1e0`, `9223372036854775808`} {
		t.Run(id, func(t *testing.T) {
			provider := githubTestProvider("secret", "https://ci.example/auth/callback/github", domain.OIDCAuthority{})
			provider.client.Transport = githubTestTransport(func(request *http.Request) (*http.Response, error) {
				if request.URL.String() == githubTokenURL {
					return githubTestResponse(http.StatusOK, validToken), nil
				}
				return githubTestResponse(http.StatusOK, `{"type":"User","id":`+id+`}`), nil
			})
			if _, err := provider.ExchangeAuthorizationCode(t.Context(), "code", "", "verifier"); err == nil {
				t.Fatal("accepted invalid ID")
			}
		})
	}
	provider := githubTestProvider("secret", "https://ci.example/auth/callback/github", domain.OIDCAuthority{})
	provider.client.Timeout = 10 * time.Millisecond
	provider.client.Transport = githubTestTransport(func(request *http.Request) (*http.Response, error) {
		<-request.Context().Done()
		return nil, request.Context().Err()
	})
	for _, verifier := range []string{"", "verifier"} {
		if _, err := provider.ExchangeAuthorizationCode(t.Context(), "code", "", verifier); err == nil || strings.Contains(err.Error(), "deadline") {
			t.Fatalf("missing verifier or timeout was accepted or exposed: %v", err)
		}
	}
}

func TestGitHubOAuthDurableDispatch(t *testing.T) {
	issuer, stop := newTestOIDCProvider(t, true, nil)
	t.Cleanup(stop)
	store := &testOIDCLoginStore{requests: make(map[domain.OIDCLoginCorrelation]domain.OIDCLoginSecrets)}
	github := oidcTestConfig("github", "", "/github")
	github.Kind = ProviderKindGitHub
	generic := oidcTestConfig("custom", issuer, "/custom")
	google := oidcTestConfig("google", googleOIDCIssuer, "/google")
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = githubTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == googleOIDCIssuer+"/.well-known/openid-configuration" {
			return githubTestResponse(http.StatusOK, `{"issuer":"https://accounts.google.com","authorization_endpoint":"https://accounts.google.com/authorize","token_endpoint":"https://accounts.google.com/token","jwks_uri":"https://accounts.google.com/keys"}`), nil
		}
		return transport.RoundTrip(request)
	})
	flow := newTestCatalogFlow(t, []OIDCProviderConfig{google, generic, github}, 1, store)
	adapter, buildErr := flow.providers[2].adapter(t.Context(), nil)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	provider, found := adapter.(*githubOAuthProvider)
	if !found {
		t.Fatal("named registration did not construct the GitHub adapter")
	}
	provider.client.Transport = githubTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid callback reached GitHub")
		return nil, nil
	})
	defaultLogin, err := flow.Begin(t.Context(), "/auth/login")
	if err != nil || !strings.HasPrefix(defaultLogin.URL, googleOIDCIssuer) {
		t.Fatalf("default login no longer selects Google: %v", err)
	}
	genericLogin, err := flow.Begin(t.Context(), "/auth/login/custom")
	if err != nil || !strings.HasPrefix(genericLogin.URL, issuer) {
		t.Fatalf("named login no longer selects generic OIDC: %v", err)
	}
	const path = "/auth/callback/github"
	const githubIssuer = "https://github.com/login/oauth"
	for _, test := range []struct {
		name  string
		query url.Values
		want  error
	}{
		{"provider denial", url.Values{"iss": {githubIssuer}, "error": {"access_denied"}}, ErrOIDCLoginFailed},
		{"denial without issuer", url.Values{"error": {"access_denied"}}, ErrOIDCInvalidCallback},
		{"duplicate error", url.Values{"iss": {githubIssuer}, "error": {"access_denied", "duplicate"}}, ErrOIDCInvalidCallback},
		{"error and code", url.Values{"iss": {githubIssuer}, "error": {"access_denied"}, "code": {"code"}}, ErrOIDCInvalidCallback},
		{"missing issuer", url.Values{"code": {"code"}}, ErrOIDCInvalidCallback},
		{"empty issuer", url.Values{"iss": {""}, "code": {"code"}}, ErrOIDCInvalidCallback},
		{"incorrect issuer", url.Values{"iss": {googleOIDCIssuer}, "code": {"code"}}, ErrOIDCInvalidCallback},
		{"identity namespace", url.Values{"iss": {githubIdentityNamespace}, "code": {"code"}}, ErrOIDCInvalidCallback},
		{"duplicate issuer", url.Values{"iss": {githubIssuer, githubIssuer}, "code": {"code"}}, ErrOIDCInvalidCallback},
		{"trailing slash", url.Values{"iss": {githubIssuer + "/"}, "code": {"code"}}, ErrOIDCInvalidCallback},
		{"different host", url.Values{"iss": {"https://github.example/login/oauth"}, "code": {"code"}}, ErrOIDCInvalidCallback},
		{"malformed issuer", url.Values{"iss": {"https://[github.com/login/oauth"}, "code": {"code"}}, ErrOIDCInvalidCallback},
		{"duplicate code", url.Values{"iss": {githubIssuer}, "code": {"code", "duplicate"}}, ErrOIDCInvalidCallback},
		{"missing code", url.Values{"iss": {githubIssuer}}, ErrOIDCInvalidCallback},
		{"blank code", url.Values{"iss": {githubIssuer}, "code": {" "}}, ErrOIDCInvalidCallback},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempt, startErr := flow.Begin(t.Context(), "/auth/login/github")
			if startErr != nil || !strings.HasPrefix(attempt.URL, githubAuthorizationURL+"?") {
				t.Fatalf("GitHub provider did not start: %v", startErr)
			}
			test.query.Set("state", attempt.State)
			for _, wrong := range []struct{ path, binding string }{{path, oauth2.GenerateVerifier()}, {"/auth/callback/custom", attempt.BrowserBinding}} {
				if _, callbackErr := flow.Complete(t.Context(), wrong.path, wrong.binding, test.query); !errors.Is(callbackErr, ErrOIDCInvalidCallback) {
					t.Fatalf("uncorrelated callback returned %v", callbackErr)
				}
			}
			if _, callbackErr := flow.Complete(t.Context(), path, attempt.BrowserBinding, test.query); !errors.Is(callbackErr, test.want) {
				t.Fatalf("callback returned %v, want %v", callbackErr, test.want)
			}
			if _, replayErr := flow.Complete(t.Context(), path, attempt.BrowserBinding, test.query); !errors.Is(replayErr, ErrOIDCInvalidCallback) {
				t.Fatalf("replay returned %v", replayErr)
			}
			corrected := url.Values{"state": {attempt.State}, "code": {"code"}, "iss": {githubIssuer}}
			if _, replayErr := flow.Complete(t.Context(), path, attempt.BrowserBinding, corrected); !errors.Is(replayErr, ErrOIDCInvalidCallback) {
				t.Fatalf("corrected callback reused a consumed attempt: %v", replayErr)
			}
		})
	}
	attempt, err := flow.Begin(t.Context(), "/auth/login/github")
	if err != nil {
		t.Fatal(err)
	}
	callback, err := url.ParseQuery("code=example-code&state=" + url.QueryEscape(attempt.State) + "&iss=https%3A%2F%2Fgithub.com%2Flogin%2Foauth")
	if err != nil {
		t.Fatal(err)
	}
	updated := newTestCatalogFlow(t, []OIDCProviderConfig{google, generic, github}, 2, store)
	if _, staleErr := updated.Complete(t.Context(), path, attempt.BrowserBinding, callback); !errors.Is(staleErr, ErrOIDCInvalidCallback) {
		t.Fatalf("stale GitHub revision returned %v", staleErr)
	}
	provider.client.Transport = githubTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == githubTokenURL {
			authorization, parseErr := url.Parse(attempt.URL)
			if parseErr != nil || request.FormValue("code") != "example-code" || oauth2.S256ChallengeFromVerifier(request.FormValue("code_verifier")) != authorization.Query().Get("code_challenge") {
				t.Fatal("exchange did not use the verifier from the persisted attempt")
			}
			return githubTestResponse(http.StatusOK, `{"access_token":"test-token","token_type":"bearer","scope":""}`), nil
		}
		return githubTestResponse(http.StatusOK, `{"id":123,"type":"User"}`), nil
	})
	proof, err := flow.Complete(t.Context(), path, attempt.BrowserBinding, callback)
	if err != nil || proof.Issuer != githubIdentityNamespace || proof.Subject != "123" || proof.Admission.RegistrationID != "github" {
		t.Fatalf("GitHub callback did not return verified proof: %+v, %v", proof, err)
	}
	if _, replayErr := flow.Complete(t.Context(), path, attempt.BrowserBinding, callback); !errors.Is(replayErr, ErrOIDCInvalidCallback) {
		t.Fatalf("successful GitHub callback was replayable: %v", replayErr)
	}
}

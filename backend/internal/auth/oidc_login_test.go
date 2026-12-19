package auth

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

type testOIDCLoginStore struct {
	mu       sync.Mutex
	requests map[domain.OIDCLoginCorrelation]domain.OIDCLoginSecrets
}

func (store *testOIDCLoginStore) Create(_ context.Context, key domain.OIDCLoginCorrelation, secrets domain.OIDCLoginSecrets) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.requests[key] = secrets
	return nil
}

func (store *testOIDCLoginStore) Consume(_ context.Context, key domain.OIDCLoginCorrelation) (domain.OIDCLoginSecrets, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	secrets, found := store.requests[key]
	delete(store.requests, key)
	return secrets, found, nil
}

func oidcTestConfig(id, issuer, route string) OIDCProviderConfig {
	return OIDCProviderConfig{Label: id, OIDCConfig: OIDCConfig{Registration: OIDCRegistrationConfig{ID: id, IssuerURL: issuer},
		ClientID: "client-id", ClientSecret: "client-secret", RedirectURL: "https://ci.example/auth/callback" + route}}
}

func TestOIDCRegistryValidation(t *testing.T) {
	first := oidcTestConfig("default", googleOIDCIssuer, "")
	second := oidcTestConfig("custom", "https://id.example/realm", "/custom")
	providers, err := ValidateOIDCProviders([]OIDCProviderConfig{first}, "", true)
	if err != nil || providers[0].Info.LoginURL != "/auth/login" || providers[0].CallbackURI != first.RedirectURL {
		t.Fatalf("unexpected legacy Google configuration: %v", err)
	}
	legacyRevision := providers[0].Revision
	first.Kind = ProviderKindOIDC
	providers, err = ValidateOIDCProviders([]OIDCProviderConfig{first, second}, "https://ci.example", false)
	if err != nil || providers[0].Info.LoginURL != "/auth/login/default" || providers[1].Info.LoginURL != "/auth/login/custom" {
		t.Fatalf("unexpected multi-provider configuration: %v", err)
	}
	if providers[0].Revision != legacyRevision || hex.EncodeToString(legacyRevision[:]) != "609c227e3d076b257ce55c5337743ee41600518789a76368868dcd9d5ba4df48" ||
		hex.EncodeToString(providers[1].Revision[:]) != "100930ae79791c932c126d46a3b1e9c5f318c05dcd4b2de84c5464aadda7d4c4" {
		t.Fatal("OIDC attempt revisions changed across the provider extraction or legacy-to-registry transition")
	}
	for _, test := range []struct {
		name   string
		change func(*OIDCProviderConfig)
	}{
		{"duplicate ID", func(cfg *OIDCProviderConfig) { cfg.Registration.ID = "default" }},
		{"duplicate issuer", func(cfg *OIDCProviderConfig) { cfg.Registration.IssuerURL = googleOIDCIssuer }},
		{"duplicate callback", func(cfg *OIDCProviderConfig) { cfg.RedirectURL = first.RedirectURL }},
		{"missing ID", func(cfg *OIDCProviderConfig) { cfg.Registration.ID = "" }},
		{"unknown scope set", func(cfg *OIDCProviderConfig) { cfg.Scopes = []string{"email"} }},
		{"cross origin callback", func(cfg *OIDCProviderConfig) { cfg.RedirectURL = "https://elsewhere.example/auth/callback/custom" }},
		{"nonlocal HTTP issuer", func(cfg *OIDCProviderConfig) { cfg.Registration.IssuerURL = "http://id.example" }},
		{"directory on unrelated provider", func(cfg *OIDCProviderConfig) { cfg.Registration.DirectoryTenantID = "C123" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := second
			test.change(&candidate)
			if _, validateErr := ValidateOIDCProviders([]OIDCProviderConfig{first, candidate}, "https://ci.example", false); validateErr == nil {
				t.Fatal("accepted invalid registry")
			}
		})
	}
}

func TestGitHubRegistryAndApproval(t *testing.T) {
	const origin = "https://ci.example"
	github := oidcTestConfig("github", "", "/github")
	github.Kind = ProviderKindGitHub
	registrations, err := ValidateOIDCProviders([]OIDCProviderConfig{github}, origin, false)
	if err != nil {
		t.Fatal(err)
	}
	registration := registrations[0]
	pin := registration.Pin()
	if registration.Kind() != ProviderKindGitHub || pin.Issuer != githubIdentityNamespace || pin.Tenant != githubIdentityNamespace || registration.Info.LoginURL != "/auth/login/github" || len(registration.DirectoryIssuers()) != 0 {
		t.Fatalf("unexpected GitHub registration: %+v", registration)
	}
	for _, change := range []func(*OIDCProviderConfig){
		func(cfg *OIDCProviderConfig) { cfg.ClientID = "other-client" },
		func(cfg *OIDCProviderConfig) { cfg.Revision = "new-epoch" },
	} {
		changed := github
		change(&changed)
		updated, updateErr := ValidateOIDCProviders([]OIDCProviderConfig{changed}, origin, false)
		if updateErr != nil || updated[0].Revision == registration.Revision || updated[0].Pin() != pin {
			t.Fatalf("configuration change did not invalidate attempts without changing the pin: %v", updateErr)
		}
	}
	for _, test := range []struct {
		name   string
		change func(*OIDCProviderConfig)
	}{
		{"kind", func(cfg *OIDCProviderConfig) { cfg.Kind = "unknown" }},
		{"unnamed", func(cfg *OIDCProviderConfig) { cfg.Registration.ID = "" }},
		{"issuer", func(cfg *OIDCProviderConfig) { cfg.Registration.IssuerURL = googleOIDCIssuer }},
		{"OIDC kind cannot reserve GitHub namespace", func(cfg *OIDCProviderConfig) {
			cfg.Kind, cfg.Registration.IssuerURL = ProviderKindOIDC, githubIdentityNamespace
		}},
		{"scope", func(cfg *OIDCProviderConfig) { cfg.Scopes = []string{"openid"} }},
		{"directory domain", func(cfg *OIDCProviderConfig) { cfg.Registration.GoogleHostedDomain = "example.com" }},
		{"directory tenant", func(cfg *OIDCProviderConfig) { cfg.Registration.DirectoryTenantID = "C123" }},
		{"no secret", func(cfg *OIDCProviderConfig) { cfg.ClientSecret = " " }},
		{"no client", func(cfg *OIDCProviderConfig) { cfg.ClientID = " " }},
		{"unnamed callback", func(cfg *OIDCProviderConfig) { cfg.RedirectURL = origin + "/auth/callback" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := github
			test.change(&candidate)
			if _, invalidErr := ValidateOIDCProviders([]OIDCProviderConfig{candidate}, origin, false); invalidErr == nil {
				t.Fatal("accepted invalid provider")
			}
		})
	}
	if _, legacyErr := ValidateOIDCProviders([]OIDCProviderConfig{github}, origin, true); legacyErr == nil {
		t.Fatal("accepted GitHub in legacy mode")
	}
	approval := domain.OIDCApproval{OIDCAuthority: pin.OIDCAuthority, Method: domain.OIDCExactSubject, Issuer: pin.Issuer, Subject: "9223372036854775807"}
	if !registration.ValidateApproval(approval) {
		t.Fatal("rejected a canonical int64 subject")
	}
	for _, subject := range []string{"", "0", "-1", "+1", "01", "1.0", " 1", "1 ", "9223372036854775808", "octocat"} {
		approval.Subject = subject
		if registration.ValidateApproval(approval) {
			t.Fatalf("accepted invalid approval subject %q", subject)
		}
	}
	approval.Subject, approval.Issuer = "1", googleOIDCIssuer
	if registration.ValidateApproval(approval) {
		t.Fatal("accepted an overridden namespace")
	}
	approval.Method, approval.Subject, approval.Issuer = domain.OIDCVerifiedEmail, "", ""
	if registration.ValidateApproval(approval) {
		t.Fatal("accepted verified-email admission for GitHub")
	}
}

type testLoginProvider struct {
	authorize func(state, nonce, verifier string) string
	validate  func(url.Values) bool
	exchange  func(context.Context, string, string, string) (ExternalIdentityEvidence, error)
}

func (provider testLoginProvider) AuthorizationURL(state, nonce, verifier string) string {
	return provider.authorize(state, nonce, verifier)
}

func (provider testLoginProvider) ValidateCallbackParameters(response url.Values) bool {
	return provider.validate(response)
}

func (provider testLoginProvider) ExchangeAuthorizationCode(ctx context.Context, code, nonce, verifier string) (ExternalIdentityEvidence, error) {
	return provider.exchange(ctx, code, nonce, verifier)
}

func TestOIDCDynamicAdapterCache(t *testing.T) {
	const origin = "https://ci.example"
	store := &testOIDCLoginStore{requests: make(map[domain.OIDCLoginCorrelation]domain.OIDCLoginSecrets)}
	configs := []OIDCProviderConfig{oidcTestConfig("first", googleOIDCIssuer, "/first"), oidcTestConfig("second", "https://id.example", "/second")}
	registrations, err := ValidateOIDCProviders(configs, origin, false)
	if err != nil {
		t.Fatal(err)
	}
	var revision [32]byte
	var builds atomic.Int32
	flow := NewDynamicOIDCLoginFlow(origin, func(context.Context) (*OIDCLoginFlow, error) {
		snapshot := NewCatalogOIDCLoginFlow(configs, registrations, revision, store, OIDCOutboundPolicy{})
		for index := range snapshot.providers {
			snapshot.providers[index].build = func(context.Context) (loginProvider, error) {
				builds.Add(1)
				return testLoginProvider{
					authorize: func(string, string, string) string { return "https://id.example/authorize" },
					validate:  func(url.Values) bool { return true },
					exchange: func(context.Context, string, string, string) (ExternalIdentityEvidence, error) {
						return ExternalIdentityEvidence{Subject: "fixture"}, nil
					},
				}, nil
			}
		}
		return snapshot, nil
	})
	begin := func(provider string) OIDCLoginStart {
		t.Helper()
		attempt, beginErr := flow.Begin(t.Context(), "/auth/login/"+provider)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		return attempt
	}
	complete := func(attempt OIDCLoginStart) (ExternalIdentityEvidence, [32]byte, error) {
		return flow.CompleteWithRevision(t.Context(), "/auth/callback/first", attempt.BrowserBinding,
			url.Values{"state": {attempt.State}, "code": {"fixture-code"}})
	}
	revision[0] = 1
	attempt := begin("first")
	if identity, actual, completeErr := complete(attempt); completeErr != nil || actual != revision || identity.Subject != "fixture" {
		t.Fatalf("callback did not use revision %v: identity=%+v revision=%v err=%v", revision, identity, actual, completeErr)
	}
	stale := begin("first")
	if count := builds.Load(); count != 1 {
		t.Fatalf("built the same provider revision %d times across starts and callback; want 1", count)
	}
	begin("second")
	revision[0] = 2
	if _, _, completeErr := complete(stale); !errors.Is(completeErr, ErrOIDCInvalidCallback) {
		t.Fatalf("old correlation survived a catalog change: %v", completeErr)
	}
	begin("first")
	if count := builds.Load(); count != 3 {
		t.Fatalf("built %d adapters; want one per provider and revision used", count)
	}
}

func TestOIDCAdapterCacheCoalescesDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &oidcAdapterCache{entries: make(map[oidcAdapterKey]*oidcAdapterBuild)}
		var builds atomic.Int32
		release := make(chan struct{})
		discoveryErr := errors.New("discovery unavailable")
		adapter := &testLoginProvider{}
		provider := oidcLoginProvider{build: func(ctx context.Context) (loginProvider, error) {
			if builds.Add(1) == 1 {
				<-release
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return nil, discoveryErr
			}
			return adapter, nil
		}}
		start := func(ctx context.Context) <-chan error {
			result := make(chan error, 1)
			go func() {
				_, err := cache.get(ctx, provider)
				result <- err
			}()
			return result
		}
		leaderCtx, cancel := context.WithCancel(t.Context())
		leader := start(leaderCtx)
		synctest.Wait()
		follower := start(t.Context())
		synctest.Wait()
		cancel()
		if cancelErr := <-leader; !errors.Is(cancelErr, context.Canceled) {
			t.Errorf("canceled waiter got %v, want context cancellation", cancelErr)
		}
		if count := builds.Load(); count != 1 {
			t.Errorf("concurrent waiters started %d builds, want 1", count)
		}
		close(release)
		if buildErr := <-follower; !errors.Is(buildErr, discoveryErr) {
			t.Fatalf("remaining waiter did not get the shared discovery result: %v", buildErr)
		}
		if _, cancelErr := cache.get(leaderCtx, provider); !errors.Is(cancelErr, context.Canceled) {
			t.Fatalf("already canceled request was accepted: %v", cancelErr)
		}
		for range 2 {
			if actual, getErr := cache.get(t.Context(), provider); getErr != nil || actual != adapter {
				t.Fatalf("retry did not return the reusable adapter: %v", getErr)
			}
		}
		if count := builds.Load(); count != 2 {
			t.Fatalf("built %d times, want one failed build and one successful retry", count)
		}
	})
}

func TestOIDCAdapterCacheBoundsRetainedRevisions(t *testing.T) {
	cache := &oidcAdapterCache{entries: make(map[oidcAdapterKey]*oidcAdapterBuild)}
	provider := oidcLoginProvider{build: func(context.Context) (loginProvider, error) { return &testLoginProvider{}, nil }}
	for revision := range maxCachedOIDCAdapters + 1 {
		provider.Revision[0] = byte(revision)
		if _, err := cache.get(t.Context(), provider); err != nil {
			t.Fatal(err)
		}
	}
	if count := len(cache.entries); count != maxCachedOIDCAdapters {
		t.Fatalf("retained %d adapters, want %d", count, maxCachedOIDCAdapters)
	}
}

func TestOIDCCatalogLoginRevision(t *testing.T) {
	const origin = "https://ci.example"
	store := &testOIDCLoginStore{requests: make(map[domain.OIDCLoginCorrelation]domain.OIDCLoginSecrets)}
	catalog := domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{
		{ID: "github", Label: "GitHub", Kind: "github", ClientID: "client"},
	}}
	credentials := map[string][]byte{domain.AuthProviderCredentialSlot("github"): []byte("fixture-credential")}
	policy := OIDCOutboundPolicy{}
	configs, registrations, err := CatalogOIDCProviders(catalog, credentials, origin, policy)
	if err != nil {
		t.Fatal(err)
	}
	pins, err := CatalogOIDCPins(catalog, origin, policy)
	if err != nil || len(pins) != 1 || pins[0] != registrations[0].Pin() {
		t.Fatalf("catalog pins differ from runtime authority: %v", err)
	}
	for _, candidate := range []domain.AuthProviderCatalog{{}, {Providers: []domain.AuthProviderSettings{catalog.Providers[0], catalog.Providers[0]}},
		{Providers: []domain.AuthProviderSettings{{ID: "github", Kind: "oidc", Issuer: "http://localhost", Label: "OIDC", ClientID: "client"}}}} {
		if _, _, invalidErr := CatalogOIDCProviders(candidate, credentials, origin, policy); !errors.Is(invalidErr, domain.ErrApplicationConfigurationInvalid) {
			t.Fatalf("invalid catalog accepted: %v", invalidErr)
		}
	}
	if _, _, missingErr := CatalogOIDCProviders(catalog, nil, origin, policy); !errors.Is(missingErr, domain.ErrApplicationConfigurationInvalid) {
		t.Fatal("catalog accepted absent credentials")
	}
	var revision [32]byte
	var resolveErr error
	var exchanges int
	flow := NewDynamicOIDCLoginFlow(origin, func(context.Context) (*OIDCLoginFlow, error) {
		if resolveErr != nil {
			return nil, resolveErr
		}
		snapshot := NewCatalogOIDCLoginFlow(configs, registrations, revision, store, policy)
		if verifyErr := snapshot.ValidateDiscovery(t.Context()); verifyErr != nil {
			t.Fatal(verifyErr)
		}
		if revision[0] > 1 {
			snapshot.providers[0].build = func(context.Context) (loginProvider, error) {
				return testLoginProvider{authorize: func(string, string, string) string { return "https://github.com/login/oauth/authorize" },
					validate: func(url.Values) bool { return true },
					exchange: func(context.Context, string, string, string) (ExternalIdentityEvidence, error) {
						exchanges++
						return ExternalIdentityEvidence{Issuer: githubIdentityNamespace, Subject: "42"}, nil
					}}, nil
			}
		}
		return snapshot, nil
	})
	revision[0] = 1
	attempt, err := flow.Begin(t.Context(), "/auth/login/github")
	if err != nil || !strings.HasPrefix(attempt.URL, "https://github.com/login/oauth/authorize?") {
		t.Fatalf("dynamic GitHub did not use the fixed HTTPS endpoint: %v", err)
	}
	revision[0] = 2
	query := url.Values{"state": {attempt.State}, "code": {"fixture-code"}}
	if _, _, staleErr := flow.CompleteWithRevision(t.Context(), "/auth/callback/github", attempt.BrowserBinding, query); !errors.Is(staleErr, ErrOIDCInvalidCallback) || exchanges != 0 {
		t.Fatalf("obsolete attempt reached exchange: %v", staleErr)
	}
	current, err := flow.Begin(t.Context(), "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	query.Set("state", current.State)
	identity, admittedRevision, err := flow.CompleteWithRevision(t.Context(), "/auth/callback/github", current.BrowserBinding, query)
	if err != nil || admittedRevision != revision || identity.Subject != "42" || exchanges != 1 {
		t.Fatalf("callback did not return verified evidence and the catalog revision: %v", err)
	}
	resolveErr = errors.New("catalog unavailable")
	if _, beginErr := flow.Begin(t.Context(), "/auth/login"); !errors.Is(beginErr, resolveErr) {
		t.Fatalf("login did not fail closed: %v", beginErr)
	}
	if _, _, callbackErr := flow.CompleteWithRevision(t.Context(), "/auth/callback/github", current.BrowserBinding, query); !errors.Is(callbackErr, resolveErr) {
		t.Fatalf("callback did not fail closed: %v", callbackErr)
	}
}

func TestOIDCLoginFlowDispatchesThroughProvider(t *testing.T) {
	issuer, stop := newTestOIDCProvider(t, true, nil)
	t.Cleanup(stop)
	store := &testOIDCLoginStore{requests: make(map[domain.OIDCLoginCorrelation]domain.OIDCLoginSecrets)}
	flow, err := NewOIDCLoginFlow(t.Context(), []OIDCProviderConfig{oidcTestConfig("default", issuer, "")}, "", true, store)
	if err != nil {
		t.Fatal(err)
	}
	if _, beginErr := flow.Begin(t.Context(), "/auth/login/default"); !errors.Is(beginErr, ErrOIDCProviderUnavailable) {
		t.Fatalf("legacy named login returned %v", beginErr)
	}
	var state, nonce, verifier string
	var validations, exchanges int
	flow.providers[0].authenticator = testLoginProvider{
		authorize: func(sentState, sentNonce, sentVerifier string) string {
			state, nonce, verifier = sentState, sentNonce, sentVerifier
			return "https://id.example/authorize"
		},
		validate: func(query url.Values) bool {
			validations++
			return query.Get("provider_parameter") == "valid"
		},
		exchange: func(_ context.Context, code, storedNonce, storedVerifier string) (ExternalIdentityEvidence, error) {
			exchanges++
			if code != "test-code" || storedNonce != nonce || storedVerifier != verifier {
				t.Fatal("provider did not receive the code and stored attempt secrets")
			}
			return ExternalIdentityEvidence{}, errors.New("provider verification failed")
		},
	}
	for _, test := range []struct {
		parameter string
		want      error
		exchanges int
	}{
		{"invalid", ErrOIDCInvalidCallback, 0},
		{"valid", ErrOIDCLoginFailed, 1},
	} {
		attempt, beginErr := flow.Begin(t.Context(), "/auth/login")
		if beginErr != nil || attempt.URL != "https://id.example/authorize" || attempt.State != state || nonce == "" || verifier == "" {
			t.Fatalf("legacy login did not delegate authorization URL: %v", beginErr)
		}
		query := url.Values{"state": {state}, "code": {"test-code"}, "provider_parameter": {test.parameter}}
		before := validations
		if _, callbackErr := flow.Complete(t.Context(), "/auth/callback", attempt.BrowserBinding, query); !errors.Is(callbackErr, test.want) || validations != before+1 || exchanges != test.exchanges {
			t.Fatalf("callback returned %v; wanted %v with %d exchanges, got %d", callbackErr, test.want, test.exchanges, exchanges)
		}
		if _, replayErr := flow.Complete(t.Context(), "/auth/callback", attempt.BrowserBinding, query); !errors.Is(replayErr, ErrOIDCInvalidCallback) || validations != before+1 || exchanges != test.exchanges {
			t.Fatalf("replayed callback reached provider or returned the wrong error: %v", replayErr)
		}
	}
}

func TestOIDCLoginFlowCorrelationAndProtocol(t *testing.T) {
	var exchanges atomic.Int32
	issuer, stop := newTestOIDCProtocolProvider(t, true, nil, func(request *http.Request, claims map[string]any) bool {
		exchanges.Add(1)
		code := strings.Split(request.FormValue("code"), ".")
		if len(code) != 2 || request.FormValue("redirect_uri") != "https://ci.example/auth/callback/custom" ||
			oauth2.S256ChallengeFromVerifier(request.FormValue("code_verifier")) != code[1] {
			return false
		}
		claims["nonce"] = code[0]
		return true
	})
	t.Cleanup(stop)
	otherIssuer, stopOther := newTestOIDCProvider(t, true, nil)
	t.Cleanup(stopOther)
	store := &testOIDCLoginStore{requests: make(map[domain.OIDCLoginCorrelation]domain.OIDCLoginSecrets)}
	configs := []OIDCProviderConfig{oidcTestConfig("other", otherIssuer, "/other"), oidcTestConfig("custom", issuer, "/custom")}
	newFlow := func(configs []OIDCProviderConfig) *OIDCLoginFlow {
		t.Helper()
		flow, err := NewOIDCLoginFlow(t.Context(), configs, "https://ci.example", false, store)
		if err != nil {
			t.Fatal(err)
		}
		return flow
	}
	flow := newFlow(configs)
	begin := func() (OIDCLoginStart, url.Values) {
		t.Helper()
		attempt, err := flow.Begin(t.Context(), "/auth/login/custom")
		if err != nil {
			t.Fatal(err)
		}
		authorization, parseErr := url.Parse(attempt.URL)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		query := authorization.Query()
		if query.Get("state") != attempt.State || query.Get("code_challenge_method") != "S256" || query.Get("response_type") != "code" ||
			query.Get("scope") != "openid email profile" || !ValidOIDCLoginToken(query.Get("code_challenge")) {
			t.Fatal("authorization request did not use default OIDC authorization code + PKCE")
		}
		values := []string{attempt.State, attempt.BrowserBinding, query.Get("nonce"), query.Get("code_challenge")}
		slices.Sort(values)
		if len(slices.Compact(values)) != 4 {
			t.Fatal("login request values were not independent")
		}
		return attempt, url.Values{"state": {attempt.State}, "iss": {issuer}, "code": {query.Get("nonce") + "." + query.Get("code_challenge")}}
	}
	reject := func(replica *OIDCLoginFlow, path, cookie string, response url.Values, want error) {
		t.Helper()
		before := exchanges.Load()
		if _, err := replica.Complete(t.Context(), path, cookie, response); !errors.Is(err, want) || exchanges.Load() != before {
			t.Fatalf("callback result = %v, expected %v without token exchange", err, want)
		}
	}
	const callback = "/auth/callback/custom"
	first, firstResponse := begin()
	second, secondResponse := begin()
	reject(flow, "/auth/callback/other", first.BrowserBinding, firstResponse, ErrOIDCInvalidCallback)
	reject(flow, callback, second.BrowserBinding, firstResponse, ErrOIDCInvalidCallback)
	retired := newFlow(configs[:1])
	reject(retired, callback, first.BrowserBinding, firstResponse, ErrOIDCProviderUnavailable)
	drifted := slices.Clone(configs)
	drifted[1].ClientID = "replacement-client"
	reject(newFlow(drifted), callback, first.BrowserBinding, firstResponse, ErrOIDCInvalidCallback)
	for _, attempt := range []struct {
		start OIDCLoginStart
		query url.Values
	}{{first, firstResponse}, {second, secondResponse}} {
		identity, err := flow.Complete(t.Context(), callback, attempt.start.BrowserBinding, attempt.query)
		if err != nil || identity.Issuer != issuer || identity.Admission.RegistrationID != "custom" || identity.Admission.EmailVerified {
			t.Fatalf("generic login failed or trusted an unapproved email claim: %v", err)
		}
		reject(flow, callback, attempt.start.BrowserBinding, attempt.query, ErrOIDCInvalidCallback)
	}
	for _, test := range []struct {
		name   string
		change func(url.Values)
		want   error
	}{
		{"provider error", func(query url.Values) { query.Set("error", "access_denied"); query.Del("code") }, ErrOIDCLoginFailed},
		{"missing advertised issuer", func(query url.Values) { query.Del("iss") }, ErrOIDCInvalidCallback},
		{"wrong response issuer", func(query url.Values) { query.Set("iss", otherIssuer) }, ErrOIDCInvalidCallback},
		{"repeated response issuer", func(query url.Values) { query.Add("iss", issuer) }, ErrOIDCInvalidCallback},
		{"repeated code", func(query url.Values) { query.Add("code", "duplicate") }, ErrOIDCInvalidCallback},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempt, response := begin()
			originalCode := response.Get("code")
			test.change(response)
			reject(flow, callback, attempt.BrowserBinding, response, test.want)
			replay := url.Values{"state": {attempt.State}, "iss": {issuer}, "code": {originalCode}}
			reject(flow, callback, attempt.BrowserBinding, replay, ErrOIDCInvalidCallback)
		})
	}
}

func TestOIDCCandidateVerificationProtocol(t *testing.T) {
	var exchanges atomic.Int32
	issuer, stop := newTestOIDCProtocolProvider(t, true, nil, func(request *http.Request, claims map[string]any) bool {
		exchanges.Add(1)
		clientID, secret, basic := request.BasicAuth()
		if !basic {
			clientID, secret = request.FormValue("client_id"), request.FormValue("client_secret")
		}
		code := strings.Split(request.FormValue("code"), ".")
		if clientID != "client-id" || secret != "client-secret" || len(code) != 2 || request.FormValue("grant_type") != "authorization_code" ||
			request.FormValue("redirect_uri") != "https://ci.example/auth/callback/custom" ||
			oauth2.S256ChallengeFromVerifier(request.FormValue("code_verifier")) != code[1] {
			return false
		}
		claims["nonce"] = code[0]
		return true
	})
	t.Cleanup(stop)
	store := &testOIDCLoginStore{requests: make(map[domain.OIDCLoginCorrelation]domain.OIDCLoginSecrets)}
	flow, err := NewOIDCLoginFlow(t.Context(), []OIDCProviderConfig{oidcTestConfig("custom", issuer, "/custom")}, "https://ci.example", false, store)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	start, err := flow.BeginVerification(t.Context(), id, "custom")
	if err != nil {
		t.Fatal(err)
	}
	authorization, err := url.Parse(start.URL)
	if err != nil {
		t.Fatal(err)
	}
	query := authorization.Query()
	if operation, valid := ParseAuthProviderVerificationState(query.Get("state")); !valid || operation != id || query.Get("state") != start.State ||
		query.Get("code_challenge_method") != "S256" || query.Get("nonce") != start.Attempt.Secrets.Nonce || len(store.requests) != 0 {
		t.Fatal("candidate authorization did not use an isolated state, PKCE and nonce")
	}
	response := url.Values{"state": {start.State}, "iss": {issuer}, "code": {query.Get("nonce") + "." + query.Get("code_challenge")}}
	if _, completeErr := flow.Complete(t.Context(), "/auth/callback/custom", start.BrowserBinding, response); !errors.Is(completeErr, ErrOIDCInvalidCallback) {
		t.Fatalf("normal login accepted candidate state: %v", completeErr)
	}
	if _, beginErr := flow.BeginVerification(t.Context(), uuid.Nil, "custom"); !errors.Is(beginErr, ErrOIDCProviderUnavailable) {
		t.Fatalf("missing verification ID triggered authorization: %v", beginErr)
	}
	for _, test := range []struct {
		name   string
		mutate func(*domain.OIDCLoginCorrelation)
	}{
		{"invalid URI", func(key *domain.OIDCLoginCorrelation) { key.CallbackURI = "%" }},
		{"unknown callback path", func(key *domain.OIDCLoginCorrelation) { key.CallbackURI += "-wrong" }},
		{"different origin", func(key *domain.OIDCLoginCorrelation) {
			key.CallbackURI = "https://elsewhere.example/auth/callback/custom"
		}},
		{"different provider", func(key *domain.OIDCLoginCorrelation) { key.RegistrationID = "other" }},
		{"different revision", func(key *domain.OIDCLoginCorrelation) { key.Revision[0] ^= 1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempt := start.Attempt
			test.mutate(&attempt.Correlation)
			if _, completeErr := flow.CompleteVerification(t.Context(), attempt, response); !errors.Is(completeErr, ErrOIDCInvalidCallback) || exchanges.Load() != 0 {
				t.Fatalf("invalid callback reached token exchange: %v", completeErr)
			}
		})
	}
	adapter, err := flow.providers[0].adapter(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	oidcAdapter, ok := adapter.(*CoreOSOIDCAuthenticator)
	if !ok {
		t.Fatalf("unexpected candidate adapter: %T", adapter)
	}
	jwks := oidcAdapter.jwksURI
	oidcAdapter.jwksURI += "-changed"
	if endpoints, discoverErr := flow.DiscoverVerificationEndpoints(t.Context()); discoverErr != nil || endpoints["custom"] == start.Attempt.Endpoints {
		t.Fatalf("publication discovery did not report changed endpoints: %v", discoverErr)
	}
	if _, completeErr := flow.CompleteVerification(t.Context(), start.Attempt, response); !errors.Is(completeErr, ErrOIDCLoginFailed) || exchanges.Load() != 0 {
		t.Fatalf("changed discovery reached token exchange: %v", completeErr)
	}
	oidcAdapter.jwksURI = jwks
	identity, err := flow.CompleteVerification(t.Context(), start.Attempt, response)
	if err != nil || identity.Issuer != issuer || identity.Subject != "user-1" || exchanges.Load() == 0 {
		t.Fatalf("candidate did not verify signed identity: %v", err)
	}
	oidcAdapter.oauthConfig.ClientSecret = "incorrect"
	if _, completeErr := flow.CompleteVerification(t.Context(), start.Attempt, response); !errors.Is(completeErr, ErrOIDCLoginFailed) {
		t.Fatalf("wrong candidate secret accepted: %v", completeErr)
	}
	flow.providers[0].build = func(context.Context) (loginProvider, error) {
		return nil, errors.New("upstream discovery error")
	}
	if _, discoverErr := flow.DiscoverVerificationEndpoints(t.Context()); !errors.Is(discoverErr, domain.ErrApplicationConfigurationInvalid) {
		t.Fatalf("publication did not sanitize discovery failure: %v", discoverErr)
	}
	if _, beginErr := flow.BeginVerification(t.Context(), id, "custom"); !errors.Is(beginErr, ErrOIDCLoginFailed) {
		t.Fatalf("authorization did not sanitize discovery failure: %v", beginErr)
	}
	if _, completeErr := flow.CompleteVerification(t.Context(), start.Attempt, response); !errors.Is(completeErr, ErrOIDCLoginFailed) {
		t.Fatalf("callback did not sanitize discovery failure: %v", completeErr)
	}
}

func TestOIDCCandidateVerificationGitHub(t *testing.T) {
	config := oidcTestConfig("github", "", "/github")
	config.Kind = ProviderKindGitHub
	store := &testOIDCLoginStore{requests: make(map[domain.OIDCLoginCorrelation]domain.OIDCLoginSecrets)}
	flow, err := NewOIDCLoginFlow(t.Context(), []OIDCProviderConfig{config}, "https://ci.example", false, store)
	if err != nil {
		t.Fatal(err)
	}
	adapter, ok := flow.providers[0].authenticator.(*githubOAuthProvider)
	if !ok {
		t.Fatal("expected GitHub adapter")
	}
	id := uuid.New()
	if _, beginErr := flow.BeginVerification(t.Context(), id, "unknown"); !errors.Is(beginErr, ErrOIDCProviderUnavailable) {
		t.Fatalf("unknown candidate accepted: %v", beginErr)
	}
	start, err := flow.BeginVerification(t.Context(), id, "github")
	if err != nil {
		t.Fatal(err)
	}
	authorization, err := url.Parse(start.URL)
	if err != nil || authorization.Host != "github.com" || authorization.Query().Get("code_challenge") != oauth2.S256ChallengeFromVerifier(start.Attempt.Secrets.Verifier) {
		t.Fatalf("unexpected GitHub authorization request: %v", err)
	}
	requests := 0
	adapter.client.Transport = githubTestTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		switch request.URL.String() {
		case githubTokenURL:
			if request.FormValue("client_secret") != config.ClientSecret || request.FormValue("code_verifier") != start.Attempt.Secrets.Verifier ||
				request.FormValue("code") != "fixture-code" || request.FormValue("redirect_uri") != config.RedirectURL {
				t.Fatal("GitHub exchange did not use the exact candidate credentials and callback")
			}
			return githubTestResponse(http.StatusOK, `{"access_token":"fixture-token","token_type":"bearer","scope":""}`), nil
		case githubUserURL:
			if request.Header.Get("Authorization") != "Bearer fixture-token" {
				t.Fatal("GitHub profile lookup did not use the exchanged token")
			}
			return githubTestResponse(http.StatusOK, `{"id":9876,"type":"User","login":"not-a-subject"}`), nil
		default:
			return nil, errors.New("unexpected GitHub URL")
		}
	})
	response := url.Values{"state": {start.State}, "code": {"fixture-code"}, "iss": {"https://github.com/login/oauth"}}
	wrong := start.Attempt
	wrong.Correlation.Revision[0] ^= 1
	if _, completeErr := flow.CompleteVerification(t.Context(), wrong, response); !errors.Is(completeErr, ErrOIDCInvalidCallback) || requests != 0 {
		t.Fatalf("wrong candidate revision reached GitHub: %v", completeErr)
	}
	proof, err := flow.CompleteVerification(t.Context(), start.Attempt, response)
	if err != nil || proof.Issuer != githubIdentityNamespace || proof.Subject != "9876" || !proof.Admission.TenantVerified || requests != 2 || len(store.requests) != 0 {
		t.Fatalf("GitHub did not verify an isolated immutable subject: %v", err)
	}
}

func TestOIDCAuthorizationCodeTokenValidation(t *testing.T) {
	for _, test := range []struct {
		name, claim string
		value       any
		accepted    bool
	}{
		{"nonce", "nonce", "wrong", false},
		{"issuer", "iss", "https://elsewhere.example", false},
		{"audience", "aud", "wrong", false},
		{"multiple audiences require authorized party", "aud", []string{"client-id", "other"}, false},
		{"authorized party for single audience", "azp", "other", false},
		{"valid authorized party", "azp", "client-id", true},
		{"malformed authorized party", "azp", nil, false},
		{"empty subject", "sub", "", false},
		{"expired", "exp", 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			issuer, stop := newTestOIDCProvider(t, true, func(claims map[string]any) { claims[test.claim] = test.value })
			t.Cleanup(stop)
			provider, err := NewOIDCAuthenticator(t.Context(), oidcTestConfig("test", issuer, "/test").OIDCConfig)
			if err != nil {
				t.Fatal(err)
			}
			if _, exchangeErr := provider.ExchangeAuthorizationCode(t.Context(), "code", "nonce-1", oauth2.GenerateVerifier()); (exchangeErr == nil) != test.accepted {
				t.Fatalf("token accepted = %t, expected %t", exchangeErr == nil, test.accepted)
			}
		})
	}
}

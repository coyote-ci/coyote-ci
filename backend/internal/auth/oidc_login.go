package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

type OIDCLoginStore interface {
	Create(context.Context, domain.OIDCLoginCorrelation, domain.OIDCLoginSecrets) error
	Consume(context.Context, domain.OIDCLoginCorrelation) (domain.OIDCLoginSecrets, bool, error)
}

var (
	ErrOIDCProviderUnavailable = errors.New("OIDC provider unavailable")
	ErrOIDCInvalidCallback     = errors.New("invalid OIDC callback")
	ErrOIDCLoginFailed         = errors.New("OIDC login failed")
)

type loginProvider interface {
	AuthorizationURL(state, nonce, verifier string) string
	ValidateCallbackParameters(response url.Values) bool
	ExchangeAuthorizationCode(ctx context.Context, code, nonce, verifier string) (ExternalIdentityEvidence, error)
}

type ExternalIdentityEvidence struct {
	Issuer      string
	Subject     string
	Email       string
	DisplayName *string
	Admission   domain.OIDCAdmission
}

type oidcLoginProvider struct {
	OIDCProviderRegistration
	authenticator loginProvider
	build         func(context.Context) (loginProvider, error)
}

const maxCachedOIDCAdapters = 32

type oidcAdapterKey struct {
	registrationID string
	revision       [32]byte
}

type oidcAdapterBuild struct {
	done    chan struct{}
	adapter loginProvider
	err     error
}

type oidcAdapterCache struct {
	mu      sync.Mutex
	entries map[oidcAdapterKey]*oidcAdapterBuild
}

func (cache *oidcAdapterCache) get(ctx context.Context, provider oidcLoginProvider) (loginProvider, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := oidcAdapterKey{registrationID: provider.Info.ID, revision: provider.Revision}
	cache.mu.Lock()
	entry := cache.entries[key]
	if entry == nil {
		entry = &oidcAdapterBuild{done: make(chan struct{})}
		cache.entries[key] = entry
		go cache.build(key, entry, provider.build)
	}
	cache.mu.Unlock()
	select {
	case <-entry.done:
		return entry.adapter, entry.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (cache *oidcAdapterCache) build(key oidcAdapterKey, entry *oidcAdapterBuild, build func(context.Context) (loginProvider, error)) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	entry.adapter, entry.err = build(ctx)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if entry.err != nil {
		delete(cache.entries, key)
	} else if len(cache.entries) > maxCachedOIDCAdapters {
		for oldKey, oldEntry := range cache.entries {
			select {
			case <-oldEntry.done:
				delete(cache.entries, oldKey)
			default:
				continue
			}
			break
		}
	}
	close(entry.done)
}

type OIDCLoginFlow struct {
	store         OIDCLoginStore
	providers     []oidcLoginProvider
	loginPaths    map[string]int
	callbackPaths map[string]int
	secureCookies bool
	legacy        bool
	resolve       func(context.Context) (*OIDCLoginFlow, error)
	revision      [32]byte
	adapters      *oidcAdapterCache
}

type OIDCLoginStart struct {
	URL            string
	State          string
	BrowserBinding string
}

func NewOIDCLoginFlow(ctx context.Context, configs []OIDCProviderConfig, publicURL string, legacy bool, store OIDCLoginStore) (*OIDCLoginFlow, error) {
	registrations, err := ValidateOIDCProviders(configs, publicURL, legacy)
	if err != nil {
		return nil, err
	}
	if store == nil {
		return nil, errors.New("OIDC login requires a request store")
	}
	flow := &OIDCLoginFlow{store: store, loginPaths: map[string]int{"/auth/login": 0}, callbackPaths: make(map[string]int),
		secureCookies: strings.HasPrefix(registrations[0].CallbackURI, "https://"), legacy: legacy}
	for index, registration := range registrations {
		cfg := configs[index].OIDCConfig
		var provider loginProvider
		if registration.Kind() == ProviderKindGitHub {
			provider = newGitHubOAuthProvider(cfg.ClientID, cfg.ClientSecret, registration.CallbackURI, registration.Pin().OIDCAuthority)
		} else {
			discoveryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			var providerErr error
			provider, providerErr = NewOIDCAuthenticator(discoveryCtx, cfg)
			cancel()
			if providerErr != nil {
				return nil, fmt.Errorf("OIDC provider %s: %w", registration.Info.ID, providerErr)
			}
		}
		callback, _ := url.Parse(registration.CallbackURI)
		flow.loginPaths[registration.Info.LoginURL] = index
		flow.callbackPaths[callback.Path] = index
		flow.providers = append(flow.providers, oidcLoginProvider{OIDCProviderRegistration: registration, authenticator: provider})
	}
	return flow, nil
}

func NewDynamicOIDCLoginFlow(publicURL string, resolve func(context.Context) (*OIDCLoginFlow, error)) *OIDCLoginFlow {
	return &OIDCLoginFlow{resolve: resolve, secureCookies: strings.HasPrefix(publicURL, "https://"),
		adapters: &oidcAdapterCache{entries: make(map[oidcAdapterKey]*oidcAdapterBuild)}}
}

func NewCatalogOIDCLoginFlow(configs []OIDCProviderConfig, registrations []OIDCProviderRegistration, revision [32]byte, store OIDCLoginStore, outbound OIDCOutboundPolicy) *OIDCLoginFlow {
	flow := &OIDCLoginFlow{store: store, loginPaths: map[string]int{"/auth/login": 0}, callbackPaths: make(map[string]int),
		secureCookies: strings.HasPrefix(registrations[0].CallbackURI, "https://"), revision: revision}
	for index, registration := range registrations {
		registration.Revision = revision
		cfg := configs[index].OIDCConfig
		callback, _ := url.Parse(registration.CallbackURI)
		flow.loginPaths[registration.Info.LoginURL] = index
		flow.callbackPaths[callback.Path] = index
		flow.providers = append(flow.providers, oidcLoginProvider{OIDCProviderRegistration: registration, build: func(ctx context.Context) (loginProvider, error) {
			if registration.Kind() == ProviderKindGitHub {
				provider := newGitHubOAuthProvider(cfg.ClientID, cfg.ClientSecret, registration.CallbackURI, registration.Pin().OIDCAuthority)
				client, _, err := (OIDCOutboundPolicy{ExtraOrigins: []string{"https://api.github.com"}}).client("https://github.com")
				if err != nil {
					return nil, err
				}
				provider.client = client
				return provider, nil
			}
			return newOIDCAuthenticator(ctx, cfg, &outbound)
		}})
	}
	return flow
}

func (f *OIDCLoginFlow) CatalogRevision() [32]byte { return f.revision }

func (f *OIDCLoginFlow) IsDynamic() bool { return f.resolve != nil }

func (f *OIDCLoginFlow) Snapshot(ctx context.Context) (*OIDCLoginFlow, error) {
	if f.resolve != nil {
		return f.resolve(ctx)
	}
	return f, nil
}

func (f *OIDCLoginFlow) ValidateDiscovery(ctx context.Context) error {
	_, err := f.DiscoverVerificationEndpoints(ctx)
	return err
}

func (f *OIDCLoginFlow) DiscoverVerificationEndpoints(ctx context.Context) (map[string][32]byte, error) {
	endpoints := make(map[string][32]byte, len(f.providers))
	for _, provider := range f.providers {
		adapter, err := provider.adapter(ctx, nil)
		if err != nil {
			return nil, domain.ErrApplicationConfigurationInvalid
		}
		digest, ok := verificationEndpoints(adapter)
		if !ok {
			return nil, domain.ErrApplicationConfigurationInvalid
		}
		endpoints[provider.Info.ID] = digest
	}
	return endpoints, nil
}

func (p oidcLoginProvider) adapter(ctx context.Context, cache *oidcAdapterCache) (loginProvider, error) {
	if p.build == nil {
		return p.authenticator, nil
	}
	if cache == nil {
		return p.build(ctx)
	}
	return cache.get(ctx, p)
}

func (f *OIDCLoginFlow) Providers() []OIDCProviderInfo {
	infos := make([]OIDCProviderInfo, 0, len(f.providers))
	for _, provider := range f.providers {
		infos = append(infos, provider.Info)
	}
	return infos
}

func (f *OIDCLoginFlow) Registration(id string) (OIDCRegistration, bool) {
	for _, provider := range f.providers {
		if provider.Info.ID == id {
			return provider.OIDCRegistration, true
		}
	}
	return OIDCRegistration{}, false
}

func (f *OIDCLoginFlow) LegacyRegistration() (OIDCRegistration, bool) {
	if f.legacy {
		return f.providers[0].OIDCRegistration, true
	}
	return OIDCRegistration{}, false
}

func (f *OIDCLoginFlow) SecureCookies() bool { return f.secureCookies }

func (f *OIDCLoginFlow) Begin(ctx context.Context, loginPath string) (OIDCLoginStart, error) {
	snapshot, err := f.Snapshot(ctx)
	if err != nil {
		return OIDCLoginStart{}, err
	}
	return snapshot.begin(ctx, loginPath, f.adapters)
}

func (f *OIDCLoginFlow) begin(ctx context.Context, loginPath string, cache *oidcAdapterCache) (OIDCLoginStart, error) {
	index, ok := f.loginPaths[loginPath]
	if !ok {
		return OIDCLoginStart{}, ErrOIDCProviderUnavailable
	}
	provider := f.providers[index]
	adapter, err := provider.adapter(ctx, cache)
	if err != nil {
		return OIDCLoginStart{}, ErrOIDCLoginFailed
	}
	state, nonce, verifier, browser := oauth2.GenerateVerifier(), oauth2.GenerateVerifier(), oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	if err := f.store.Create(ctx, provider.correlation(state, browser), domain.OIDCLoginSecrets{Nonce: nonce, Verifier: verifier}); err != nil {
		return OIDCLoginStart{}, errors.New("could not persist OIDC login request")
	}
	return OIDCLoginStart{URL: adapter.AuthorizationURL(state, nonce, verifier), State: state, BrowserBinding: browser}, nil
}

func (f *OIDCLoginFlow) Complete(ctx context.Context, callbackPath, browser string, response url.Values) (ExternalIdentityEvidence, error) {
	identity, _, err := f.CompleteWithRevision(ctx, callbackPath, browser, response)
	return identity, err
}

func (f *OIDCLoginFlow) CompleteWithRevision(ctx context.Context, callbackPath, browser string, response url.Values) (ExternalIdentityEvidence, [32]byte, error) {
	snapshot, err := f.Snapshot(ctx)
	if err != nil {
		return OIDCIdentity{}, [32]byte{}, err
	}
	identity, err := snapshot.complete(ctx, callbackPath, browser, response, f.adapters)
	if err != nil {
		return OIDCIdentity{}, [32]byte{}, err
	}
	return identity, snapshot.providers[snapshot.callbackPaths[callbackPath]].Revision, nil
}

func (f *OIDCLoginFlow) complete(ctx context.Context, callbackPath, browser string, response url.Values, cache *oidcAdapterCache) (ExternalIdentityEvidence, error) {
	index, configured := f.callbackPaths[callbackPath]
	if !configured {
		return OIDCIdentity{}, ErrOIDCProviderUnavailable
	}
	states := response["state"]
	if len(states) != 1 || !ValidOIDCLoginToken(states[0]) || !ValidOIDCLoginToken(browser) {
		return OIDCIdentity{}, ErrOIDCInvalidCallback
	}
	provider := f.providers[index]
	secrets, consumed, err := f.store.Consume(ctx, provider.correlation(states[0], browser))
	if err != nil {
		return OIDCIdentity{}, errors.New("could not consume OIDC login request")
	}
	if !consumed {
		return OIDCIdentity{}, ErrOIDCInvalidCallback
	}
	adapter, adapterErr := provider.adapter(ctx, cache)
	if adapterErr != nil {
		return OIDCIdentity{}, ErrOIDCLoginFailed
	}
	return exchangeOAuthCallback(ctx, adapter, secrets, response)
}

const candidateStatePrefix = "coyote-verify."

func IsAuthProviderVerificationCallback(response url.Values) bool {
	for _, state := range response["state"] {
		if strings.HasPrefix(state, candidateStatePrefix) {
			return true
		}
	}
	return false
}

func ParseAuthProviderVerificationState(state string) (uuid.UUID, bool) {
	value, candidate := strings.CutPrefix(state, candidateStatePrefix)
	idText, random, found := strings.Cut(value, ".")
	id, err := uuid.Parse(idText)
	return id, candidate && found && err == nil && id != uuid.Nil && id.String() == idText && ValidOIDCLoginToken(random)
}

func (f *OIDCLoginFlow) BeginVerification(ctx context.Context, id uuid.UUID, providerID string) (domain.AuthProviderVerificationStart, error) {
	index := slices.IndexFunc(f.providers, func(provider oidcLoginProvider) bool { return provider.Info.ID == providerID })
	if index < 0 || id == uuid.Nil {
		return domain.AuthProviderVerificationStart{}, ErrOIDCProviderUnavailable
	}
	provider := f.providers[index]
	adapter, err := provider.adapter(ctx, nil)
	if err != nil {
		return domain.AuthProviderVerificationStart{}, ErrOIDCLoginFailed
	}
	endpoints, ok := verificationEndpoints(adapter)
	if !ok {
		return domain.AuthProviderVerificationStart{}, ErrOIDCLoginFailed
	}
	state := candidateStatePrefix + id.String() + "." + oauth2.GenerateVerifier()
	browser := oauth2.GenerateVerifier()
	secrets := domain.OIDCLoginSecrets{Nonce: oauth2.GenerateVerifier(), Verifier: oauth2.GenerateVerifier()}
	return domain.AuthProviderVerificationStart{URL: adapter.AuthorizationURL(state, secrets.Nonce, secrets.Verifier), State: state,
		BrowserBinding: browser, Attempt: domain.AuthProviderVerificationAttempt{Correlation: provider.correlation(state, browser), Secrets: secrets, Endpoints: endpoints}}, nil
}

func (f *OIDCLoginFlow) CompleteVerification(ctx context.Context, attempt domain.AuthProviderVerificationAttempt, response url.Values) (ExternalIdentityEvidence, error) {
	callback, err := url.Parse(attempt.Correlation.CallbackURI)
	if err != nil {
		return OIDCIdentity{}, ErrOIDCInvalidCallback
	}
	index, exists := f.callbackPaths[callback.EscapedPath()]
	if !exists {
		return OIDCIdentity{}, ErrOIDCInvalidCallback
	}
	provider := f.providers[index]
	if provider.Info.ID != attempt.Correlation.RegistrationID || provider.CallbackURI != attempt.Correlation.CallbackURI || provider.Revision != attempt.Correlation.Revision {
		return OIDCIdentity{}, ErrOIDCInvalidCallback
	}
	adapter, err := provider.adapter(ctx, nil)
	if err != nil {
		return OIDCIdentity{}, ErrOIDCLoginFailed
	}
	endpoints, ok := verificationEndpoints(adapter)
	if !ok || endpoints != attempt.Endpoints {
		return OIDCIdentity{}, ErrOIDCLoginFailed
	}
	return exchangeOAuthCallback(ctx, adapter, attempt.Secrets, response)
}

func verificationEndpoints(adapter loginProvider) ([32]byte, bool) {
	var endpoints []string
	switch provider := adapter.(type) {
	case *CoreOSOIDCAuthenticator:
		endpoints = []string{provider.oauthConfig.Endpoint.AuthURL, provider.oauthConfig.Endpoint.TokenURL, provider.jwksURI}
	case *githubOAuthProvider:
		endpoints = []string{githubAuthorizationURL, githubTokenURL, githubUserURL}
	default:
		return [32]byte{}, false
	}
	encoded, _ := json.Marshal(endpoints)
	return sha256.Sum256(encoded), true
}

func exchangeOAuthCallback(ctx context.Context, adapter loginProvider, secrets domain.OIDCLoginSecrets, response url.Values) (ExternalIdentityEvidence, error) {
	if !adapter.ValidateCallbackParameters(response) {
		return OIDCIdentity{}, ErrOIDCInvalidCallback
	}
	if _, hasError := response["error"]; hasError {
		return OIDCIdentity{}, ErrOIDCLoginFailed
	}
	codes := response["code"]
	if len(codes) != 1 || strings.TrimSpace(codes[0]) == "" {
		return OIDCIdentity{}, ErrOIDCInvalidCallback
	}
	identity, exchangeErr := adapter.ExchangeAuthorizationCode(ctx, codes[0], secrets.Nonce, secrets.Verifier)
	if exchangeErr != nil {
		return OIDCIdentity{}, ErrOIDCLoginFailed
	}
	return identity, nil
}

func (p oidcLoginProvider) correlation(state, browser string) domain.OIDCLoginCorrelation {
	return domain.OIDCLoginCorrelation{StateDigest: sha256.Sum256([]byte(state)), BrowserDigest: sha256.Sum256([]byte(browser)),
		RegistrationID: p.Info.ID, CallbackURI: p.CallbackURI, Revision: p.Revision}
}

func ValidOIDCLoginToken(value string) bool {
	if len(value) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	var decoded [32]byte
	_, err := base64.RawURLEncoding.Strict().Decode(decoded[:], []byte(value))
	return err == nil
}

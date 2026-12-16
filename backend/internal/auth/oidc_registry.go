package auth

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

const (
	ProviderKindOIDC   = "oidc"
	ProviderKindGitHub = "github"
)

type OIDCProviderConfig struct {
	OIDCConfig
	Kind     string
	Label    string
	Revision string
}

type OIDCProviderInfo struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	LoginURL string `json:"login_url"`
}

type OIDCProviderRegistration struct {
	OIDCRegistration
	Info        OIDCProviderInfo
	CallbackURI string
	Revision    [32]byte
}

func ValidateOIDCProviders(configs []OIDCProviderConfig, publicURL string, legacy bool) ([]OIDCProviderRegistration, error) {
	if len(configs) == 0 || (legacy && len(configs) != 1) {
		return nil, errors.New("invalid OIDC provider configuration")
	}
	if publicURL == "" && legacy {
		callback, err := oidcHTTPURL(configs[0].RedirectURL)
		if err != nil {
			return nil, err
		}
		publicURL = callback.Scheme + "://" + callback.Host
	}
	origin, err := oidcHTTPURL(publicURL)
	if err != nil || (origin.Path != "" && origin.Path != "/") || origin.ForceQuery || origin.RawQuery != "" {
		return nil, errors.New("OIDC requires an HTTPS public origin (HTTP is allowed on localhost and loopback IPs)")
	}
	ids, issuers, callbacks := map[string]bool{}, map[string]bool{}, map[string]bool{}
	providers := make([]OIDCProviderRegistration, 0, len(configs))
	for index, cfg := range configs {
		registration, registrationErr := providerRegistration(cfg, legacy)
		if registrationErr != nil {
			return nil, fmt.Errorf("OIDC provider %d: %w", index+1, registrationErr)
		}
		label := strings.TrimSpace(cfg.Label)
		if (!legacy && cfg.Registration.ID == "") || label == "" || len(label) > 128 || strings.ContainsFunc(label, unicode.IsControl) || strings.TrimSpace(cfg.ClientID) == "" {
			return nil, fmt.Errorf("OIDC provider %d requires an ID, display label and client ID", index+1)
		}
		if len(cfg.Scopes) != 0 && !slices.Contains(cfg.Scopes, "openid") {
			return nil, fmt.Errorf("OIDC provider %d scopes must include openid", index+1)
		}
		path := "/auth/callback/" + registration.id
		login := "/auth/login/" + registration.id
		if legacy {
			path, login = "/auth/callback", "/auth/login"
		}
		// Keep the original callback for an existing PR 8A registration when adding providers.
		if !legacy && registration.Kind() == ProviderKindOIDC && cfg.RedirectURL == origin.Scheme+"://"+origin.Host+"/auth/callback" {
			path = "/auth/callback"
		}
		if cfg.RedirectURL != origin.Scheme+"://"+origin.Host+path {
			return nil, fmt.Errorf("OIDC provider %d callback must match the public origin and its registration route", index+1)
		}
		if ids[registration.id] || issuers[registration.issuer] || callbacks[cfg.RedirectURL] {
			return nil, errors.New("duplicate OIDC registration ID, issuer or callback URI")
		}
		ids[registration.id], issuers[registration.issuer], callbacks[cfg.RedirectURL] = true, true, true
		scopes := cfg.Scopes
		var revisionKind string
		if registration.Kind() == ProviderKindGitHub {
			revisionKind = ProviderKindGitHub
		} else if len(scopes) == 0 {
			scopes = DefaultOIDCScopes()
		}
		revisionInput, marshalErr := json.Marshal(struct {
			Pin                          domain.OIDCRegistrationPin
			ClientID, CallbackURI, Epoch string
			Scopes                       []string
			Kind                         string `json:",omitempty"`
		}{registration.Pin(), strings.TrimSpace(cfg.ClientID), cfg.RedirectURL, cfg.Revision, scopes, revisionKind})
		if marshalErr != nil {
			return nil, marshalErr
		}
		providers = append(providers, OIDCProviderRegistration{OIDCRegistration: registration,
			Info: OIDCProviderInfo{ID: registration.id, Label: label, LoginURL: login}, CallbackURI: cfg.RedirectURL, Revision: sha256.Sum256(revisionInput)})
	}
	return providers, nil
}

func providerRegistration(cfg OIDCProviderConfig, legacy bool) (OIDCRegistration, error) {
	switch cfg.Kind {
	case "", ProviderKindOIDC:
		return NewOIDCRegistration(cfg.Registration)
	case ProviderKindGitHub:
		if legacy || !domain.ValidOIDCRegistrationID(cfg.Registration.ID) || strings.TrimSpace(cfg.ClientSecret) == "" {
			return OIDCRegistration{}, errors.New("GitHub requires a named registration and client secret")
		}
		if cfg.Registration.IssuerURL != "" || cfg.Scopes != nil || cfg.Registration.GoogleHostedDomain != "" || cfg.Registration.DirectoryTenantID != "" {
			return OIDCRegistration{}, errors.New("GitHub does not accept an issuer, scopes, or Google directory settings")
		}
		return OIDCRegistration{id: cfg.Registration.ID, issuer: githubIdentityNamespace}, nil
	default:
		return OIDCRegistration{}, errors.New("unsupported provider kind")
	}
}

func oidcHTTPURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Hostname() != "" && parsed.User == nil && !strings.ContainsAny(raw, "?#") {
		host := parsed.Hostname()
		if parsed.Scheme == "https" || (parsed.Scheme == "http" && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback())) {
			return parsed, nil
		}
	}
	return nil, errors.New("invalid OIDC HTTPS URL")
}

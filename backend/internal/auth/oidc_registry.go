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

func CatalogOIDCProviders(catalog domain.AuthProviderCatalog, credentials map[string][]byte, publicURL string, outbound OIDCOutboundPolicy) ([]OIDCProviderConfig, []OIDCProviderRegistration, error) {
	slots, err := catalog.CredentialSlots()
	if err != nil || len(slots) != len(credentials) {
		return nil, nil, domain.ErrApplicationConfigurationInvalid
	}
	configs := make([]OIDCProviderConfig, 0, len(catalog.Providers))
	for _, entry := range catalog.Providers {
		credential := credentials[domain.AuthProviderCredentialSlot(entry.ID)]
		if len(credential) == 0 || strings.TrimSpace(string(credential)) == "" {
			return nil, nil, domain.ErrApplicationConfigurationInvalid
		}
		if entry.Kind != ProviderKindGitHub {
			if entry.Issuer == githubIdentityNamespace || outbound.ValidateIssuer(entry.Issuer) != nil {
				return nil, nil, domain.ErrApplicationConfigurationInvalid
			}
		}
		configs = append(configs, OIDCProviderConfig{Kind: entry.Kind, Label: entry.Label, OIDCConfig: OIDCConfig{
			Registration: OIDCRegistrationConfig{ID: entry.ID, IssuerURL: entry.Issuer, GoogleHostedDomain: entry.GoogleHostedDomain, DirectoryTenantID: entry.DirectoryTenantID},
			ClientID:     entry.ClientID, ClientSecret: string(credential), RedirectURL: strings.TrimSuffix(publicURL, "/") + "/auth/callback/" + entry.ID,
			Scopes: entry.Scopes,
		}})
	}
	registrations, err := ValidateOIDCProviders(configs, publicURL, false)
	if err != nil {
		return nil, nil, domain.ErrApplicationConfigurationInvalid
	}
	return configs, registrations, nil
}

func CatalogOIDCPins(catalog domain.AuthProviderCatalog, publicURL string, outbound OIDCOutboundPolicy) ([]domain.OIDCRegistrationPin, error) {
	credentials := make(map[string][]byte, len(catalog.Providers))
	for _, entry := range catalog.Providers {
		credentials[domain.AuthProviderCredentialSlot(entry.ID)] = []byte("not used for pin derivation")
	}
	_, registrations, err := CatalogOIDCProviders(catalog, credentials, publicURL, outbound)
	if err != nil {
		return nil, err
	}
	pins := make([]domain.OIDCRegistrationPin, 0, len(registrations))
	for _, registration := range registrations {
		pins = append(pins, registration.Pin())
	}
	return pins, nil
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

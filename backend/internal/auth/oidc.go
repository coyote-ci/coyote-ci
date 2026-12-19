package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"golang.org/x/oauth2"
)

type OIDCConfig struct {
	Registration OIDCRegistrationConfig
	ClientID     string
	ClientSecret string
	RedirectURL  string
	Scopes       []string
}

type OIDCIdentity = ExternalIdentityEvidence

type CoreOSOIDCAuthenticator struct {
	oauthConfig           oauth2.Config
	verifier              *oidc.IDTokenVerifier
	registration          OIDCRegistration
	requireResponseIssuer bool
	httpClient            *http.Client
	jwksURI               string
}

type oidcClaims struct {
	AuthorizedParty   json.RawMessage `json:"azp"`
	EmailVerified     json.RawMessage `json:"email_verified"`
	Email             json.RawMessage `json:"email"`
	Name              string          `json:"name"`
	PreferredUsername string          `json:"preferred_username"`
	HostedDomain      json.RawMessage `json:"hd"`
}

func newOIDCAuthenticator(ctx context.Context, cfg OIDCConfig, outbound OIDCOutboundPolicy) (*CoreOSOIDCAuthenticator, error) {
	return discoverOIDCAuthenticator(ctx, cfg, outbound.client)
}

func discoverOIDCAuthenticator(ctx context.Context, cfg OIDCConfig, clientForIssuer func(string) (*http.Client, func(string) bool, error)) (*CoreOSOIDCAuthenticator, error) {
	clientID := strings.TrimSpace(cfg.ClientID)
	clientSecret := strings.TrimSpace(cfg.ClientSecret)
	redirectURL := strings.TrimSpace(cfg.RedirectURL)
	if strings.TrimSpace(cfg.Registration.IssuerURL) == "" || clientID == "" || clientSecret == "" || redirectURL == "" {
		return nil, errors.New("OIDC issuer, client ID, client secret, and callback URL are required")
	}
	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = DefaultOIDCScopes()
	}
	if !slices.Contains(scopes, oidc.ScopeOpenID) {
		return nil, errors.New("OIDC scopes must include openid")
	}

	registration, registrationErr := NewOIDCRegistration(cfg.Registration)
	if registrationErr != nil {
		return nil, registrationErr
	}
	client, endpointAllowed, clientErr := clientForIssuer(registration.issuer)
	if clientErr != nil {
		return nil, clientErr
	}
	provider, providerErr := oidc.NewProvider(oidc.ClientContext(ctx, client), registration.issuer)
	if providerErr != nil {
		return nil, errors.New("OIDC provider discovery failed")
	}
	var metadata struct {
		ResponseIssuerSupported bool   `json:"authorization_response_iss_parameter_supported"`
		JWKSURI                 string `json:"jwks_uri"`
	}
	if claimsErr := provider.Claims(&metadata); claimsErr != nil {
		return nil, errors.New("invalid OIDC discovery metadata")
	}
	endpoint := provider.Endpoint()
	for _, raw := range []string{endpoint.AuthURL, endpoint.TokenURL, metadata.JWKSURI} {
		if !endpointAllowed(raw) {
			return nil, errOIDCOutbound
		}
		address, parseErr := url.Parse(raw)
		if parseErr != nil || address.User != nil || strings.Contains(raw, "#") {
			return nil, errors.New("invalid OIDC discovery endpoint")
		}
		if _, urlErr := oidcHTTPURL(address.Scheme + "://" + address.Host); urlErr != nil ||
			(address.Scheme == "http" && !strings.HasPrefix(registration.issuer, "http://")) {
			return nil, errors.New("OIDC discovery endpoints must use HTTPS")
		}
	}

	return &CoreOSOIDCAuthenticator{
		oauthConfig: oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURL:  redirectURL,
			Endpoint:     endpoint,
			Scopes:       scopes,
		},
		verifier:              provider.Verifier(&oidc.Config{ClientID: clientID}),
		registration:          registration,
		requireResponseIssuer: metadata.ResponseIssuerSupported,
		httpClient:            client,
		jwksURI:               metadata.JWKSURI,
	}, nil
}

func DefaultOIDCScopes() []string {
	return []string{oidc.ScopeOpenID, "email", "profile"}
}

func (a *CoreOSOIDCAuthenticator) AuthorizationURL(state, nonce, verifier string) string {
	return a.oauthConfig.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
}

func (a *CoreOSOIDCAuthenticator) ValidateCallbackParameters(response url.Values) bool {
	issuers, present := response["iss"]
	return len(issuers) <= 1 && a.AcceptsResponseIssuer(response.Get("iss"), present)
}

func (a *CoreOSOIDCAuthenticator) AcceptsResponseIssuer(issuer string, present bool) bool {
	if !present {
		return !a.requireResponseIssuer
	}
	return issuer == a.registration.issuer
}

func (a *CoreOSOIDCAuthenticator) ExchangeAuthorizationCode(ctx context.Context, code, nonce, verifier string) (OIDCIdentity, error) {
	if nonce == "" || verifier == "" {
		return OIDCIdentity{}, errors.New("incomplete OIDC login request")
	}
	if a.httpClient != nil {
		ctx = oidc.ClientContext(ctx, a.httpClient)
	}
	token, exchangeErr := a.oauthConfig.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if exchangeErr != nil {
		return OIDCIdentity{}, errors.New("OIDC token exchange failed")
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || strings.TrimSpace(rawIDToken) == "" {
		return OIDCIdentity{}, errors.New("oidc provider did not return an id_token")
	}
	idToken, verifyErr := a.verifier.Verify(ctx, rawIDToken)
	if verifyErr != nil {
		return OIDCIdentity{}, errors.New("OIDC ID token verification failed")
	}
	if idToken.Nonce != strings.TrimSpace(nonce) {
		return OIDCIdentity{}, errors.New("oidc nonce mismatch")
	}

	var claims oidcClaims
	if claimsErr := idToken.Claims(&claims); claimsErr != nil {
		return OIDCIdentity{}, errors.New("invalid OIDC claims")
	}
	if len(claims.AuthorizedParty) != 0 || len(idToken.Audience) > 1 {
		var party string
		if json.Unmarshal(claims.AuthorizedParty, &party) != nil || party != a.oauthConfig.ClientID {
			return OIDCIdentity{}, errors.New("invalid OIDC authorized party")
		}
	}
	identity := identityFromOIDCClaims(claims)
	if !a.registration.acceptsIssuer(idToken.Issuer) || strings.TrimSpace(idToken.Subject) == "" {
		return OIDCIdentity{}, errors.New("oidc issuer or subject is invalid")
	}
	identity.Issuer, identity.Subject = idToken.Issuer, idToken.Subject
	var hostedDomain string
	if len(claims.HostedDomain) != 0 {
		_ = json.Unmarshal(claims.HostedDomain, &hostedDomain)
	}
	var verified bool
	verifiedClaim := json.Unmarshal(claims.EmailVerified, &verified) == nil && verified
	identity.Admission = domain.OIDCAdmission{OIDCAuthority: a.registration.Pin().OIDCAuthority,
		TenantVerified: a.registration.allowsFirstBinding(identity.Issuer, hostedDomain),
		EmailVerified: a.registration.issuer == googleOIDCIssuer && verifiedClaim &&
			(strings.HasSuffix(strings.ToLower(identity.Email), "@gmail.com") || googleHostedDomainPattern.MatchString(hostedDomain))}
	return identity, nil
}

func identityFromOIDCClaims(claims oidcClaims) OIDCIdentity {
	var email string
	_ = json.Unmarshal(claims.Email, &email)
	var displayName *string
	if name := strings.TrimSpace(claims.Name); name != "" {
		displayName = &name
	} else if username := strings.TrimSpace(claims.PreferredUsername); username != "" {
		displayName = &username
	}

	return OIDCIdentity{Email: strings.TrimSpace(email), DisplayName: displayName}
}

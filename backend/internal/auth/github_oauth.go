package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"golang.org/x/oauth2"
)

const (
	githubIdentityNamespace   = "urn:coyote:identity:github.com"
	githubAuthorizationIssuer = "https://github.com/login/oauth"
	githubAuthorizationURL    = "https://github.com/login/oauth/authorize"
	githubTokenURL            = "https://github.com/login/oauth/access_token"
	githubUserURL             = "https://api.github.com/user"
	githubResponseLimit       = 64 << 10
)

type githubOAuthProvider struct {
	config    oauth2.Config
	client    *http.Client
	admission domain.OIDCAdmission
}

var _ loginProvider = (*githubOAuthProvider)(nil)

func newGitHubOAuthProvider(clientID, secret, callback string, authority domain.OIDCAuthority) *githubOAuthProvider {
	return &githubOAuthProvider{
		config: oauth2.Config{ClientID: strings.TrimSpace(clientID), ClientSecret: strings.TrimSpace(secret), RedirectURL: callback,
			Endpoint: oauth2.Endpoint{AuthURL: githubAuthorizationURL}},
		client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		admission: domain.OIDCAdmission{OIDCAuthority: authority, TenantVerified: true},
	}
}

func (provider *githubOAuthProvider) AuthorizationURL(state, _, verifier string) string {
	return provider.config.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier))
}

func (*githubOAuthProvider) ValidateCallbackParameters(response url.Values) bool {
	issuers := response["iss"]
	return len(issuers) == 1 && issuers[0] == githubAuthorizationIssuer &&
		len(response["error"]) <= 1 && (len(response["error"]) == 0 || len(response["code"]) == 0)
}

func (provider *githubOAuthProvider) ExchangeAuthorizationCode(ctx context.Context, code, _, verifier string) (ExternalIdentityEvidence, error) {
	if verifier == "" {
		return ExternalIdentityEvidence{}, errors.New("incomplete GitHub login request")
	}
	form := url.Values{
		"client_id": {provider.config.ClientID}, "client_secret": {provider.config.ClientSecret},
		"redirect_uri": {provider.config.RedirectURL}, "code": {code}, "code_verifier": {verifier},
	}
	var token struct {
		AccessToken string  `json:"access_token"`
		TokenType   string  `json:"token_type"`
		Scope       *string `json:"scope"`
		Error       string  `json:"error"`
	}
	if !provider.readJSON(ctx, http.MethodPost, githubTokenURL, form.Encode(), "", &token) ||
		token.Error != "" || strings.TrimSpace(token.AccessToken) == "" || !strings.EqualFold(token.TokenType, "bearer") ||
		token.Scope == nil || *token.Scope != "" {
		return ExternalIdentityEvidence{}, errors.New("GitHub token exchange failed")
	}
	var user struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	}
	if !provider.readJSON(ctx, http.MethodGet, githubUserURL, "", token.AccessToken, &user) || user.ID <= 0 || user.Type != "User" {
		return ExternalIdentityEvidence{}, errors.New("GitHub user verification failed")
	}
	return ExternalIdentityEvidence{Issuer: githubIdentityNamespace, Subject: strconv.FormatInt(user.ID, 10), Admission: provider.admission}, nil
}

func (provider *githubOAuthProvider) readJSON(ctx context.Context, method, endpoint, body, bearer string, result any) bool {
	request, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(body))
	if err != nil {
		return false
	}
	request.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		request.Header.Set("Accept", "application/vnd.github+json")
		request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := provider.client.Do(request)
	if err != nil {
		return false
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return false
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, githubResponseLimit+1))
	return err == nil && len(payload) <= githubResponseLimit && json.Unmarshal(payload, result) == nil
}

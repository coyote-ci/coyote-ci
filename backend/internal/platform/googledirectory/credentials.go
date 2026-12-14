package googledirectory

import (
	"context"
	"errors"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/impersonate"
	"google.golang.org/api/option"
)

func DelegatedHTTPClient(ctx context.Context, serviceAccount, admin string) (*http.Client, error) {
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	adcCtx := context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: 4 * time.Second, CheckRedirect: noRedirect})
	adc, err := google.DefaultClient(adcCtx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, errors.New("directory access for Google Workspace requires Application Default Credentials for IAM signJwt")
	}
	credentialClient := &http.Client{Timeout: 4 * time.Second, CheckRedirect: noRedirect, Transport: credentialTransport{iam: adc.Transport}}
	tokens, tokenErr := impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
		TargetPrincipal: serviceAccount,
		Subject:         admin,
		Scopes: []string{
			"https://www.googleapis.com/auth/admin.directory.user.readonly",
			"https://www.googleapis.com/auth/admin.directory.group.readonly",
		},
	}, option.WithHTTPClient(credentialClient))
	if tokenErr != nil {
		return nil, errors.New("could not configure Google Workspace delegated credentials")
	}
	return &http.Client{Transport: &delegatedTransport{tokens: tokens, gate: make(chan struct{}, 1)}}, nil
}

type credentialTransport struct{ iam http.RoundTripper }

func (transport credentialTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	switch request.URL.Host {
	case "iamcredentials.googleapis.com":
		return transport.iam.RoundTrip(request)
	case "oauth2.googleapis.com":
		return http.DefaultTransport.RoundTrip(request)
	default:
		return nil, errors.New("unexpected Google Workspace credential endpoint")
	}
}

type delegatedTransport struct {
	tokens oauth2.TokenSource
	gate   chan struct{}
}

func (transport *delegatedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	token, err := transport.token(ctx)
	if err != nil {
		return nil, err
	}
	authenticated := request.Clone(ctx)
	token.SetAuthHeader(authenticated)
	return http.DefaultTransport.RoundTrip(authenticated)
}

func (transport *delegatedTransport) token(ctx context.Context) (*oauth2.Token, error) {
	select {
	case transport.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-transport.gate
		return nil, err
	}
	ready := make(chan *oauth2.Token, 1)
	go func() {
		defer func() { <-transport.gate }()
		token, err := transport.tokens.Token()
		if err != nil {
			token = nil
		}
		ready <- token
	}()
	select {
	case token := <-ready:
		if !token.Valid() {
			return nil, errors.New("delegated Google Workspace token unavailable")
		}
		return token, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

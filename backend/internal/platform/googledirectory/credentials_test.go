package googledirectory

import (
	"context"
	"errors"
	"testing"

	"golang.org/x/oauth2"
)

type fixtureTokenSource func() (*oauth2.Token, error)

func (source fixtureTokenSource) Token() (*oauth2.Token, error) { return source() }

func TestGoogleDirectoryCredentialCancellation(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	transport := delegatedTransport{gate: make(chan struct{}, 1), tokens: fixtureTokenSource(func() (*oauth2.Token, error) {
		close(entered)
		<-release
		return nil, errors.New("credential failure")
	})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		_, err := transport.token(ctx)
		returned <- err
	}()
	<-entered
	cancel()
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatalf("token wait did not cancel: %v", err)
	}
	if _, err := transport.token(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("another token wait did not cancel: %v", err)
	}
}

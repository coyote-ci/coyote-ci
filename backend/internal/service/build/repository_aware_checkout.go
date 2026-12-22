package build

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	platformgithubapp "github.com/coyote-ci/coyote-ci/backend/internal/platform/githubapp"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/source"
)

var ErrRepositoryCheckoutIdentityIncomplete = errors.New("repository checkout identity is incomplete")
var ErrRepositoryCheckoutIdentityMismatch = errors.New("repository checkout identity does not match registered repository")
var ErrRepositoryCheckoutConnectionDisabled = errors.New("scm connection is disabled for checkout")
var ErrRepositoryCheckoutRepositoryDisabled = errors.New("registered repository is disabled for checkout")
var ErrRepositoryCheckoutConnectionInvalid = errors.New("github app connection is invalid for checkout")
var ErrRepositoryCheckoutPrivateKeyUnavailable = errors.New("github app private key is unavailable for checkout")
var ErrRepositoryCheckoutRepositoryUnavailable = errors.New("repository is unavailable through the snapshotted connection")

type repositoryCheckoutConnectionRepository interface {
	repository.SCMRuntimeAuthorizer
	GetByID(ctx context.Context, id string) (domain.SCMConnectionDetail, error)
}

type repositoryCheckoutRegistrationRepository interface {
	GetByID(ctx context.Context, id string) (domain.SCMRepositoryRegistration, error)
}

type repositoryCheckoutSecretResolver interface {
	Resolve(ctx context.Context, ref string) (string, error)
}

type repositoryCheckoutGitHubClient interface {
	GetInstallationToken(ctx context.Context, input platformgithubapp.InstallationTokenRequest) (platformgithubapp.InstallationToken, error)
	GetFreshInstallationToken(ctx context.Context, input platformgithubapp.InstallationTokenRequest) (platformgithubapp.InstallationToken, error)
	GetRepositoryByIDWithToken(ctx context.Context, apiBaseURL string, token platformgithubapp.InstallationToken, repositoryID string) (platformgithubapp.Repository, error)
}

type RepositoryAwareCheckoutResolverConfig struct {
	Connections   repositoryCheckoutConnectionRepository
	Registrations repositoryCheckoutRegistrationRepository
	Secrets       repositoryCheckoutSecretResolver
	GitHub        repositoryCheckoutGitHubClient
}

type RepositoryAwareCheckoutResolver struct {
	connections   repositoryCheckoutConnectionRepository
	registrations repositoryCheckoutRegistrationRepository
	secrets       repositoryCheckoutSecretResolver
	github        repositoryCheckoutGitHubClient
}

type RepositoryAwareCheckout struct {
	RepositoryURL     string
	Credential        source.HTTPSCredential
	refreshCredential func(context.Context) (source.HTTPSCredential, error)
	grant             scmRuntimeGrant
}

type scmRuntimeGrant struct {
	authorizer  repository.SCMRuntimeAuthorizer
	projectID   string
	identity    domain.RepositoryIdentitySnapshot
	incarnation string
}

func (grant scmRuntimeGrant) acquire(ctx context.Context, candidate func(context.Context) (platformgithubapp.InstallationToken, error)) (platformgithubapp.InstallationToken, scmRuntimeGrant, error) {
	if grant.projectID == "" {
		return platformgithubapp.InstallationToken{}, scmRuntimeGrant{}, repository.ErrSCMProjectAccessDenied
	}
	incarnation, err := grant.authorizer.AuthorizeSCMRuntime(ctx, grant.projectID, grant.identity, grant.incarnation)
	if err != nil {
		return platformgithubapp.InstallationToken{}, scmRuntimeGrant{}, err
	}
	if incarnation == "" {
		return platformgithubapp.InstallationToken{}, scmRuntimeGrant{}, repository.ErrSCMProjectAccessDenied
	}
	grant.incarnation = incarnation
	token, err := candidate(ctx)
	if err != nil {
		return platformgithubapp.InstallationToken{}, scmRuntimeGrant{}, err
	}
	if handoffErr := grant.authorizeHandoff(ctx); handoffErr != nil {
		return platformgithubapp.InstallationToken{}, scmRuntimeGrant{}, handoffErr
	}
	return token, grant, nil
}

func (grant scmRuntimeGrant) authorizeHandoff(ctx context.Context) error {
	if grant.incarnation == "" {
		return repository.ErrSCMProjectAccessDenied
	}
	_, err := grant.authorizer.AuthorizeSCMRuntime(ctx, grant.projectID, grant.identity, grant.incarnation)
	return err
}

func (checkout RepositoryAwareCheckout) AuthorizeSourceHandoff(ctx context.Context) error {
	return checkout.grant.authorizeHandoff(ctx)
}

func NewRepositoryAwareCheckoutResolver(cfg RepositoryAwareCheckoutResolverConfig) (*RepositoryAwareCheckoutResolver, error) {
	if cfg.Connections == nil || cfg.Registrations == nil || cfg.Secrets == nil || cfg.GitHub == nil {
		return nil, errors.New("repository-aware checkout resolver requires connection, registered repository, secret, and github app dependencies")
	}
	return &RepositoryAwareCheckoutResolver{connections: cfg.Connections, registrations: cfg.Registrations, secrets: cfg.Secrets, github: cfg.GitHub}, nil
}

func (r *RepositoryAwareCheckoutResolver) Resolve(ctx context.Context, projectID string, snapshot domain.RepositoryIdentitySnapshot) (RepositoryAwareCheckout, error) {
	if err := snapshot.Validate(); err != nil {
		return RepositoryAwareCheckout{}, ErrRepositoryCheckoutIdentityIncomplete
	}
	var request platformgithubapp.InstallationTokenRequest
	grant := scmRuntimeGrant{authorizer: r.connections, projectID: projectID, identity: snapshot}
	token, grant, err := grant.acquire(ctx, func(ctx context.Context) (platformgithubapp.InstallationToken, error) {
		var requestErr error
		request, requestErr = r.tokenRequest(ctx, snapshot)
		if requestErr != nil {
			return platformgithubapp.InstallationToken{}, requestErr
		}
		return r.github.GetInstallationToken(ctx, request)
	})
	if err != nil {
		return RepositoryAwareCheckout{}, classifyRepositoryCheckoutProviderError(err)
	}
	refresh := func(refreshCtx context.Context) (platformgithubapp.InstallationToken, error) {
		freshToken, _, refreshErr := grant.acquire(refreshCtx, func(ctx context.Context) (platformgithubapp.InstallationToken, error) {
			return r.github.GetFreshInstallationToken(ctx, request)
		})
		return freshToken, classifyRepositoryCheckoutProviderError(refreshErr)
	}
	providerRepository, err := r.github.GetRepositoryByIDWithToken(ctx, request.APIBaseURL, token, snapshot.ProviderRepositoryID)
	if errors.Is(err, platformgithubapp.ErrAuthentication) {
		token, err = refresh(ctx)
		if err == nil {
			providerRepository, err = r.github.GetRepositoryByIDWithToken(ctx, request.APIBaseURL, token, snapshot.ProviderRepositoryID)
		}
	}
	if err != nil {
		return RepositoryAwareCheckout{}, classifyRepositoryCheckoutProviderError(err)
	}
	if strings.TrimSpace(providerRepository.ID) != snapshot.ProviderRepositoryID || strings.TrimSpace(providerRepository.CloneURL) == "" {
		return RepositoryAwareCheckout{}, ErrRepositoryCheckoutIdentityMismatch
	}
	if handoffErr := grant.authorizeHandoff(ctx); handoffErr != nil {
		return RepositoryAwareCheckout{}, handoffErr
	}
	return RepositoryAwareCheckout{
		RepositoryURL: strings.TrimSpace(providerRepository.CloneURL),
		Credential:    source.HTTPSCredential{Username: "x-access-token", Password: token.Value},
		grant:         grant,
		refreshCredential: func(refreshCtx context.Context) (source.HTTPSCredential, error) {
			freshToken, refreshErr := refresh(refreshCtx)
			if refreshErr != nil {
				return source.HTTPSCredential{}, refreshErr
			}
			return source.HTTPSCredential{Username: "x-access-token", Password: freshToken.Value}, nil
		},
	}, nil
}

func (r *RepositoryAwareCheckoutResolver) tokenRequest(ctx context.Context, snapshot domain.RepositoryIdentitySnapshot) (platformgithubapp.InstallationTokenRequest, error) {
	registration, err := r.registrations.GetByID(ctx, snapshot.RegisteredRepositoryID)
	if err != nil {
		return platformgithubapp.InstallationTokenRequest{}, fmt.Errorf("registered repository: %w", err)
	}
	if registration.ID != snapshot.RegisteredRepositoryID || registration.ConnectionID != snapshot.SCMConnectionID || registration.ProviderRepositoryID != snapshot.ProviderRepositoryID {
		return platformgithubapp.InstallationTokenRequest{}, ErrRepositoryCheckoutIdentityMismatch
	}
	if registration.Disabled {
		return platformgithubapp.InstallationTokenRequest{}, ErrRepositoryCheckoutRepositoryDisabled
	}
	detail, err := r.connections.GetByID(ctx, snapshot.SCMConnectionID)
	if err != nil {
		return platformgithubapp.InstallationTokenRequest{}, fmt.Errorf("scm connection: %w", err)
	}
	if !detail.Connection.Enabled {
		return platformgithubapp.InstallationTokenRequest{}, ErrRepositoryCheckoutConnectionDisabled
	}
	if detail.Connection.Provider != domain.SCMProviderGitHub || detail.GitHubAppRegistration == nil || detail.GitHubAppInstallation == nil {
		return platformgithubapp.InstallationTokenRequest{}, ErrRepositoryCheckoutConnectionInvalid
	}
	app := detail.GitHubAppRegistration.Normalize()
	installation := detail.GitHubAppInstallation.Normalize()
	if app.ID == "" || app.AppID == "" || app.PrivateKeySecretRef == "" || app.APIBaseURL == "" || installation.InstallationID == "" || detail.Connection.APIBaseURL != app.APIBaseURL {
		return platformgithubapp.InstallationTokenRequest{}, ErrRepositoryCheckoutConnectionInvalid
	}
	privateKey, err := r.secrets.Resolve(ctx, app.PrivateKeySecretRef)
	if err != nil || strings.TrimSpace(privateKey) == "" {
		return platformgithubapp.InstallationTokenRequest{}, ErrRepositoryCheckoutPrivateKeyUnavailable
	}
	return platformgithubapp.InstallationTokenRequest{AppRegistrationID: app.ID, AppID: app.AppID, InstallationID: installation.InstallationID, APIBaseURL: app.APIBaseURL, PrivateKeyPEM: privateKey, RepositoryIDs: []string{snapshot.ProviderRepositoryID}}, nil
}

// RunWithCredentialRetry invokes operation once and retries exactly once with a
// freshly exchanged credential only after an explicit authentication rejection.
func (checkout RepositoryAwareCheckout) RunWithCredentialRetry(ctx context.Context, operation func(source.HTTPSCredential) error) error {
	if operation == nil {
		return errors.New("repository checkout operation is required")
	}
	operationErr := operation(checkout.Credential)
	if !source.IsAuthenticationFailure(operationErr) || checkout.refreshCredential == nil {
		return operationErr
	}
	freshCredential, refreshErr := checkout.refreshCredential(ctx)
	if refreshErr != nil {
		return refreshErr
	}
	return operation(freshCredential)
}

func classifyRepositoryCheckoutProviderError(err error) error {
	switch {
	case errors.Is(err, platformgithubapp.ErrRepositoryInaccessible), errors.Is(err, platformgithubapp.ErrInstallationUnavailable):
		return ErrRepositoryCheckoutRepositoryUnavailable
	case errors.Is(err, platformgithubapp.ErrPrivateKeyMissing), errors.Is(err, platformgithubapp.ErrPrivateKeyMalformed), errors.Is(err, platformgithubapp.ErrPrivateKeyNotRSA):
		return ErrRepositoryCheckoutPrivateKeyUnavailable
	default:
		return err
	}
}

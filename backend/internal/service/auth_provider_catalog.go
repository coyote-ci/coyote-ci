package service

import (
	"bytes"
	"context"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
)

type authCatalogStore interface {
	applicationConfigurationStore[domain.AuthProviderCatalog]
	Publish(context.Context, domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog], []domain.OIDCRegistrationPin) (int64, error)
}

type AuthProviderCatalog struct {
	configuration *ApplicationConfiguration[domain.AuthProviderCatalog]
	policy        domain.AuthProviderRevisionPolicy
	baseline      ApplicationConfigurationValues[domain.AuthProviderCatalog]
	pinsFor       func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error)
}

func NewAuthProviderCatalog(store authCatalogStore, policy config.ApplicationConfigurationPolicy, loadCipher func() (*secret.CredentialCipher, error),
	recovery config.AuthProviderRecovery,
	validate func(ApplicationConfigurationValues[domain.AuthProviderCatalog]) error,
	prepare func(context.Context, ApplicationConfigurationValues[domain.AuthProviderCatalog]) error,
	pinsFor func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error)) (*AuthProviderCatalog, error) {
	if policy.Epoch() <= 0 || validate == nil || prepare == nil || pinsFor == nil {
		return nil, domain.ErrApplicationConfigurationInvalid
	}
	secretBytes, err := recovery.Credential()
	if err != nil {
		return nil, err
	}
	catalog := &AuthProviderCatalog{policy: domain.AuthProviderRevisionPolicy{Application: policy.AllowsApplication(), Epoch: policy.Epoch(), Generation: recovery.Generation}, pinsFor: pinsFor,
		baseline: ApplicationConfigurationValues[domain.AuthProviderCatalog]{Settings: domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{recovery.Provider}},
			Credentials: map[string][]byte{domain.AuthProviderCredentialSlot(recovery.Provider.ID): secretBytes}}}
	if err := validate(catalog.baseline); err != nil {
		clear(secretBytes)
		return nil, err
	}
	catalog.configuration = newDynamicApplicationConfiguration(store, policy, loadCipher, domain.AuthProviderCatalog.CredentialSlots, validate, prepare,
		func(ctx context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog]) (int64, error) {
			var pins []domain.OIDCRegistrationPin
			if prepared.Ownership.Owner == domain.ApplicationConfigurationApplication {
				derived, err := pinsFor(prepared.Snapshot.Settings)
				if err != nil {
					return 0, err
				}
				pins = derived
			}
			return store.Publish(ctx, prepared, pins)
		})
	return catalog, nil
}

func (catalog *AuthProviderCatalog) RevisionPolicy() domain.AuthProviderRevisionPolicy {
	return catalog.policy
}

func (catalog *AuthProviderCatalog) Recovery(ctx context.Context) (ApplicationConfigurationValues[domain.AuthProviderCatalog], error) {
	return catalog.deployment(ctx)
}

func (catalog *AuthProviderCatalog) UseRecovery(ctx context.Context, expected int64) (int64, error) {
	return catalog.configuration.UseDeployment(ctx, expected, catalog.deployment)
}

func (catalog *AuthProviderCatalog) Activate(ctx context.Context, expected int64, candidate ApplicationConfigurationCandidate[domain.AuthProviderCatalog]) (int64, error) {
	return catalog.configuration.Activate(ctx, expected, candidate)
}

func (catalog *AuthProviderCatalog) Update(ctx context.Context, expected int64, candidate ApplicationConfigurationCandidate[domain.AuthProviderCatalog]) (int64, error) {
	return catalog.configuration.Update(ctx, expected, candidate)
}

func (catalog *AuthProviderCatalog) Restore(ctx context.Context, expected, historicalRevision int64, changes ApplicationCredentialChanges) (int64, error) {
	return catalog.configuration.Restore(ctx, expected, historicalRevision, changes)
}

func (catalog *AuthProviderCatalog) ResolveLogin(ctx context.Context) (ApplicationConfigurationValues[domain.AuthProviderCatalog], [32]byte, error) {
	snapshot, err := catalog.configuration.ResolveSnapshot(ctx, catalog.deployment)
	if err != nil {
		return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, [32]byte{}, err
	}
	revision, err := catalog.policy.Token(snapshot.GroupID, snapshot.Revision, snapshot.Ownership)
	if err != nil {
		clearApplicationCredentials(snapshot.Credentials)
		return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, [32]byte{}, err
	}
	return snapshot.ApplicationConfigurationValues, revision, nil
}

func (catalog *AuthProviderCatalog) deployment(context.Context) (ApplicationConfigurationValues[domain.AuthProviderCatalog], error) {
	values := ApplicationConfigurationValues[domain.AuthProviderCatalog]{Settings: catalog.baseline.Settings, Credentials: make(map[string][]byte, len(catalog.baseline.Credentials))}
	for slot, credential := range catalog.baseline.Credentials {
		values.Credentials[slot] = bytes.Clone(credential)
	}
	return values, nil
}

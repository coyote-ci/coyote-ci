package service

import (
	"bytes"
	"context"
	"errors"
	"strconv"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/google/uuid"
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
	readCatalog   func(context.Context) (domain.ApplicationConfigurationSnapshot[domain.AuthProviderCatalog], error)
}

type localAuthCatalogStore interface {
	authCatalogStore
	Get(context.Context) (domain.ApplicationConfigurationSnapshot[domain.AuthProviderCatalog], error)
}

func NewLocalAuthProviderCatalog(store localAuthCatalogStore, policy config.ApplicationConfigurationPolicy, loadCipher func() (*secret.CredentialCipher, error),
	validate func(ApplicationConfigurationValues[domain.AuthProviderCatalog]) error,
	pinsFor func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error)) *AuthProviderCatalog {
	writePolicy := policy
	if !policy.AllowsApplication() && policy.Epoch() > 0 {
		writePolicy, _ = config.ParseApplicationConfigurationPolicy("application", strconv.FormatInt(policy.Epoch(), 10))
	}
	return &AuthProviderCatalog{
		policy:  domain.AuthProviderRevisionPolicy{Application: policy.AllowsApplication(), Epoch: policy.Epoch(), Cutover: true},
		pinsFor: pinsFor, readCatalog: store.Get,
		configuration: newDynamicApplicationConfiguration(store, writePolicy, loadCipher, domain.AuthProviderCatalog.CredentialSlots, validate, nil, nil),
	}
}

func (catalog *AuthProviderCatalog) recoveryMetadata(ctx context.Context) (ResolvedApplicationConfiguration[domain.AuthProviderCatalog], error) {
	var current ResolvedApplicationConfiguration[domain.AuthProviderCatalog]
	snapshot, err := catalog.readCatalog(ctx)
	if errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
		return current, nil
	}
	if err != nil {
		return current, err
	}
	if snapshot.GroupID == uuid.Nil || snapshot.Revision <= 0 || !snapshot.Ownership.Valid() {
		return current, domain.ErrApplicationConfigurationInvalid
	}
	slots, slotErr := snapshot.Settings.CredentialSlots()
	application := snapshot.Ownership.Owner == domain.ApplicationConfigurationApplication
	if application && (slotErr != nil || len(slots) != len(snapshot.Credentials)) {
		return current, domain.ErrApplicationConfigurationInvalid
	}
	if application {
		if _, pinErr := catalog.pinsFor(snapshot.Settings); pinErr != nil {
			return current, domain.ErrApplicationConfigurationInvalid
		}
	}
	for slot, credential := range snapshot.Credentials {
		if !domain.ValidApplicationConfigurationName(slot) || credential.LogicalVersion <= 0 || credential.LogicalVersion > snapshot.Revision ||
			credential.StorageGeneration == uuid.Nil || (application && !slots[slot]) {
			return current, domain.ErrApplicationConfigurationInvalid
		}
	}
	current.Settings, current.GroupID, current.Revision, current.Ownership, current.Application = snapshot.Settings, snapshot.GroupID, snapshot.Revision, snapshot.Ownership, application
	current.storage = snapshot.Credentials
	return current, nil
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
	if catalog.policy.Cutover && !catalog.policy.Application {
		return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, [32]byte{}, ErrApplicationConfigurationIneligible
	}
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
	if catalog.policy.Cutover {
		return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, ErrApplicationConfigurationIneligible
	}
	values := ApplicationConfigurationValues[domain.AuthProviderCatalog]{Settings: catalog.baseline.Settings, Credentials: make(map[string][]byte, len(catalog.baseline.Credentials))}
	for slot, credential := range catalog.baseline.Credentials {
		values.Credentials[slot] = bytes.Clone(credential)
	}
	return values, nil
}

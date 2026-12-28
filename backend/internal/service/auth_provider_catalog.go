package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"strconv"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/google/uuid"
)

type NativeAuthLifecycle struct {
	Policy domain.InstallationLifecyclePolicy
	State  domain.InstallationLifecycleState
}

type nativeAuthLifecycleKey struct{}

func WithNativeAuthLifecycle(ctx context.Context, lifecycle NativeAuthLifecycle) context.Context {
	return context.WithValue(ctx, nativeAuthLifecycleKey{}, lifecycle)
}

func NativeAuthLifecycleFromContext(ctx context.Context) (NativeAuthLifecycle, bool) {
	lifecycle, ok := ctx.Value(nativeAuthLifecycleKey{}).(NativeAuthLifecycle)
	return lifecycle, ok
}

func (lifecycle NativeAuthLifecycle) Allows(intent domain.InstallationIntent) bool {
	if lifecycle.Policy.Mode != domain.InstallationLifecycleManaged || lifecycle.Policy.Epoch <= 0 || lifecycle.Policy.Intent != intent {
		return false
	}
	return (intent == domain.InstallationIntentNormal && lifecycle.State == domain.InstallationInitialized) ||
		(intent == domain.InstallationIntentRecovery && lifecycle.State == domain.InstallationRecovering)
}

func OIDCBrowserDigest(ctx context.Context, purpose, browser string) [32]byte {
	if lifecycle, managed := NativeAuthLifecycleFromContext(ctx); managed {
		return sha256.Sum256([]byte("coyote-managed-oauth-v1\x00" + purpose + "\x00" +
			strconv.FormatInt(lifecycle.Policy.Epoch, 10) + "\x00" + string(lifecycle.Policy.Intent) + "\x00" + browser))
	}
	return sha256.Sum256([]byte(browser))
}

type AuthProviderCatalog struct {
	configuration *ApplicationConfiguration[domain.AuthProviderCatalog]
	policy        domain.AuthProviderRevisionPolicy
	pinsFor       func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error)
	readCatalog   func(context.Context) (domain.ApplicationConfigurationSnapshot[domain.AuthProviderCatalog], error)
}

type localAuthCatalogStore interface {
	applicationConfigurationStore[domain.AuthProviderCatalog]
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
		policy:  domain.AuthProviderRevisionPolicy{Application: policy.AllowsApplication(), Epoch: policy.Epoch()},
		pinsFor: pinsFor, readCatalog: store.Get,
		configuration: newDynamicApplicationConfiguration(store, writePolicy, loadCipher, domain.AuthProviderCatalog.CredentialSlots, validate, nil, nil),
	}
}

func (catalog *AuthProviderCatalog) metadata(ctx context.Context) (ResolvedApplicationConfiguration[domain.AuthProviderCatalog], error) {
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

func (catalog *AuthProviderCatalog) RevisionPolicy() domain.AuthProviderRevisionPolicy {
	return catalog.policy
}

func (catalog *AuthProviderCatalog) matchesNativeLifecycle(ctx context.Context) bool {
	lifecycle, managed := NativeAuthLifecycleFromContext(ctx)
	if !managed {
		return true
	}
	intent := domain.InstallationIntentRecovery
	if catalog.policy.Application {
		intent = domain.InstallationIntentNormal
	}
	return lifecycle.Allows(intent) && lifecycle.Policy.Epoch == catalog.policy.Epoch
}

func (catalog *AuthProviderCatalog) ResolveLogin(ctx context.Context) (ApplicationConfigurationValues[domain.AuthProviderCatalog], [32]byte, error) {
	if !catalog.policy.Application || !catalog.matchesNativeLifecycle(ctx) {
		return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, [32]byte{}, ErrApplicationConfigurationIneligible
	}
	snapshot, err := catalog.configuration.ResolveSnapshot(ctx, nil)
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

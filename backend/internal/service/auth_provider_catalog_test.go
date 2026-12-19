package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/google/uuid"
)

type catalogTestSnapshot = domain.ApplicationConfigurationSnapshot[domain.AuthProviderCatalog]
type catalogTestValues = ApplicationConfigurationValues[domain.AuthProviderCatalog]

type authCatalogTestStore struct {
	applicationConfigurationStore[domain.AuthProviderCatalog]
	snapshot      catalogTestSnapshot
	err           error
	reads, writes int
	prepared      domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog]
}

func (store *authCatalogTestStore) GetEffective(context.Context, int64) (catalogTestSnapshot, error) {
	store.reads++
	return store.snapshot, store.err
}

func (store *authCatalogTestStore) GetMutationSnapshot(context.Context) (catalogTestSnapshot, error) {
	return store.snapshot, store.err
}

func (store *authCatalogTestStore) Publish(_ context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog], _ []domain.OIDCRegistrationPin) (int64, error) {
	store.writes++
	store.prepared = prepared
	return prepared.Snapshot.Revision + 1, nil
}

func TestAuthProviderCatalogEffectiveSource(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "recovery-secret")
	if err := os.WriteFile(file, []byte("recovery-credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovery := config.AuthProviderRecovery{Provider: domain.AuthProviderSettings{ID: "recovery"}, Generation: "deployment-1", ClientSecret: file}
	appSlot := domain.AuthProviderCredentialSlot("application")
	ring, group := testConfigurationCipher(t), uuid.New()
	envelope, err := ring.Encrypt(group, appSlot, []byte("application-credential"))
	if err != nil {
		t.Fatal(err)
	}
	current := catalogTestSnapshot{GroupID: group, Revision: 8, Ownership: testConfigOwnership(2),
		Settings:    domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{{ID: "application"}}},
		Credentials: map[string]domain.StoredApplicationCredential{appSlot: {Envelope: envelope}}}
	store := &authCatalogTestStore{snapshot: current}
	var loads, discoveries int
	load := func() (*secret.CredentialCipher, error) { loads++; return ring, nil }
	validate := func(values catalogTestValues) error {
		slots, slotsErr := values.Settings.CredentialSlots()
		if slotsErr != nil || len(slots) != len(values.Credentials) {
			return domain.ErrApplicationConfigurationInvalid
		}
		for slot := range slots {
			if len(values.Credentials[slot]) == 0 {
				return domain.ErrApplicationConfigurationInvalid
			}
		}
		return nil
	}
	discover := func(context.Context, catalogTestValues) error { discoveries++; return nil }
	pins := func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) { return nil, nil }
	application, err := NewAuthProviderCatalog(store, testConfigurationPolicy(t, "application", "2"), load, recovery, validate, discover, pins)
	if err != nil {
		t.Fatal(err)
	}
	values, appRevision, err := application.ResolveLogin(ctx)
	if err != nil || string(values.Credentials[appSlot]) != "application-credential" || len(values.Credentials) != 1 || loads != 1 {
		t.Fatalf("expected only the current application catalog: loads=%d err=%v", loads, err)
	}
	if _, nextRevision, nextErr := application.ResolveLogin(ctx); nextErr != nil || nextRevision != appRevision {
		t.Fatalf("same snapshot did not produce the same revision: %v", nextErr)
	}
	store.snapshot.Revision++
	if _, nextRevision, nextErr := application.ResolveLogin(ctx); nextErr != nil || nextRevision == appRevision {
		t.Fatalf("publication did not invalidate the application revision: %v", nextErr)
	}
	store.snapshot.Ownership = testConfigOwnership(3)
	if _, _, futureErr := application.ResolveLogin(ctx); !errors.Is(futureErr, ErrApplicationConfigurationFuture) {
		t.Fatalf("future activation must fail closed: %v", futureErr)
	}
	reads := store.reads
	recoveryMode, err := NewAuthProviderCatalog(store, testConfigurationPolicy(t, "recovery", "3"), nil, recovery, validate, discover, pins)
	if err != nil {
		t.Fatal(err)
	}
	store.err = domain.ErrApplicationConfigurationPersistence
	values, recoveryRevision, err := recoveryMode.ResolveLogin(ctx)
	recoverySlot := domain.AuthProviderCredentialSlot("recovery")
	if err != nil || string(values.Credentials[recoverySlot]) != "recovery-credential" || len(values.Credentials) != 1 || recoveryRevision == appRevision || store.reads != reads {
		t.Fatal("explicit recovery must use only independent deployment credentials without reading the catalog")
	}
	clear(values.Credentials[recoverySlot])
	if again, recoveryErr := recoveryMode.Recovery(ctx); recoveryErr != nil || string(again.Credentials[recoverySlot]) != "recovery-credential" {
		t.Fatal("clearing returned plaintext modified the recovery baseline")
	}
	store.snapshot, store.err = current, nil
	replacement := domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{{ID: "replacement"}}}
	replacementSlot := domain.AuthProviderCredentialSlot("replacement")
	if _, updateErr := application.Update(ctx, 8, ApplicationConfigurationCandidate[domain.AuthProviderCatalog]{Settings: replacement,
		Credentials: ApplicationCredentialChanges{replacementSlot: []byte("replacement-credential")}}); updateErr != nil {
		t.Fatal(updateErr)
	}
	cleared, existed := store.prepared.Credentials[appSlot]
	if !existed || cleared != nil || store.prepared.Credentials[replacementSlot] == nil || discoveries != 1 || store.writes != 1 {
		t.Fatal("catalog update must stage validation, credential retirement, and replacement in one publication")
	}
	if _, useErr := application.UseRecovery(ctx, 8); useErr != nil || store.prepared.Ownership.Owner != domain.ApplicationConfigurationDeployment {
		t.Fatalf("could not select validated recovery baseline: %v", useErr)
	}
}

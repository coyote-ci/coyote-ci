package service

import (
	"context"
	"errors"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/google/uuid"
)

type catalogTestSnapshot = domain.ApplicationConfigurationSnapshot[domain.AuthProviderCatalog]
type catalogTestValues = ApplicationConfigurationValues[domain.AuthProviderCatalog]

type authCatalogTestStore struct {
	applicationConfigurationStore[domain.AuthProviderCatalog]
	snapshot catalogTestSnapshot
	err      error
	reads    int
}

func (store *authCatalogTestStore) GetEffective(context.Context, int64) (catalogTestSnapshot, error) {
	store.reads++
	return store.snapshot, store.err
}

func (store *authCatalogTestStore) Get(context.Context) (catalogTestSnapshot, error) {
	return store.snapshot, store.err
}

func TestAuthProviderCatalogEffectiveSource(t *testing.T) {
	ctx := t.Context()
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
	var loads int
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
	pins := func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) { return nil, nil }
	application := NewLocalAuthProviderCatalog(store, testConfigurationPolicy(t, "application", "2"), load, validate, pins)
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
	store.snapshot.Ownership = testConfigOwnership(1)
	if _, _, staleErr := application.ResolveLogin(ctx); staleErr == nil {
		t.Fatal("an old activation epoch must not enable ordinary OAuth")
	}
	store.err = domain.ErrApplicationConfigurationPersistence
	if _, _, readErr := application.ResolveLogin(ctx); !errors.Is(readErr, store.err) {
		t.Fatalf("unreadable application catalog did not fail closed: %v", readErr)
	}
	for _, mode := range []string{"deployment", "recovery"} {
		reads := store.reads
		local := NewLocalAuthProviderCatalog(store, testConfigurationPolicy(t, mode, "3"), nil, validate, pins)
		if _, revision, resolveErr := local.ResolveLogin(ctx); !errors.Is(resolveErr, ErrApplicationConfigurationIneligible) || revision != [32]byte{} || store.reads != reads {
			t.Fatalf("%s must disable ordinary OAuth without reading the catalog: %v", mode, resolveErr)
		}
	}
}

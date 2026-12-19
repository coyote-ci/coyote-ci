package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
)

type testConfigurationSettings struct {
	Label string `json:"label"`
}

func (testConfigurationSettings) NonsecretApplicationSettings() {}

type testConfigurationSnapshot = domain.ApplicationConfigurationSnapshot[testConfigurationSettings]
type testConfigurationValues = ApplicationConfigurationValues[testConfigurationSettings]
type testConfigurationCandidate = ApplicationConfigurationCandidate[testConfigurationSettings]

type testConfigurationStore struct {
	applicationConfigurationStore[testConfigurationSettings]
	snapshot  testConfigurationSnapshot
	err       error
	reads     int
	published int
}

func (store *testConfigurationStore) Get(context.Context) (testConfigurationSnapshot, error) {
	store.reads++
	return store.snapshot, store.err
}

func (store *testConfigurationStore) GetMutationSnapshot(ctx context.Context) (testConfigurationSnapshot, error) {
	snapshot, err := store.Get(ctx)
	snapshot.Settings = testConfigurationSettings{}
	return snapshot, err
}

func (store *testConfigurationStore) GetEffective(ctx context.Context, _ int64) (testConfigurationSnapshot, error) {
	return store.Get(ctx)
}

func (store *testConfigurationStore) GetRestoreSnapshot(ctx context.Context, _, _ int64) (testConfigurationSnapshot, error) {
	return store.Get(ctx)
}

func (store *testConfigurationStore) Update(_ context.Context, expected int64, initial uuid.UUID, owner domain.ApplicationConfigurationOwnership,
	settings testConfigurationSettings, _ map[string]*domain.EncryptedApplicationCredential, _ time.Time) (int64, error) {
	store.published++
	store.snapshot.Settings, store.snapshot.Ownership, store.snapshot.Revision = settings, owner, expected+1
	if initial != uuid.Nil {
		store.snapshot.GroupID = initial
	}
	store.err = nil
	return expected + 1, nil
}

func (store *testConfigurationStore) UseDeployment(ctx context.Context, expected int64, now time.Time) (int64, error) {
	return store.Update(ctx, expected, uuid.Nil, domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationDeployment}, store.snapshot.Settings, nil, now)
}

func testConfigOwnership(epoch int64) domain.ApplicationConfigurationOwnership {
	return domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationApplication, ActivationEpoch: epoch}
}

func testConfigurationPolicy(t *testing.T, mode, epoch string) config.ApplicationConfigurationPolicy {
	t.Helper()
	policy, err := config.ParseApplicationConfigurationPolicy(mode, epoch)
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func testConfigurationCipher(t *testing.T) *secret.CredentialCipher {
	t.Helper()
	ring, err := secret.ParseKeyring(strings.NewReader(`{"version":1,"write_key_id":"test","keys":{"test":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`))
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func TestApplicationConfigurationResolution(t *testing.T) {
	ring := testConfigurationCipher(t)
	groupID := uuid.New()
	envelope, err := ring.Encrypt(groupID, "client", []byte("credential-marker"))
	if err != nil {
		t.Fatal(err)
	}
	broken := envelope
	broken.Ciphertext = nil
	for _, test := range []struct {
		name, mode                  string
		owner                       domain.ApplicationConfigurationOwnership
		storeErr                    error
		corrupt, badSettings, noKey bool
		badDeployment               bool
		want                        string
		wantErr                     error
		reads, loads                int
	}{
		{name: "default deployment", want: "deploy"},
		{name: "deployment override", mode: "deployment", owner: testConfigOwnership(2), want: "deploy"},
		{name: "recovery override", mode: "recovery", owner: testConfigOwnership(2), want: "deploy"},
		{name: "no activation", mode: "application", storeErr: domain.ErrApplicationConfigurationNotFound, want: "deploy", reads: 1},
		{name: "deployment owner", mode: "application", owner: domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationDeployment}, want: "deploy", reads: 1},
		{name: "old epoch", mode: "application", owner: testConfigOwnership(1), want: "deploy", reads: 1},
		{name: "invalid deployment baseline", mode: "deployment", owner: testConfigOwnership(2), badDeployment: true, wantErr: domain.ErrApplicationConfigurationInvalid},
		{name: "invalid recovery baseline", mode: "recovery", owner: testConfigOwnership(2), badDeployment: true, wantErr: domain.ErrApplicationConfigurationInvalid},
		{name: "invalid baseline without activation", mode: "application", storeErr: domain.ErrApplicationConfigurationNotFound, badDeployment: true, wantErr: domain.ErrApplicationConfigurationInvalid, reads: 1},
		{name: "invalid baseline with stale activation", mode: "application", owner: testConfigOwnership(1), badDeployment: true, wantErr: domain.ErrApplicationConfigurationInvalid, reads: 1},
		{name: "future epoch", mode: "application", owner: testConfigOwnership(3), wantErr: ErrApplicationConfigurationFuture, reads: 1},
		{name: "invalid owner", mode: "application", wantErr: domain.ErrApplicationConfigurationInvalid, reads: 1},
		{name: "active", mode: "application", owner: testConfigOwnership(2), want: "app", reads: 1, loads: 1},
		{name: "invalid settings", mode: "application", owner: testConfigOwnership(2), badSettings: true, wantErr: domain.ErrApplicationConfigurationInvalid, reads: 1, loads: 1},
		{name: "corrupt", mode: "application", owner: testConfigOwnership(2), corrupt: true, wantErr: secret.ErrCredentialCipher, reads: 1, loads: 1},
		{name: "keyring unavailable", mode: "application", owner: testConfigOwnership(2), noKey: true, wantErr: secret.ErrInvalidKeyring, reads: 1, loads: 1},
		{name: "storage unavailable", mode: "application", storeErr: domain.ErrApplicationConfigurationPersistence, wantErr: domain.ErrApplicationConfigurationPersistence, reads: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			label := "app"
			if test.badSettings {
				label = ""
			}
			stored := envelope
			if test.corrupt {
				stored = broken
			}
			store := &testConfigurationStore{err: test.storeErr, snapshot: testConfigurationSnapshot{GroupID: groupID, Revision: 1,
				Ownership: test.owner, Settings: testConfigurationSettings{Label: label}, Credentials: map[string]domain.StoredApplicationCredential{"client": {Envelope: stored}}}}
			loads := 0
			configService, newErr := NewApplicationConfiguration(store, testConfigurationPolicy(t, test.mode, "2"), func() (*secret.CredentialCipher, error) {
				loads++
				if test.noKey {
					return nil, errors.New("credential-marker")
				}
				return ring, nil
			}, []string{"client"}, func(values testConfigurationValues) error {
				if values.Settings.Label == "" {
					return errors.New(string(values.Credentials["client"]))
				}
				return nil
			})
			if newErr != nil {
				t.Fatal(newErr)
			}
			deploymentCalls := 0
			values, resolveErr := configService.Resolve(t.Context(), func(context.Context) (testConfigurationValues, error) {
				deploymentCalls++
				if test.badDeployment {
					return testConfigurationValues{Credentials: map[string][]byte{"client": []byte("credential-marker")}}, nil
				}
				return testConfigurationValues{Settings: testConfigurationSettings{Label: "deploy"}, Credentials: map[string][]byte{"client": []byte("deploy-only"), "extra": []byte("other")}}, nil
			})
			if values.Settings.Label != test.want || resolveErr != test.wantErr || store.reads != test.reads || loads != test.loads || (deploymentCalls == 1) != (test.want == "deploy" || test.badDeployment) {
				t.Fatalf("resolution label=%q error=%v reads=%d loads=%d deployment=%d", values.Settings.Label, resolveErr, store.reads, loads, deploymentCalls)
			}
			if test.badDeployment && values.Credentials != nil {
				t.Fatal("invalid deployment baseline exposed partial values")
			}
			if test.want == "deploy" && (string(values.Credentials["client"]) != "deploy-only" || len(values.Credentials) != 2) {
				t.Fatal("deployment group was mixed with application credentials")
			}
			if test.want == "app" && (string(values.Credentials["client"]) != "credential-marker" || len(values.Credentials) != 1) {
				t.Fatal("application group was mixed with deployment credentials")
			}
		})
	}
}

func TestApplicationConfigurationMutationGuards(t *testing.T) {
	for _, mode := range []string{"deployment", "recovery", "application"} {
		t.Run(mode, func(t *testing.T) {
			store := &testConfigurationStore{snapshot: testConfigurationSnapshot{Revision: 2, GroupID: uuid.New(), Ownership: testConfigOwnership(1)}}
			service, err := NewApplicationConfiguration(store, testConfigurationPolicy(t, mode, "2"), func() (*secret.CredentialCipher, error) {
				t.Fatal("credentials were accessed for an ineligible operation")
				return nil, nil
			}, []string{"client"}, func(values testConfigurationValues) error {
				if values.Settings.Label != "new" {
					return errors.New("private details")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			candidate := testConfigurationCandidate{Settings: testConfigurationSettings{Label: "new"}}
			if _, updateErr := service.Update(t.Context(), 2, candidate); updateErr != ErrApplicationConfigurationIneligible {
				t.Fatal("update activated an ineligible configuration")
			}
			if _, restoreErr := service.Restore(t.Context(), 2, 1, nil); restoreErr != ErrApplicationConfigurationIneligible {
				t.Fatal("restore activated an ineligible configuration")
			}
			if mode != "application" {
				if _, activateErr := service.Activate(t.Context(), 2, candidate); activateErr != ErrApplicationConfigurationIneligible {
					t.Fatal("activation bypassed deployment policy")
				}
				if _, deployErr := service.UseDeployment(t.Context(), 2, func(context.Context) (testConfigurationValues, error) {
					t.Fatal("disabled mutation invoked the deployment resolver")
					return testConfigurationValues{}, nil
				}); deployErr != ErrApplicationConfigurationIneligible || store.reads != 0 {
					t.Fatal("deployment policy allowed mutation or repository access")
				}
				return
			}
			if _, activateErr := service.Activate(t.Context(), 2, testConfigurationCandidate{}); activateErr != domain.ErrApplicationConfigurationInvalid || store.published != 0 {
				t.Fatal("invalid candidate published or validator error leaked")
			}
			if revision, activateErr := service.Activate(t.Context(), 2, candidate); activateErr != nil || revision != 3 || store.snapshot.Ownership != testConfigOwnership(2) {
				t.Fatal("explicit activation did not advance to current epoch")
			}
			if _, updateErr := service.Update(t.Context(), 2, candidate); updateErr != domain.ErrApplicationConfigurationConflict {
				t.Fatal("stale update did not conflict")
			}
			if revision, deployErr := service.UseDeployment(t.Context(), 3, nil); deployErr != domain.ErrApplicationConfigurationInvalid || revision != 0 || store.published != 1 {
				t.Fatal("ownership changed without a deployment baseline")
			}
			if revision, deployErr := service.UseDeployment(t.Context(), 3, func(context.Context) (testConfigurationValues, error) {
				return testConfigurationValues{Settings: candidate.Settings}, nil
			}); deployErr != nil || revision != 4 || store.snapshot.Ownership.Owner != domain.ApplicationConfigurationDeployment {
				t.Fatal("explicit deployment ownership failed")
			}
		})
	}
}

func TestApplicationConfigurationRetiredCredentialSlot(t *testing.T) {
	configService, err := NewApplicationConfiguration[testConfigurationSettings](nil, config.ApplicationConfigurationPolicy{}, nil, []string{"client"},
		func(values testConfigurationValues) error {
			if len(values.Credentials) != 0 {
				return domain.ErrApplicationConfigurationInvalid
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		stored    bool
		changes   ApplicationCredentialChanges
		wantClear bool
	}{
		{name: "clear existing", stored: true, changes: ApplicationCredentialChanges{"retired": nil}, wantClear: true},
		{name: "leave untouched", stored: true},
		{name: "replace existing", stored: true, changes: ApplicationCredentialChanges{"retired": []byte("replacement")}},
		{name: "clear absent", changes: ApplicationCredentialChanges{"retired": nil}},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := testConfigurationSnapshot{GroupID: uuid.New()}
			if test.stored {
				snapshot.Credentials = map[string]domain.StoredApplicationCredential{"retired": {}}
			}
			envelopes, stageErr := configService.stageMutation(context.Background(), snapshot, test.changes)
			if !test.wantClear {
				if !errors.Is(stageErr, domain.ErrApplicationConfigurationInvalid) || envelopes != nil {
					t.Fatalf("expected an invalid configuration with no staged change, got %v", stageErr)
				}
				return
			}
			if envelope, found := envelopes["retired"]; stageErr != nil || len(envelopes) != 1 || !found || envelope != nil {
				t.Fatalf("expected a staged clear without a keyring, got %v", stageErr)
			}
		})
	}
}

func TestApplicationConfigurationDeploymentErrorIsSafe(t *testing.T) {
	configService, err := NewApplicationConfiguration[testConfigurationSettings](nil, config.ApplicationConfigurationPolicy{}, nil, nil,
		func(testConfigurationValues) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	values, err := configService.Resolve(t.Context(), func(context.Context) (testConfigurationValues, error) {
		return testConfigurationValues{Credentials: map[string][]byte{"client": []byte("credential-marker")}}, errors.New("credential-marker")
	})
	if values.Credentials != nil || err != domain.ErrApplicationConfigurationInvalid {
		t.Fatal("deployment error or partial credential was not sanitized")
	}
}

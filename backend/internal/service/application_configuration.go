package service

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
)

var (
	ErrApplicationConfigurationIneligible = errors.New("application configuration is not active for the deployment policy")
	ErrApplicationConfigurationFuture     = errors.New("application configuration activation is newer than the deployment policy")
)

type ApplicationCredentialChanges map[string][]byte

type ApplicationConfigurationCandidate[Settings domain.NonsecretApplicationSettings] struct {
	Settings    Settings
	Credentials ApplicationCredentialChanges
}

type ApplicationConfigurationValues[Settings domain.NonsecretApplicationSettings] struct {
	Settings    Settings
	Credentials map[string][]byte
}

type ResolvedApplicationConfiguration[Settings domain.NonsecretApplicationSettings] struct {
	ApplicationConfigurationValues[Settings]
	GroupID     uuid.UUID
	Revision    int64
	Ownership   domain.ApplicationConfigurationOwnership
	Application bool
	storage     map[string]domain.StoredApplicationCredential
}

type applicationConfigurationStore[Settings domain.NonsecretApplicationSettings] interface {
	GetMutationSnapshot(context.Context) (domain.ApplicationConfigurationSnapshot[Settings], error)
	GetEffective(context.Context, int64) (domain.ApplicationConfigurationSnapshot[Settings], error)
	GetRestoreSnapshot(context.Context, int64, int64) (domain.ApplicationConfigurationSnapshot[Settings], error)
	Update(context.Context, int64, uuid.UUID, domain.ApplicationConfigurationOwnership, Settings, map[string]*domain.EncryptedApplicationCredential, time.Time) (int64, error)
	Restore(context.Context, int64, int64, map[string]*domain.EncryptedApplicationCredential, time.Time) (int64, error)
	UseDeployment(context.Context, int64, time.Time) (int64, error)
}

type ApplicationConfiguration[Settings domain.NonsecretApplicationSettings] struct {
	store      applicationConfigurationStore[Settings]
	policy     config.ApplicationConfigurationPolicy
	loadCipher func() (*secret.CredentialCipher, error)
	slots      map[string]bool
	slotsFor   func(Settings) (map[string]bool, error)
	validate   func(ApplicationConfigurationValues[Settings]) error
	prepare    func(context.Context, ApplicationConfigurationValues[Settings]) error
	commit     func(context.Context, domain.PreparedApplicationConfiguration[Settings]) (int64, error)
}

// NewApplicationConfiguration uses the same validator for application and deployment values.
// Validators must treat settings and credential buffers as read-only, must not
// retain credential references, and must never log or serialize credential-bearing values.
func NewApplicationConfiguration[Settings domain.NonsecretApplicationSettings](store applicationConfigurationStore[Settings], policy config.ApplicationConfigurationPolicy,
	loadCipher func() (*secret.CredentialCipher, error), slots []string, validate func(ApplicationConfigurationValues[Settings]) error) (*ApplicationConfiguration[Settings], error) {
	registered := make(map[string]bool, len(slots))
	for _, slot := range slots {
		if !domain.ValidApplicationConfigurationName(slot) || registered[slot] {
			return nil, domain.ErrApplicationConfigurationInvalid
		}
		registered[slot] = true
	}
	if validate == nil {
		return nil, domain.ErrApplicationConfigurationInvalid
	}
	return &ApplicationConfiguration[Settings]{store: store, policy: policy, loadCipher: loadCipher, slots: registered, validate: validate}, nil
}

func newDynamicApplicationConfiguration[Settings domain.NonsecretApplicationSettings](store applicationConfigurationStore[Settings], policy config.ApplicationConfigurationPolicy,
	loadCipher func() (*secret.CredentialCipher, error), slotsFor func(Settings) (map[string]bool, error),
	validate func(ApplicationConfigurationValues[Settings]) error, prepare func(context.Context, ApplicationConfigurationValues[Settings]) error,
	commit func(context.Context, domain.PreparedApplicationConfiguration[Settings]) (int64, error)) *ApplicationConfiguration[Settings] {
	return &ApplicationConfiguration[Settings]{store: store, policy: policy, loadCipher: loadCipher, slotsFor: slotsFor, validate: validate, prepare: prepare, commit: commit}
}

func (service *ApplicationConfiguration[Settings]) Resolve(ctx context.Context,
	deployment func(context.Context) (ApplicationConfigurationValues[Settings], error)) (ApplicationConfigurationValues[Settings], error) {
	resolved, err := service.ResolveSnapshot(ctx, deployment)
	return resolved.ApplicationConfigurationValues, err
}

func (service *ApplicationConfiguration[Settings]) ResolveSnapshot(ctx context.Context,
	deployment func(context.Context) (ApplicationConfigurationValues[Settings], error)) (ResolvedApplicationConfiguration[Settings], error) {
	var resolved ResolvedApplicationConfiguration[Settings]
	if !service.policy.AllowsApplication() {
		values, err := service.resolveDeployment(ctx, deployment)
		resolved.ApplicationConfigurationValues = values
		return resolved, err
	}
	snapshot, err := service.store.GetEffective(ctx, service.policy.Epoch())
	missing := errors.Is(err, domain.ErrApplicationConfigurationNotFound)
	if err != nil && !missing {
		return resolved, err
	}
	resolved.GroupID, resolved.Revision, resolved.Ownership = snapshot.GroupID, snapshot.Revision, snapshot.Ownership
	if !missing {
		eligible, eligibilityErr := service.eligible(snapshot.Ownership)
		if eligibilityErr != nil {
			return resolved, eligibilityErr
		}
		resolved.Application = eligible
	}
	if !resolved.Application {
		resolved.ApplicationConfigurationValues, err = service.resolveDeployment(ctx, deployment)
	} else {
		resolved.ApplicationConfigurationValues, _, err = service.stage(snapshot.GroupID, snapshot.Settings, snapshot.Credentials, nil)
	}
	return resolved, err
}

func (service *ApplicationConfiguration[Settings]) resolveDeployment(ctx context.Context,
	deployment func(context.Context) (ApplicationConfigurationValues[Settings], error)) (ApplicationConfigurationValues[Settings], error) {
	var zero ApplicationConfigurationValues[Settings]
	if deployment == nil {
		return zero, domain.ErrApplicationConfigurationInvalid
	}
	values, err := deployment(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return zero, domain.ErrApplicationConfigurationInvalid
	}
	if service.validate(values) != nil {
		return zero, domain.ErrApplicationConfigurationInvalid
	}
	return values, nil
}

func (service *ApplicationConfiguration[Settings]) Activate(ctx context.Context, expected int64, candidate ApplicationConfigurationCandidate[Settings]) (int64, error) {
	return service.publish(ctx, expected, candidate, true)
}

func (service *ApplicationConfiguration[Settings]) Update(ctx context.Context, expected int64, candidate ApplicationConfigurationCandidate[Settings]) (int64, error) {
	return service.publish(ctx, expected, candidate, false)
}

func (service *ApplicationConfiguration[Settings]) publish(ctx context.Context, expected int64, candidate ApplicationConfigurationCandidate[Settings], activate bool) (int64, error) {
	return service.publishWith(ctx, expected, candidate, activate, service.commit)
}

func (service *ApplicationConfiguration[Settings]) publishWith(ctx context.Context, expected int64, candidate ApplicationConfigurationCandidate[Settings], activate bool,
	commit func(context.Context, domain.PreparedApplicationConfiguration[Settings]) (int64, error)) (int64, error) {
	if !service.policy.AllowsApplication() {
		return 0, ErrApplicationConfigurationIneligible
	}
	if expected < 0 {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	current, err := service.store.GetMutationSnapshot(ctx)
	var initialID uuid.UUID
	if errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
		if expected != 0 {
			return 0, domain.ErrApplicationConfigurationConflict
		}
		if !activate {
			return 0, ErrApplicationConfigurationIneligible
		}
		initialID, err = uuid.NewRandom()
		if err != nil {
			return 0, domain.ErrApplicationConfigurationPersistence
		}
		current.GroupID = initialID
	} else if err != nil {
		return 0, err
	} else {
		if current.Revision != expected {
			return 0, domain.ErrApplicationConfigurationConflict
		}
		eligible, eligibilityErr := service.eligible(current.Ownership)
		if eligibilityErr != nil {
			return 0, eligibilityErr
		}
		if !activate && !eligible {
			return 0, ErrApplicationConfigurationIneligible
		}
	}
	current.Settings = candidate.Settings
	changes, err := service.stageMutation(ctx, current, candidate.Credentials)
	if err != nil {
		return 0, err
	}
	ownership := domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationApplication, ActivationEpoch: service.policy.Epoch()}
	if commit != nil {
		return commit(ctx, domain.PreparedApplicationConfiguration[Settings]{Snapshot: current, InitialGroupID: initialID,
			Ownership: ownership, Credentials: changes, PreparedAt: time.Now()})
	}
	return service.store.Update(ctx, expected, initialID, ownership, candidate.Settings, changes, time.Now())
}

func (service *ApplicationConfiguration[Settings]) Restore(ctx context.Context, expected, historicalRevision int64, changes ApplicationCredentialChanges) (int64, error) {
	return service.restoreWith(ctx, expected, historicalRevision, changes, service.commit)
}

func (service *ApplicationConfiguration[Settings]) restoreWith(ctx context.Context, expected, historicalRevision int64, changes ApplicationCredentialChanges,
	commit func(context.Context, domain.PreparedApplicationConfiguration[Settings]) (int64, error)) (int64, error) {
	if !service.policy.AllowsApplication() {
		return 0, ErrApplicationConfigurationIneligible
	}
	snapshot, err := service.store.GetRestoreSnapshot(ctx, expected, historicalRevision)
	if err != nil {
		return 0, err
	}
	eligible, err := service.eligible(snapshot.Ownership)
	if err != nil {
		return 0, err
	}
	if !eligible {
		return 0, ErrApplicationConfigurationIneligible
	}
	envelopes, err := service.stageMutation(ctx, snapshot, changes)
	if err != nil {
		return 0, err
	}
	if commit != nil {
		return commit(ctx, domain.PreparedApplicationConfiguration[Settings]{Snapshot: snapshot, Ownership: snapshot.Ownership,
			HistoricalRevision: historicalRevision, Credentials: envelopes, PreparedAt: time.Now()})
	}
	return service.store.Restore(ctx, expected, historicalRevision, envelopes, time.Now())
}

func (service *ApplicationConfiguration[Settings]) UseDeployment(ctx context.Context, expected int64,
	deployment func(context.Context) (ApplicationConfigurationValues[Settings], error)) (int64, error) {
	if !service.policy.AllowsApplication() {
		return 0, ErrApplicationConfigurationIneligible
	}
	current, err := service.store.GetMutationSnapshot(ctx)
	if errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
		if expected == 0 {
			return 0, nil
		}
		return 0, domain.ErrApplicationConfigurationConflict
	}
	if err != nil {
		return 0, err
	}
	if current.Revision != expected {
		return 0, domain.ErrApplicationConfigurationConflict
	}
	if _, eligibilityErr := service.eligible(current.Ownership); eligibilityErr != nil {
		return 0, eligibilityErr
	}
	if _, baselineErr := service.resolveDeployment(ctx, deployment); baselineErr != nil {
		return 0, baselineErr
	}
	if service.commit != nil {
		return service.commit(ctx, domain.PreparedApplicationConfiguration[Settings]{Snapshot: current,
			Ownership: domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationDeployment}, PreparedAt: time.Now()})
	}
	return service.store.UseDeployment(ctx, expected, time.Now())
}

func (service *ApplicationConfiguration[Settings]) eligible(ownership domain.ApplicationConfigurationOwnership) (bool, error) {
	if !ownership.Valid() {
		return false, domain.ErrApplicationConfigurationInvalid
	}
	if ownership.ActivationEpoch > service.policy.Epoch() {
		return false, ErrApplicationConfigurationFuture
	}
	return ownership.Owner == domain.ApplicationConfigurationApplication && ownership.ActivationEpoch == service.policy.Epoch(), nil
}

func (service *ApplicationConfiguration[Settings]) stageMutation(ctx context.Context, snapshot domain.ApplicationConfigurationSnapshot[Settings], changes ApplicationCredentialChanges) (map[string]*domain.EncryptedApplicationCredential, error) {
	if service.slotsFor != nil {
		slots, err := service.slotsFor(snapshot.Settings)
		if err != nil {
			return nil, domain.ErrApplicationConfigurationInvalid
		}
		retirements := make(ApplicationCredentialChanges, len(changes))
		for slot, replacement := range changes {
			retirements[slot] = replacement
		}
		for slot := range snapshot.Credentials {
			if _, touched := retirements[slot]; !touched && !slots[slot] {
				retirements[slot] = nil
			}
		}
		changes = retirements
	}
	values, envelopes, err := service.stage(snapshot.GroupID, snapshot.Settings, snapshot.Credentials, changes)
	defer clearApplicationCredentials(values.Credentials)
	if err == nil && service.prepare != nil {
		err = service.prepare(ctx, values)
	}
	return envelopes, err
}

func (service *ApplicationConfiguration[Settings]) stage(groupID uuid.UUID, settings Settings, stored map[string]domain.StoredApplicationCredential,
	changes ApplicationCredentialChanges) (values ApplicationConfigurationValues[Settings], envelopes map[string]*domain.EncryptedApplicationCredential, err error) {
	slots := service.slots
	if service.slotsFor != nil {
		slots, err = service.slotsFor(settings)
		if err != nil {
			return values, nil, domain.ErrApplicationConfigurationInvalid
		}
	}
	values = ApplicationConfigurationValues[Settings]{Settings: settings, Credentials: make(map[string][]byte)}
	defer func() {
		if err != nil {
			clearApplicationCredentials(values.Credentials)
			values = ApplicationConfigurationValues[Settings]{}
		}
	}()
	var ring *secret.CredentialCipher
	load := func() error {
		if ring != nil {
			return nil
		}
		if service.loadCipher != nil {
			loaded, loadErr := service.loadCipher()
			if loadErr == nil && loaded != nil {
				ring = loaded
				return nil
			}
		}
		return secret.ErrInvalidKeyring
	}
	for slot, replacement := range changes {
		if !slots[slot] {
			if _, exists := stored[slot]; replacement != nil || !exists {
				return values, nil, domain.ErrApplicationConfigurationInvalid
			}
		}
		if replacement != nil {
			if len(replacement) == 0 || len(replacement) > secret.MaxCredentialBytes {
				return values, nil, domain.ErrApplicationConfigurationInvalid
			}
			values.Credentials[slot] = bytes.Clone(replacement)
		}
	}
	for slot, credential := range stored {
		if _, touched := changes[slot]; touched {
			continue
		}
		if !slots[slot] {
			return values, nil, domain.ErrApplicationConfigurationInvalid
		}
		if loadErr := load(); loadErr != nil {
			return values, nil, loadErr
		}
		plaintext, openErr := ring.Decrypt(groupID, slot, credential.Envelope)
		if openErr != nil {
			return values, nil, openErr
		}
		values.Credentials[slot] = plaintext
	}
	if service.validate(values) != nil {
		return values, nil, domain.ErrApplicationConfigurationInvalid
	}
	if len(changes) == 0 {
		return values, nil, nil
	}
	envelopes = make(map[string]*domain.EncryptedApplicationCredential, len(changes))
	for slot, replacement := range changes {
		if replacement == nil {
			envelopes[slot] = nil
			continue
		}
		if loadErr := load(); loadErr != nil {
			return values, nil, loadErr
		}
		envelope, sealErr := ring.Encrypt(groupID, slot, values.Credentials[slot])
		if sealErr != nil {
			return values, nil, sealErr
		}
		envelopes[slot] = &envelope
	}
	return values, envelopes, nil
}

func clearApplicationCredentials(credentials map[string][]byte) {
	for _, plaintext := range credentials {
		clear(plaintext)
	}
}

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

const (
	authProviderCatalogLockClass  = 0x434f5954
	authProviderCatalogLockObject = 3
)

type AuthProviderCatalogRepository struct {
	*ApplicationConfigurationRepository[domain.AuthProviderCatalog]
	users *UserRepository
}

func NewAuthProviderCatalogRepository(db *sql.DB, users *UserRepository) *AuthProviderCatalogRepository {
	return &AuthProviderCatalogRepository{
		ApplicationConfigurationRepository: &ApplicationConfigurationRepository[domain.AuthProviderCatalog]{db: db, groupKey: domain.AuthProviderCatalogKey},
		users:                              users,
	}
}

// Catalog lock precedes the configuration group, human-admin set, principal, and profile locks.
func lockAuthProviderCatalog(ctx context.Context, tx *sql.Tx, shared bool) error {
	query := `SELECT pg_advisory_xact_lock($1::int, $2::int)`
	if shared {
		query = `SELECT pg_advisory_xact_lock_shared($1::int, $2::int)`
	}
	_, err := tx.ExecContext(ctx, query, authProviderCatalogLockClass, authProviderCatalogLockObject)
	return err
}

func (repo *AuthProviderCatalogRepository) PublishAsAdministrator(ctx context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog],
	pins []domain.OIDCRegistrationPin, guard domain.AuthProviderPublicationGuard) (int64, error) {
	return repo.publish(ctx, prepared, pins, &guard)
}

func (repo *AuthProviderCatalogRepository) publish(ctx context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog],
	pins []domain.OIDCRegistrationPin, guard *domain.AuthProviderPublicationGuard) (int64, error) {
	if guard == nil {
		actor, _ := domain.AuditActorFromContext(ctx)
		_, managed := domain.NativeAuthLifecycleFromContext(ctx)
		if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); managed || recovery || actor.Origin == domain.AuditOriginLocalRecovery {
			return 0, domain.ErrApplicationConfigurationConflict
		}
	}
	if !prepared.Ownership.Valid() || (prepared.Snapshot.Revision == 0) != (prepared.InitialGroupID != uuid.Nil) ||
		prepared.HistoricalRevision < 0 || (prepared.HistoricalRevision > 0 && (prepared.HistoricalRevision >= prepared.Snapshot.Revision || prepared.Ownership != prepared.Snapshot.Ownership)) {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	var settings string
	if prepared.Ownership.Owner == domain.ApplicationConfigurationApplication {
		if !validCatalogPublication(prepared, pins) {
			return 0, domain.ErrApplicationConfigurationInvalid
		}
		encoded, err := json.Marshal(prepared.Snapshot.Settings)
		if err != nil {
			return 0, domain.ErrApplicationConfigurationInvalid
		}
		settings = string(encoded)
	} else if prepared.Snapshot.Revision == 0 || prepared.HistoricalRevision != 0 || len(pins) != 0 || len(prepared.Credentials) != 0 {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	return repo.guardedMutation(ctx, prepared.Snapshot.Revision, prepared.InitialGroupID, prepared.Ownership,
		settings, prepared.HistoricalRevision, prepared.Credentials, prepared.PreparedAt,
		func(tx *sql.Tx) error {
			if guard == nil {
				return nativeCatalogFenceError(fenceLegacyNativeAuth(ctx, tx, false))
			}
			return lockNativeAuthProviderCatalog(ctx, tx, guard.Policy, false)
		},
		func(tx *sql.Tx, groupID uuid.UUID, current int64) error {
			var previous domain.AuthProviderCatalog
			if current != 0 {
				snapshot, err := repo.get(ctx, tx, guard != nil && guard.Verification == nil)
				if err != nil {
					return err
				}
				if snapshot.GroupID != prepared.Snapshot.GroupID || snapshot.Ownership != prepared.Snapshot.Ownership || len(snapshot.Credentials) != len(prepared.Snapshot.Credentials) {
					return domain.ErrApplicationConfigurationConflict
				}
				for slot, stored := range snapshot.Credentials {
					if prepared.Snapshot.Credentials[slot].StorageGeneration != stored.StorageGeneration {
						return domain.ErrApplicationConfigurationConflict
					}
				}
				previous = snapshot.Settings
			} else if groupID != prepared.Snapshot.GroupID {
				return domain.ErrApplicationConfigurationConflict
			}
			if prepared.HistoricalRevision > 0 {
				var matches bool
				if err := tx.QueryRowContext(ctx, `SELECT settings = $3::jsonb FROM application_config_revisions WHERE group_id=$1 AND revision=$2`,
					groupID, prepared.HistoricalRevision, settings).Scan(&matches); err != nil || !matches {
					return domain.ErrApplicationConfigurationInvalid
				}
			}
			if err := lockHumanAdministratorSet(ctx, tx); err != nil {
				return err
			}
			if guard != nil {
				if guardErr := checkAuthProviderPublicationGuard(ctx, tx, previous, prepared, *guard); guardErr != nil {
					return guardErr
				}
			}
			for _, pin := range pins {
				if err := pinOIDCRegistration(ctx, tx, pin); err != nil {
					if guard != nil && errors.Is(err, repository.ErrOIDCRegistrationConflict) {
						return domain.ErrApplicationConfigurationConflict
					}
					return err
				}
			}
			if guard != nil && !guard.Policy.Application {
				return approveAuthProviderRecoveryTarget(ctx, tx, pins, *guard.Verification.Spec.RecoveryTarget, prepared.PreparedAt)
			}
			return nil
		})
}

func approveAuthProviderRecoveryTarget(ctx context.Context, tx *sql.Tx, pins []domain.OIDCRegistrationPin, target domain.AuthProviderRecoveryTarget, now time.Time) error {
	for _, pin := range pins {
		if pin.RegistrationID != target.RegistrationID || !pin.AcceptsExactSubject(target.Issuer, target.Subject) {
			continue
		}
		_, bound, err := readAuthProviderTarget(ctx, tx, target, true)
		if err != nil || bound {
			return err
		}
		actor, _ := domain.AuditActorFromContext(ctx)
		approval := domain.OIDCApproval{RegistrationID: pin.RegistrationID, Tenant: pin.Tenant, Method: "exact_subject", Issuer: target.Issuer, Subject: target.Subject}
		return setOIDCApproval(ctx, tx, target.ID, &approval, actor, now)
	}
	return domain.ErrApplicationConfigurationConflict
}

func validCatalogPublication(prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog], pins []domain.OIDCRegistrationPin) bool {
	providers := prepared.Snapshot.Settings.Providers
	slots, err := prepared.Snapshot.Settings.CredentialSlots()
	if err != nil || len(pins) != len(providers) {
		return false
	}
	for index, provider := range providers {
		issuer := strings.TrimSpace(provider.Issuer)
		domainName := strings.ToLower(strings.TrimSpace(provider.GoogleHostedDomain))
		switch provider.Kind {
		case "github":
			if issuer != "" || domainName != "" || provider.DirectoryTenantID != "" {
				return false
			}
			issuer = "urn:coyote:identity:github.com"
		case "oidc", "":
			if issuer == "" || issuer == "urn:coyote:identity:github.com" {
				return false
			}
		default:
			return false
		}
		tenant := issuer
		if domainName != "" {
			tenant = domainName
		}
		if provider.DirectoryTenantID != "" {
			tenant = provider.DirectoryTenantID
		}
		if pins[index] != (domain.OIDCRegistrationPin{
			OIDCAuthority: domain.OIDCAuthority{RegistrationID: provider.ID, Tenant: tenant},
			Issuer:        issuer, HostedDomain: domainName, DirectoryTenant: provider.DirectoryTenantID,
		}) {
			return false
		}
	}
	for slot := range slots {
		if envelope, changed := prepared.Credentials[slot]; changed {
			if envelope == nil {
				return false
			}
		} else if _, exists := prepared.Snapshot.Credentials[slot]; !exists {
			return false
		}
	}
	for slot, envelope := range prepared.Credentials {
		if !slots[slot] {
			if _, exists := prepared.Snapshot.Credentials[slot]; !exists || envelope != nil {
				return false
			}
		}
	}
	for slot := range prepared.Snapshot.Credentials {
		if _, removed := prepared.Credentials[slot]; !slots[slot] && !removed {
			return false
		}
	}
	return true
}

func (repo *AuthProviderCatalogRepository) Admit(ctx context.Context, policy domain.AuthProviderRevisionPolicy, evidence domain.AuthProviderAdmission, now time.Time) (domain.User, error) {
	if !policy.Application {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.User, error) {
		application, err := repo.fence(ctx, tx, policy, evidence.Revision)
		if err != nil {
			return domain.User{}, err
		}
		if !application {
			return domain.User{}, repository.ErrInvalidHumanIdentity
		}
		return repo.users.resolveOIDC(ctx, tx, evidence.Issuer, evidence.Subject, evidence.Email, evidence.DisplayName, now, evidence.OIDC)
	})
}

func (repo *AuthProviderCatalogRepository) SetCatalogApproval(ctx context.Context, policy domain.AuthProviderRevisionPolicy, revision [32]byte,
	id string, approval domain.OIDCApproval, actor domain.AuditActor, now time.Time) error {
	_, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (struct{}, error) {
		application, fenceErr := repo.fence(ctx, tx, policy, revision)
		if errors.Is(fenceErr, domain.ErrApplicationConfigurationConflict) {
			return struct{}{}, repository.ErrOIDCApprovalConflict
		}
		if fenceErr != nil {
			return struct{}{}, fenceErr
		}
		if !application {
			return struct{}{}, repository.ErrOIDCApprovalConflict
		}
		if guardErr := rejectDesignatedLocalPrincipal(ctx, tx, id); guardErr != nil {
			return struct{}{}, guardErr
		}
		return struct{}{}, setOIDCApproval(ctx, tx, id, &approval, actor, now)
	})
	return err
}

func (repo *AuthProviderCatalogRepository) fence(ctx context.Context, tx *sql.Tx, policy domain.AuthProviderRevisionPolicy, expected [32]byte) (bool, error) {
	if lockErr := lockNativeAuthProviderCatalog(ctx, tx, policy, true); lockErr != nil {
		return false, lockErr
	}
	var metadata domain.ApplicationConfigurationSnapshot[domain.AuthProviderCatalog]
	if policy.Application {
		observed, readErr := repo.getMetadata(ctx, tx)
		if readErr != nil && !errors.Is(readErr, domain.ErrApplicationConfigurationNotFound) {
			return false, readErr
		}
		metadata = observed
	}
	revision, err := policy.Token(metadata.GroupID, metadata.Revision, metadata.Ownership)
	if err != nil || revision != expected {
		return false, domain.ErrApplicationConfigurationConflict
	}
	return policy.Application && metadata.Ownership.Owner == domain.ApplicationConfigurationApplication && metadata.Ownership.ActivationEpoch == policy.Epoch, nil
}

func lockNativeAuthProviderCatalog(ctx context.Context, tx *sql.Tx, policy domain.AuthProviderRevisionPolicy, shared bool) error {
	lifecycle, managed := domain.NativeAuthLifecycleFromContext(ctx)
	if !managed {
		return nativeCatalogFenceError(fenceLegacyNativeAuth(ctx, tx, shared))
	}
	if lifecycle.Policy.Epoch != policy.Epoch {
		return domain.ErrApplicationConfigurationConflict
	}
	intent := domain.InstallationIntentNormal
	if !policy.Application {
		intent = domain.InstallationIntentRecovery
	}
	return nativeCatalogFenceError(fenceNativeAuth(ctx, tx, intent, shared))
}

func nativeCatalogFenceError(err error) error {
	if errors.Is(err, ErrInstallationConflict) {
		return domain.ErrApplicationConfigurationConflict
	}
	return err
}

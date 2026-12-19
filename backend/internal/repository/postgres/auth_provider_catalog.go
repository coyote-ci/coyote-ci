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

// Publish commits inputs prepared by the auth provider catalog service. Callers must
// use that service for structural validation, discovery, and credential preparation.
func (repo *AuthProviderCatalogRepository) Publish(ctx context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog], pins []domain.OIDCRegistrationPin) (int64, error) {
	return repo.publish(ctx, prepared, pins, nil)
}

func (repo *AuthProviderCatalogRepository) PublishAsAdministrator(ctx context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog],
	pins []domain.OIDCRegistrationPin, guard domain.AuthProviderPublicationGuard) (int64, error) {
	return repo.publish(ctx, prepared, pins, &guard)
}

func (repo *AuthProviderCatalogRepository) publish(ctx context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog],
	pins []domain.OIDCRegistrationPin, guard *domain.AuthProviderPublicationGuard) (int64, error) {
	if guard == nil {
		actor, _ := domain.AuditActorFromContext(ctx)
		if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); recovery || actor.Origin == domain.AuditOriginLocalRecovery {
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
		func(tx *sql.Tx) error { return lockAuthProviderCatalog(ctx, tx, false) },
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
			if guard == nil || !guard.Policy.Cutover {
				var id string
				if err := tx.QueryRowContext(ctx, `SELECT user_id FROM auth_provider_recovery WHERE singleton`).Scan(&id); err != nil {
					return domain.ErrApplicationConfigurationInvalid
				}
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
			if guard != nil && guard.Policy.Cutover && !guard.Policy.Application {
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

func (repo *AuthProviderCatalogRepository) DesignateRecovery(ctx context.Context, userID string, pin domain.OIDCRegistrationPin) error {
	_, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (struct{}, error) {
		if lockErr := lockAuthProviderCatalog(ctx, tx, false); lockErr != nil {
			return struct{}{}, lockErr
		}
		if lockErr := lockHumanAdministratorSet(ctx, tx); lockErr != nil {
			return struct{}{}, lockErr
		}
		principal, lockErr := lockHumanPrincipal(ctx, tx, userID)
		if lockErr != nil || !principal.isActiveAdministrator() {
			return struct{}{}, domain.ErrApplicationConfigurationInvalid
		}
		var issuer, subject string
		if readErr := tx.QueryRowContext(ctx, `SELECT COALESCE(oidc_issuer, ''), COALESCE(oidc_subject, '') FROM users WHERE id=$1 FOR UPDATE`, userID).Scan(&issuer, &subject); readErr != nil || subject == "" ||
			(issuer != pin.Issuer && (pin.Issuer != "https://accounts.google.com" || issuer != "accounts.google.com")) {
			return struct{}{}, domain.ErrApplicationConfigurationInvalid
		}
		if pinErr := pinOIDCRegistration(ctx, tx, pin); pinErr != nil {
			return struct{}{}, pinErr
		}
		result, writeErr := tx.ExecContext(ctx, `INSERT INTO auth_provider_recovery (user_id, registration_id, registration_issuer, binding_issuer, binding_subject)
			VALUES ($1,$2,$3,$4,$5) ON CONFLICT (singleton) DO NOTHING`, userID, pin.RegistrationID, pin.Issuer, issuer, subject)
		if writeErr != nil {
			return struct{}{}, writeErr
		}
		inserted, countErr := result.RowsAffected()
		if countErr != nil {
			return struct{}{}, countErr
		}
		if inserted == 0 {
			var matches bool
			if readErr := tx.QueryRowContext(ctx, `SELECT user_id=$1 AND registration_id=$2 AND registration_issuer=$3 AND binding_issuer=$4 AND binding_subject=$5 FROM auth_provider_recovery WHERE singleton`,
				userID, pin.RegistrationID, pin.Issuer, issuer, subject).Scan(&matches); readErr != nil || !matches {
				return struct{}{}, domain.ErrApplicationConfigurationInvalid
			}
			return struct{}{}, nil
		}
		actor := domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: uuid.NewString()}
		return struct{}{}, appendAuditEvent(ctx, tx, domain.NewAuditEvent(actor, domain.PrincipalAuditTarget(userID), domain.AuditHumanRecoveryDesignate, time.Now()))
	})
	return safeApplicationConfigurationError(err)
}

func (repo *AuthProviderCatalogRepository) Admit(ctx context.Context, policy domain.AuthProviderRevisionPolicy, evidence domain.AuthProviderAdmission, now time.Time) (domain.User, error) {
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.User, error) {
		application, err := repo.fence(ctx, tx, policy, evidence.Revision)
		if err != nil {
			return domain.User{}, err
		}
		if !application {
			if policy.Cutover {
				return domain.User{}, repository.ErrInvalidHumanIdentity
			}
			if !evidence.OIDC.TenantVerified {
				return domain.User{}, repository.ErrInvalidHumanIdentity
			}
			var matches bool
			if readErr := tx.QueryRowContext(ctx, `SELECT recovery.binding_issuer=$1 AND recovery.binding_subject=$2 AND pin.id=$3 AND pin.tenant=$4
				FROM auth_provider_recovery recovery JOIN oidc_registrations pin
				ON pin.id=recovery.registration_id AND pin.issuer=recovery.registration_issuer WHERE recovery.singleton`,
				evidence.Issuer, evidence.Subject, evidence.OIDC.RegistrationID, evidence.OIDC.Tenant).Scan(&matches); readErr != nil || !matches {
				return domain.User{}, repository.ErrInvalidHumanIdentity
			}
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
		if policy.Cutover {
			if guardErr := rejectDesignatedLocalPrincipal(ctx, tx, id); guardErr != nil {
				return struct{}{}, guardErr
			}
		}
		return struct{}{}, setOIDCApproval(ctx, tx, id, &approval, actor, now)
	})
	return err
}

func (repo *AuthProviderCatalogRepository) fence(ctx context.Context, tx *sql.Tx, policy domain.AuthProviderRevisionPolicy, expected [32]byte) (bool, error) {
	if lockErr := lockAuthProviderCatalog(ctx, tx, true); lockErr != nil {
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

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

func (repo *InstallationBootstrapRepository) CompleteWizard(ctx context.Context, policy domain.InstallationLifecyclePolicy, session [32]byte,
	candidate domain.InstallationCompletionCandidate) error {
	actor := domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: uuid.NewString()}
	ctx = domain.WithAuditActor(ctx, actor)
	finished, _, err := repo.withLifecycleSlot(ctx, policy, true, false, func(tx *sql.Tx, slot bootstrapSlot, now time.Time) (time.Time, error) {
		if !slot.matchesSession(policy.Epoch, session, now) {
			return time.Time{}, domain.ErrInstallationWizardSession
		}
		if completeErr := repo.completeWizard(ctx, tx, policy.Epoch, session, candidate, actor, slot.sessionExpiresAt.Time, now); completeErr != nil {
			return time.Time{}, completeErr
		}
		return now, nil
	})
	if err == nil && finished.IsZero() {
		return domain.ErrInstallationWizardSession
	}
	return err
}

func (repo *InstallationBootstrapRepository) completeWizard(ctx context.Context, tx *sql.Tx, epoch int64, session [32]byte,
	candidate domain.InstallationCompletionCandidate, actor domain.AuditActor, sessionExpiry, now time.Time) error {
	var encoded []byte
	if readErr := tx.QueryRowContext(ctx, `SELECT progress FROM installation_wizard WHERE epoch=$1`, epoch).Scan(&encoded); readErr != nil {
		if errors.Is(readErr, sql.ErrNoRows) {
			return domain.ErrApplicationConfigurationConflict
		}
		return readErr
	}
	var progress domain.InstallationWizardProgress
	if decodeErr := json.Unmarshal(encoded, &progress); decodeErr != nil {
		return decodeErr
	}
	proof := candidate.Proof
	if progress.Revision != candidate.Revision || progress.Draft == nil || progress.Draft.ID != candidate.DraftID ||
		progress.StorageFingerprint == "" || progress.StorageFingerprint != candidate.StorageFingerprint ||
		progress.StorageValidationAttempt == uuid.Nil || progress.StorageValidationAttempt != candidate.StorageAttempt ||
		progress.Verification == nil || progress.Verification.Session != session || progress.Verification.Proof == nil ||
		!progress.Verification.Proof.ExpiresAt.Equal(proof.ExpiresAt) || progress.Verification.Proof.Endpoints != proof.Endpoints ||
		progress.Verification.Proof.Pin != proof.Pin || progress.Verification.Proof.Issuer != proof.Issuer || progress.Verification.Proof.Subject != proof.Subject ||
		!now.Before(proof.ExpiresAt) || !proof.Pin.AcceptsExactSubject(proof.Issuer, proof.Subject) {
		return domain.ErrApplicationConfigurationConflict
	}
	settings, encodeErr := json.Marshal(progress.Draft.Settings)
	if encodeErr != nil {
		return encodeErr
	}
	configuration := NewAuthProviderCatalogRepository(repo.db, nil).ApplicationConfigurationRepository
	ownership := domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationApplication, ActivationEpoch: epoch}
	credentials := map[string]*domain.EncryptedApplicationCredential{domain.AuthProviderCredentialSlot(proof.Pin.RegistrationID): &candidate.Credential}
	_, writeErr := configuration.writeRevision(ctx, tx, 0, candidate.DraftID, ownership, string(settings), 0, credentials, now, nil,
		func(tx *sql.Tx, _ uuid.UUID, _ int64) error {
			if adminLockErr := lockHumanAdministratorSet(ctx, tx); adminLockErr != nil {
				return adminLockErr
			}
			var existing bool
			if readErr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM principals p WHERE p.kind='human' AND NOT EXISTS
				(SELECT FROM local_auth_recovery r WHERE r.user_id=p.id)) OR EXISTS (SELECT FROM oidc_registrations)`).Scan(&existing); readErr != nil {
				return readErr
			}
			if existing {
				return domain.ErrApplicationConfigurationConflict
			}
			return pinOIDCRegistration(ctx, tx, proof.Pin)
		})
	if writeErr != nil {
		return writeErr
	}
	user := candidate.Administrator
	user.GlobalRole, user.CreatedAt, user.UpdatedAt = domain.GlobalRoleAdmin, now, now
	if insertErr := insertHumanProfile(ctx, tx, user, proof.Issuer, proof.Subject); insertErr != nil {
		if errors.Is(insertErr, repository.ErrUserEmailConflict) {
			return domain.ErrApplicationConfigurationConflict
		}
		return insertErr
	}
	if auditErr := appendHumanAdministratorAudit(ctx, tx, actor, user.ID, domain.AuditHumanUserProvision); auditErr != nil {
		return auditErr
	}
	if _, writeErr = tx.ExecContext(ctx, `UPDATE installation_bootstrap SET epoch=NULL, session_digest=NULL, session_expires_at=NULL WHERE singleton`); writeErr != nil {
		return writeErr
	}
	if _, writeErr = tx.ExecContext(ctx, `DELETE FROM installation_wizard WHERE epoch=$1`, epoch); writeErr != nil {
		return writeErr
	}
	if clockErr := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); clockErr != nil {
		return clockErr
	}
	if !now.Before(sessionExpiry) {
		return domain.ErrInstallationWizardSession
	}
	if !now.Before(proof.ExpiresAt) {
		return domain.ErrApplicationConfigurationConflict
	}
	if _, writeErr = tx.ExecContext(ctx, `UPDATE installation_lifecycle SET completed_at=$1 WHERE singleton`, now); writeErr != nil {
		return writeErr
	}
	return auditBootstrap(ctx, tx, epoch, actor, domain.AuditInstallationComplete, now)
}

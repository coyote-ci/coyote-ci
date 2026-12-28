package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

func verificationLifecycle(ctx context.Context, actor *domain.AuthProviderAdministrator) (json.RawMessage, domain.InstallationIntent, error) {
	lifecycle, managed := domain.NativeAuthLifecycleFromContext(ctx)
	if !managed {
		return nil, "", nil
	}
	intent := lifecycle.Policy.Intent
	if !lifecycle.Allows(intent) {
		return nil, "", domain.ErrApplicationConfigurationConflict
	}
	credentialClass := "oidc"
	if intent == domain.InstallationIntentRecovery {
		credentialClass = "local_recovery"
	}
	if actor != nil {
		identity, recovery := domain.LocalRecoveryIdentityFromContext(ctx)
		if (intent == domain.InstallationIntentRecovery) != recovery ||
			(recovery && (actor.RecoveryGeneration <= 0 || identity.CredentialGeneration != actor.RecoveryGeneration ||
				identity.AuthGeneration != actor.Generation || identity.UserID != actor.ID)) || (!recovery && actor.RecoveryGeneration != 0) {
			return nil, "", domain.ErrApplicationConfigurationConflict
		}
	}
	stamp, err := json.Marshal(struct {
		Version int
		Mode    domain.InstallationLifecycleMode
		Epoch   int64
		Intent  domain.InstallationIntent
		Class   string
	}{1, lifecycle.Policy.Mode, lifecycle.Policy.Epoch, intent, credentialClass})
	return stamp, intent, err
}

func verificationMutationError(err error) error {
	if errors.Is(err, ErrInstallationConflict) {
		return domain.ErrApplicationConfigurationConflict
	}
	return safeApplicationConfigurationError(err)
}

func (repo *AuthProviderCatalogRepository) CreateVerification(ctx context.Context, verification domain.AuthProviderVerification) error {
	stamp, intent, err := verificationLifecycle(ctx, &verification.Administrator)
	if err != nil {
		return err
	}
	verification.Spec.Lifecycle = stamp
	spec, err := json.Marshal(verification.Spec)
	if err != nil {
		return domain.ErrApplicationConfigurationInvalid
	}
	replacements, err := json.Marshal(verification.Replacements)
	if err != nil {
		return domain.ErrApplicationConfigurationInvalid
	}
	_, err = auditTransaction(ctx, repo.db, func(tx *sql.Tx) (struct{}, error) {
		if fenceErr := fenceNativeAuth(ctx, tx, intent, true); fenceErr != nil {
			return struct{}{}, fenceErr
		}
		if verification.Administrator.RecoveryGeneration > 0 {
			if lockErr := lockHumanAdministratorSet(ctx, tx); lockErr != nil {
				return struct{}{}, lockErr
			}
			if verifyErr := checkRecoveryVerification(ctx, tx, verification); verifyErr != nil {
				return struct{}{}, verifyErr
			}
		} else if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); recovery || verification.Spec.RecoveryTarget != nil || verification.Spec.RecoveryGeneration != 0 {
			return struct{}{}, domain.ErrApplicationConfigurationConflict
		}
		principal, lockErr := lockHumanPrincipal(ctx, tx, verification.Administrator.ID)
		if errors.Is(lockErr, repository.ErrUserNotFound) || (lockErr == nil && !principal.isActiveAdministrator()) {
			return struct{}{}, domain.ErrApplicationConfigurationConflict
		}
		if lockErr != nil {
			return struct{}{}, lockErr
		}
		var actorID string
		if generationErr := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=$1 AND auth_generation=$2 FOR UPDATE`,
			verification.Administrator.ID, verification.Administrator.Generation).Scan(&actorID); generationErr != nil {
			if errors.Is(generationErr, sql.ErrNoRows) {
				return struct{}{}, domain.ErrApplicationConfigurationConflict
			}
			return struct{}{}, generationErr
		}
		result, writeErr := tx.ExecContext(ctx, `INSERT INTO auth_provider_verifications
			(id, administrator_id, auth_generation, expected_revision, effective_revision, operation, replacements)
			SELECT $1,$2,$3,$4,$5,$6,$7 WHERE (SELECT count(*) FROM auth_provider_verifications
			WHERE administrator_id=$2 AND auth_generation=$3 AND expires_at > clock_timestamp()) < 8`,
			verification.ID, actorID, verification.Administrator.Generation, verification.ExpectedRevision,
			verification.EffectiveRevision[:], string(spec), string(replacements))
		if writeErr != nil {
			return struct{}{}, writeErr
		}
		return struct{}{}, verificationWriteResult(result)
	})
	return verificationMutationError(err)
}

func (repo *AuthProviderCatalogRepository) GetVerification(ctx context.Context, id uuid.UUID, actor domain.AuthProviderAdministrator) (domain.AuthProviderVerification, error) {
	return readAuthProviderVerification(ctx, repo.db, id, actor, false)
}

type authProviderVerificationQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readAuthProviderVerification(ctx context.Context, db authProviderVerificationQueryer, id uuid.UUID, actor domain.AuthProviderAdministrator, lock bool) (domain.AuthProviderVerification, error) {
	stamp, _, err := verificationLifecycle(ctx, &actor)
	if err != nil {
		return domain.AuthProviderVerification{}, err
	}
	verification := domain.AuthProviderVerification{ID: id, Administrator: actor}
	var revision, spec, replacements, results []byte
	query := `SELECT expected_revision, effective_revision, operation, replacements, results, expires_at, clock_timestamp()
		FROM auth_provider_verifications WHERE id=$1 AND administrator_id=$2 AND auth_generation=$3
		AND operation->'Lifecycle' IS NOT DISTINCT FROM $4::jsonb`
	if lock {
		query += ` FOR UPDATE`
	}
	err = db.QueryRowContext(ctx, query, id, actor.ID, actor.Generation, stamp).Scan(&verification.ExpectedRevision, &revision, &spec,
		&replacements, &results, &verification.ExpiresAt, &verification.ObservedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AuthProviderVerification{}, domain.ErrApplicationConfigurationNotFound
	}
	if err != nil || len(revision) != 32 || json.Unmarshal(spec, &verification.Spec) != nil ||
		json.Unmarshal(replacements, &verification.Replacements) != nil || json.Unmarshal(results, &verification.Results) != nil {
		return domain.AuthProviderVerification{}, domain.ErrApplicationConfigurationPersistence
	}
	if verification.Spec.RecoveryGeneration != actor.RecoveryGeneration || (verification.Spec.RecoveryTarget != nil) != (actor.RecoveryGeneration > 0) {
		return domain.AuthProviderVerification{}, domain.ErrApplicationConfigurationNotFound
	}
	copy(verification.EffectiveRevision[:], revision)
	return verification, nil
}

func (repo *AuthProviderCatalogRepository) CreateVerificationAttempt(ctx context.Context, id uuid.UUID, actor domain.AuthProviderAdministrator, attempt domain.AuthProviderVerificationAttempt) error {
	stamp, intent, err := verificationLifecycle(ctx, &actor)
	if err != nil {
		return err
	}
	key := attempt.Correlation
	result, err := nativeAuthWrite(ctx, repo.db, intent, func(query nativeAuthWriter) (sql.Result, error) {
		return query.ExecContext(ctx, `INSERT INTO oidc_login_requests
		(state_digest,browser_digest,verification_id,candidate_registration_id,callback_uri,revision,nonce,pkce_verifier,candidate_endpoints,expires_at)
		SELECT $1,$2,id,$3,$4,$5,$6,$7,$8,LEAST(expires_at,clock_timestamp() + INTERVAL '10 minutes')
		FROM auth_provider_verifications WHERE id=$9 AND administrator_id=$10 AND auth_generation=$11
		AND effective_revision=$5 AND expires_at > clock_timestamp() AND operation->'Callbacks'->>$3=$4
		AND COALESCE((operation->>'RecoveryGeneration')::bigint,0)=$12
		AND operation->'Lifecycle' IS NOT DISTINCT FROM $13::jsonb
		ON CONFLICT (verification_id,candidate_registration_id) WHERE verification_id IS NOT NULL DO UPDATE SET
		state_digest=EXCLUDED.state_digest,browser_digest=EXCLUDED.browser_digest,nonce=EXCLUDED.nonce,
		pkce_verifier=EXCLUDED.pkce_verifier,candidate_endpoints=EXCLUDED.candidate_endpoints,expires_at=EXCLUDED.expires_at`,
			key.StateDigest[:], key.BrowserDigest[:], key.RegistrationID, key.CallbackURI, key.Revision[:],
			attempt.Secrets.Nonce, attempt.Secrets.Verifier, attempt.Endpoints[:], id, actor.ID, actor.Generation, actor.RecoveryGeneration, stamp)
	})
	if err != nil {
		return verificationMutationError(err)
	}
	return verificationWriteResult(result)
}

func (repo *AuthProviderCatalogRepository) CheckVerificationAttempt(ctx context.Context, id uuid.UUID, key domain.OIDCLoginCorrelation) error {
	stamp, _, err := verificationLifecycle(ctx, nil)
	if err != nil {
		return err
	}
	var found bool
	err = repo.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM oidc_login_requests attempt JOIN auth_provider_verifications op ON op.id=attempt.verification_id
		WHERE op.id=$1 AND attempt.state_digest=$2 AND attempt.browser_digest=$3
		AND attempt.candidate_registration_id=$4 AND attempt.callback_uri=$5 AND attempt.revision=op.effective_revision
		AND attempt.expires_at > clock_timestamp() AND op.expires_at > clock_timestamp()
		AND op.operation->'Lifecycle' IS NOT DISTINCT FROM $6::jsonb)`,
		id, key.StateDigest[:], key.BrowserDigest[:], key.RegistrationID, key.CallbackURI, stamp).Scan(&found)
	if err != nil {
		return safeApplicationConfigurationError(err)
	}
	if !found {
		return domain.ErrApplicationConfigurationConflict
	}
	return nil
}

func (repo *AuthProviderCatalogRepository) ClaimVerificationAttempt(ctx context.Context, id uuid.UUID, actor domain.AuthProviderAdministrator, key domain.OIDCLoginCorrelation) (domain.AuthProviderVerificationAttempt, error) {
	stamp, intent, err := verificationLifecycle(ctx, &actor)
	if err != nil {
		return domain.AuthProviderVerificationAttempt{}, err
	}
	return nativeAuthWrite(ctx, repo.db, intent, func(query nativeAuthWriter) (domain.AuthProviderVerificationAttempt, error) {
		attempt := domain.AuthProviderVerificationAttempt{Correlation: key, Lifecycle: stamp}
		var endpoints []byte
		readErr := query.QueryRowContext(ctx, `DELETE FROM oidc_login_requests attempt USING auth_provider_verifications op
		WHERE attempt.verification_id=op.id AND op.id=$1 AND op.administrator_id=$2 AND op.auth_generation=$3
		AND attempt.state_digest=$4 AND attempt.browser_digest=$5 AND attempt.candidate_registration_id=$6
		AND attempt.callback_uri=$7 AND attempt.revision=$8 AND op.effective_revision=$8
		AND COALESCE((op.operation->>'RecoveryGeneration')::bigint,0)=$9
		AND op.operation->'Lifecycle' IS NOT DISTINCT FROM $10::jsonb
		AND attempt.expires_at > clock_timestamp() AND op.expires_at > clock_timestamp()
		RETURNING attempt.nonce,attempt.pkce_verifier,attempt.candidate_endpoints,attempt.expires_at`, id, actor.ID, actor.Generation,
			key.StateDigest[:], key.BrowserDigest[:], key.RegistrationID, key.CallbackURI, key.Revision[:], actor.RecoveryGeneration, stamp).
			Scan(&attempt.Secrets.Nonce, &attempt.Secrets.Verifier, &endpoints, &attempt.ExpiresAt)
		if errors.Is(readErr, sql.ErrNoRows) {
			return domain.AuthProviderVerificationAttempt{}, domain.ErrApplicationConfigurationConflict
		}
		if readErr != nil || len(endpoints) != 32 {
			return domain.AuthProviderVerificationAttempt{}, domain.ErrApplicationConfigurationPersistence
		}
		copy(attempt.Endpoints[:], endpoints)
		return attempt, nil
	})
}

func (repo *AuthProviderCatalogRepository) RecordVerificationResult(ctx context.Context, id uuid.UUID, actor domain.AuthProviderAdministrator, attempt domain.AuthProviderVerificationAttempt, success, matched bool) error {
	stamp, intent, err := verificationLifecycle(ctx, &actor)
	if err != nil {
		return err
	}
	if !bytes.Equal(attempt.Lifecycle, stamp) {
		return domain.ErrApplicationConfigurationConflict
	}
	result, err := nativeAuthWrite(ctx, repo.db, intent, func(query nativeAuthWriter) (sql.Result, error) {
		return query.ExecContext(ctx, `UPDATE auth_provider_verifications SET results=CASE
		WHEN (results->$4->>'expires_at')::timestamptz > clock_timestamp()
			AND NOT (results->$4->>'failed')::boolean
			AND results->$4->>'endpoints' <> ''
			AND (NOT $6::boolean OR ((results->$4->>'admin_match')::boolean AND NOT $5::boolean)) THEN results
		ELSE jsonb_set(results, ARRAY[$4::text],
		jsonb_build_object('expires_at',LEAST(expires_at,clock_timestamp() + INTERVAL '5 minutes'), 'admin_match',$5::boolean,
			'failed',NOT $6::boolean,'endpoints',CASE WHEN $6 THEN $8::text ELSE '' END))
		END
		WHERE id=$1 AND administrator_id=$2 AND auth_generation=$3 AND expires_at > clock_timestamp()
		AND operation->'Callbacks' ? $4 AND $7 > clock_timestamp() AND COALESCE((operation->>'RecoveryGeneration')::bigint,0)=$9
		AND operation->'Lifecycle' IS NOT DISTINCT FROM $10::jsonb`,
			id, actor.ID, actor.Generation, attempt.Correlation.RegistrationID, matched, success, attempt.ExpiresAt, hex.EncodeToString(attempt.Endpoints[:]), actor.RecoveryGeneration, stamp)
	})
	if err != nil {
		return verificationMutationError(err)
	}
	return verificationWriteResult(result)
}

func (repo *AuthProviderCatalogRepository) VerificationAdministratorBinding(ctx context.Context, actor domain.AuthProviderAdministrator) (string, string, error) {
	var issuer, subject string
	err := repo.db.QueryRowContext(ctx, `SELECT COALESCE(oidc_issuer,''),COALESCE(oidc_subject,'') FROM users JOIN principals USING (id)
		WHERE id=$1 AND auth_generation=$2 AND kind='human' AND status='active' AND global_role='admin'`, actor.ID, actor.Generation).Scan(&issuer, &subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", domain.ErrApplicationConfigurationConflict
	}
	return issuer, subject, safeApplicationConfigurationError(err)
}

func (repo *AuthProviderCatalogRepository) VerificationTargetGeneration(ctx context.Context, target domain.AuthProviderRecoveryTarget) (int64, error) {
	generation, _, err := readAuthProviderTarget(ctx, repo.db, target, false)
	return generation, safeApplicationConfigurationError(err)
}

func readAuthProviderTarget(ctx context.Context, db authProviderVerificationQueryer, target domain.AuthProviderRecoveryTarget, lock bool) (int64, bool, error) {
	query := `SELECT u.auth_generation, NOT u.oidc_unbound FROM users u JOIN principals p ON p.id=u.id
		WHERE u.id=$1 AND p.kind='human' AND p.status='active' AND p.global_role='admin'
		AND (u.oidc_unbound OR (u.oidc_issuer=$2 AND u.oidc_subject=$3))
		AND NOT EXISTS (SELECT 1 FROM local_auth_recovery WHERE user_id=u.id)`
	if lock {
		query += ` FOR UPDATE OF p,u`
	}
	var generation int64
	var bound bool
	err := db.QueryRowContext(ctx, query, target.ID, target.Issuer, target.Subject).Scan(&generation, &bound)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, domain.ErrApplicationConfigurationConflict
	}
	return generation, bound, err
}

func checkRecoveryVerification(ctx context.Context, tx *sql.Tx, verification domain.AuthProviderVerification) error {
	actor, target := verification.Administrator, verification.Spec.RecoveryTarget
	identity, recovery := domain.LocalRecoveryIdentityFromContext(ctx)
	if !recovery || actor.ID != identity.UserID || actor.Generation != identity.AuthGeneration ||
		actor.RecoveryGeneration <= 0 || actor.RecoveryGeneration != identity.CredentialGeneration ||
		verification.Spec.RecoveryGeneration != actor.RecoveryGeneration || target == nil || target.ID == actor.ID ||
		target.Issuer == "" || target.Subject == "" || !verification.Spec.RequireAdminMatch || verification.Spec.Callbacks[target.RegistrationID] == "" {
		return domain.ErrApplicationConfigurationConflict
	}
	auditActor := domain.HumanAuditActor(actor.ID, domain.AuditOriginLocalRecovery, domain.AuditRequestID(ctx))
	if err := checkLocalRecoveryUserMutation(ctx, tx, &auditActor, target.ID); err != nil {
		if errors.Is(err, domain.ErrLocalRecoveryState) {
			return domain.ErrApplicationConfigurationConflict
		}
		return err
	}
	generation, _, err := readAuthProviderTarget(ctx, tx, *target, true)
	if err != nil {
		return err
	}
	if generation != target.Generation {
		return domain.ErrApplicationConfigurationConflict
	}
	return nil
}

func (repo *AuthProviderCatalogRepository) ProviderRevisionHistory(ctx context.Context, groupID uuid.UUID, before int64) ([]domain.AuthProviderHistoricalRevision, error) {
	rows, err := repo.db.QueryContext(ctx, `SELECT revision,created_at,settings FROM application_config_revisions
		WHERE group_id=$1 AND owner='application' AND revision < $2 ORDER BY revision DESC LIMIT 20`, groupID, before)
	if err != nil {
		return nil, safeApplicationConfigurationError(err)
	}
	defer func() { _ = rows.Close() }()
	history := make([]domain.AuthProviderHistoricalRevision, 0)
	for rows.Next() {
		var entry domain.AuthProviderHistoricalRevision
		var settings []byte
		if scanErr := rows.Scan(&entry.Revision, &entry.CreatedAt, &settings); scanErr != nil || json.Unmarshal(settings, &entry.Settings) != nil {
			return nil, domain.ErrApplicationConfigurationPersistence
		}
		history = append(history, entry)
	}
	return history, safeApplicationConfigurationError(rows.Err())
}

func consumeAuthProviderVerification(ctx context.Context, tx *sql.Tx, expected domain.AuthProviderVerification) error {
	stored, err := readAuthProviderVerification(ctx, tx, expected.ID, expected.Administrator, true)
	if errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
		return domain.ErrApplicationConfigurationConflict
	}
	if err != nil {
		return err
	}
	if stored.ExpectedRevision != expected.ExpectedRevision || stored.EffectiveRevision != expected.EffectiveRevision ||
		!reflect.DeepEqual(stored.Spec, expected.Spec) || !reflect.DeepEqual(stored.Replacements, expected.Replacements) {
		return domain.ErrApplicationConfigurationConflict
	}
	var now domain.AuthProviderVerification
	if clockErr := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now.ObservedAt); clockErr != nil {
		return clockErr
	}
	if !stored.VerifiedAt(now.ObservedAt) {
		return domain.ErrApplicationConfigurationConflict
	}
	for providerID := range stored.Spec.Callbacks {
		if stored.Results[providerID].Endpoints != expected.Results[providerID].Endpoints {
			return domain.ErrApplicationConfigurationConflict
		}
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM auth_provider_verifications WHERE id=$1 AND expires_at > clock_timestamp()`, stored.ID)
	if err != nil {
		return err
	}
	return verificationWriteResult(result)
}

func checkAuthProviderPublicationGuard(ctx context.Context, tx *sql.Tx, previous domain.AuthProviderCatalog, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog], guard domain.AuthProviderPublicationGuard) error {
	groupID := prepared.Snapshot.GroupID
	if prepared.Snapshot.Revision == 0 {
		groupID = uuid.Nil
	}
	revision, err := guard.Policy.Token(groupID, prepared.Snapshot.Revision, prepared.Snapshot.Ownership)
	recovery := !guard.Policy.Application
	if recovery {
		revision, err = guard.Policy.RecoveryToken(groupID, prepared.Snapshot.Revision, prepared.Snapshot.Ownership, prepared.Snapshot.Credentials)
	}
	if err != nil || revision != guard.Revision || prepared.Ownership.Owner != domain.ApplicationConfigurationApplication ||
		prepared.Ownership.ActivationEpoch != guard.Policy.Epoch {
		return domain.ErrApplicationConfigurationConflict
	}
	actor, _ := domain.AuditActorFromContext(ctx)
	_, recoverySession := domain.LocalRecoveryIdentityFromContext(ctx)
	if recovery {
		if guard.Verification == nil || actor.Origin != domain.AuditOriginLocalRecovery || actor.PrincipalID != guard.Administrator.ID {
			return domain.ErrApplicationConfigurationConflict
		}
		if verifyErr := checkRecoveryVerification(ctx, tx, *guard.Verification); verifyErr != nil {
			return verifyErr
		}
	} else if recoverySession || actor.Origin == domain.AuditOriginLocalRecovery || guard.Administrator.RecoveryGeneration != 0 {
		return domain.ErrApplicationConfigurationConflict
	}
	principal, err := lockHumanPrincipal(ctx, tx, guard.Administrator.ID)
	if errors.Is(err, repository.ErrUserNotFound) || (err == nil && !principal.isActiveAdministrator()) {
		return domain.ErrApplicationConfigurationConflict
	}
	if err != nil {
		return err
	}
	var generation int64
	if generationErr := tx.QueryRowContext(ctx, `SELECT auth_generation FROM users WHERE id=$1 FOR UPDATE`, guard.Administrator.ID).Scan(&generation); generationErr != nil {
		return generationErr
	}
	if generation != guard.Administrator.Generation {
		return domain.ErrApplicationConfigurationConflict
	}
	if guard.Verification == nil {
		if prepared.Snapshot.Ownership != prepared.Ownership || prepared.HistoricalRevision != 0 || !prooflessAuthProviderArrangement(previous, prepared) {
			return domain.ErrApplicationConfigurationConflict
		}
		return nil
	}
	verification := *guard.Verification
	if verification.Administrator != guard.Administrator || verification.EffectiveRevision != revision ||
		verification.ExpectedRevision != prepared.Snapshot.Revision || verification.Spec.HistoricalRevision != prepared.HistoricalRevision ||
		verification.Spec.Activate != (prepared.Snapshot.Ownership != prepared.Ownership) ||
		!reflect.DeepEqual(verification.Spec.Settings, prepared.Snapshot.Settings) {
		return domain.ErrApplicationConfigurationConflict
	}
	for slot, envelope := range prepared.Credentials {
		if _, staged := verification.Replacements[slot]; staged != (envelope != nil) {
			return domain.ErrApplicationConfigurationConflict
		}
	}
	for slot := range verification.Replacements {
		if prepared.Credentials[slot] == nil {
			return domain.ErrApplicationConfigurationConflict
		}
	}
	if recovery {
		for _, provider := range prepared.Snapshot.Settings.Providers {
			if verification.Spec.Callbacks[provider.ID] == "" || prepared.Credentials[domain.AuthProviderCredentialSlot(provider.ID)] == nil {
				return domain.ErrApplicationConfigurationConflict
			}
		}
	}
	return consumeAuthProviderVerification(ctx, tx, verification)
}

func prooflessAuthProviderArrangement(previous domain.AuthProviderCatalog, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog]) bool {
	providers := prepared.Snapshot.Settings.Providers
	if len(providers) > len(previous.Providers) || len(previous.Providers)-len(providers) > 1 {
		return false
	}
	for _, envelope := range prepared.Credentials {
		if envelope != nil {
			return false
		}
	}
	for _, provider := range providers {
		if !slices.ContainsFunc(previous.Providers, func(current domain.AuthProviderSettings) bool { return reflect.DeepEqual(current, provider) }) {
			return false
		}
	}
	return true
}

func verificationWriteResult(result sql.Result) error {
	count, err := result.RowsAffected()
	if err != nil {
		return domain.ErrApplicationConfigurationPersistence
	}
	if count != 1 {
		return domain.ErrApplicationConfigurationConflict
	}
	return nil
}

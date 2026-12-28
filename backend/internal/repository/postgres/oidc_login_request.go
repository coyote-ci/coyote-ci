package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type OIDCLoginRepository struct {
	db *sql.DB
}

func NewOIDCLoginRepository(db *sql.DB) *OIDCLoginRepository {
	return &OIDCLoginRepository{db: db}
}

func (r *OIDCLoginRepository) Create(ctx context.Context, key domain.OIDCLoginCorrelation, secrets domain.OIDCLoginSecrets) error {
	_, err := nativeAuthWrite(ctx, r.db, domain.InstallationIntentNormal, func(query nativeAuthWriter) (sql.Result, error) {
		return query.ExecContext(ctx, `INSERT INTO oidc_login_requests
		(state_digest, browser_digest, registration_id, callback_uri, revision, nonce, pkce_verifier, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,statement_timestamp() + $8::bigint * INTERVAL '1 second')`,
			key.StateDigest[:], key.BrowserDigest[:], key.RegistrationID, key.CallbackURI, key.Revision[:],
			secrets.Nonce, secrets.Verifier, int64(domain.OIDCLoginLifetime.Seconds()))
	})
	return err
}

func (r *OIDCLoginRepository) Consume(ctx context.Context, key domain.OIDCLoginCorrelation) (domain.OIDCLoginSecrets, bool, error) {
	secrets, err := nativeAuthWrite(ctx, r.db, domain.InstallationIntentNormal, func(query nativeAuthWriter) (domain.OIDCLoginSecrets, error) {
		var secrets domain.OIDCLoginSecrets
		readErr := query.QueryRowContext(ctx, `DELETE FROM oidc_login_requests
		WHERE state_digest=$1 AND browser_digest=$2 AND registration_id=$3 AND callback_uri=$4
		AND revision=$5 AND verification_id IS NULL AND expires_at > clock_timestamp() RETURNING nonce, pkce_verifier`,
			key.StateDigest[:], key.BrowserDigest[:], key.RegistrationID, key.CallbackURI, key.Revision[:]).Scan(&secrets.Nonce, &secrets.Verifier)
		return secrets, readErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.OIDCLoginSecrets{}, false, nil
	}
	return secrets, err == nil, err
}

func (r *OIDCLoginRepository) DeleteExpired(ctx context.Context) error {
	_, err := auditTransaction(ctx, r.db, func(tx *sql.Tx) (struct{}, error) {
		if _, deleteErr := tx.ExecContext(ctx, `DELETE FROM auth_provider_verifications op WHERE expires_at <= statement_timestamp()
			OR expected_revision < (SELECT active_revision FROM application_config_groups WHERE group_key=$1)
			OR NOT EXISTS (SELECT 1 FROM users JOIN principals USING (id) WHERE id=op.administrator_id AND auth_generation=op.auth_generation
				AND kind='human' AND status='active' AND global_role='admin')
			OR (operation ? 'RecoveryTarget' AND NOT EXISTS (
				SELECT 1 FROM users u JOIN principals p ON p.id=u.id
				WHERE u.id::text=op.operation#>>'{RecoveryTarget,ID}' AND u.auth_generation::text=op.operation#>>'{RecoveryTarget,Generation}'
				AND p.kind='human' AND p.status='active' AND p.global_role='admin'
				AND ((u.oidc_issuer IS NULL AND u.oidc_subject IS NULL) OR
					(u.oidc_issuer=op.operation#>>'{RecoveryTarget,Issuer}' AND u.oidc_subject=op.operation#>>'{RecoveryTarget,Subject}'))))`, domain.AuthProviderCatalogKey); deleteErr != nil {
			return struct{}{}, deleteErr
		}
		_, deleteErr := tx.ExecContext(ctx, `DELETE FROM oidc_login_requests WHERE expires_at <= statement_timestamp()`)
		return struct{}{}, deleteErr
	})
	return err
}

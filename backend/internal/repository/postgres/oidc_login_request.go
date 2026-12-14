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
	_, err := r.db.ExecContext(ctx, `INSERT INTO oidc_login_requests
		(state_digest, browser_digest, registration_id, callback_uri, revision, nonce, pkce_verifier, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,statement_timestamp() + $8::bigint * INTERVAL '1 second')`,
		key.StateDigest[:], key.BrowserDigest[:], key.RegistrationID, key.CallbackURI, key.Revision[:],
		secrets.Nonce, secrets.Verifier, int64(domain.OIDCLoginLifetime.Seconds()))
	return err
}

func (r *OIDCLoginRepository) Consume(ctx context.Context, key domain.OIDCLoginCorrelation) (domain.OIDCLoginSecrets, bool, error) {
	var secrets domain.OIDCLoginSecrets
	err := r.db.QueryRowContext(ctx, `DELETE FROM oidc_login_requests
		WHERE state_digest=$1 AND browser_digest=$2 AND registration_id=$3 AND callback_uri=$4
		AND revision=$5 AND expires_at > clock_timestamp() RETURNING nonce, pkce_verifier`,
		key.StateDigest[:], key.BrowserDigest[:], key.RegistrationID, key.CallbackURI, key.Revision[:]).Scan(&secrets.Nonce, &secrets.Verifier)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.OIDCLoginSecrets{}, false, nil
	}
	return secrets, err == nil, err
}

func (r *OIDCLoginRepository) DeleteExpired(ctx context.Context) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM oidc_login_requests WHERE expires_at <= statement_timestamp()`)
	return err
}

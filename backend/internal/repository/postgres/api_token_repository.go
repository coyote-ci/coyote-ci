package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type APITokenRepository struct {
	db *sql.DB
}

func NewAPITokenRepository(db *sql.DB) *APITokenRepository {
	return &APITokenRepository{db: db}
}

func (r *APITokenRepository) Create(ctx context.Context, token domain.APIToken) (domain.APIToken, error) {
	return serviceAccountTransaction(ctx, r.db, func(tx *sql.Tx) (domain.APIToken, error) {
		return insertAPIToken(ctx, tx, token)
	})
}

func (r *APITokenRepository) CreateAudited(ctx context.Context, token domain.APIToken, actor domain.AuditActor) (domain.APIToken, error) {
	return serviceAccountTransaction(ctx, r.db, func(tx *sql.Tx) (domain.APIToken, error) {
		if guardErr := rejectLocalRecoveryCredentialWrite(ctx, actor); guardErr != nil {
			return domain.APIToken{}, guardErr
		}
		if guardErr := rejectDesignatedLocalPrincipal(ctx, tx, actor.PrincipalID); guardErr != nil {
			return domain.APIToken{}, guardErr
		}
		created, createErr := insertAPIToken(ctx, tx, token)
		if createErr != nil {
			return domain.APIToken{}, createErr
		}
		event := domain.NewAuditEvent(actor, domain.CredentialAuditTarget(created.UserID, created.ID), domain.AuditHumanPATIssue, created.CreatedAt)
		event.Metadata = domain.HumanPATIssueAuditMetadata{Scopes: created.Scopes, ExpiresAt: created.ExpiresAt}
		return created, appendAuditEvent(ctx, tx, event)
	})
}

func insertAPIToken(ctx context.Context, tx *sql.Tx, token domain.APIToken) (domain.APIToken, error) {
	if guardErr := rejectLocalRecoveryCredentialWrite(ctx, domain.AuditActor{}); guardErr != nil {
		return domain.APIToken{}, guardErr
	}
	owner, lockErr := lockHumanPrincipal(ctx, tx, token.UserID)
	if lockErr != nil {
		return domain.APIToken{}, lockErr
	}
	if owner.status != domain.PrincipalStatusActive {
		return domain.APIToken{}, repository.ErrInactiveHumanIdentity
	}
	if guardErr := rejectDesignatedLocalPrincipal(ctx, tx, token.UserID); guardErr != nil {
		return domain.APIToken{}, guardErr
	}
	const query = `
		INSERT INTO api_tokens (id, user_id, name, scopes, token_hash, token_prefix, expires_at, last_used_at, revoked_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4::jsonb, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id, user_id, name, scopes, token_hash, token_prefix, expires_at, last_used_at, revoked_at, created_at, updated_at
	`
	scopesJSON, err := marshalAPITokenScopes(token.Scopes)
	if err != nil {
		return domain.APIToken{}, err
	}

	created, err := scanAPIToken(tx.QueryRowContext(ctx, query,
		token.ID,
		token.UserID,
		token.Name,
		string(scopesJSON),
		token.TokenHash,
		token.TokenPrefix,
		token.ExpiresAt,
		token.LastUsedAt,
		token.RevokedAt,
		token.CreatedAt,
		token.UpdatedAt,
	))
	if err != nil {
		return domain.APIToken{}, mapAPITokenWriteError(err)
	}
	return created, nil
}

func (r *APITokenRepository) ListByUserID(ctx context.Context, userID string) (tokens []domain.APIToken, err error) {
	const query = `
		SELECT id, user_id, name, scopes, token_hash, token_prefix, expires_at, last_used_at, revoked_at, created_at, updated_at
		FROM api_tokens
		WHERE user_id = $1
		ORDER BY created_at ASC, id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	tokens = make([]domain.APIToken, 0)
	for rows.Next() {
		token, scanErr := scanAPIToken(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tokens, nil
}

func (r *APITokenRepository) GetByHash(ctx context.Context, tokenHash string) (domain.APIToken, error) {
	const query = `
		SELECT id, user_id, name, scopes, token_hash, token_prefix, expires_at, last_used_at, revoked_at, created_at, updated_at
		FROM api_tokens
		WHERE token_hash = $1
	`

	token, err := scanAPIToken(r.db.QueryRowContext(ctx, query, tokenHash))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.APIToken{}, repository.ErrAPITokenNotFound
		}
		return domain.APIToken{}, err
	}
	return token, nil
}

func (r *APITokenRepository) GetByHashWithOwner(ctx context.Context, tokenHash string) (domain.APIToken, domain.User, error) {
	const query = `SELECT t.id, t.user_id, t.name, t.scopes, t.token_hash, t.token_prefix,
		t.expires_at, t.last_used_at, t.revoked_at, t.created_at, t.updated_at, ` + humanUserColumns + `
		FROM api_tokens t JOIN users u ON u.id = t.user_id LEFT JOIN principals p ON p.id = u.id
		WHERE t.token_hash = $1`
	var user domain.User
	var name sql.NullString
	token, err := scanAPIToken(r.db.QueryRowContext(ctx, query, tokenHash), &user.ID, &user.Email, &name, &user.CreatedAt, &user.UpdatedAt,
		&user.PrincipalID, &user.PrincipalKind, &user.GlobalRole, &user.PrincipalStatus, &user.AuthGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.APIToken{}, domain.User{}, repository.ErrAPITokenNotFound
	}
	if err != nil {
		return domain.APIToken{}, domain.User{}, err
	}
	if name.Valid {
		user.DisplayName = &name.String
	}
	return token, user, nil
}

func (r *APITokenRepository) RevokeByID(ctx context.Context, userID string, tokenID string, revokedAt time.Time) error {
	const query = `
		UPDATE api_tokens
		SET revoked_at = $3,
			updated_at = $3
		WHERE id = $1 AND user_id = $2
	`
	result, err := r.db.ExecContext(ctx, query, tokenID, userID, revokedAt)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return repository.ErrAPITokenNotFound
	}
	return nil
}

func (r *APITokenRepository) RevokeAudited(ctx context.Context, userID string, tokenID string, revokedAt time.Time, actor domain.AuditActor) error {
	_, err := serviceAccountTransaction(ctx, r.db, func(tx *sql.Tx) (bool, error) {
		const query = `UPDATE api_tokens SET revoked_at = $3, updated_at = $3
			WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL RETURNING user_id::text, id::text, revoked_at`
		var storedUserID, storedTokenID string
		var occurredAt time.Time
		updateErr := tx.QueryRowContext(ctx, query, tokenID, userID, revokedAt).Scan(&storedUserID, &storedTokenID, &occurredAt)
		if errors.Is(updateErr, sql.ErrNoRows) {
			var exists bool
			if lookupErr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM api_tokens WHERE id = $1 AND user_id = $2)`, tokenID, userID).Scan(&exists); lookupErr != nil {
				return false, lookupErr
			}
			if !exists {
				return false, repository.ErrAPITokenNotFound
			}
			return false, nil
		}
		if updateErr != nil {
			return false, updateErr
		}
		event := domain.NewAuditEvent(actor, domain.CredentialAuditTarget(storedUserID, storedTokenID), domain.AuditHumanPATRevoke, occurredAt)
		return true, appendAuditEvent(ctx, tx, event)
	})
	return err
}

func (r *APITokenRepository) TouchLastUsed(ctx context.Context, tokenID string, lastUsedAt time.Time) error {
	const query = `
		UPDATE api_tokens
		SET last_used_at = $2,
			updated_at = $2
		WHERE id = $1
	`
	result, err := r.db.ExecContext(ctx, query, tokenID, lastUsedAt)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return repository.ErrAPITokenNotFound
	}
	return nil
}

func scanAPIToken(scanner rowScanner, extra ...any) (domain.APIToken, error) {
	var token domain.APIToken
	var scopesJSON []byte
	var expiresAt sql.NullTime
	var lastUsedAt sql.NullTime
	var revokedAt sql.NullTime
	err := scanner.Scan(append([]any{
		&token.ID,
		&token.UserID,
		&token.Name,
		&scopesJSON,
		&token.TokenHash,
		&token.TokenPrefix,
		&expiresAt,
		&lastUsedAt,
		&revokedAt,
		&token.CreatedAt,
		&token.UpdatedAt,
	}, extra...)...)
	if err != nil {
		return domain.APIToken{}, err
	}
	scopes, err := unmarshalAPITokenScopes(scopesJSON)
	if err != nil {
		return domain.APIToken{}, err
	}
	token.Scopes = scopes
	if expiresAt.Valid {
		token.ExpiresAt = &expiresAt.Time
	}
	if lastUsedAt.Valid {
		token.LastUsedAt = &lastUsedAt.Time
	}
	if revokedAt.Valid {
		token.RevokedAt = &revokedAt.Time
	}
	return token, nil
}

func mapAPITokenWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "api_tokens_user_id_fkey" {
		return repository.ErrUserNotFound
	}
	return err
}

func marshalAPITokenScopes(scopes []domain.APITokenScope) ([]byte, error) {
	values := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		values = append(values, string(scope))
	}
	return json.Marshal(values)
}

func unmarshalAPITokenScopes(raw []byte) ([]domain.APITokenScope, error) {
	if len(raw) == 0 {
		return []domain.APITokenScope{}, nil
	}
	var values []domain.APITokenScope
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, domain.ErrUnknownAPITokenScope
	}
	if values == nil {
		return nil, domain.ErrUnknownAPITokenScope
	}
	for _, scope := range values {
		if !domain.IsAPITokenScope(scope) {
			return nil, domain.ErrUnknownAPITokenScope
		}
	}
	return values, nil
}

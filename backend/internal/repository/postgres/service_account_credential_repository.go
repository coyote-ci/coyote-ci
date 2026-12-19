package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

const credentialColumns = `c.id,c.service_account_id,c.name,c.display_prefix,array_to_json(c.scopes),
	c.issued_by_principal_id,c.created_at,c.expires_at,c.last_used_at,c.revoked_at`

func (repo *ServiceAccountRepository) IssueCredential(ctx context.Context, credential domain.ServiceAccountCredential, hash string, actor domain.AuditActor) (domain.ServiceAccountCredential, error) {
	return serviceAccountTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.ServiceAccountCredential, error) {
		if guardErr := rejectLocalRecoveryCredentialWrite(ctx, actor); guardErr != nil {
			return domain.ServiceAccountCredential{}, guardErr
		}
		if guardErr := rejectDesignatedLocalPrincipal(ctx, tx, actor.PrincipalID); guardErr != nil {
			return domain.ServiceAccountCredential{}, guardErr
		}
		account, err := lockServiceAccount(ctx, tx, credential.ServiceAccountID)
		if err != nil {
			return domain.ServiceAccountCredential{}, err
		}
		if account.Status != domain.PrincipalStatusActive {
			return domain.ServiceAccountCredential{}, repository.ErrServiceAccountInactive
		}
		credential.IssuedByPrincipalID = actor.PrincipalID
		scopes := make([]string, 0, len(credential.Scopes))
		for _, scope := range credential.Scopes {
			scopes = append(scopes, string(scope))
		}
		result, insertErr := tx.ExecContext(ctx, `INSERT INTO service_account_credentials
			(id,service_account_id,name,display_prefix,scopes,issued_by_principal_id,created_at,expires_at,secret_hash)
			SELECT $1,$2,$3,$4,$5::text[],$6,$7,$8,$9 WHERE $8::timestamptz > clock_timestamp()`,
			credential.ID, account.ID, credential.Name, credential.DisplayPrefix, scopes, actor.PrincipalID,
			credential.CreatedAt, credential.ExpiresAt, hash)
		if insertErr != nil {
			return domain.ServiceAccountCredential{}, insertErr
		}
		count, countErr := result.RowsAffected()
		if countErr != nil {
			return domain.ServiceAccountCredential{}, countErr
		}
		if count == 0 {
			return domain.ServiceAccountCredential{}, repository.ErrServiceAccountCredentialExpiration
		}
		event := serviceAccountEvent(actor, account.ID, domain.AuditServiceAccountCredentialIssue, credential.CreatedAt)
		event.Target = domain.CredentialAuditTarget(account.ID, credential.ID)
		event.Metadata = domain.ServiceAccountCredentialIssueAuditMetadata{Scopes: credential.Scopes, ExpiresAt: credential.ExpiresAt}
		return credential, appendAuditEvent(ctx, tx, event)
	})
}

func (repo *ServiceAccountRepository) ListCredentials(ctx context.Context, accountID string) ([]domain.ServiceAccountCredential, error) {
	if _, err := repo.Get(ctx, accountID); err != nil {
		return nil, err
	}
	rows, err := repo.db.QueryContext(ctx, `SELECT `+credentialColumns+` FROM service_account_credentials c
		WHERE c.service_account_id=$1 ORDER BY c.created_at DESC,c.id`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	credentials := make([]domain.ServiceAccountCredential, 0)
	for rows.Next() {
		credential, scanErr := scanCredential(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		credentials = append(credentials, credential)
	}
	return credentials, rows.Err()
}

func (repo *ServiceAccountRepository) RevokeCredential(ctx context.Context, accountID string, credentialID string, actor domain.AuditActor) error {
	_, err := serviceAccountTransaction(ctx, repo.db, func(tx *sql.Tx) (bool, error) {
		if _, lockErr := lockServiceAccount(ctx, tx, accountID); lockErr != nil {
			return false, lockErr
		}
		var revoked time.Time
		updateErr := tx.QueryRowContext(ctx, `UPDATE service_account_credentials SET revoked_at=GREATEST(created_at,clock_timestamp())
			WHERE service_account_id=$1 AND id=$2 AND revoked_at IS NULL RETURNING revoked_at`, accountID, credentialID).Scan(&revoked)
		if errors.Is(updateErr, sql.ErrNoRows) {
			var exists bool
			if queryErr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM service_account_credentials
				WHERE service_account_id=$1 AND id=$2)`, accountID, credentialID).Scan(&exists); queryErr != nil {
				return false, queryErr
			}
			if !exists {
				return false, repository.ErrServiceAccountCredentialNotFound
			}
			return false, nil
		}
		if updateErr != nil {
			return false, updateErr
		}
		event := serviceAccountEvent(actor, accountID, domain.AuditServiceAccountCredentialRevoke, revoked.UTC())
		event.Target = domain.CredentialAuditTarget(accountID, credentialID)
		event.Metadata = domain.ServiceAccountCredentialRevokeAuditMetadata{}
		return true, appendAuditEvent(ctx, tx, event)
	})
	return err
}

const validCredentialOwner = `p.service_account_profile_id=sa.id AND p.id=sa.id
	AND p.kind='service_account' AND p.global_role='user' AND p.status='active'`

func (repo *ServiceAccountRepository) ResolveCredential(ctx context.Context, hash string) (domain.ServiceAccountCredential, error) {
	credential, err := scanCredential(repo.db.QueryRowContext(ctx, `SELECT `+credentialColumns+`
		FROM service_account_credentials c JOIN service_accounts sa ON sa.id=c.service_account_id
		JOIN principals p ON `+validCredentialOwner+`
		WHERE c.secret_hash=$1 AND c.revoked_at IS NULL AND isfinite(c.expires_at)
		AND c.expires_at>c.created_at AND c.expires_at>clock_timestamp()`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ServiceAccountCredential{}, repository.ErrServiceAccountCredentialNotFound
	}
	return credential, err
}

func (repo *ServiceAccountRepository) TouchCredentialLastUsed(ctx context.Context, accountID string, credentialID string) error {
	_, err := repo.db.ExecContext(ctx, `WITH stamp AS MATERIALIZED (SELECT clock_timestamp() AS used_at)
		UPDATE service_account_credentials c SET last_used_at=stamp.used_at
		FROM service_accounts sa JOIN principals p ON `+validCredentialOwner+`, stamp
		WHERE c.id=$1 AND c.service_account_id=$2 AND sa.id=c.service_account_id
		AND c.revoked_at IS NULL AND isfinite(c.expires_at) AND c.expires_at>clock_timestamp()
		AND stamp.used_at>=c.created_at AND stamp.used_at<c.expires_at
		AND (c.last_used_at IS NULL OR c.last_used_at<=stamp.used_at-interval '5 minutes')`, credentialID, accountID)
	return err
}

func scanCredential(scanner rowScanner) (domain.ServiceAccountCredential, error) {
	var credential domain.ServiceAccountCredential
	var scopes []byte
	if err := scanner.Scan(&credential.ID, &credential.ServiceAccountID, &credential.Name, &credential.DisplayPrefix,
		&scopes, &credential.IssuedByPrincipalID, &credential.CreatedAt, &credential.ExpiresAt,
		&credential.LastUsedAt, &credential.RevokedAt); err != nil {
		return domain.ServiceAccountCredential{}, err
	}
	if err := json.Unmarshal(scopes, &credential.Scopes); err != nil {
		return domain.ServiceAccountCredential{}, err
	}
	return credential, nil
}

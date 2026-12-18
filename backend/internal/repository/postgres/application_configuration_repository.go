package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type ApplicationConfigurationRepository[Settings domain.NonsecretApplicationSettings] struct {
	db       *sql.DB
	groupKey string
}

func NewApplicationConfigurationRepository[Settings domain.NonsecretApplicationSettings](db *sql.DB, groupKey string) (*ApplicationConfigurationRepository[Settings], error) {
	if !domain.ValidApplicationConfigurationName(groupKey) {
		return nil, domain.ErrApplicationConfigurationInvalid
	}
	return &ApplicationConfigurationRepository[Settings]{db: db, groupKey: groupKey}, nil
}

func (repo *ApplicationConfigurationRepository[Settings]) Get(ctx context.Context) (domain.ApplicationConfigurationSnapshot[Settings], error) {
	var result domain.ApplicationConfigurationSnapshot[Settings]
	rows, err := repo.db.QueryContext(ctx, `SELECT config.id, revision.revision, revision.owner,
		COALESCE(revision.activation_epoch, 0), revision.settings, credential.slot, credential.logical_version,
		credential.storage_generation, credential.format_version, credential.key_id, credential.nonce, credential.ciphertext
		FROM application_config_groups config
		JOIN application_config_revisions revision ON (revision.group_id, revision.revision) = (config.id, config.active_revision)
		LEFT JOIN application_config_credentials credential ON credential.group_id = config.id
		WHERE config.group_key = $1`, repo.groupKey)
	if err != nil {
		return result, safeApplicationConfigurationError(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var groupID uuid.UUID
		var revision int64
		var ownership domain.ApplicationConfigurationOwnership
		var settings []byte
		var slot, keyID sql.NullString
		var version sql.NullInt64
		var generation uuid.NullUUID
		var format sql.NullInt16
		var nonce, ciphertext []byte
		if scanErr := rows.Scan(&groupID, &revision, &ownership.Owner, &ownership.ActivationEpoch, &settings,
			&slot, &version, &generation, &format, &keyID, &nonce, &ciphertext); scanErr != nil {
			return domain.ApplicationConfigurationSnapshot[Settings]{}, safeApplicationConfigurationError(scanErr)
		}
		if result.Revision == 0 {
			result.GroupID, result.Revision, result.Ownership = groupID, revision, ownership
			if decodeErr := json.Unmarshal(settings, &result.Settings); decodeErr != nil {
				return domain.ApplicationConfigurationSnapshot[Settings]{}, domain.ErrApplicationConfigurationInvalid
			}
		}
		if slot.Valid {
			if result.Credentials == nil {
				result.Credentials = make(map[string]domain.StoredApplicationCredential)
			}
			result.Credentials[slot.String] = domain.StoredApplicationCredential{
				Envelope:       domain.EncryptedApplicationCredential{FormatVersion: format.Int16, KeyID: keyID.String, Nonce: nonce, Ciphertext: ciphertext},
				LogicalVersion: version.Int64, StorageGeneration: generation.UUID,
			}
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return domain.ApplicationConfigurationSnapshot[Settings]{}, safeApplicationConfigurationError(rowsErr)
	}
	if result.Revision == 0 {
		return result, domain.ErrApplicationConfigurationNotFound
	}
	return result, nil
}

// Update leaves omitted credential slots unchanged. An explicit nil envelope
// clears its slot and advances the revision with a clear audit event, even if it is absent.
func (repo *ApplicationConfigurationRepository[Settings]) Update(ctx context.Context, expected int64, initialGroupID uuid.UUID, ownership domain.ApplicationConfigurationOwnership,
	settings Settings, credentials map[string]*domain.EncryptedApplicationCredential, now time.Time) (int64, error) {
	encoded, err := json.Marshal(settings)
	if err != nil || len(encoded) == 0 || encoded[0] != '{' || !ownership.Valid() || (expected == 0) != (initialGroupID != uuid.Nil) {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	return repo.mutate(ctx, expected, initialGroupID, ownership, string(encoded), 0, credentials, now)
}

// Restore copies historical settings into a new revision and applies the same
// credential mutation semantics as Update; it does not restore old credentials.
func (repo *ApplicationConfigurationRepository[Settings]) Restore(ctx context.Context, expected, historicalRevision int64,
	credentials map[string]*domain.EncryptedApplicationCredential, now time.Time) (int64, error) {
	if historicalRevision <= 0 || historicalRevision >= expected {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	return repo.mutate(ctx, expected, uuid.Nil, domain.ApplicationConfigurationOwnership{}, "", historicalRevision, credentials, now)
}

func (repo *ApplicationConfigurationRepository[Settings]) mutate(ctx context.Context, expected int64, initialGroupID uuid.UUID, ownership domain.ApplicationConfigurationOwnership,
	settings string, restore int64, credentials map[string]*domain.EncryptedApplicationCredential, now time.Time) (int64, error) {
	if expected < 0 || now.IsZero() {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	for slot, envelope := range credentials {
		if !domain.ValidApplicationConfigurationName(slot) || (envelope != nil && !envelope.Valid()) {
			return 0, domain.ErrApplicationConfigurationInvalid
		}
	}
	revision, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (int64, error) {
		groupID, current, lockErr := repo.lockGroup(ctx, tx, initialGroupID)
		if lockErr != nil {
			return 0, lockErr
		}
		if expected != current || (expected == 0 && groupID != initialGroupID) {
			return 0, domain.ErrApplicationConfigurationConflict
		}
		operation := domain.AuditOperation(domain.AuditApplicationConfigurationActivate)
		if current > 0 {
			var previous domain.ApplicationConfigurationOwnership
			var sameSettings bool
			if readErr := tx.QueryRowContext(ctx, `SELECT owner, COALESCE(activation_epoch, 0), settings = COALESCE(NULLIF($3, '')::jsonb, settings)
				FROM application_config_revisions WHERE group_id = $1 AND revision = $2`, groupID, current, settings).
				Scan(&previous.Owner, &previous.ActivationEpoch, &sameSettings); readErr != nil {
				return 0, readErr
			}
			switch {
			case restore > 0:
				if restoreErr := tx.QueryRowContext(ctx, `SELECT settings FROM application_config_revisions WHERE group_id = $1 AND revision = $2`,
					groupID, restore).Scan(&settings); restoreErr != nil {
					if errors.Is(restoreErr, sql.ErrNoRows) {
						return 0, domain.ErrApplicationConfigurationNotFound
					}
					return 0, restoreErr
				}
				ownership, operation = previous, domain.AuditApplicationConfigurationRestore
			case ownership != previous:
			case !sameSettings:
				operation = domain.AuditApplicationConfigurationUpdate
			case len(credentials) == 0:
				return current, nil
			default:
				operation = ""
			}
		}
		if current == math.MaxInt64 {
			return 0, domain.ErrApplicationConfigurationInvalid
		}
		next := current + 1
		if _, writeErr := tx.ExecContext(ctx, `INSERT INTO application_config_revisions (group_id, revision, owner, activation_epoch, settings, created_at)
			VALUES ($1, $2, $3, NULLIF($4::bigint, 0), $5, $6)`, groupID, next, ownership.Owner, ownership.ActivationEpoch, settings, now); writeErr != nil {
			return 0, writeErr
		}
		replaced, cleared, credentialErr := writeApplicationCredentials(ctx, tx, groupID, next, credentials)
		if credentialErr != nil {
			return 0, credentialErr
		}
		if _, pointerErr := tx.ExecContext(ctx, `UPDATE application_config_groups SET active_revision = $2 WHERE id = $1`, groupID, next); pointerErr != nil {
			return 0, pointerErr
		}
		if operation != "" {
			if auditErr := appendApplicationConfigurationAudit(ctx, tx, groupID, next, operation, now); auditErr != nil {
				return 0, auditErr
			}
		}
		if replaced {
			if auditErr := appendApplicationConfigurationAudit(ctx, tx, groupID, next, domain.AuditApplicationConfigurationCredentialReplace, now); auditErr != nil {
				return 0, auditErr
			}
		}
		if cleared {
			if auditErr := appendApplicationConfigurationAudit(ctx, tx, groupID, next, domain.AuditApplicationConfigurationCredentialClear, now); auditErr != nil {
				return 0, auditErr
			}
		}
		return next, nil
	})
	return revision, safeApplicationConfigurationError(err)
}

func (repo *ApplicationConfigurationRepository[Settings]) Reencrypt(ctx context.Context, slot string, expected uuid.UUID,
	envelope domain.EncryptedApplicationCredential, now time.Time) error {
	if !domain.ValidApplicationConfigurationName(slot) || expected == uuid.Nil || !envelope.Valid() || now.IsZero() {
		return domain.ErrApplicationConfigurationInvalid
	}
	_, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (struct{}, error) {
		groupID, revision, lockErr := repo.lockGroup(ctx, tx, uuid.Nil)
		if lockErr != nil {
			return struct{}{}, lockErr
		}
		var generation uuid.UUID
		if updateErr := tx.QueryRowContext(ctx, `UPDATE application_config_credentials
			SET storage_generation = $4, format_version = $5, key_id = $6, nonce = $7, ciphertext = $8
			WHERE group_id = $1 AND slot = $2 AND storage_generation = $3 RETURNING storage_generation`,
			groupID, slot, expected, uuid.New(), envelope.FormatVersion, envelope.KeyID, envelope.Nonce, envelope.Ciphertext).Scan(&generation); updateErr != nil {
			if errors.Is(updateErr, sql.ErrNoRows) {
				return struct{}{}, domain.ErrApplicationConfigurationConflict
			}
			return struct{}{}, updateErr
		}
		return struct{}{}, appendApplicationConfigurationAudit(ctx, tx, groupID, revision, domain.AuditApplicationConfigurationCredentialReencrypt, now)
	})
	return safeApplicationConfigurationError(err)
}

func (repo *ApplicationConfigurationRepository[Settings]) lockGroup(ctx context.Context, tx *sql.Tx, initialGroupID uuid.UUID) (uuid.UUID, int64, error) {
	if initialGroupID != uuid.Nil {
		if _, insertErr := tx.ExecContext(ctx, `INSERT INTO application_config_groups (id, group_key) VALUES ($1, $2)
			ON CONFLICT (group_key) DO NOTHING`, initialGroupID, repo.groupKey); insertErr != nil {
			return uuid.Nil, 0, insertErr
		}
	}
	var id uuid.UUID
	var revision int64
	err := tx.QueryRowContext(ctx, `SELECT id, COALESCE(active_revision, 0) FROM application_config_groups
		WHERE group_key = $1 FOR UPDATE`, repo.groupKey).Scan(&id, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		err = domain.ErrApplicationConfigurationConflict
	}
	return id, revision, err
}

func writeApplicationCredentials(ctx context.Context, tx *sql.Tx, groupID uuid.UUID, revision int64,
	credentials map[string]*domain.EncryptedApplicationCredential) (replaced, cleared bool, err error) {
	for slot, envelope := range credentials {
		if envelope == nil {
			if _, clearErr := tx.ExecContext(ctx, `DELETE FROM application_config_credentials WHERE group_id = $1 AND slot = $2`, groupID, slot); clearErr != nil {
				return false, false, clearErr
			}
			cleared = true
			continue
		}
		if _, replaceErr := tx.ExecContext(ctx, `INSERT INTO application_config_credentials
			(group_id, slot, logical_version, storage_generation, format_version, key_id, nonce, ciphertext)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (group_id, slot) DO UPDATE SET logical_version = EXCLUDED.logical_version,
				storage_generation = EXCLUDED.storage_generation, format_version = EXCLUDED.format_version,
				key_id = EXCLUDED.key_id, nonce = EXCLUDED.nonce, ciphertext = EXCLUDED.ciphertext`,
			groupID, slot, revision, uuid.New(), envelope.FormatVersion, envelope.KeyID, envelope.Nonce, envelope.Ciphertext); replaceErr != nil {
			return false, false, replaceErr
		}
		replaced = true
	}
	return replaced, cleared, nil
}

func appendApplicationConfigurationAudit(ctx context.Context, tx *sql.Tx, groupID uuid.UUID,
	revision int64, operation domain.AuditOperation, now time.Time) error {
	actor, _ := domain.AuditActorFromContext(ctx)
	event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: domain.AuditTargetApplicationConfiguration, ID: groupID.String()}, operation, now)
	event.Metadata = domain.ApplicationConfigurationAuditMetadata{Revision: revision}
	return appendAuditEvent(ctx, tx, event)
}

func safeApplicationConfigurationError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, domain.ErrApplicationConfigurationInvalid):
		return domain.ErrApplicationConfigurationInvalid
	case errors.Is(err, domain.ErrApplicationConfigurationNotFound):
		return domain.ErrApplicationConfigurationNotFound
	case errors.Is(err, domain.ErrApplicationConfigurationConflict):
		return domain.ErrApplicationConfigurationConflict
	case errors.Is(err, domain.ErrInvalidAuditEvent):
		return domain.ErrInvalidAuditEvent
	default:
		return domain.ErrApplicationConfigurationPersistence
	}
}

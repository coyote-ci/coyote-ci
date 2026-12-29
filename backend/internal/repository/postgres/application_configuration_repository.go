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
	return repo.get(ctx, repo.db, true)
}

func (repo *ApplicationConfigurationRepository[Settings]) GetMutationSnapshot(ctx context.Context) (domain.ApplicationConfigurationSnapshot[Settings], error) {
	return repo.get(ctx, repo.db, false)
}

func (repo *ApplicationConfigurationRepository[Settings]) GetEffective(ctx context.Context, epoch int64) (domain.ApplicationConfigurationSnapshot[Settings], error) {
	return applicationConfigurationRead(ctx, repo.db, func(tx *sql.Tx) (domain.ApplicationConfigurationSnapshot[Settings], error) {
		result, err := repo.getMetadata(ctx, tx)
		if err != nil || result.Ownership.Owner != domain.ApplicationConfigurationApplication || result.Ownership.ActivationEpoch != epoch {
			return result, err
		}
		return repo.get(ctx, tx, true)
	})
}

func (repo *ApplicationConfigurationRepository[Settings]) getMetadata(ctx context.Context, tx *sql.Tx) (domain.ApplicationConfigurationSnapshot[Settings], error) {
	var result domain.ApplicationConfigurationSnapshot[Settings]
	err := tx.QueryRowContext(ctx, `SELECT config.id, revision.revision, revision.owner, COALESCE(revision.activation_epoch, 0)
		FROM application_config_groups config LEFT JOIN application_config_revisions revision
		ON (revision.group_id, revision.revision) = (config.id, config.active_revision) WHERE config.group_key = $1`, repo.groupKey).
		Scan(&result.GroupID, &result.Revision, &result.Ownership.Owner, &result.Ownership.ActivationEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		err = domain.ErrApplicationConfigurationNotFound
	}
	return result, err
}

func (repo *ApplicationConfigurationRepository[Settings]) GetRestoreSnapshot(ctx context.Context, expected, historicalRevision int64) (domain.ApplicationConfigurationSnapshot[Settings], error) {
	if historicalRevision <= 0 || historicalRevision >= expected {
		return domain.ApplicationConfigurationSnapshot[Settings]{}, domain.ErrApplicationConfigurationInvalid
	}
	return applicationConfigurationRead(ctx, repo.db, func(tx *sql.Tx) (domain.ApplicationConfigurationSnapshot[Settings], error) {
		current, err := repo.get(ctx, tx, false)
		if err != nil {
			return current, err
		}
		if current.Revision != expected {
			return current, domain.ErrApplicationConfigurationConflict
		}
		var encoded []byte
		err = tx.QueryRowContext(ctx, `SELECT settings FROM application_config_revisions WHERE group_id = $1 AND revision = $2`,
			current.GroupID, historicalRevision).Scan(&encoded)
		if errors.Is(err, sql.ErrNoRows) {
			return current, domain.ErrApplicationConfigurationNotFound
		}
		if err != nil {
			return current, err
		}
		var historical Settings
		if decodeErr := json.Unmarshal(encoded, &historical); decodeErr != nil {
			return current, domain.ErrApplicationConfigurationInvalid
		}
		current.Settings = historical
		return current, nil
	})
}

func applicationConfigurationRead[Result any](ctx context.Context, db *sql.DB, read func(*sql.Tx) (Result, error)) (Result, error) {
	var zero Result
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return zero, safeApplicationConfigurationError(err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := read(tx)
	if err != nil {
		return zero, safeApplicationConfigurationError(err)
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return zero, safeApplicationConfigurationError(commitErr)
	}
	return result, nil
}

type applicationConfigurationQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (repo *ApplicationConfigurationRepository[Settings]) get(ctx context.Context, db applicationConfigurationQueryer, includeSettings bool) (domain.ApplicationConfigurationSnapshot[Settings], error) {
	var result domain.ApplicationConfigurationSnapshot[Settings]
	rows, err := db.QueryContext(ctx, `SELECT config.id, revision.revision, revision.owner,
		COALESCE(revision.activation_epoch, 0), CASE WHEN $2 THEN revision.settings END, credential.slot, credential.logical_version,
		credential.storage_generation, credential.format_version, credential.key_id, credential.nonce, credential.ciphertext
		FROM application_config_groups config
		LEFT JOIN application_config_revisions revision ON (revision.group_id, revision.revision) = (config.id, config.active_revision)
		LEFT JOIN application_config_credentials credential ON credential.group_id = config.id
		WHERE config.group_key = $1`, repo.groupKey, includeSettings)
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
			if includeSettings {
				if decodeErr := json.Unmarshal(settings, &result.Settings); decodeErr != nil {
					return domain.ApplicationConfigurationSnapshot[Settings]{}, domain.ErrApplicationConfigurationInvalid
				}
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

func (repo *ApplicationConfigurationRepository[Settings]) UseDeployment(ctx context.Context, expected int64, now time.Time) (int64, error) {
	if expected <= 0 {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	return repo.mutate(ctx, expected, uuid.Nil, domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationDeployment}, "", 0, nil, now)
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
	actor, _ := domain.AuditActorFromContext(ctx)
	if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); repo.groupKey == domain.AuthProviderCatalogKey || recovery || actor.Origin == domain.AuditOriginLocalRecovery {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	return repo.guardedMutation(ctx, expected, initialGroupID, ownership, settings, restore, credentials, now, nil, nil)
}

func (repo *ApplicationConfigurationRepository[Settings]) guardedMutation(ctx context.Context, expected int64, initialGroupID uuid.UUID, ownership domain.ApplicationConfigurationOwnership,
	settings string, restore int64, credentials map[string]*domain.EncryptedApplicationCredential, now time.Time,
	beforeGroup func(*sql.Tx) error, afterGroup func(*sql.Tx, uuid.UUID, int64) error) (int64, error) {
	return repo.writeRevision(ctx, nil, expected, initialGroupID, ownership, settings, restore, credentials, now, beforeGroup, afterGroup)
}

func (repo *ApplicationConfigurationRepository[Settings]) writeRevision(ctx context.Context, existingTx *sql.Tx, expected int64, initialGroupID uuid.UUID,
	ownership domain.ApplicationConfigurationOwnership, settings string, restore int64, credentials map[string]*domain.EncryptedApplicationCredential,
	now time.Time, beforeGroup func(*sql.Tx) error, afterGroup func(*sql.Tx, uuid.UUID, int64) error) (int64, error) {
	if expected < 0 || now.IsZero() {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	for slot, envelope := range credentials {
		if !domain.ValidApplicationConfigurationName(slot) || (envelope != nil && !envelope.Valid()) {
			return 0, domain.ErrApplicationConfigurationInvalid
		}
	}
	apply := func(tx *sql.Tx) (int64, error) {
		if beforeGroup != nil {
			if beforeErr := beforeGroup(tx); beforeErr != nil {
				return 0, beforeErr
			}
		}
		groupID, current, lockErr := repo.lockGroup(ctx, tx, initialGroupID)
		if lockErr != nil {
			return 0, lockErr
		}
		if expected != current || (expected == 0 && groupID != initialGroupID) {
			return 0, domain.ErrApplicationConfigurationConflict
		}
		if afterGroup != nil {
			if guardErr := afterGroup(tx, groupID, current); guardErr != nil {
				return 0, guardErr
			}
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
			VALUES ($1, $2, $3, NULLIF($4::bigint, 0), COALESCE(NULLIF($5, '')::jsonb,
				(SELECT settings FROM application_config_revisions WHERE group_id = $1 AND revision = $7)), $6)`,
			groupID, next, ownership.Owner, ownership.ActivationEpoch, settings, now, current); writeErr != nil {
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
	}
	if existingTx != nil {
		return apply(existingTx)
	}
	revision, err := auditTransaction(ctx, repo.db, apply)
	return revision, safeApplicationConfigurationError(err)
}

func (repo *ApplicationConfigurationRepository[Settings]) Reencrypt(ctx context.Context, slot string, expected uuid.UUID,
	envelope domain.EncryptedApplicationCredential, now time.Time) error {
	return reencryptApplicationCredential(ctx, repo.db, slot, expected, envelope, now, func(tx *sql.Tx) (uuid.UUID, int64, error) {
		return repo.lockGroup(ctx, tx, uuid.Nil)
	})
}

type ApplicationCredentialLocation struct {
	GroupID uuid.UUID
	Slot    string
}

type ApplicationCredentialRotationRepository struct {
	db *sql.DB
}

func NewApplicationCredentialRotationRepository(db *sql.DB) *ApplicationCredentialRotationRepository {
	return &ApplicationCredentialRotationRepository{db: db}
}

func (repo *ApplicationCredentialRotationRepository) ListNonWriteKey(ctx context.Context, writeKey string, after *ApplicationCredentialLocation, limit int) ([]ApplicationCredentialLocation, error) {
	if limit <= 0 || limit > 128 {
		return nil, domain.ErrApplicationConfigurationInvalid
	}
	var cursorID any
	var cursorSlot string
	if after != nil {
		cursorID, cursorSlot = after.GroupID, after.Slot
	}
	rows, err := repo.db.QueryContext(ctx, `SELECT group_id, slot FROM application_config_credentials
		WHERE key_id <> $1 AND ($2::uuid IS NULL OR (group_id, slot) > ($2::uuid, $3::text))
		ORDER BY group_id, slot LIMIT $4`, writeKey, cursorID, cursorSlot, limit)
	if err != nil {
		return nil, safeApplicationConfigurationError(err)
	}
	defer func() { _ = rows.Close() }()
	var locations []ApplicationCredentialLocation
	for rows.Next() {
		var location ApplicationCredentialLocation
		if scanErr := rows.Scan(&location.GroupID, &location.Slot); scanErr != nil {
			return nil, safeApplicationConfigurationError(scanErr)
		}
		locations = append(locations, location)
	}
	return locations, safeApplicationConfigurationError(rows.Err())
}

func (repo *ApplicationCredentialRotationRepository) Get(ctx context.Context, location ApplicationCredentialLocation) (domain.StoredApplicationCredential, error) {
	var stored domain.StoredApplicationCredential
	err := repo.db.QueryRowContext(ctx, `SELECT logical_version, storage_generation, format_version, key_id, nonce, ciphertext
		FROM application_config_credentials WHERE group_id = $1 AND slot = $2`, location.GroupID, location.Slot).
		Scan(&stored.LogicalVersion, &stored.StorageGeneration, &stored.Envelope.FormatVersion, &stored.Envelope.KeyID, &stored.Envelope.Nonce, &stored.Envelope.Ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return stored, domain.ErrApplicationConfigurationNotFound
	}
	return stored, safeApplicationConfigurationError(err)
}

func (repo *ApplicationCredentialRotationRepository) HasNonWriteKey(ctx context.Context, writeKey string) (bool, error) {
	var remaining bool
	err := repo.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM application_config_credentials WHERE key_id <> $1)`, writeKey).Scan(&remaining)
	return remaining, safeApplicationConfigurationError(err)
}

func (repo *ApplicationCredentialRotationRepository) Reencrypt(ctx context.Context, location ApplicationCredentialLocation, expected uuid.UUID,
	envelope domain.EncryptedApplicationCredential, now time.Time) error {
	return reencryptApplicationCredential(ctx, repo.db, location.Slot, expected, envelope, now, func(tx *sql.Tx) (uuid.UUID, int64, error) {
		var revision int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(active_revision, 0) FROM application_config_groups WHERE id = $1 FOR UPDATE`, location.GroupID).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			err = domain.ErrApplicationConfigurationConflict
		}
		return location.GroupID, revision, err
	})
}

func reencryptApplicationCredential(ctx context.Context, db *sql.DB, slot string, expected uuid.UUID,
	envelope domain.EncryptedApplicationCredential, now time.Time, lockGroup func(*sql.Tx) (uuid.UUID, int64, error)) error {
	if !domain.ValidApplicationConfigurationName(slot) || expected == uuid.Nil || !envelope.Valid() || now.IsZero() {
		return domain.ErrApplicationConfigurationInvalid
	}
	_, err := auditTransaction(ctx, db, func(tx *sql.Tx) (struct{}, error) {
		groupID, revision, lockErr := lockGroup(tx)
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

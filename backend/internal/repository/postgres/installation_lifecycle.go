package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

var (
	ErrInstallationConflict     = errors.New("installation lifecycle conflicts with the requested operation or epoch")
	ErrInstallationNotFresh     = errors.New("database has prior application activity; commissioning refused")
	ErrInstallationNotAdoptable = errors.New("adoption requires a current application catalog and an active ordinary administrator bound to an eligible registration")
)

type InstallationLifecycle struct {
	Epoch       int64
	Intent      string
	CompletedAt *time.Time
	ArmedEpoch  *int64
}

func (state InstallationLifecycle) Record() domain.InstallationLifecycle {
	return domain.InstallationLifecycle{Epoch: state.Epoch, Intent: domain.InstallationIntent(state.Intent), CompletedAt: state.CompletedAt, ArmedEpoch: state.ArmedEpoch}
}

type InstallationLifecycleRepository struct {
	db         *sql.DB
	derivePins func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error)
}

func NewInstallationLifecycleRepository(db *sql.DB, derivePins func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error)) *InstallationLifecycleRepository {
	return &InstallationLifecycleRepository{db: db, derivePins: derivePins}
}

const installationLifecycleColumns = `accepted_epoch, accepted_intent, completed_at, armed_epoch`
const selectInstallationLifecycle = `SELECT ` + installationLifecycleColumns + ` FROM installation_lifecycle WHERE singleton`

func readInstallationLifecycle(row rowScanner) (InstallationLifecycle, error) {
	var state InstallationLifecycle
	err := row.Scan(&state.Epoch, &state.Intent, &state.CompletedAt, &state.ArmedEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return InstallationLifecycle{}, nil
	}
	return state, err
}

func (repo *InstallationLifecycleRepository) Status(ctx context.Context) (InstallationLifecycle, error) {
	return readInstallationLifecycle(repo.db.QueryRowContext(ctx, selectInstallationLifecycle))
}

func (repo *InstallationLifecycleRepository) RuntimeStatus(ctx context.Context) (domain.InstallationLifecycle, error) {
	state, err := repo.Status(ctx)
	return state.Record(), err
}

// FenceInstallationLifecycle must precede catalog, administrator, and other row locks in the caller's transaction.
// The transaction must use READ COMMITTED so the read sees transitions that committed while waiting for the lock.
func FenceInstallationLifecycle(ctx context.Context, tx *sql.Tx, policy domain.InstallationLifecyclePolicy, required domain.InstallationLifecycleState) error {
	return fenceInstallationLifecycle(ctx, tx, policy, required, true)
}

func fenceInstallationLifecycle(ctx context.Context, tx *sql.Tx, policy domain.InstallationLifecyclePolicy, required domain.InstallationLifecycleState, shared bool) error {
	switch required {
	case domain.InstallationCommissioned, domain.InstallationInitialized, domain.InstallationRecovering:
	default:
		return ErrInstallationConflict
	}
	record, err := lockedInstallationLifecycle(ctx, tx, shared)
	if err != nil {
		return err
	}
	if domain.ResolveInstallationLifecycle(policy, record.Record(), nil) != required {
		return ErrInstallationConflict
	}
	return nil
}

func lockedInstallationLifecycle(ctx context.Context, tx *sql.Tx, shared bool) (InstallationLifecycle, error) {
	var isolation string
	if err := tx.QueryRowContext(ctx, `SHOW transaction_isolation`).Scan(&isolation); err != nil {
		return InstallationLifecycle{}, err
	}
	if isolation != "read committed" {
		return InstallationLifecycle{}, ErrInstallationConflict
	}
	if err := lockAuthProviderCatalog(ctx, tx, shared); err != nil {
		return InstallationLifecycle{}, err
	}
	return readInstallationLifecycle(tx.QueryRowContext(ctx, selectInstallationLifecycle))
}

func fenceLegacyNativeAuth(ctx context.Context, tx *sql.Tx, shared bool) error {
	record, err := lockedInstallationLifecycle(ctx, tx, shared)
	if err != nil {
		return err
	}
	if _, managed := domain.NativeAuthLifecycleFromContext(ctx); managed || record.ArmedEpoch != nil {
		return ErrInstallationConflict
	}
	return nil
}

func fenceNativeAuth(ctx context.Context, tx *sql.Tx, intent domain.InstallationIntent, shared bool) error {
	lifecycle, managed := domain.NativeAuthLifecycleFromContext(ctx)
	if !managed {
		return fenceLegacyNativeAuth(ctx, tx, shared)
	}
	if !lifecycle.Allows(intent) {
		return ErrInstallationConflict
	}
	return fenceInstallationLifecycle(ctx, tx, lifecycle.Policy, lifecycle.State, shared)
}

func fenceNativeHumanAuth(ctx context.Context, tx *sql.Tx) error {
	intent := domain.InstallationIntentNormal
	if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); recovery {
		intent = domain.InstallationIntentRecovery
	}
	return fenceNativeAuth(ctx, tx, intent, true)
}

type nativeAuthWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func nativeAuthWrite[Result any](ctx context.Context, db *sql.DB, intent domain.InstallationIntent, write func(nativeAuthWriter) (Result, error)) (Result, error) {
	return auditTransaction(ctx, db, func(tx *sql.Tx) (Result, error) {
		if err := fenceNativeAuth(ctx, tx, intent, true); err != nil {
			var zero Result
			return zero, err
		}
		return write(tx)
	})
}

func (repo *InstallationLifecycleRepository) Record(ctx context.Context, operation domain.AuditOperation, epoch int64,
	descriptor domain.LocalRecoveryDescriptorIdentity, actor domain.AuditActor) (InstallationLifecycle, error) {
	intent := "normal"
	switch operation {
	case domain.AuditInstallationCommission, domain.AuditInstallationAdopt:
	case domain.AuditInstallationAcceptRecovery:
		intent = "recovery"
	default:
		return InstallationLifecycle{}, ErrInstallationConflict
	}
	if epoch <= 0 {
		return InstallationLifecycle{}, ErrInstallationConflict
	}
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) (InstallationLifecycle, error) {
		if lockErr := lockAuthProviderCatalog(ctx, tx, false); lockErr != nil {
			return InstallationLifecycle{}, lockErr
		}
		previous, err := readInstallationLifecycle(tx.QueryRowContext(ctx, selectInstallationLifecycle+` FOR UPDATE`))
		if err != nil {
			return InstallationLifecycle{}, err
		}
		if previous.Epoch == epoch && previous.Intent == intent &&
			(operation != domain.AuditInstallationCommission || previous.CompletedAt == nil) &&
			(operation != domain.AuditInstallationAdopt || previous.CompletedAt != nil) {
			return previous, nil
		}
		if (intent == "normal" && previous.Epoch != 0) ||
			(intent == "recovery" && (previous.CompletedAt == nil || epoch <= previous.Epoch)) {
			return InstallationLifecycle{}, ErrInstallationConflict
		}
		var pins []domain.OIDCRegistrationPin
		if operation == domain.AuditInstallationAdopt {
			pins, err = repo.readInstallationCatalogPins(ctx, tx, epoch)
			if err != nil {
				return InstallationLifecycle{}, err
			}
		}
		if lockErr := lockHumanAdministratorSet(ctx, tx); lockErr != nil {
			return InstallationLifecycle{}, lockErr
		}
		if intent == "normal" {
			recovery, readErr := scanLocalRecovery(tx.QueryRowContext(ctx, selectLocalRecovery))
			if readErr != nil || recovery.LocalRecoveryDescriptorIdentity != descriptor {
				return InstallationLifecycle{}, domain.ErrLocalRecoveryState
			}
			if operation == domain.AuditInstallationCommission {
				err = checkInstallationFreshness(ctx, tx, descriptor.AdministratorID.String(), 0)
			} else {
				err = checkInstallationAdministrator(ctx, tx, pins)
			}
			if err != nil {
				return InstallationLifecycle{}, err
			}
		}
		var recorded InstallationLifecycle
		if intent == "normal" {
			recorded, err = readInstallationLifecycle(tx.QueryRowContext(ctx, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent, completed_at)
				VALUES ($1, 'normal', CASE WHEN $2 THEN clock_timestamp() END) RETURNING `+installationLifecycleColumns,
				epoch, operation == domain.AuditInstallationAdopt))
		} else {
			recorded, err = readInstallationLifecycle(tx.QueryRowContext(ctx, `UPDATE installation_lifecycle
				SET accepted_epoch=$1, accepted_intent='recovery' WHERE singleton RETURNING `+installationLifecycleColumns, epoch))
		}
		if err != nil {
			return InstallationLifecycle{}, err
		}
		event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: domain.AuditTargetInstallation, ID: domain.InstallationAuditID}, operation, time.Now().UTC())
		event.Metadata = domain.InstallationAuditMetadata{Epoch: epoch, Intent: intent, PreviousEpoch: previous.Epoch, PreviousIntent: previous.Intent}
		return recorded, appendAuditEvent(ctx, tx, event)
	})
}

func (repo *InstallationLifecycleRepository) Arm(ctx context.Context, epoch int64, expected domain.InstallationLifecycleState,
	descriptor domain.LocalRecoveryDescriptorIdentity, actor domain.AuditActor) (InstallationLifecycle, error) {
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) (InstallationLifecycle, error) {
		if lockErr := lockAuthProviderCatalog(ctx, tx, false); lockErr != nil {
			return InstallationLifecycle{}, lockErr
		}
		current, err := readInstallationLifecycle(tx.QueryRowContext(ctx, selectInstallationLifecycle+` FOR UPDATE`))
		if err != nil {
			return InstallationLifecycle{}, err
		}
		intent := domain.InstallationIntentNormal
		switch expected {
		case domain.InstallationCommissioned, domain.InstallationInitialized:
		case domain.InstallationRecovering:
			intent = domain.InstallationIntentRecovery
		default:
			return InstallationLifecycle{}, ErrInstallationConflict
		}
		policy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: epoch, Intent: intent}
		if domain.ResolveInstallationLifecycle(policy, current.Record(), nil) != expected {
			return InstallationLifecycle{}, ErrInstallationConflict
		}
		if current.ArmedEpoch != nil {
			if *current.ArmedEpoch == epoch {
				return current, nil
			}
			return InstallationLifecycle{}, ErrInstallationConflict
		}
		var pins []domain.OIDCRegistrationPin
		if expected == domain.InstallationInitialized {
			pins, err = repo.readInstallationCatalogPins(ctx, tx, epoch)
			if err != nil {
				return InstallationLifecycle{}, err
			}
		}
		if lockErr := lockHumanAdministratorSet(ctx, tx); lockErr != nil {
			return InstallationLifecycle{}, lockErr
		}
		recovery, readErr := scanLocalRecovery(tx.QueryRowContext(ctx, selectLocalRecovery))
		if readErr != nil || recovery.LocalRecoveryDescriptorIdentity != descriptor {
			return InstallationLifecycle{}, domain.ErrLocalRecoveryState
		}
		switch expected {
		case domain.InstallationCommissioned:
			err = checkInstallationFreshness(ctx, tx, descriptor.AdministratorID.String(), epoch)
		case domain.InstallationInitialized:
			err = checkInstallationAdministrator(ctx, tx, pins)
		}
		if err != nil {
			return InstallationLifecycle{}, err
		}
		armed, err := readInstallationLifecycle(tx.QueryRowContext(ctx, `UPDATE installation_lifecycle
			SET armed_epoch = $1 WHERE singleton RETURNING `+installationLifecycleColumns, epoch))
		if err != nil {
			return InstallationLifecycle{}, err
		}
		event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: domain.AuditTargetInstallation, ID: domain.InstallationAuditID}, domain.AuditInstallationArm, time.Now().UTC())
		event.Metadata = domain.InstallationAuditMetadata{Epoch: epoch, Intent: string(intent)}
		return armed, appendAuditEvent(ctx, tx, event)
	})
}

func checkInstallationFreshness(ctx context.Context, tx *sql.Tx, recoveryID string, commissionEpoch int64) error {
	var used bool
	err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT FROM principals WHERE id <> $1::uuid) OR
		EXISTS (SELECT FROM application_config_groups WHERE group_key = $2) OR
		EXISTS (SELECT FROM oidc_registrations) OR
		EXISTS (SELECT FROM source_credentials) OR
		EXISTS (SELECT FROM jobs) OR EXISTS (SELECT FROM builds) OR
		EXISTS (SELECT FROM projects WHERE id <> '00000000-0000-0000-0000-000000000001'::uuid
			OR slug <> 'default' OR name <> 'Default Project' OR updated_at <> created_at
			OR description IS DISTINCT FROM 'Compatibility project for jobs created before project assignment existed.') OR
		EXISTS (SELECT FROM audit_events WHERE NOT ((target_kind = 'principal' AND target_id = $1::uuid
			AND operation IN ('local_auth_recovery.initialize', 'local_auth_recovery.apply_generation', 'local_auth_recovery.login'))
			OR (target_kind = 'installation' AND operation = 'installation.commission' AND metadata = jsonb_build_object('epoch', $3::bigint, 'intent', 'normal'))))`,
		recoveryID, domain.AuthProviderCatalogKey, commissionEpoch).Scan(&used)
	if err != nil {
		return err
	}
	if used {
		return ErrInstallationNotFresh
	}
	return nil
}

func (repo *InstallationLifecycleRepository) readInstallationCatalogPins(ctx context.Context, tx *sql.Tx, epoch int64) ([]domain.OIDCRegistrationPin, error) {
	var settings, metadata []byte
	err := tx.QueryRowContext(ctx, `SELECT revision.settings, COALESCE((
		SELECT jsonb_object_agg(slot, storage_generation <> '00000000-0000-0000-0000-000000000000'::uuid)
		FROM application_config_credentials WHERE group_id = catalog.id), '{}'::jsonb)
		FROM application_config_groups catalog
		JOIN application_config_revisions revision ON revision.group_id = catalog.id AND revision.revision = catalog.active_revision
		WHERE catalog.group_key = $1 AND revision.owner = 'application' AND revision.activation_epoch = $2
		FOR UPDATE OF catalog`, domain.AuthProviderCatalogKey, epoch).Scan(&settings, &metadata)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInstallationNotAdoptable
	}
	if err != nil {
		return nil, err
	}
	var catalog domain.AuthProviderCatalog
	var stored map[string]bool
	if json.Unmarshal(settings, &catalog) != nil || json.Unmarshal(metadata, &stored) != nil || repo.derivePins == nil {
		return nil, ErrInstallationNotAdoptable
	}
	slots, err := catalog.CredentialSlots()
	if err != nil || !maps.Equal(slots, stored) {
		return nil, ErrInstallationNotAdoptable
	}
	pins, err := repo.derivePins(catalog)
	if err != nil {
		return nil, ErrInstallationNotAdoptable
	}
	return pins, nil
}

func checkInstallationAdministrator(ctx context.Context, tx *sql.Tx, pins []domain.OIDCRegistrationPin) error {
	for _, pin := range pins {
		rows, err := tx.QueryContext(ctx, `SELECT profile.oidc_issuer, profile.oidc_subject
			FROM oidc_registrations registration
			JOIN users profile ON (profile.oidc_issuer = registration.issuer
				OR (registration.issuer = 'https://accounts.google.com' AND profile.oidc_issuer = 'accounts.google.com'))
			JOIN principals principal ON principal.human_profile_id = profile.id
			WHERE registration.id = $1 AND registration.issuer = $2 AND registration.tenant = $3
				AND registration.hosted_domain = $4 AND registration.directory_tenant = $5
				AND principal.kind = 'human' AND principal.status = 'active' AND principal.global_role = 'admin'
				AND profile.oidc_subject IS NOT NULL AND NOT EXISTS (SELECT FROM local_auth_recovery WHERE user_id = principal.id)
				AND NOT EXISTS (SELECT FROM oidc_registrations other WHERE other.issuer = registration.issuer AND other.id <> registration.id)
			ORDER BY principal.id FOR UPDATE OF principal, profile`, pin.RegistrationID, pin.Issuer, pin.Tenant, pin.HostedDomain, pin.DirectoryTenant)
		if err != nil {
			return err
		}
		for rows.Next() {
			var boundIssuer, subject string
			if scanErr := rows.Scan(&boundIssuer, &subject); scanErr != nil {
				return errors.Join(scanErr, rows.Close())
			}
			if pin.AcceptsExactSubject(boundIssuer, subject) {
				return rows.Close()
			}
		}
		if iterationErr := rows.Err(); iterationErr != nil {
			return iterationErr
		}
	}
	return ErrInstallationNotAdoptable
}

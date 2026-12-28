package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type LocalAuthRecoveryRepository struct {
	db *sql.DB
}

func NewLocalAuthRecoveryRepository(db *sql.DB) *LocalAuthRecoveryRepository {
	return &LocalAuthRecoveryRepository{db: db}
}

const selectLocalRecovery = `SELECT recovery.user_id, recovery.credential_generation, recovery.descriptor_fingerprint, users.auth_generation
	FROM local_auth_recovery recovery JOIN users ON users.id = recovery.user_id
	JOIN principals ON principals.id = users.id AND principals.human_profile_id = users.id
	WHERE recovery.singleton AND users.oidc_unbound AND principals.kind = 'human'
	AND principals.status = 'active' AND principals.global_role = 'admin'`

type localRecoveryState struct {
	domain.LocalRecoveryDescriptorIdentity
	authGeneration int64
}

func scanLocalRecovery(reader rowScanner) (localRecoveryState, error) {
	var state localRecoveryState
	var fingerprint []byte
	err := reader.Scan(&state.AdministratorID, &state.Generation, &fingerprint, &state.authGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return localRecoveryState{}, domain.ErrLocalRecoveryNotInitialized
	}
	if err != nil {
		return localRecoveryState{}, err
	}
	if state.AdministratorID == uuid.Nil || state.Generation <= 0 || state.authGeneration <= 0 || len(fingerprint) != len(state.Fingerprint) {
		return localRecoveryState{}, domain.ErrLocalRecoveryState
	}
	copy(state.Fingerprint[:], fingerprint)
	return state, nil
}

func (repo *LocalAuthRecoveryRepository) ValidateDescriptor(ctx context.Context, descriptor domain.LocalRecoveryDescriptorIdentity) error {
	state, err := scanLocalRecovery(repo.db.QueryRowContext(ctx, selectLocalRecovery))
	if err != nil {
		return err
	}
	if state.LocalRecoveryDescriptorIdentity != descriptor {
		return domain.ErrLocalRecoveryState
	}
	return nil
}

func (repo *LocalAuthRecoveryRepository) ReserveLogin(ctx context.Context, descriptor domain.LocalRecoveryDescriptorIdentity) (bool, error) {
	reserved, err := nativeAuthWrite(ctx, repo.db, domain.InstallationIntentRecovery, func(query nativeAuthWriter) (bool, error) {
		var reserved bool
		readErr := query.QueryRowContext(ctx, `UPDATE local_auth_recovery
		SET throttle_attempts = CASE WHEN throttle_window <= statement_timestamp() - interval '20 seconds' THEN 1 ELSE throttle_attempts + 1 END,
		throttle_window = CASE WHEN throttle_window <= statement_timestamp() - interval '20 seconds' THEN statement_timestamp() ELSE throttle_window END
		WHERE singleton AND user_id=$1 AND credential_generation=$2 AND descriptor_fingerprint=$3
		AND (throttle_window <= statement_timestamp() - interval '20 seconds' OR throttle_attempts < 6)
		RETURNING true`, descriptor.AdministratorID, descriptor.Generation, descriptor.Fingerprint[:]).Scan(&reserved)
		return reserved, readErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return reserved, err
}

func (repo *LocalAuthRecoveryRepository) CompleteLogin(ctx context.Context, descriptor domain.LocalRecoveryDescriptorIdentity, requestID string) (domain.LocalRecoverySessionIdentity, error) {
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.LocalRecoverySessionIdentity, error) {
		if fenceErr := fenceNativeAuth(ctx, tx, domain.InstallationIntentRecovery, true); fenceErr != nil {
			return domain.LocalRecoverySessionIdentity{}, fenceErr
		}
		if lockErr := lockHumanAdministratorSet(ctx, tx); lockErr != nil {
			return domain.LocalRecoverySessionIdentity{}, lockErr
		}
		state, err := scanLocalRecovery(tx.QueryRowContext(ctx, selectLocalRecovery))
		if err != nil {
			return domain.LocalRecoverySessionIdentity{}, err
		}
		if state.LocalRecoveryDescriptorIdentity != descriptor {
			return domain.LocalRecoverySessionIdentity{}, domain.ErrLocalRecoveryState
		}
		id := state.AdministratorID.String()
		actor := domain.HumanAuditActor(id, domain.AuditOriginLocalRecovery, requestID)
		if auditErr := appendHumanAdministratorAudit(ctx, tx, actor, id, domain.AuditLocalRecoveryLogin); auditErr != nil {
			return domain.LocalRecoverySessionIdentity{}, auditErr
		}
		return domain.LocalRecoverySessionIdentity{UserID: id, AuthGeneration: state.authGeneration, CredentialGeneration: state.Generation}, nil
	})
}

func (repo *LocalAuthRecoveryRepository) AuthenticateSession(ctx context.Context, descriptor domain.LocalRecoveryDescriptorIdentity, identity domain.LocalRecoverySessionIdentity) (domain.User, error) {
	if descriptor.AdministratorID.String() != identity.UserID || descriptor.Generation != identity.CredentialGeneration || identity.AuthGeneration <= 0 {
		return domain.User{}, domain.ErrLocalRecoveryState
	}
	return scanUser(repo.db.QueryRowContext(ctx, selectHumanUser+` WHERE u.id=$1 AND u.auth_generation=$2 AND u.oidc_unbound
		AND p.kind='human' AND p.status='active' AND p.global_role='admin' AND EXISTS (SELECT 1 FROM local_auth_recovery
		WHERE singleton AND user_id=u.id AND credential_generation=$3 AND descriptor_fingerprint=$4)`,
		identity.UserID, identity.AuthGeneration, identity.CredentialGeneration, descriptor.Fingerprint[:]))
}

func (repo *LocalAuthRecoveryRepository) Initialize(ctx context.Context, descriptor domain.LocalRecoveryDescriptorIdentity, actor domain.AuditActor) error {
	if descriptor.AdministratorID == uuid.Nil || descriptor.Generation <= 0 {
		return domain.ErrLocalRecoveryState
	}
	return repo.operatorMutation(ctx, func(tx *sql.Tx) error {
		state, err := scanLocalRecovery(tx.QueryRowContext(ctx, selectLocalRecovery))
		if err == nil {
			if state.LocalRecoveryDescriptorIdentity == descriptor {
				return nil
			}
			return domain.ErrLocalRecoveryState
		}
		if !errors.Is(err, domain.ErrLocalRecoveryNotInitialized) {
			return err
		}
		var hasHistory, occupied bool
		if readErr := tx.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT FROM principals WHERE kind='human') OR
			EXISTS (SELECT FROM audit_events WHERE actor_kind='human' OR operation LIKE 'human_user.%' OR operation LIKE 'local_auth_recovery.%'),
			EXISTS (SELECT FROM principals WHERE id=$1) OR EXISTS (SELECT FROM local_auth_recovery)`, descriptor.AdministratorID).Scan(&hasHistory, &occupied); readErr != nil {
			return readErr
		}
		if occupied || hasHistory {
			return domain.ErrLocalRecoveryState
		}
		now := time.Now().UTC()
		if _, createErr := tx.ExecContext(ctx, `INSERT INTO principals (id,kind,global_role,status,created_at,updated_at)
			VALUES ($1,'human','admin','active',$2,$2)`, descriptor.AdministratorID, now); createErr != nil {
			return createErr
		}
		if _, createErr := tx.ExecContext(ctx, `INSERT INTO users (id,email,display_name,created_at,updated_at)
			VALUES ($1,$2,'Local recovery administrator',$3,$3)`, descriptor.AdministratorID, descriptor.AdministratorID.String()+"@recovery.invalid", now); createErr != nil {
			return createErr
		}
		if _, designateErr := tx.ExecContext(ctx, `INSERT INTO local_auth_recovery (user_id,credential_generation,descriptor_fingerprint)
			VALUES ($1,$2,$3)`, descriptor.AdministratorID, descriptor.Generation, descriptor.Fingerprint[:]); designateErr != nil {
			return designateErr
		}
		return appendHumanAdministratorAudit(ctx, tx, actor, descriptor.AdministratorID.String(), domain.AuditLocalRecoveryInitialize)
	})
}

func (repo *LocalAuthRecoveryRepository) ApplyGeneration(ctx context.Context, descriptor domain.LocalRecoveryDescriptorIdentity, actor domain.AuditActor) error {
	return repo.operatorMutation(ctx, func(tx *sql.Tx) error {
		state, err := scanLocalRecovery(tx.QueryRowContext(ctx, selectLocalRecovery))
		if err != nil {
			return err
		}
		if state.LocalRecoveryDescriptorIdentity == descriptor {
			return nil
		}
		if state.AdministratorID != descriptor.AdministratorID || state.Generation >= descriptor.Generation {
			return domain.ErrLocalRecoveryState
		}
		if _, lockErr := lockHumanPrincipal(ctx, tx, descriptor.AdministratorID.String()); lockErr != nil {
			return lockErr
		}
		var authGeneration int64
		if lockErr := tx.QueryRowContext(ctx, `SELECT auth_generation FROM users WHERE id=$1 FOR UPDATE`, descriptor.AdministratorID).Scan(&authGeneration); lockErr != nil {
			return lockErr
		}
		if authGeneration != state.authGeneration {
			return domain.ErrLocalRecoveryState
		}
		if _, updateErr := tx.ExecContext(ctx, `UPDATE local_auth_recovery SET credential_generation=$1, descriptor_fingerprint=$2,
			throttle_window='-infinity', throttle_attempts=0 WHERE singleton`, descriptor.Generation, descriptor.Fingerprint[:]); updateErr != nil {
			return updateErr
		}
		if _, deleteErr := tx.ExecContext(ctx, `DELETE FROM auth_provider_verifications WHERE administrator_id=$1`, descriptor.AdministratorID); deleteErr != nil {
			return deleteErr
		}
		return appendHumanAdministratorAudit(ctx, tx, actor, descriptor.AdministratorID.String(), domain.AuditLocalRecoveryApplyGeneration)
	})
}

func (repo *LocalAuthRecoveryRepository) operatorMutation(ctx context.Context, mutate func(*sql.Tx) error) error {
	_, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (struct{}, error) {
		if lockErr := lockAuthProviderCatalog(ctx, tx, false); lockErr != nil {
			return struct{}{}, lockErr
		}
		if lockErr := lockHumanAdministratorSet(ctx, tx); lockErr != nil {
			return struct{}{}, lockErr
		}
		return struct{}{}, mutate(tx)
	})
	return err
}

func checkLocalRecoveryUserMutation(ctx context.Context, tx *sql.Tx, actor *domain.AuditActor, target string) error {
	identity, recovery := domain.LocalRecoveryIdentityFromContext(ctx)
	if !recovery && (actor == nil || actor.Origin != domain.AuditOriginLocalRecovery) {
		return nil
	}
	if actor == nil || !recovery || actor.Origin != domain.AuditOriginLocalRecovery || actor.PrincipalID != identity.UserID || target == identity.UserID {
		return domain.ErrLocalRecoveryState
	}
	state, err := scanLocalRecovery(tx.QueryRowContext(ctx, selectLocalRecovery))
	if err != nil {
		return err
	}
	if state.AdministratorID.String() != identity.UserID || state.Generation != identity.CredentialGeneration || state.authGeneration != identity.AuthGeneration {
		return domain.ErrLocalRecoveryState
	}
	return nil
}

func rejectLocalRecoveryCredentialWrite(ctx context.Context, actor domain.AuditActor) error {
	if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); recovery || actor.Origin == domain.AuditOriginLocalRecovery {
		return domain.ErrLocalRecoveryState
	}
	return nil
}

func rejectDesignatedLocalPrincipal(ctx context.Context, tx *sql.Tx, id string) error {
	if id == "" {
		return nil
	}
	var designated bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM local_auth_recovery WHERE user_id=$1::uuid)`, id).Scan(&designated); err != nil {
		return err
	}
	if designated {
		return repository.ErrRecoveryAdministratorProtected
	}
	return nil
}

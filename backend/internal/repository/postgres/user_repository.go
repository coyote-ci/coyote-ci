package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type UserRepository struct {
	db *sql.DB
}

func NewUserRepository(db *sql.DB) *UserRepository {
	return &UserRepository{db: db}
}

const humanUserColumns = `u.id, u.email, u.display_name, u.created_at, u.updated_at,
	COALESCE(p.human_profile_id::text, ''), COALESCE(p.kind, ''), COALESCE(p.global_role, ''), COALESCE(p.status, ''), u.auth_generation`

const selectHumanUser = `SELECT ` + humanUserColumns + ` FROM users u LEFT JOIN principals p ON p.id = u.id`

func (r *UserRepository) ResolveOIDC(ctx context.Context, issuer, subject, email string, name *string, now time.Time, admission domain.OIDCAdmission) (domain.User, error) {
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (domain.User, error) {
		if fenceErr := fenceLegacyNativeAuth(ctx, tx, true); fenceErr != nil {
			if errors.Is(fenceErr, ErrInstallationConflict) {
				return domain.User{}, repository.ErrInvalidHumanIdentity
			}
			return domain.User{}, fenceErr
		}
		return r.resolveOIDC(ctx, tx, issuer, subject, email, name, now, admission)
	})
}

func (r *UserRepository) resolveOIDC(ctx context.Context, tx *sql.Tx, issuer, subject, email string, name *string, now time.Time, admission domain.OIDCAdmission) (domain.User, error) {
	if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); recovery {
		return domain.User{}, domain.ErrLocalRecoveryState
	}
	if issuer == "" || subject == "" {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	var id string
	var method string
	lookupErr := tx.QueryRowContext(ctx, `SELECT id, method FROM (
		SELECT id, '' AS method, 0 AS priority FROM users WHERE oidc_issuer = $1 AND oidc_subject = $2
		UNION ALL
		SELECT u.id, a.method, CASE WHEN a.method = 'exact_subject' THEN 1 ELSE 2 END
		FROM oidc_first_binding_approvals a JOIN users u ON u.id = a.user_id
		JOIN oidc_registrations p ON p.id = a.registration_id AND p.tenant = a.tenant
		WHERE $4 AND a.registration_id = $5 AND a.tenant = $6 AND u.oidc_issuer IS NULL AND NOT a.revoked
		AND (p.issuer = $1 OR (p.issuer = 'https://accounts.google.com' AND $1 = 'accounts.google.com'))
		AND ((a.method = 'exact_subject' AND a.issuer = $1 AND a.subject = $2)
			OR (a.method = 'verified_email' AND $7 AND u.email = $3 AND $3 <> ''))
		) candidates ORDER BY priority LIMIT 1`, issuer, subject, email, admission.TenantVerified,
		admission.RegistrationID, admission.Tenant, admission.EmailVerified).Scan(&id, &method)
	if errors.Is(lookupErr, sql.ErrNoRows) {
		return domain.User{}, repository.ErrUserNotFound
	}
	if lookupErr != nil {
		return domain.User{}, lookupErr
	}
	principal, lockErr := lockHumanPrincipal(ctx, tx, id)
	if lockErr != nil {
		return domain.User{}, lockErr
	}
	if principal.status != domain.PrincipalStatusActive {
		return domain.User{}, repository.ErrInactiveHumanIdentity
	}
	var boundIssuer, boundSubject sql.NullString
	var currentEmail string
	if readErr := tx.QueryRowContext(ctx, `SELECT email, oidc_issuer, oidc_subject FROM users WHERE id = $1`, id).
		Scan(&currentEmail, &boundIssuer, &boundSubject); readErr != nil {
		return domain.User{}, readErr
	}
	if boundIssuer.Valid {
		if boundIssuer.String != issuer || boundSubject.String != subject {
			r.rejectOIDCBinding(ctx, tx, id)
			return domain.User{}, repository.ErrInvalidHumanIdentity
		}
	} else {
		approval, approvalErr := readOIDCApproval(ctx, tx, id)
		if approvalErr != nil {
			return domain.User{}, approvalErr
		}
		if approval == nil || string(approval.Method) != method || !approval.Matches(admission, issuer, subject, email, currentEmail) {
			return domain.User{}, repository.ErrUserNotFound
		}
		if _, bindErr := tx.ExecContext(ctx, `UPDATE users SET oidc_issuer = $2, oidc_subject = $3 WHERE id = $1`, id, issuer, subject); bindErr != nil {
			var pgErr *pgconn.PgError
			if errors.As(bindErr, &pgErr) && pgErr.ConstraintName == "users_oidc_binding_key" {
				r.rejectOIDCBinding(ctx, tx, id)
				return domain.User{}, repository.ErrInvalidHumanIdentity
			}
			return domain.User{}, bindErr
		}
		if _, consumeErr := tx.ExecContext(ctx, `DELETE FROM oidc_first_binding_approvals WHERE user_id = $1`, id); consumeErr != nil {
			return domain.User{}, consumeErr
		}
		actor := domain.HumanAuditActor(id, domain.AuditOriginOIDC, domain.AuditRequestID(ctx))
		event := domain.NewAuditEvent(actor, domain.PrincipalAuditTarget(id), domain.AuditHumanOIDCBind, now)
		if auditErr := appendAuditEvent(ctx, tx, event); auditErr != nil {
			return domain.User{}, auditErr
		}
	}
	if name != nil {
		if _, syncErr := tx.ExecContext(ctx, `UPDATE users SET display_name = $2, updated_at = $3
			WHERE id = $1 AND display_name IS DISTINCT FROM $2`, id, name, now); syncErr != nil {
			return domain.User{}, syncErr
		}
	}
	user, readErr := scanUser(tx.QueryRowContext(ctx, selectHumanUser+` WHERE u.id = $1`, id))
	if readErr != nil {
		return domain.User{}, readErr
	}
	return user, nil
}

func (r *UserRepository) Create(ctx context.Context, user domain.User) (domain.User, error) {
	return r.create(ctx, user, nil)
}

func (r *UserRepository) rejectOIDCBinding(ctx context.Context, tx *sql.Tx, principalID string) {
	_ = tx.Rollback()
	actor := domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: domain.AuditRequestID(ctx)}
	recordAuditDenial(ctx, r.db, actor, principalID, domain.AuditHumanOIDCBind, domain.AuditDenialOIDCConflict)
}

func (r *UserRepository) CreateAudited(ctx context.Context, user domain.User, actor domain.AuditActor) (domain.User, error) {
	return r.create(ctx, user, &actor)
}

func (r *UserRepository) create(ctx context.Context, user domain.User, actor *domain.AuditActor) (domain.User, error) {
	_, recovery := domain.LocalRecoveryIdentityFromContext(ctx)
	tx, err := r.beginUserMutation(ctx, recovery || user.GlobalRole == domain.GlobalRoleAdmin)
	if err != nil {
		return domain.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if actorErr := checkLocalRecoveryUserMutation(ctx, tx, actor, user.ID); actorErr != nil {
		return domain.User{}, actorErr
	}
	if recovery && user.GlobalRole != domain.GlobalRoleAdmin {
		return domain.User{}, domain.ErrLocalRecoveryState
	}
	if insertErr := insertHumanProfile(ctx, tx, user, "", ""); insertErr != nil {
		return domain.User{}, insertErr
	}
	created, err := scanUser(tx.QueryRowContext(ctx, selectHumanUser+` WHERE u.id = $1`, user.ID))
	if err != nil {
		return domain.User{}, err
	}
	if actor != nil {
		if auditErr := appendHumanAdministratorAudit(ctx, tx, *actor, created.PrincipalID, domain.AuditHumanUserProvision); auditErr != nil {
			return domain.User{}, auditErr
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.User{}, commitErr
	}
	return created, nil
}

func insertHumanProfile(ctx context.Context, tx *sql.Tx, user domain.User, issuer, subject string) error {
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO principals (id, kind, global_role, status, created_at, updated_at)
		VALUES ($1, 'human', $2, 'active', $3, $4)`, user.ID, user.GlobalRole, user.CreatedAt, user.UpdatedAt); insertErr != nil {
		return insertErr
	}
	_, insertErr := tx.ExecContext(ctx, `INSERT INTO users (id, email, display_name, created_at, updated_at, oidc_issuer, oidc_subject)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6,''), NULLIF($7,''))`, user.ID, user.Email, user.DisplayName, user.CreatedAt, user.UpdatedAt, issuer, subject)
	return mapUserWriteError(insertErr)
}

func (r *UserRepository) GetByID(ctx context.Context, id string) (domain.User, error) {
	return scanUser(r.db.QueryRowContext(ctx, selectHumanUser+` WHERE u.id = $1`, id))
}

func (r *UserRepository) GetByEmail(ctx context.Context, email string) (domain.User, error) {
	return scanUser(r.db.QueryRowContext(ctx, selectHumanUser+` WHERE u.email = $1`, email))
}

func (r *UserRepository) List(ctx context.Context) (users []domain.User, err error) {
	rows, err := r.db.QueryContext(ctx, selectHumanUser+` ORDER BY u.created_at ASC, u.id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	users = make([]domain.User, 0)
	for rows.Next() {
		user, scanErr := scanUser(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		users = append(users, user)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}
	return users, nil
}

func (r *UserRepository) Update(ctx context.Context, id string, patch repository.UserPatch) (domain.User, error) {
	_, recovery := domain.LocalRecoveryIdentityFromContext(ctx)
	tx, err := r.beginUserMutation(ctx, recovery || patch.GlobalRole != nil)
	if err != nil {
		return domain.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if actorErr := checkLocalRecoveryUserMutation(ctx, tx, patch.AuditActor, id); actorErr != nil {
		return domain.User{}, actorErr
	}
	principal, lockErr := lockHumanPrincipal(ctx, tx, id)
	if lockErr != nil {
		return domain.User{}, lockErr
	}
	if recovery && principal.role != domain.GlobalRoleAdmin && (patch.GlobalRole == nil || *patch.GlobalRole != domain.GlobalRoleAdmin) {
		return domain.User{}, domain.ErrLocalRecoveryState
	}
	if patch.RequireActive && principal.status != domain.PrincipalStatusActive {
		return domain.User{}, repository.ErrInactiveHumanIdentity
	}
	if patch.GlobalRole != nil {
		if _, roleErr := tx.ExecContext(ctx, `UPDATE principals SET global_role = $2, updated_at = $3 WHERE id = $1`, id, patch.GlobalRole, patch.UpdatedAt); roleErr != nil {
			return domain.User{}, recoveryPrincipalMutationError(roleErr)
		}
	}
	var nameChanged bool
	if patch.SetDisplayName && patch.AuditActor != nil {
		if readErr := tx.QueryRowContext(ctx, `SELECT display_name IS DISTINCT FROM $2::text FROM users WHERE id = $1`, id, patch.DisplayName).Scan(&nameChanged); readErr != nil {
			return domain.User{}, readErr
		}
	}
	var updatedID string
	profileErr := tx.QueryRowContext(ctx, `UPDATE users
		SET display_name = CASE WHEN $2 THEN $3 ELSE display_name END, updated_at = $4
		WHERE id = $1 AND ($5::text IS NULL OR email = $5) RETURNING id`,
		id, patch.SetDisplayName, patch.DisplayName, patch.UpdatedAt, patch.ExpectedEmail).Scan(&updatedID)
	if errors.Is(profileErr, sql.ErrNoRows) {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	if profileErr != nil {
		return domain.User{}, mapUserWriteError(profileErr)
	}
	updated, err := scanUser(tx.QueryRowContext(ctx, selectHumanUser+` WHERE u.id = $1`, updatedID))
	if err != nil {
		return domain.User{}, err
	}
	if principal.isActiveAdministrator() && updated.GlobalRole != principal.role {
		if populationErr := requireActiveHumanAdministrator(ctx, tx); populationErr != nil {
			if patch.AuditActor != nil && errors.Is(populationErr, repository.ErrLastActiveHumanAdministrator) {
				_ = tx.Rollback()
				recordAuditDenial(ctx, r.db, *patch.AuditActor, updated.PrincipalID, domain.AuditHumanUserDemote, domain.AuditDenialLastAdministrator)
			}
			return domain.User{}, populationErr
		}
	}
	if principal.role == domain.GlobalRoleAdmin && updated.GlobalRole != principal.role {
		if _, discardErr := tx.ExecContext(ctx, `DELETE FROM auth_provider_verifications WHERE administrator_id=$1`, id); discardErr != nil {
			return domain.User{}, discardErr
		}
	}
	if patch.AuditActor != nil && updated.GlobalRole != principal.role {
		operation := domain.AuditHumanUserPromote
		if principal.role == domain.GlobalRoleAdmin {
			operation = domain.AuditHumanUserDemote
		}
		if auditErr := appendHumanAdministratorAudit(ctx, tx, *patch.AuditActor, updated.PrincipalID, operation); auditErr != nil {
			return domain.User{}, auditErr
		}
	}
	if nameChanged {
		if auditErr := appendHumanAdministratorAudit(ctx, tx, *patch.AuditActor, updated.PrincipalID, domain.AuditHumanUserProfileUpdate); auditErr != nil {
			return domain.User{}, auditErr
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.User{}, commitErr
	}
	return updated, nil
}

func (r *UserRepository) SetHumanStatus(ctx context.Context, id string, status domain.PrincipalStatus, actor domain.AuditActor, now time.Time) (domain.User, error) {
	if status != domain.PrincipalStatusActive && status != domain.PrincipalStatusInactive {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	tx, err := r.beginUserMutation(ctx, true)
	if err != nil {
		return domain.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if actorErr := checkLocalRecoveryUserMutation(ctx, tx, &actor, id); actorErr != nil {
		return domain.User{}, actorErr
	}
	principal, lockErr := lockHumanPrincipal(ctx, tx, id)
	if lockErr != nil {
		return domain.User{}, lockErr
	}
	if actor.Origin == domain.AuditOriginLocalRecovery && principal.role != domain.GlobalRoleAdmin {
		return domain.User{}, domain.ErrLocalRecoveryState
	}
	current, readErr := scanUser(tx.QueryRowContext(ctx, selectHumanUser+` WHERE u.id = $1`, id))
	if readErr != nil {
		return domain.User{}, readErr
	}
	if principal.status == status {
		return current, tx.Commit()
	}
	if _, updateErr := tx.ExecContext(ctx, `UPDATE principals SET status = $2, updated_at = $3 WHERE id = $1`, id, status, now); updateErr != nil {
		return domain.User{}, recoveryPrincipalMutationError(updateErr)
	}
	event := domain.NewAuditEvent(actor, domain.PrincipalAuditTarget(current.PrincipalID), domain.AuditHumanUserReactivate, now)
	if status == domain.PrincipalStatusInactive {
		if principal.isActiveAdministrator() {
			if guardErr := requireActiveHumanAdministrator(ctx, tx); guardErr != nil {
				if errors.Is(guardErr, repository.ErrLastActiveHumanAdministrator) {
					_ = tx.Rollback()
					recordAuditDenial(ctx, r.db, actor, current.PrincipalID, domain.AuditHumanUserDisable, domain.AuditDenialLastAdministrator)
				}
				return domain.User{}, guardErr
			}
		}
		if _, generationErr := tx.ExecContext(ctx, `UPDATE users SET auth_generation = auth_generation + 1, updated_at = $2 WHERE id = $1`, id, now); generationErr != nil {
			return domain.User{}, generationErr
		}
		result, revokeErr := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = $2, updated_at = $2 WHERE user_id = $1 AND revoked_at IS NULL`, id, now)
		if revokeErr != nil {
			return domain.User{}, revokeErr
		}
		count, countErr := result.RowsAffected()
		if countErr != nil {
			return domain.User{}, countErr
		}
		if cancelErr := suppressPrivateNotificationDeliveries(ctx, tx, current, now); cancelErr != nil {
			return domain.User{}, cancelErr
		}
		event.Operation = domain.AuditHumanUserDisable
		event.Metadata = domain.HumanUserDisableAuditMetadata{RevokedCredentialCount: count}
	} else if _, updateErr := tx.ExecContext(ctx, `UPDATE users SET updated_at = $2 WHERE id = $1`, id, now); updateErr != nil {
		return domain.User{}, updateErr
	}
	if auditErr := appendAuditEvent(ctx, tx, event); auditErr != nil {
		return domain.User{}, auditErr
	}
	updated, readErr := scanUser(tx.QueryRowContext(ctx, selectHumanUser+` WHERE u.id = $1`, id))
	if readErr != nil {
		return domain.User{}, readErr
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.User{}, commitErr
	}
	return updated, nil
}

func appendHumanAdministratorAudit(ctx context.Context, tx *sql.Tx, actor domain.AuditActor, targetID string, operation domain.AuditOperation) error {
	return appendAuditEvent(ctx, tx, domain.NewAuditEvent(actor, domain.PrincipalAuditTarget(targetID), operation, time.Now()))
}

// The two-int key (COYT, 1) is reserved for the human administrator set.
// Future status, kind, and pairing mutations must take it before any row lock.
const humanAdministratorLockClass = 0x434f5954
const humanAdministratorLockObject = 1

func (r *UserRepository) beginUserMutation(ctx context.Context, lockAdministratorSet bool) (*sql.Tx, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	if fenceErr := fenceNativeHumanAuth(ctx, tx); fenceErr != nil {
		_ = tx.Rollback()
		return nil, fenceErr
	}
	if lockAdministratorSet {
		if lockErr := lockHumanAdministratorSet(ctx, tx); lockErr != nil {
			_ = tx.Rollback()
			return nil, lockErr
		}
	}
	return tx, nil
}

func lockHumanAdministratorSet(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1::int, $2::int)`, humanAdministratorLockClass, humanAdministratorLockObject)
	return err
}

func recoveryPrincipalMutationError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "local_auth_recovery_principal_fkey" {
		return repository.ErrRecoveryAdministratorProtected
	}
	return err
}

type lockedHumanPrincipal struct {
	id     string
	role   domain.GlobalRole
	status domain.PrincipalStatus
}

func (principal lockedHumanPrincipal) isActiveAdministrator() bool {
	return principal.role == domain.GlobalRoleAdmin && principal.status == domain.PrincipalStatusActive
}

func lockHumanPrincipal(ctx context.Context, tx *sql.Tx, id string) (lockedHumanPrincipal, error) {
	var principal lockedHumanPrincipal
	err := tx.QueryRowContext(ctx, `SELECT p.id, p.global_role, p.status FROM principals p
		JOIN users u ON u.id = p.human_profile_id WHERE u.id = $1 FOR UPDATE OF p`, id).Scan(&principal.id, &principal.role, &principal.status)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedHumanPrincipal{}, repository.ErrUserNotFound
	}
	return principal, err
}

func requireActiveHumanAdministrator(ctx context.Context, tx *sql.Tx) error {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM principals p JOIN users u ON u.id = p.human_profile_id
		WHERE p.kind = 'human' AND p.global_role = 'admin' AND p.status = 'active'
		AND NOT EXISTS (SELECT 1 FROM local_auth_recovery recovery WHERE recovery.user_id = p.id))`).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return repository.ErrLastActiveHumanAdministrator
	}
	return nil
}

func scanUser(scanner rowScanner) (domain.User, error) {
	var user domain.User
	var displayName sql.NullString
	err := scanner.Scan(&user.ID, &user.Email, &displayName, &user.CreatedAt, &user.UpdatedAt,
		&user.PrincipalID, &user.PrincipalKind, &user.GlobalRole, &user.PrincipalStatus, &user.AuthGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, repository.ErrUserNotFound
	}
	if err != nil {
		return domain.User{}, err
	}
	if !user.HasValidHumanPrincipal() {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	if displayName.Valid {
		user.DisplayName = &displayName.String
	}
	return user, nil
}

func mapUserWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "users_email_key" {
		return repository.ErrUserEmailConflict
	}
	return err
}

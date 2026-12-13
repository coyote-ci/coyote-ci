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

func (r *UserRepository) ResolveOIDC(ctx context.Context, issuer, subject, email string, name *string, now time.Time) (domain.User, error) {
	if issuer == "" || subject == "" || email == "" {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	tx, err := r.beginUserMutation(ctx, false)
	if err != nil {
		return domain.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	lookupErr := tx.QueryRowContext(ctx, `SELECT id FROM users
		WHERE (oidc_issuer = $1 AND oidc_subject = $2) OR email = $3
		ORDER BY (oidc_issuer = $1 AND oidc_subject = $2) DESC NULLS LAST LIMIT 1`, issuer, subject, email).Scan(&id)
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
			return domain.User{}, repository.ErrInvalidHumanIdentity
		}
	} else {
		if currentEmail != email {
			return domain.User{}, repository.ErrInvalidHumanIdentity
		}
		if _, bindErr := tx.ExecContext(ctx, `UPDATE users SET oidc_issuer = $2, oidc_subject = $3 WHERE id = $1`, id, issuer, subject); bindErr != nil {
			var pgErr *pgconn.PgError
			if errors.As(bindErr, &pgErr) && pgErr.ConstraintName == "users_oidc_binding_key" {
				return domain.User{}, repository.ErrInvalidHumanIdentity
			}
			return domain.User{}, bindErr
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
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.User{}, commitErr
	}
	return user, nil
}

func (r *UserRepository) Create(ctx context.Context, user domain.User) (domain.User, error) {
	tx, err := r.beginUserMutation(ctx, user.GlobalRole == domain.GlobalRoleAdmin)
	if err != nil {
		return domain.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO principals (id, kind, global_role, status, created_at, updated_at)
		VALUES ($1, 'human', $2, 'active', $3, $4)`, user.ID, user.GlobalRole, user.CreatedAt, user.UpdatedAt); insertErr != nil {
		return domain.User{}, insertErr
	}
	if _, insertErr := tx.ExecContext(ctx, `INSERT INTO users (id, email, display_name, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5)`, user.ID, user.Email, user.DisplayName, user.CreatedAt, user.UpdatedAt); insertErr != nil {
		return domain.User{}, mapUserWriteError(insertErr)
	}
	created, err := scanUser(tx.QueryRowContext(ctx, selectHumanUser+` WHERE u.id = $1`, user.ID))
	if err != nil {
		return domain.User{}, err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.User{}, commitErr
	}
	return created, nil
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
	tx, err := r.beginUserMutation(ctx, patch.GlobalRole != nil)
	if err != nil {
		return domain.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	principal, lockErr := lockHumanPrincipal(ctx, tx, id)
	if lockErr != nil {
		return domain.User{}, lockErr
	}
	if patch.RequireActive && principal.status != domain.PrincipalStatusActive {
		return domain.User{}, repository.ErrInactiveHumanIdentity
	}
	if patch.GlobalRole != nil {
		if _, roleErr := tx.ExecContext(ctx, `UPDATE principals SET global_role = $2, updated_at = $3 WHERE id = $1`, id, patch.GlobalRole, patch.UpdatedAt); roleErr != nil {
			return domain.User{}, roleErr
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
			return domain.User{}, populationErr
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
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.User{}, commitErr
	}
	return updated, nil
}

func (r *UserRepository) Delete(ctx context.Context, id string, actor *domain.AuditActor) error {
	tx, err := r.beginUserMutation(ctx, true)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	principal, lockErr := lockHumanPrincipal(ctx, tx, id)
	if lockErr != nil {
		return lockErr
	}
	if _, deleteErr := tx.ExecContext(ctx, `DELETE FROM principals WHERE id = $1`, principal.id); deleteErr != nil {
		return deleteErr
	}
	if principal.isActiveAdministrator() {
		if populationErr := requireActiveHumanAdministrator(ctx, tx); populationErr != nil {
			return populationErr
		}
	}
	if actor != nil && principal.role == domain.GlobalRoleAdmin {
		if auditErr := appendHumanAdministratorAudit(ctx, tx, *actor, principal.id, domain.AuditHumanUserDeleteAdmin); auditErr != nil {
			return auditErr
		}
	}
	return tx.Commit()
}

func appendHumanAdministratorAudit(ctx context.Context, tx *sql.Tx, actor domain.AuditActor, targetID string, operation domain.AuditOperation) error {
	return appendAuditEvent(ctx, tx, domain.AuditEvent{
		Actor: actor, TargetPrincipalID: targetID, Operation: operation, Outcome: "success", OccurredAt: time.Now().UTC(),
	})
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
	if lockAdministratorSet {
		if _, lockErr := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1::int, $2::int)`, humanAdministratorLockClass, humanAdministratorLockObject); lockErr != nil {
			_ = tx.Rollback()
			return nil, lockErr
		}
	}
	return tx, nil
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
		WHERE p.kind = 'human' AND p.global_role = 'admin' AND p.status = 'active')`).Scan(&exists)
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

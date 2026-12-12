package postgres

import (
	"context"
	"database/sql"
	"errors"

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

const selectHumanUser = `SELECT u.id, u.email, u.display_name, u.created_at, u.updated_at,
	COALESCE(p.human_profile_id::text, ''), COALESCE(p.kind, ''), COALESCE(p.global_role, ''), COALESCE(p.status, '')
	FROM users u LEFT JOIN principals p ON p.id = u.id`

func (r *UserRepository) Create(ctx context.Context, user domain.User) (domain.User, error) {
	tx, err := r.db.BeginTx(ctx, nil)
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
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var status domain.PrincipalStatus
	lockErr := tx.QueryRowContext(ctx, `SELECT status FROM principals WHERE human_profile_id = $1 FOR UPDATE`, id).Scan(&status)
	if errors.Is(lockErr, sql.ErrNoRows) {
		return domain.User{}, repository.ErrUserNotFound
	}
	if lockErr != nil {
		return domain.User{}, lockErr
	}
	if patch.RequireActive && status != domain.PrincipalStatusActive {
		return domain.User{}, repository.ErrInactiveHumanIdentity
	}
	if patch.GlobalRole != nil {
		if _, roleErr := tx.ExecContext(ctx, `UPDATE principals SET global_role = $2, updated_at = $3 WHERE id = $1`, id, patch.GlobalRole, patch.UpdatedAt); roleErr != nil {
			return domain.User{}, roleErr
		}
	}
	var updatedID string
	profileErr := tx.QueryRowContext(ctx, `UPDATE users SET email = COALESCE($2, email),
		display_name = CASE WHEN $3 THEN $4 ELSE display_name END, updated_at = $5
		WHERE id = $1 AND ($6::text IS NULL OR email = $6) RETURNING id`,
		id, patch.Email, patch.SetDisplayName, patch.DisplayName, patch.UpdatedAt, patch.ExpectedEmail).Scan(&updatedID)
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
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.User{}, commitErr
	}
	return updated, nil
}

func (r *UserRepository) Delete(ctx context.Context, id string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM principals WHERE human_profile_id = $1`, id)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return repository.ErrUserNotFound
	}
	return nil
}

func scanUser(scanner rowScanner) (domain.User, error) {
	var user domain.User
	var displayName sql.NullString
	err := scanner.Scan(&user.ID, &user.Email, &displayName, &user.CreatedAt, &user.UpdatedAt,
		&user.PrincipalID, &user.PrincipalKind, &user.GlobalRole, &user.PrincipalStatus)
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

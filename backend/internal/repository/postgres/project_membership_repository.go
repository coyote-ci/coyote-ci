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

type ProjectMembershipRepository struct {
	db *sql.DB
}

func NewProjectMembershipRepository(db *sql.DB) *ProjectMembershipRepository {
	return &ProjectMembershipRepository{db: db}
}

func (r *ProjectMembershipRepository) Upsert(ctx context.Context, membership domain.ProjectMembership, actors ...domain.AuditActor) (domain.ProjectMembership, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return domain.ProjectMembership{}, err
	}
	defer func() { _ = tx.Rollback() }()
	principal, lockErr := lockHumanPrincipal(ctx, tx, membership.PrincipalID)
	if lockErr != nil {
		return domain.ProjectMembership{}, lockErr
	}
	if principal.status != domain.PrincipalStatusActive {
		return domain.ProjectMembership{}, repository.ErrInactiveHumanIdentity
	}
	previous, lookupErr := scanProjectMembership(tx.QueryRowContext(ctx, `SELECT project_id,principal_id,role,created_at,updated_at
		FROM project_memberships WHERE project_id=$1 AND principal_id=$2 FOR UPDATE`, membership.ProjectID, membership.PrincipalID))
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		return domain.ProjectMembership{}, lookupErr
	}
	if lookupErr == nil && previous.Role == membership.Role {
		return previous, nil
	}
	const query = `
		INSERT INTO project_memberships (project_id, principal_id, role, created_at, updated_at)
		SELECT $1, u.id, $3, $4, $5 FROM users u
		JOIN principals p ON p.human_profile_id = u.id
		WHERE u.id = $2
		ON CONFLICT (project_id, principal_id) DO UPDATE
		SET role = EXCLUDED.role,
			updated_at = EXCLUDED.updated_at
		RETURNING project_id, principal_id, role, created_at, updated_at
	`

	upserted, err := scanProjectMembership(tx.QueryRowContext(ctx, query,
		membership.ProjectID,
		membership.PrincipalID,
		membership.Role,
		membership.CreatedAt,
		membership.UpdatedAt,
	))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ProjectMembership{}, repository.ErrUserNotFound
		}
		return domain.ProjectMembership{}, mapProjectMembershipWriteError(err)
	}
	if len(actors) != 0 {
		operation := domain.AuditProjectMembershipGrant
		if lookupErr == nil {
			operation = domain.AuditProjectMembershipChangeRole
		}
		if auditErr := appendMembershipAudit(ctx, tx, actors[0], upserted, operation,
			domain.MembershipAuditMetadata{Before: previous.Role, After: upserted.Role}); auditErr != nil {
			return domain.ProjectMembership{}, auditErr
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.ProjectMembership{}, commitErr
	}
	return upserted, nil
}

func (r *ProjectMembershipRepository) Get(ctx context.Context, projectID string, principalID string) (domain.ProjectMembership, error) {
	const query = `
		SELECT project_id, principal_id, role, created_at, updated_at
		FROM project_memberships
		WHERE project_id = $1 AND principal_id = $2
	`

	membership, err := scanProjectMembership(r.db.QueryRowContext(ctx, query, projectID, principalID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ProjectMembership{}, repository.ErrProjectMembershipNotFound
		}
		return domain.ProjectMembership{}, err
	}
	return membership, nil
}

func (r *ProjectMembershipRepository) ListByPrincipalID(ctx context.Context, principalID string) (memberships []domain.ProjectMembership, err error) {
	const query = `
		SELECT project_id, principal_id, role, created_at, updated_at
		FROM project_memberships
		WHERE principal_id = $1
		ORDER BY project_id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, principalID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	memberships = make([]domain.ProjectMembership, 0)
	for rows.Next() {
		membership, scanErr := scanProjectMembership(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		memberships = append(memberships, membership)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return memberships, nil
}

func (r *ProjectMembershipRepository) ListByProjectID(ctx context.Context, projectID string) (memberships []domain.ProjectMembershipWithUser, err error) {
	const query = `
		SELECT pm.project_id, pm.principal_id, pm.role, pm.created_at, pm.updated_at, u.email, u.display_name, p.status
		FROM project_memberships pm
		JOIN users u ON u.id = pm.principal_id
		JOIN principals p ON p.human_profile_id = u.id
		WHERE pm.project_id = $1
		ORDER BY u.email ASC, pm.principal_id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, projectID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	memberships = make([]domain.ProjectMembershipWithUser, 0)
	for rows.Next() {
		membership, scanErr := scanProjectMembershipWithUser(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		memberships = append(memberships, membership)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}
	return memberships, nil
}

func (r *ProjectMembershipRepository) Delete(ctx context.Context, projectID string, principalID string, actors ...domain.AuditActor) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, lockErr := lockHumanPrincipal(ctx, tx, principalID); lockErr != nil {
		if errors.Is(lockErr, repository.ErrUserNotFound) {
			return repository.ErrProjectMembershipNotFound
		}
		return lockErr
	}
	const query = `
		DELETE FROM project_memberships
		WHERE project_id = $1 AND principal_id = $2
		AND EXISTS (SELECT 1 FROM users WHERE users.id = $2)
		RETURNING project_id, principal_id, role, created_at, updated_at
	`
	removed, err := scanProjectMembership(tx.QueryRowContext(ctx, query, projectID, principalID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return repository.ErrProjectMembershipNotFound
		}
		return err
	}
	if len(actors) != 0 {
		if auditErr := appendMembershipAudit(ctx, tx, actors[0], removed, domain.AuditProjectMembershipRemove,
			domain.MembershipAuditMetadata{Before: removed.Role}); auditErr != nil {
			return auditErr
		}
	}
	return tx.Commit()
}

func appendMembershipAudit(ctx context.Context, tx *sql.Tx, actor domain.AuditActor, membership domain.ProjectMembership,
	operation domain.AuditOperation, metadata domain.MembershipAuditMetadata) error {
	event := domain.NewAuditEvent(actor, domain.MembershipAuditTarget(membership.PrincipalID), operation, time.Now())
	event.ProjectID, event.Audience, event.Metadata = membership.ProjectID, domain.AuditAudienceProject, metadata
	return appendAuditEvent(ctx, tx, event)
}

func scanProjectMembership(scanner rowScanner) (domain.ProjectMembership, error) {
	var membership domain.ProjectMembership
	var role string
	err := scanner.Scan(
		&membership.ProjectID,
		&membership.PrincipalID,
		&role,
		&membership.CreatedAt,
		&membership.UpdatedAt,
	)
	if err != nil {
		return domain.ProjectMembership{}, err
	}
	membership.Role = domain.ProjectMemberRole(role)
	return membership, nil
}

func scanProjectMembershipWithUser(scanner rowScanner) (domain.ProjectMembershipWithUser, error) {
	var membership domain.ProjectMembershipWithUser
	var role string
	var displayName sql.NullString
	err := scanner.Scan(
		&membership.ProjectID,
		&membership.PrincipalID,
		&role,
		&membership.CreatedAt,
		&membership.UpdatedAt,
		&membership.Email,
		&displayName,
		&membership.PrincipalStatus,
	)
	if err != nil {
		return domain.ProjectMembershipWithUser{}, err
	}
	membership.Role = domain.ProjectMemberRole(role)
	if displayName.Valid {
		membership.DisplayName = &displayName.String
	}
	return membership, nil
}

func mapProjectMembershipWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.ConstraintName {
		case "project_memberships_project_id_fkey":
			return repository.ErrProjectNotFound
		case "project_memberships_principal_id_fkey":
			return repository.ErrUserNotFound
		}
	}
	return err
}

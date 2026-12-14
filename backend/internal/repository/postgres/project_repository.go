package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type ProjectRepository struct {
	db *sql.DB
}

func NewProjectRepository(db *sql.DB) *ProjectRepository {
	return &ProjectRepository{db: db}
}

func (r *ProjectRepository) Create(ctx context.Context, project domain.Project) (domain.Project, error) {
	return insertProject(ctx, r.db, project)
}

type projectQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func insertProject(ctx context.Context, db projectQuerier, project domain.Project) (domain.Project, error) {
	const query = `
		INSERT INTO projects (id, name, slug, description, is_public, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, name, slug, description, is_public, created_at, updated_at
	`

	created, err := scanProject(db.QueryRowContext(ctx, query,
		project.ID,
		project.Name,
		project.Slug,
		project.Description,
		project.IsPublic,
		project.CreatedAt,
		project.UpdatedAt,
	))
	if err != nil {
		if isProjectSlugConflict(err) {
			return domain.Project{}, repository.ErrProjectSlugConflict
		}
		return domain.Project{}, err
	}

	return created, nil
}

func (r *ProjectRepository) GetByID(ctx context.Context, id string) (domain.Project, error) {
	const query = `
		SELECT id, name, slug, description, is_public, created_at, updated_at
		FROM projects
		WHERE id = $1
	`

	project, err := scanProject(r.db.QueryRowContext(ctx, query, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Project{}, repository.ErrProjectNotFound
		}
		return domain.Project{}, err
	}
	return project, nil
}

func (r *ProjectRepository) GetByIDs(ctx context.Context, ids []string) (projects []domain.Project, err error) {
	ids = uniqueProjectIDs(ids)
	if len(ids) == 0 {
		return []domain.Project{}, nil
	}

	args := make([]any, 0, len(ids))
	placeholders := make([]string, 0, len(ids))
	for idx, id := range ids {
		args = append(args, id)
		placeholders = append(placeholders, fmt.Sprintf("$%d", idx+1))
	}

	query := `
		SELECT id, name, slug, description, is_public, created_at, updated_at
		FROM projects
		WHERE id IN (` + strings.Join(placeholders, ", ") + `)
		ORDER BY created_at ASC, id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	projects = make([]domain.Project, 0, len(ids))
	for rows.Next() {
		project, scanErr := scanProject(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		projects = append(projects, project)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return projects, nil
}

func (r *ProjectRepository) GetBySlug(ctx context.Context, slug string) (domain.Project, error) {
	const query = `
		SELECT id, name, slug, description, is_public, created_at, updated_at
		FROM projects
		WHERE slug = $1
	`

	project, err := scanProject(r.db.QueryRowContext(ctx, query, slug))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Project{}, repository.ErrProjectNotFound
		}
		return domain.Project{}, err
	}
	return project, nil
}

func (r *ProjectRepository) List(ctx context.Context) (projects []domain.Project, err error) {
	const query = `
		SELECT id, name, slug, description, is_public, created_at, updated_at
		FROM projects
		ORDER BY created_at ASC, id ASC
	`

	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	projects = make([]domain.Project, 0)
	for rows.Next() {
		project, scanErr := scanProject(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		projects = append(projects, project)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return projects, nil
}

func (r *ProjectRepository) Update(ctx context.Context, project domain.Project) (domain.Project, error) {
	return updateProject(ctx, r.db, project)
}

func updateProject(ctx context.Context, db projectQuerier, project domain.Project) (domain.Project, error) {
	const query = `
		UPDATE projects
		SET name = $2,
			slug = $3,
			description = $4,
			is_public = $5,
			updated_at = $6
		WHERE id = $1
		RETURNING id, name, slug, description, is_public, created_at, updated_at
	`

	updated, err := scanProject(db.QueryRowContext(ctx, query,
		project.ID,
		project.Name,
		project.Slug,
		project.Description,
		project.IsPublic,
		project.UpdatedAt,
	))
	if err != nil {
		if isProjectSlugConflict(err) {
			return domain.Project{}, repository.ErrProjectSlugConflict
		}
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Project{}, repository.ErrProjectNotFound
		}
		return domain.Project{}, err
	}

	return updated, nil
}

func (r *ProjectRepository) Delete(ctx context.Context, id string) error {
	return deleteProject(ctx, r.db, id)
}

func deleteProject(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, id string) error {
	const deleteQuery = `
		DELETE FROM projects
		WHERE id = $1
	`
	result, err := db.ExecContext(ctx, deleteQuery, id)
	if err != nil {
		if isProjectDeleteBlockedByJobs(err) {
			return repository.ErrProjectHasJobs
		}
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return repository.ErrProjectNotFound
	}
	return nil
}

func (r *ProjectRepository) CreateAudited(ctx context.Context, project domain.Project, actor domain.AuditActor) (domain.Project, error) {
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (domain.Project, error) {
		if actor.Kind == domain.AuditActorHuman {
			principal, lockErr := lockHumanPrincipal(ctx, tx, actor.PrincipalID)
			if lockErr != nil {
				return domain.Project{}, lockErr
			}
			if principal.status != domain.PrincipalStatusActive {
				return domain.Project{}, repository.ErrInactiveHumanIdentity
			}
		}
		created, err := insertProject(ctx, tx, project)
		if err != nil {
			return domain.Project{}, err
		}
		if auditErr := appendProjectAudit(ctx, tx, actor, created.ID, domain.AuditProjectCreate, created.CreatedAt, nil); auditErr != nil {
			return domain.Project{}, auditErr
		}
		if actor.Kind == domain.AuditActorHuman {
			membership := domain.ProjectMembership{ProjectID: created.ID, PrincipalID: actor.PrincipalID,
				Role: domain.ProjectMemberRoleOwner, CreatedAt: created.CreatedAt, UpdatedAt: created.CreatedAt}
			if _, ownerErr := tx.ExecContext(ctx, `INSERT INTO project_memberships(project_id,principal_id,role,created_at,updated_at)
				VALUES($1,$2,$3,$4,$4)`, membership.ProjectID, membership.PrincipalID, membership.Role, membership.CreatedAt); ownerErr != nil {
				return domain.Project{}, ownerErr
			}
			if auditErr := appendMembershipAudit(ctx, tx, actor, membership, domain.AuditProjectMembershipGrant,
				domain.MembershipAuditMetadata{After: membership.Role}); auditErr != nil {
				return domain.Project{}, auditErr
			}
		}
		return created, nil
	})
}

func (r *ProjectRepository) UpdateAudited(ctx context.Context, id string, patch repository.ProjectAuditPatch, actor domain.AuditActor) (domain.Project, error) {
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (domain.Project, error) {
		project, err := lockProjectForAudit(ctx, tx, id)
		if err != nil {
			return domain.Project{}, err
		}
		changes := domain.ProjectUpdateAuditMetadata{}
		if patch.Name != nil && *patch.Name != project.Name {
			project.Name, changes.NameChanged = *patch.Name, true
		}
		if patch.Slug != nil && *patch.Slug != project.Slug {
			project.Slug, changes.SlugChanged = *patch.Slug, true
		}
		if patch.SetDescription && !sameProjectDescription(project.Description, patch.Description) {
			project.Description, changes.DescriptionChanged = patch.Description, true
		}
		if patch.IsPublic != nil && *patch.IsPublic != project.IsPublic {
			project.IsPublic, changes.VisibilityChanged = *patch.IsPublic, true
		}
		if changes == (domain.ProjectUpdateAuditMetadata{}) {
			return project, nil
		}
		project.UpdatedAt = patch.UpdatedAt
		updated, err := updateProject(ctx, tx, project)
		if err != nil {
			return domain.Project{}, err
		}
		return updated, appendProjectAudit(ctx, tx, actor, updated.ID, domain.AuditProjectUpdate, updated.UpdatedAt, changes)
	})
}

func (r *ProjectRepository) DeleteAudited(ctx context.Context, id string, actor domain.AuditActor, now time.Time) error {
	_, err := auditTransaction(ctx, r.db, func(tx *sql.Tx) (bool, error) {
		project, lookupErr := lockProjectForAudit(ctx, tx, id)
		if lookupErr != nil {
			return false, lookupErr
		}
		if project.Slug == domain.DefaultProjectSlug {
			return false, repository.ErrDefaultProjectDeleteForbidden
		}
		if mappingErr := deleteProjectDirectoryMappings(ctx, tx, project.ID, actor, now); mappingErr != nil {
			return false, mappingErr
		}
		if deleteErr := deleteProject(ctx, tx, project.ID); deleteErr != nil {
			return false, deleteErr
		}
		return true, appendProjectAudit(ctx, tx, actor, project.ID, domain.AuditProjectDelete, now, nil)
	})
	return err
}

func lockProjectForAudit(ctx context.Context, tx *sql.Tx, id string) (domain.Project, error) {
	project, err := scanProject(tx.QueryRowContext(ctx, `SELECT id,name,slug,description,is_public,created_at,updated_at
		FROM projects WHERE id=$1 FOR UPDATE`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Project{}, repository.ErrProjectNotFound
	}
	return project, err
}

func sameProjectDescription(left, right *string) bool {
	return left == right || (left != nil && right != nil && *left == *right)
}

func appendProjectAudit(ctx context.Context, tx *sql.Tx, actor domain.AuditActor, id string, operation domain.AuditOperation, now time.Time, metadata domain.AuditMetadata) error {
	event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: domain.AuditTargetProject, ID: id}, operation, now)
	event.ProjectID, event.Metadata = id, metadata
	if operation != domain.AuditProjectDelete {
		event.Audience = domain.AuditAudienceProject
	}
	return appendAuditEvent(ctx, tx, event)
}

func scanProject(scanner rowScanner) (domain.Project, error) {
	var project domain.Project
	var description sql.NullString
	err := scanner.Scan(
		&project.ID,
		&project.Name,
		&project.Slug,
		&description,
		&project.IsPublic,
		&project.CreatedAt,
		&project.UpdatedAt,
	)
	if err != nil {
		return domain.Project{}, err
	}
	if description.Valid {
		project.Description = &description.String
	}
	return project, nil
}

func isProjectSlugConflict(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

func isProjectDeleteBlockedByJobs(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23503" && pgErr.ConstraintName == "fk_jobs_project_id"
	}
	return false
}

func uniqueProjectIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		trimmedID := strings.TrimSpace(id)
		if trimmedID == "" {
			continue
		}
		if _, parseErr := uuid.Parse(trimmedID); parseErr != nil {
			continue
		}
		if _, ok := seen[trimmedID]; ok {
			continue
		}
		seen[trimmedID] = struct{}{}
		result = append(result, trimmedID)
	}
	return result
}

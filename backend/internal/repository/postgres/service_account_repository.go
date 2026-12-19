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

type ServiceAccountRepository struct {
	db *sql.DB
}

func NewServiceAccountRepository(db *sql.DB) *ServiceAccountRepository {
	return &ServiceAccountRepository{db: db}
}

const selectServiceAccount = `SELECT sa.id, sa.slug, sa.display_name, sa.description, p.status,
	sa.created_by_principal_id, sa.created_at, GREATEST(sa.updated_at, p.updated_at)
	FROM service_accounts sa JOIN principals p ON p.service_account_profile_id = sa.id`

func (repo *ServiceAccountRepository) Create(ctx context.Context, account domain.ServiceAccount, actor domain.AuditActor) (domain.ServiceAccount, error) {
	if guardErr := rejectLocalRecoveryCredentialWrite(ctx, actor); guardErr != nil {
		return domain.ServiceAccount{}, guardErr
	}
	return serviceAccountTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.ServiceAccount, error) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO principals (id,kind,global_role,status,created_at,updated_at)
			VALUES ($1,'service_account','user','active',$2,$2)`, account.ID, account.CreatedAt); err != nil {
			return domain.ServiceAccount{}, err
		}
		_, profileErr := tx.ExecContext(ctx, `INSERT INTO service_accounts (id,slug,display_name,description,created_by_principal_id,created_at,updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$6)`, account.ID, account.Slug, account.DisplayName, account.Description, actor.PrincipalID, account.CreatedAt)
		if profileErr != nil {
			var pgErr *pgconn.PgError
			if errors.As(profileErr, &pgErr) && pgErr.ConstraintName == "service_accounts_slug_key" {
				return domain.ServiceAccount{}, repository.ErrServiceAccountSlugConflict
			}
			return domain.ServiceAccount{}, profileErr
		}
		if auditErr := appendAuditEvent(ctx, tx, serviceAccountEvent(actor, account.ID, domain.AuditServiceAccountCreate, account.CreatedAt)); auditErr != nil {
			return domain.ServiceAccount{}, auditErr
		}
		return scanServiceAccount(tx.QueryRowContext(ctx, selectServiceAccount+` WHERE sa.id=$1`, account.ID))
	})
}

func (repo *ServiceAccountRepository) Get(ctx context.Context, id string) (domain.ServiceAccount, error) {
	return scanServiceAccount(repo.db.QueryRowContext(ctx, selectServiceAccount+` WHERE sa.id=$1`, id))
}

func (repo *ServiceAccountRepository) List(ctx context.Context) ([]domain.ServiceAccount, error) {
	rows, err := repo.db.QueryContext(ctx, selectServiceAccount+` ORDER BY sa.slug`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	accounts := make([]domain.ServiceAccount, 0)
	for rows.Next() {
		account, scanErr := scanServiceAccount(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}

func (repo *ServiceAccountRepository) ListGrants(ctx context.Context, id string) ([]domain.ProjectMembership, error) {
	rows, err := repo.db.QueryContext(ctx, `SELECT pm.project_id, pm.principal_id, pm.role, pm.created_at, pm.updated_at
		FROM project_memberships pm JOIN service_accounts sa ON sa.id=pm.principal_id
		WHERE sa.id=$1 ORDER BY pm.project_id`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	grants := make([]domain.ProjectMembership, 0)
	for rows.Next() {
		grant, scanErr := scanProjectMembership(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

func (repo *ServiceAccountRepository) Update(ctx context.Context, id string, patch domain.ServiceAccountPatch, actor domain.AuditActor, now time.Time) (domain.ServiceAccount, error) {
	return serviceAccountTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.ServiceAccount, error) {
		account, err := lockServiceAccount(ctx, tx, id)
		if err != nil {
			return domain.ServiceAccount{}, err
		}
		nameChanged := patch.DisplayName != nil && *patch.DisplayName != account.DisplayName
		descriptionChanged := patch.DescriptionSet && !sameDescription(patch.Description, account.Description)
		if !nameChanged && !descriptionChanged {
			return account, nil
		}
		if _, updateErr := tx.ExecContext(ctx, `UPDATE service_accounts SET display_name=COALESCE($2,display_name),
			description=CASE WHEN $3 THEN $4 ELSE description END, updated_at=GREATEST(updated_at,$5) WHERE id=$1`,
			id, patch.DisplayName, patch.DescriptionSet, patch.Description, now); updateErr != nil {
			return domain.ServiceAccount{}, updateErr
		}
		event := serviceAccountEvent(actor, id, domain.AuditServiceAccountUpdate, now)
		event.Metadata = domain.ServiceAccountUpdateAuditMetadata{DisplayNameChanged: nameChanged, DescriptionChanged: descriptionChanged}
		if auditErr := appendAuditEvent(ctx, tx, event); auditErr != nil {
			return domain.ServiceAccount{}, auditErr
		}
		return scanServiceAccount(tx.QueryRowContext(ctx, selectServiceAccount+` WHERE sa.id=$1`, id))
	})
}

func (repo *ServiceAccountRepository) SetActive(ctx context.Context, id string, active bool, actor domain.AuditActor, now time.Time) (domain.ServiceAccount, error) {
	status, operation := domain.PrincipalStatusInactive, domain.AuditServiceAccountDisable
	if active {
		status, operation = domain.PrincipalStatusActive, domain.AuditServiceAccountReactivate
	}
	return serviceAccountTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.ServiceAccount, error) {
		account, err := lockServiceAccount(ctx, tx, id)
		if err != nil || account.Status == status {
			return account, err
		}
		if _, updateErr := tx.ExecContext(ctx, `UPDATE principals SET status=$2, updated_at=GREATEST(updated_at,$3) WHERE id=$1`, id, status, now); updateErr != nil {
			return domain.ServiceAccount{}, updateErr
		}
		event := serviceAccountEvent(actor, id, operation, now)
		if !active {
			result, revokeErr := tx.ExecContext(ctx, `UPDATE service_account_credentials
				SET revoked_at=GREATEST(created_at, clock_timestamp()) WHERE service_account_id=$1 AND revoked_at IS NULL`, id)
			if revokeErr != nil {
				return domain.ServiceAccount{}, revokeErr
			}
			count, countErr := result.RowsAffected()
			if countErr != nil {
				return domain.ServiceAccount{}, countErr
			}
			event.Metadata = domain.ServiceAccountDisableAuditMetadata{RevokedCredentialCount: count}
		}
		if auditErr := appendAuditEvent(ctx, tx, event); auditErr != nil {
			return domain.ServiceAccount{}, auditErr
		}
		return scanServiceAccount(tx.QueryRowContext(ctx, selectServiceAccount+` WHERE sa.id=$1`, id))
	})
}

func (repo *ServiceAccountRepository) GrantViewer(ctx context.Context, id string, projectID string, actor domain.AuditActor, now time.Time) (domain.ProjectMembership, error) {
	return serviceAccountTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.ProjectMembership, error) {
		if _, err := lockServiceAccount(ctx, tx, id); err != nil {
			return domain.ProjectMembership{}, err
		}
		grant, err := scanProjectMembership(tx.QueryRowContext(ctx, `INSERT INTO project_memberships (project_id,principal_id,role,created_at,updated_at)
			VALUES ($1,$2,'viewer',$3,$3) ON CONFLICT (project_id,principal_id) DO UPDATE
			SET role='viewer', updated_at=GREATEST(project_memberships.updated_at,EXCLUDED.updated_at) WHERE project_memberships.role <> 'viewer'
			RETURNING project_id,principal_id,role,created_at,updated_at`, projectID, id, now))
		if errors.Is(err, sql.ErrNoRows) {
			return scanProjectMembership(tx.QueryRowContext(ctx, `SELECT project_id,principal_id,role,created_at,updated_at
				FROM project_memberships WHERE project_id=$1 AND principal_id=$2`, projectID, id))
		}
		if err != nil {
			return domain.ProjectMembership{}, mapProjectMembershipWriteError(err)
		}
		event := serviceAccountEvent(actor, id, domain.AuditServiceAccountGrant, now)
		event.Target = domain.MembershipAuditTarget(id)
		event.ProjectID, event.Audience = projectID, domain.AuditAudienceProject
		return grant, appendAuditEvent(ctx, tx, event)
	})
}

func (repo *ServiceAccountRepository) RemoveGrant(ctx context.Context, id string, projectID string, actor domain.AuditActor, now time.Time) error {
	_, err := serviceAccountTransaction(ctx, repo.db, func(tx *sql.Tx) (bool, error) {
		if _, lockErr := lockServiceAccount(ctx, tx, id); lockErr != nil {
			return false, lockErr
		}
		result, deleteErr := tx.ExecContext(ctx, `DELETE FROM project_memberships WHERE project_id=$1 AND principal_id=$2`, projectID, id)
		if deleteErr != nil {
			return false, deleteErr
		}
		count, countErr := result.RowsAffected()
		if countErr != nil || count == 0 {
			return false, countErr
		}
		event := serviceAccountEvent(actor, id, domain.AuditServiceAccountRemove, now)
		event.Target = domain.MembershipAuditTarget(id)
		event.ProjectID, event.Audience = projectID, domain.AuditAudienceProject
		return true, appendAuditEvent(ctx, tx, event)
	})
	return err
}

func scanServiceAccount(scanner rowScanner) (domain.ServiceAccount, error) {
	var account domain.ServiceAccount
	err := scanner.Scan(&account.ID, &account.Slug, &account.DisplayName, &account.Description, &account.Status,
		&account.CreatedByPrincipalID, &account.CreatedAt, &account.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ServiceAccount{}, repository.ErrServiceAccountNotFound
	}
	return account, err
}

func lockServiceAccount(ctx context.Context, tx *sql.Tx, id string) (domain.ServiceAccount, error) {
	var lockedID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM principals WHERE service_account_profile_id=$1 FOR UPDATE`, id).Scan(&lockedID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ServiceAccount{}, repository.ErrServiceAccountNotFound
	}
	if err != nil {
		return domain.ServiceAccount{}, err
	}
	return scanServiceAccount(tx.QueryRowContext(ctx, selectServiceAccount+` WHERE sa.id=$1`, lockedID))
}

func sameDescription(left *string, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func serviceAccountTransaction[T any](ctx context.Context, db *sql.DB, mutate func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := mutate(tx)
	if err != nil {
		return zero, err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return zero, commitErr
	}
	return result, nil
}

func serviceAccountEvent(actor domain.AuditActor, id string, operation domain.AuditOperation, now time.Time) domain.AuditEvent {
	return domain.NewAuditEvent(actor, domain.PrincipalAuditTarget(id), operation, now)
}

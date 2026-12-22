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

type SCMConnectionRepository struct {
	db           *sql.DB
	requireAudit bool
}

func NewSCMConnectionRepository(db *sql.DB) *SCMConnectionRepository {
	return &SCMConnectionRepository{db: db}
}

func NewAuditedSCMConnectionRepository(db *sql.DB) *SCMConnectionRepository {
	return &SCMConnectionRepository{db: db, requireAudit: true}
}

func (r *SCMConnectionRepository) ListProjectGrants(ctx context.Context, connectionID string) ([]domain.SCMProjectConnectionGrant, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT g.project_id, g.created_at
		FROM scm_connections c LEFT JOIN scm_project_connection_grants g ON g.connection_id = c.id
		WHERE c.id = $1 ORDER BY g.project_id`, connectionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	grants := []domain.SCMProjectConnectionGrant{}
	found := false
	for rows.Next() {
		found = true
		var projectID sql.NullString
		var createdAt sql.NullTime
		if scanErr := rows.Scan(&projectID, &createdAt); scanErr != nil {
			return nil, scanErr
		}
		if projectID.Valid {
			grants = append(grants, domain.SCMProjectConnectionGrant{ProjectID: projectID.String, ConnectionID: connectionID, CreatedAt: createdAt.Time.UTC()})
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}
	if !found {
		return nil, repository.ErrSCMConnectionNotFound
	}
	return grants, nil
}

func (r *SCMConnectionRepository) HasProjectGrant(ctx context.Context, projectID, connectionID string) (bool, error) {
	return hasSCMProjectGrant(ctx, r.db, projectID, connectionID)
}

func hasSCMProjectGrant(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID, connectionID string) (bool, error) {
	var found bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM scm_project_connection_grants
		WHERE project_id = $1 AND connection_id = $2)`, projectID, connectionID).Scan(&found)
	return found, err
}

func lockSCMProjectAccess(ctx context.Context, tx *sql.Tx, projectID string, identity domain.RepositoryIdentitySnapshot) error {
	if err := lockSCMAccessParents(ctx, tx, projectID, identity); err != nil {
		return err
	}
	granted, err := hasSCMProjectGrant(ctx, tx, projectID, identity.SCMConnectionID)
	if err != nil {
		return err
	}
	if !granted {
		return repository.ErrSCMProjectAccessDenied
	}
	return nil
}

func lockSCMAccessParents(ctx context.Context, tx *sql.Tx, projectID string, identity domain.RepositoryIdentitySnapshot) error {
	if identity.Validate() != nil {
		return repository.ErrSCMProjectAccessDenied
	}
	return lockEnabledSCMParents(ctx, tx, projectID, identity.SCMConnectionID)
}

func lockEnabledSCMParents(ctx context.Context, tx *sql.Tx, projectID, connectionID string) error {
	var enabled bool
	if lockErr := tx.QueryRowContext(ctx, `SELECT enabled FROM scm_connections WHERE id=$1 FOR SHARE`, connectionID).Scan(&enabled); lockErr != nil {
		if errors.Is(lockErr, sql.ErrNoRows) {
			return repository.ErrSCMProjectAccessDenied
		}
		return lockErr
	}
	if !enabled {
		return repository.ErrSCMProjectAccessDenied
	}
	var present int
	if projectErr := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id=$1 FOR KEY SHARE`, projectID).Scan(&present); projectErr != nil {
		if errors.Is(projectErr, sql.ErrNoRows) {
			return repository.ErrSCMProjectAccessDenied
		}
		return projectErr
	}
	return nil
}

func lockExecutionGrant(ctx context.Context, tx *sql.Tx, build domain.Build) (domain.RepositoryIdentitySnapshot, string, error) {
	identity, required, err := repository.ExecutionSCMIdentity(build)
	if err != nil || !required {
		return identity, "", err
	}
	incarnation, err := lockSCMGrantIncarnation(ctx, tx, build.ProjectID, identity)
	return identity, incarnation, err
}

func lockSCMGrantIncarnation(ctx context.Context, tx *sql.Tx, projectID string, identity domain.RepositoryIdentitySnapshot) (string, error) {
	if identity.Validate() != nil {
		return "", repository.ErrSCMProjectAccessDenied
	}
	return lockProjectConnectionIncarnation(ctx, tx, projectID, identity.SCMConnectionID, "")
}

func (r *SCMConnectionRepository) ListProjectConnections(ctx context.Context, projectID string, limit int, offset int64) ([]domain.SCMConnection, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT c.id, c.display_name, c.provider, c.web_base_url
		FROM scm_project_connection_grants g JOIN scm_connections c ON c.id = g.connection_id
		WHERE g.project_id = $1 AND c.enabled AND c.provider = 'github'
		ORDER BY g.connection_id LIMIT $2 OFFSET $3`, projectID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]domain.SCMConnection, 0)
	for rows.Next() {
		var item domain.SCMConnection
		if scanErr := rows.Scan(&item.ID, &item.DisplayName, &item.Provider, &item.WebBaseURL); scanErr != nil {
			return nil, scanErr
		}
		item.Enabled = true
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *SCMConnectionRepository) AuthorizeProjectConnection(ctx context.Context, projectID, connectionID, expected string) (string, error) {
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (string, error) {
		return lockProjectConnectionIncarnation(ctx, tx, projectID, connectionID, expected)
	})
}

func lockProjectConnectionIncarnation(ctx context.Context, tx *sql.Tx, projectID, connectionID, expected string) (string, error) {
	if lockErr := lockEnabledSCMParents(ctx, tx, projectID, connectionID); lockErr != nil {
		return "", lockErr
	}
	var incarnation string
	readErr := tx.QueryRowContext(ctx, `SELECT incarnation_id FROM scm_project_connection_grants WHERE project_id=$1 AND connection_id=$2`, projectID, connectionID).Scan(&incarnation)
	if errors.Is(readErr, sql.ErrNoRows) || (readErr == nil && (incarnation == "" || (expected != "" && expected != incarnation))) {
		return "", repository.ErrSCMProjectAccessDenied
	}
	return incarnation, readErr
}

func (r *SCMConnectionRepository) AuthorizeSCMRuntime(ctx context.Context, projectID string, identity domain.RepositoryIdentitySnapshot, expectedIncarnation string) (string, error) {
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (string, error) {
		incarnation, err := lockSCMGrantIncarnation(ctx, tx, projectID, identity)
		if err != nil {
			return "", err
		}
		if expectedIncarnation != "" && incarnation != expectedIncarnation {
			return "", repository.ErrSCMProjectAccessDenied
		}
		if _, lockErr := lockAuthorizedSCMRepository(ctx, tx, identity); lockErr != nil {
			return "", lockErr
		}
		return incarnation, nil
	})
}

func lockAuthorizedSCMRepository(ctx context.Context, tx *sql.Tx, identity domain.RepositoryIdentitySnapshot) (string, error) {
	var cloneURL string
	err := tx.QueryRowContext(ctx, `SELECT clone_url FROM scm_registered_repositories
		WHERE id=$1 AND connection_id=$2 AND provider_repository_id=$3 AND NOT disabled FOR SHARE`,
		identity.RegisteredRepositoryID, identity.SCMConnectionID, identity.ProviderRepositoryID).Scan(&cloneURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", repository.ErrSCMProjectAccessDenied
	}
	return cloneURL, err
}

type scmProjectGrantResult struct {
	grant   domain.SCMProjectConnectionGrant
	created bool
}

func (r *SCMConnectionRepository) GrantProjectAudited(ctx context.Context, grant domain.SCMProjectConnectionGrant) (domain.SCMProjectConnectionGrant, bool, error) {
	result, err := auditTransaction(ctx, r.db, func(tx *sql.Tx) (scmProjectGrantResult, error) {
		if lockErr := lockSCMProjectGrantParents(ctx, tx, grant.ProjectID, grant.ConnectionID); lockErr != nil {
			return scmProjectGrantResult{}, lockErr
		}
		created, writeErr := tx.ExecContext(ctx, `INSERT INTO scm_project_connection_grants (project_id, connection_id, created_at)
			VALUES ($1, $2, $3) ON CONFLICT (project_id, connection_id) DO NOTHING`, grant.ProjectID, grant.ConnectionID, grant.CreatedAt)
		if writeErr != nil {
			return scmProjectGrantResult{}, writeErr
		}
		count, countErr := created.RowsAffected()
		if countErr != nil {
			return scmProjectGrantResult{}, countErr
		}
		if readErr := tx.QueryRowContext(ctx, `SELECT created_at FROM scm_project_connection_grants
			WHERE project_id = $1 AND connection_id = $2`, grant.ProjectID, grant.ConnectionID).Scan(&grant.CreatedAt); readErr != nil {
			return scmProjectGrantResult{}, readErr
		}
		grant.CreatedAt = grant.CreatedAt.UTC()
		if count != 0 {
			if auditErr := appendResourceAudit(ctx, tx, domain.AuditTargetSCMProjectConnectionGrant, grant.ConnectionID, grant.ProjectID,
				domain.AuditSCMProjectConnectionGrant, grant.CreatedAt, domain.AuditAudienceSystem); auditErr != nil {
				return scmProjectGrantResult{}, auditErr
			}
		}
		return scmProjectGrantResult{grant: grant, created: count != 0}, nil
	})
	return result.grant, result.created, err
}

func (r *SCMConnectionRepository) RevokeProjectAudited(ctx context.Context, projectID, connectionID string, now time.Time) error {
	_, err := auditTransaction(ctx, r.db, func(tx *sql.Tx) (struct{}, error) {
		if lockErr := lockSCMProjectGrantParents(ctx, tx, projectID, connectionID); lockErr != nil {
			return struct{}{}, lockErr
		}
		deleted, deleteErr := tx.ExecContext(ctx, `DELETE FROM scm_project_connection_grants WHERE project_id = $1 AND connection_id = $2`, projectID, connectionID)
		if deleteErr != nil {
			return struct{}{}, deleteErr
		}
		count, countErr := deleted.RowsAffected()
		if countErr != nil || count == 0 {
			return struct{}{}, countErr
		}
		return struct{}{}, appendResourceAudit(ctx, tx, domain.AuditTargetSCMProjectConnectionGrant, connectionID, projectID,
			domain.AuditSCMProjectConnectionRevoke, now, domain.AuditAudienceSystem)
	})
	return err
}

func lockSCMProjectGrantParents(ctx context.Context, tx *sql.Tx, projectID, connectionID string) error {
	var present int
	if lockErr := tx.QueryRowContext(ctx, `SELECT 1 FROM scm_connections WHERE id = $1 FOR UPDATE`, connectionID).Scan(&present); lockErr != nil {
		if errors.Is(lockErr, sql.ErrNoRows) {
			return repository.ErrSCMConnectionNotFound
		}
		return lockErr
	}
	projectErr := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR KEY SHARE`, projectID).Scan(&present)
	if errors.Is(projectErr, sql.ErrNoRows) {
		return repository.ErrProjectNotFound
	}
	return projectErr
}

const scmConnectionColumns = `c.id, c.provider, c.display_name, c.deployment_kind, c.api_base_url, c.web_base_url, c.enabled, c.health_status, c.health_summary, c.last_health_checked_at, c.created_at, c.updated_at,
	ga.id, ga.app_id, ga.display_name, ga.api_base_url, ga.web_base_url, ga.private_key_secret_ref, ga.webhook_secret_ref, ga.created_at, ga.updated_at,
	gi.connection_id, gi.app_registration_id, gi.installation_id, gi.account_login, gi.account_type, gi.account_id, gi.created_at, gi.updated_at`

func (r *SCMConnectionRepository) CreateGitHubAppRegistration(ctx context.Context, registration domain.GitHubAppRegistration) (domain.GitHubAppRegistration, error) {
	if guardErr := rejectLocalRecoveryCredentialWrite(ctx, domain.AuditActor{}); guardErr != nil {
		return domain.GitHubAppRegistration{}, guardErr
	}
	if !r.requireAudit {
		return insertGitHubAppRegistration(ctx, r.db, registration)
	}
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (domain.GitHubAppRegistration, error) {
		created, err := insertGitHubAppRegistration(ctx, tx, registration)
		if err != nil {
			return domain.GitHubAppRegistration{}, err
		}
		return created, appendResourceAudit(ctx, tx, domain.AuditTargetSCMApp, created.ID, "", domain.AuditSCMAppCreate, created.CreatedAt, domain.AuditAudienceSystem)
	})
}

func insertGitHubAppRegistration(ctx context.Context, db projectQuerier, registration domain.GitHubAppRegistration) (domain.GitHubAppRegistration, error) {
	registration = registration.Normalize()
	if err := registration.Validate(); err != nil {
		return domain.GitHubAppRegistration{}, err
	}

	const query = `
		INSERT INTO github_app_registrations (
			id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at
	`
	created, err := scanGitHubAppRegistration(db.QueryRowContext(ctx, query,
		registration.ID,
		registration.AppID,
		registration.DisplayName,
		registration.APIBaseURL,
		registration.WebBaseURL,
		registration.PrivateKeySecretRef,
		registration.WebhookSecretRef,
		registration.CreatedAt,
		registration.UpdatedAt,
	))
	if err != nil {
		if isSCMConnectionUniqueViolation(err, "github_app_registrations_app_id_api_base_url_web_base_url_key") || isSCMConnectionUniqueViolation(err, "github_app_registrations_pkey") {
			return domain.GitHubAppRegistration{}, repository.ErrSCMGitHubAppRegistrationConflict
		}
		return domain.GitHubAppRegistration{}, err
	}
	return created, nil
}

func (r *SCMConnectionRepository) ListGitHubAppRegistrations(ctx context.Context) ([]domain.GitHubAppRegistration, error) {
	const query = `
		SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at
		FROM github_app_registrations
		ORDER BY created_at DESC, id DESC
	`
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]domain.GitHubAppRegistration, 0)
	for rows.Next() {
		item, scanErr := scanGitHubAppRegistration(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (r *SCMConnectionRepository) GetGitHubAppRegistrationByID(ctx context.Context, id string) (domain.GitHubAppRegistration, error) {
	const query = `
		SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at
		FROM github_app_registrations
		WHERE id = $1
	`
	registration, err := scanGitHubAppRegistration(r.db.QueryRowContext(ctx, query, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.GitHubAppRegistration{}, repository.ErrSCMGitHubAppRegistrationNotFound
		}
		return domain.GitHubAppRegistration{}, err
	}
	return registration, nil
}

func (r *SCMConnectionRepository) CreateGitHubAppInstallationConnection(ctx context.Context, detail domain.SCMConnectionDetail) (domain.SCMConnectionDetail, error) {
	if guardErr := rejectLocalRecoveryCredentialWrite(ctx, domain.AuditActor{}); guardErr != nil {
		return domain.SCMConnectionDetail{}, guardErr
	}
	detail = detail.Normalize()
	if err := detail.Validate(); err != nil {
		return domain.SCMConnectionDetail{}, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.SCMConnectionDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()

	registration, err := getGitHubAppRegistrationForUpdate(ctx, tx, detail.GitHubAppRegistration.ID)
	if err != nil {
		return domain.SCMConnectionDetail{}, err
	}

	const insertConnectionQuery = `
		INSERT INTO scm_connections (
			id, provider, display_name, deployment_kind, api_base_url, web_base_url, enabled, health_status, health_summary, last_health_checked_at, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`
	_, err = tx.ExecContext(ctx, insertConnectionQuery,
		detail.Connection.ID,
		string(detail.Connection.Provider),
		detail.Connection.DisplayName,
		string(detail.Connection.DeploymentKind),
		detail.Connection.APIBaseURL,
		detail.Connection.WebBaseURL,
		detail.Connection.Enabled,
		string(detail.Connection.HealthStatus),
		detail.Connection.HealthSummary,
		detail.Connection.LastHealthCheckedAt,
		detail.Connection.CreatedAt,
		detail.Connection.UpdatedAt,
	)
	if err != nil {
		if isSCMConnectionUniqueViolation(err, "scm_connections_pkey") {
			return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionConflict
		}
		return domain.SCMConnectionDetail{}, err
	}

	installation := *detail.GitHubAppInstallation
	const insertInstallationQuery = `
		INSERT INTO github_app_installations (
			connection_id, app_registration_id, installation_id, account_login, account_type, account_id, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`
	_, err = tx.ExecContext(ctx, insertInstallationQuery,
		installation.ConnectionID,
		installation.AppRegistrationID,
		installation.InstallationID,
		installation.AccountLogin,
		installation.AccountType,
		installation.AccountID,
		installation.CreatedAt,
		installation.UpdatedAt,
	)
	if err != nil {
		if isSCMConnectionUniqueViolation(err, "github_app_installations_app_registration_id_installation_id_key") {
			return domain.SCMConnectionDetail{}, repository.ErrSCMGitHubAppInstallationConflict
		}
		return domain.SCMConnectionDetail{}, err
	}

	if r.requireAudit {
		if auditErr := appendResourceAudit(ctx, tx, domain.AuditTargetSCMConnection, detail.Connection.ID, "",
			domain.AuditSCMConnectionCreate, detail.Connection.CreatedAt, domain.AuditAudienceSystem); auditErr != nil {
			return domain.SCMConnectionDetail{}, auditErr
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return domain.SCMConnectionDetail{}, commitErr
	}
	return domain.SCMConnectionDetail{Connection: detail.Connection, GitHubAppRegistration: &registration, GitHubAppInstallation: &installation}, nil
}

func (r *SCMConnectionRepository) GetGitHubAppInstallationConnection(ctx context.Context, registrationID string, installationID string) (domain.SCMConnectionDetail, error) {
	const query = `
		SELECT ` + scmConnectionColumns + `
		FROM github_app_installations gi
		JOIN scm_connections c ON c.id = gi.connection_id
		JOIN github_app_registrations ga ON ga.id = gi.app_registration_id
		WHERE gi.app_registration_id = $1 AND gi.installation_id = $2
	`
	item, err := scanSCMConnectionDetail(r.db.QueryRowContext(ctx, query, registrationID, installationID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionNotFound
		}
		return domain.SCMConnectionDetail{}, err
	}
	return item, nil
}

func (r *SCMConnectionRepository) List(ctx context.Context) ([]domain.SCMConnectionDetail, error) {
	const query = `
		SELECT ` + scmConnectionColumns + `
		FROM scm_connections c
		LEFT JOIN github_app_installations gi ON gi.connection_id = c.id
		LEFT JOIN github_app_registrations ga ON ga.id = gi.app_registration_id
		ORDER BY c.created_at DESC, c.id DESC
	`
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]domain.SCMConnectionDetail, 0)
	for rows.Next() {
		item, scanErr := scanSCMConnectionDetail(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (r *SCMConnectionRepository) GetByID(ctx context.Context, id string) (domain.SCMConnectionDetail, error) {
	return getSCMConnectionByID(ctx, r.db, id)
}

func getSCMConnectionByID(ctx context.Context, db projectQuerier, id string) (domain.SCMConnectionDetail, error) {
	const query = `
		SELECT ` + scmConnectionColumns + `
		FROM scm_connections c
		LEFT JOIN github_app_installations gi ON gi.connection_id = c.id
		LEFT JOIN github_app_registrations ga ON ga.id = gi.app_registration_id
		WHERE c.id = $1
	`
	item, err := scanSCMConnectionDetail(db.QueryRowContext(ctx, query, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionNotFound
		}
		return domain.SCMConnectionDetail{}, err
	}
	return item, nil
}

func (r *SCMConnectionRepository) SetEnabled(ctx context.Context, id string, enabled bool, updatedAt time.Time) (domain.SCMConnectionDetail, error) {
	if r.requireAudit {
		return auditTransaction(ctx, r.db, func(tx *sql.Tx) (domain.SCMConnectionDetail, error) {
			var changedID string
			changeErr := tx.QueryRowContext(ctx, `UPDATE scm_connections SET enabled=$2, updated_at=$3
				WHERE id=$1 AND enabled IS DISTINCT FROM $2 RETURNING id`, id, enabled, updatedAt.UTC()).Scan(&changedID)
			if changeErr != nil && !errors.Is(changeErr, sql.ErrNoRows) {
				return domain.SCMConnectionDetail{}, changeErr
			}
			detail, err := getSCMConnectionByID(ctx, tx, id)
			if err != nil || changedID == "" {
				return detail, err
			}
			return detail, appendResourceAudit(ctx, tx, domain.AuditTargetSCMConnection, changedID, "",
				domain.AuditSCMConnectionChange, updatedAt, domain.AuditAudienceSystem)
		})
	}
	const query = `
		UPDATE scm_connections
		SET enabled = $2, updated_at = $3
		WHERE id = $1
		RETURNING id
	`
	var returnedID string
	if err := r.db.QueryRowContext(ctx, query, id, enabled, updatedAt.UTC()).Scan(&returnedID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionNotFound
		}
		return domain.SCMConnectionDetail{}, err
	}
	return r.GetByID(ctx, returnedID)
}

func (r *SCMConnectionRepository) UpdateHealth(ctx context.Context, id string, status domain.SCMConnectionHealthStatus, summary *string, checkedAt time.Time, updatedAt time.Time) (domain.SCMConnectionDetail, error) {
	const query = `
		UPDATE scm_connections
		SET health_status = $2, health_summary = $3, last_health_checked_at = $4, updated_at = $5
		WHERE id = $1
		RETURNING id
	`
	var returnedID string
	if err := r.db.QueryRowContext(ctx, query, id, string(status), summary, checkedAt.UTC(), updatedAt.UTC()).Scan(&returnedID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionNotFound
		}
		return domain.SCMConnectionDetail{}, err
	}
	return r.GetByID(ctx, returnedID)
}

func getGitHubAppRegistrationForUpdate(ctx context.Context, tx *sql.Tx, registrationID string) (domain.GitHubAppRegistration, error) {
	const query = `
		SELECT id, app_id, display_name, api_base_url, web_base_url, private_key_secret_ref, webhook_secret_ref, created_at, updated_at
		FROM github_app_registrations
		WHERE id = $1
		FOR UPDATE
	`
	registration, err := scanGitHubAppRegistration(tx.QueryRowContext(ctx, query, registrationID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.GitHubAppRegistration{}, repository.ErrSCMGitHubAppRegistrationNotFound
		}
		return domain.GitHubAppRegistration{}, err
	}
	return registration, nil
}

type scmConnectionDetailScanner interface{ Scan(dest ...any) error }

func scanSCMConnectionDetail(scanner scmConnectionDetailScanner) (domain.SCMConnectionDetail, error) {
	var detail domain.SCMConnectionDetail
	var provider string
	var deploymentKind string
	var healthStatus string
	var connectionHealthSummary sql.NullString
	var connectionLastHealthCheckedAt sql.NullTime
	var registrationID sql.NullString
	var registrationAppID sql.NullString
	var registrationDisplayName sql.NullString
	var registrationAPIBaseURL sql.NullString
	var registrationWebBaseURL sql.NullString
	var registrationPrivateKeySecretRef sql.NullString
	var registrationWebhookSecretRef sql.NullString
	var registrationCreatedAt sql.NullTime
	var registrationUpdatedAt sql.NullTime
	var installationConnectionID sql.NullString
	var installationAppRegistrationID sql.NullString
	var installationID sql.NullString
	var installationAccountLogin sql.NullString
	var installationAccountType sql.NullString
	var installationAccountID sql.NullString
	var installationCreatedAt sql.NullTime
	var installationUpdatedAt sql.NullTime
	if err := scanner.Scan(
		&detail.Connection.ID,
		&provider,
		&detail.Connection.DisplayName,
		&deploymentKind,
		&detail.Connection.APIBaseURL,
		&detail.Connection.WebBaseURL,
		&detail.Connection.Enabled,
		&healthStatus,
		&connectionHealthSummary,
		&connectionLastHealthCheckedAt,
		&detail.Connection.CreatedAt,
		&detail.Connection.UpdatedAt,
		&registrationID,
		&registrationAppID,
		&registrationDisplayName,
		&registrationAPIBaseURL,
		&registrationWebBaseURL,
		&registrationPrivateKeySecretRef,
		&registrationWebhookSecretRef,
		&registrationCreatedAt,
		&registrationUpdatedAt,
		&installationConnectionID,
		&installationAppRegistrationID,
		&installationID,
		&installationAccountLogin,
		&installationAccountType,
		&installationAccountID,
		&installationCreatedAt,
		&installationUpdatedAt,
	); err != nil {
		return domain.SCMConnectionDetail{}, err
	}
	detail.Connection.Provider = domain.SCMProvider(provider)
	detail.Connection.DeploymentKind = domain.SCMDeploymentKind(deploymentKind)
	detail.Connection.HealthStatus = domain.SCMConnectionHealthStatus(healthStatus)
	if connectionHealthSummary.Valid {
		value := connectionHealthSummary.String
		detail.Connection.HealthSummary = &value
	}
	if connectionLastHealthCheckedAt.Valid {
		value := connectionLastHealthCheckedAt.Time
		detail.Connection.LastHealthCheckedAt = &value
	}
	if registrationID.Valid {
		registration := domain.GitHubAppRegistration{
			ID:                  registrationID.String,
			AppID:               registrationAppID.String,
			APIBaseURL:          registrationAPIBaseURL.String,
			WebBaseURL:          registrationWebBaseURL.String,
			PrivateKeySecretRef: registrationPrivateKeySecretRef.String,
			WebhookSecretRef:    registrationWebhookSecretRef.String,
		}
		if registrationDisplayName.Valid {
			value := registrationDisplayName.String
			registration.DisplayName = &value
		}
		if registrationCreatedAt.Valid {
			registration.CreatedAt = registrationCreatedAt.Time
		}
		if registrationUpdatedAt.Valid {
			registration.UpdatedAt = registrationUpdatedAt.Time
		}
		detail.GitHubAppRegistration = &registration
	}
	if installationConnectionID.Valid {
		installation := domain.GitHubAppInstallation{
			ConnectionID:      installationConnectionID.String,
			AppRegistrationID: installationAppRegistrationID.String,
			InstallationID:    installationID.String,
			AccountLogin:      installationAccountLogin.String,
			AccountType:       installationAccountType.String,
			AccountID:         installationAccountID.String,
		}
		if installationCreatedAt.Valid {
			installation.CreatedAt = installationCreatedAt.Time
		}
		if installationUpdatedAt.Valid {
			installation.UpdatedAt = installationUpdatedAt.Time
		}
		detail.GitHubAppInstallation = &installation
	}
	return detail.Normalize(), nil
}

type githubAppRegistrationScanner interface{ Scan(dest ...any) error }

func scanGitHubAppRegistration(scanner githubAppRegistrationScanner) (domain.GitHubAppRegistration, error) {
	var registration domain.GitHubAppRegistration
	var displayName sql.NullString
	if err := scanner.Scan(
		&registration.ID,
		&registration.AppID,
		&displayName,
		&registration.APIBaseURL,
		&registration.WebBaseURL,
		&registration.PrivateKeySecretRef,
		&registration.WebhookSecretRef,
		&registration.CreatedAt,
		&registration.UpdatedAt,
	); err != nil {
		return domain.GitHubAppRegistration{}, err
	}
	if displayName.Valid {
		value := displayName.String
		registration.DisplayName = &value
	}
	return registration.Normalize(), nil
}

func isSCMConnectionUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}

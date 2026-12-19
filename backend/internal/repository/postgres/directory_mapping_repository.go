package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var ErrDirectoryScopeConflict = errors.New("directory registration is pinned to a different provider or tenant")

type DirectoryRepository struct{ db *sql.DB }

func NewDirectoryRepository(db *sql.DB) *DirectoryRepository { return &DirectoryRepository{db: db} }

func (repo *DirectoryRepository) PinScope(ctx context.Context, scope domain.DirectoryScope) error {
	_, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (struct{}, error) {
		if lockErr := lockAuthProviderCatalog(ctx, tx, false); lockErr != nil {
			return struct{}{}, lockErr
		}
		var conflict bool
		if readErr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM oidc_registrations WHERE id=$1
			AND ($2 <> 'google_workspace' OR issuer <> 'https://accounts.google.com' OR directory_tenant <> $3))`,
			scope.RegistrationID, scope.Provider, scope.TenantID).Scan(&conflict); readErr != nil {
			return struct{}{}, readErr
		}
		if conflict {
			return struct{}{}, ErrDirectoryScopeConflict
		}
		if _, writeErr := tx.ExecContext(ctx, `INSERT INTO directory_registrations (registration_id,provider,tenant_id)
			VALUES ($1,$2,$3) ON CONFLICT (registration_id) DO NOTHING`, scope.RegistrationID, scope.Provider, scope.TenantID); writeErr != nil {
			return struct{}{}, writeErr
		}
		var matches bool
		if readErr := tx.QueryRowContext(ctx, `SELECT provider=$2 AND tenant_id=$3 FROM directory_registrations
			WHERE registration_id=$1`, scope.RegistrationID, scope.Provider, scope.TenantID).Scan(&matches); readErr != nil {
			return struct{}{}, readErr
		}
		if !matches {
			return struct{}{}, ErrDirectoryScopeConflict
		}
		return struct{}{}, nil
	})
	return err
}

func (repo *DirectoryRepository) PinnedGoogleRegistration(ctx context.Context, id string) (domain.OIDCRegistrationPin, error) {
	var pin domain.OIDCRegistrationPin
	err := repo.db.QueryRowContext(ctx, `SELECT pin.id, pin.issuer, pin.tenant, pin.hosted_domain, pin.directory_tenant
		FROM oidc_registrations pin
		WHERE pin.issuer='https://accounts.google.com' AND pin.directory_tenant<>''
		AND (pin.id=$1 OR ($1='' AND EXISTS (
			SELECT FROM directory_registrations WHERE provider='google_workspace'
			HAVING count(*)=1 AND min(registration_id)=pin.id AND min(tenant_id)=pin.directory_tenant
		)))`, id).Scan(&pin.RegistrationID, &pin.Issuer, &pin.Tenant, &pin.HostedDomain, &pin.DirectoryTenant)
	return pin, err
}

func (repo *DirectoryRepository) CreateMapping(ctx context.Context, mapping domain.DirectoryMapping, actor domain.AuditActor, now time.Time) (domain.DirectoryMapping, error) {
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.DirectoryMapping, error) {
		mapping.ID, mapping.Revision = uuid.NewString(), 1
		if _, err := tx.ExecContext(ctx, `INSERT INTO directory_mappings (id,registration_id,provider,tenant_id,group_id,project_id,role)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`, mapping.ID, mapping.RegistrationID, mapping.Provider, mapping.TenantID,
			mapping.GroupID, mapping.ProjectID, mapping.Role); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) {
				switch pgErr.ConstraintName {
				case "directory_mappings_registration_id_group_id_project_id_key":
					return domain.DirectoryMapping{}, repository.ErrDirectoryMappingConflict
				case "directory_mappings_project_id_fkey":
					return domain.DirectoryMapping{}, repository.ErrProjectNotFound
				}
			}
			return domain.DirectoryMapping{}, err
		}
		return mapping, directoryMappingAudit(ctx, tx, mapping, actor, domain.AuditDirectoryMappingCreate,
			domain.DirectoryMappingAuditMetadata{After: mapping.Role}, now)
	})
}

func (repo *DirectoryRepository) ChangeMappingRole(ctx context.Context, scope domain.DirectoryScope, id string, revision int64, role domain.ProjectMemberRole, actor domain.AuditActor, now time.Time) (domain.DirectoryMapping, error) {
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) (domain.DirectoryMapping, error) {
		mapping, err := lockDirectoryMapping(ctx, tx, scope, id, revision)
		if err != nil || mapping.Role == role {
			return mapping, err
		}
		if _, updateErr := tx.ExecContext(ctx, `UPDATE directory_mappings SET role=$2, revision=revision+1 WHERE id=$1`, id, role); updateErr != nil {
			return domain.DirectoryMapping{}, updateErr
		}
		if clearErr := clearDirectoryMappingEvidence(ctx, tx, mapping, now); clearErr != nil {
			return domain.DirectoryMapping{}, clearErr
		}
		metadata := domain.DirectoryMappingAuditMetadata{Before: mapping.Role, After: role}
		mapping.Role, mapping.Revision = role, revision+1
		return mapping, directoryMappingAudit(ctx, tx, mapping, actor, domain.AuditDirectoryMappingUpdate, metadata, now)
	})
}

func (repo *DirectoryRepository) DeleteMapping(ctx context.Context, scope domain.DirectoryScope, id string, revision int64, actor domain.AuditActor, now time.Time) error {
	_, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (bool, error) {
		mapping, lockErr := lockDirectoryMapping(ctx, tx, scope, id, revision)
		if lockErr != nil {
			return false, lockErr
		}
		return true, deleteDirectoryMapping(ctx, tx, mapping, actor, now)
	})
	return err
}

func lockDirectoryMapping(ctx context.Context, tx *sql.Tx, scope domain.DirectoryScope, id string, revision int64) (domain.DirectoryMapping, error) {
	var mapping domain.DirectoryMapping
	mapping.ID, mapping.Revision = id, revision
	err := tx.QueryRowContext(ctx, `SELECT registration_id,provider,tenant_id,group_id,project_id,role
		FROM directory_mappings WHERE id=$1 AND revision=$2 AND registration_id=$3 AND provider=$4 AND tenant_id=$5 FOR UPDATE`,
		id, revision, scope.RegistrationID, scope.Provider, scope.TenantID).
		Scan(&mapping.RegistrationID, &mapping.Provider, &mapping.TenantID, &mapping.GroupID, &mapping.ProjectID, &mapping.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DirectoryMapping{}, repository.ErrDirectoryMappingRevision
	}
	return mapping, err
}

func deleteDirectoryMapping(ctx context.Context, tx *sql.Tx, mapping domain.DirectoryMapping, actor domain.AuditActor, now time.Time) error {
	if err := clearDirectoryMappingEvidence(ctx, tx, mapping, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM directory_mappings WHERE id=$1`, mapping.ID); err != nil {
		return err
	}
	return directoryMappingAudit(ctx, tx, mapping, actor, domain.AuditDirectoryMappingDelete,
		domain.DirectoryMappingAuditMetadata{Before: mapping.Role}, now)
}

func deleteProjectDirectoryMappings(ctx context.Context, tx *sql.Tx, projectID string, actor domain.AuditActor, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,role FROM directory_mappings WHERE project_id=$1 ORDER BY id FOR UPDATE`, projectID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var mappings []domain.DirectoryMapping
	for rows.Next() {
		mapping := domain.DirectoryMapping{ProjectID: projectID}
		if scanErr := rows.Scan(&mapping.ID, &mapping.Role); scanErr != nil {
			return scanErr
		}
		mappings = append(mappings, mapping)
	}
	if readErr := rows.Err(); readErr != nil {
		return readErr
	}
	for _, mapping := range mappings {
		if deleteErr := deleteDirectoryMapping(ctx, tx, mapping, actor, now); deleteErr != nil {
			return deleteErr
		}
	}
	return nil
}

func clearDirectoryMappingEvidence(ctx context.Context, tx *sql.Tx, mapping domain.DirectoryMapping, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `DELETE FROM directory_membership_evidence WHERE mapping_id=$1 RETURNING principal_id, expires_at`, mapping.ID)
	if err != nil {
		return err
	}
	type evidence struct {
		principalID string
		expires     sql.NullTime
	}
	var removed []evidence
	for rows.Next() {
		var entry evidence
		if scanErr := rows.Scan(&entry.principalID, &entry.expires); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if entry.expires.Valid {
			removed = append(removed, entry)
		}
	}
	if readErr := rows.Err(); readErr != nil {
		return readErr
	}
	for _, entry := range removed {
		operation := domain.AuditDirectoryEvidenceRemove
		if !entry.expires.Time.After(now) {
			operation = domain.AuditDirectoryEvidenceExpire
		}
		if auditErr := directoryEvidenceAudit(ctx, tx, mapping.ID, mapping.ProjectID, entry.principalID, operation, now); auditErr != nil {
			return auditErr
		}
	}
	return nil
}

func directoryMappingAudit(ctx context.Context, tx *sql.Tx, mapping domain.DirectoryMapping, actor domain.AuditActor, operation domain.AuditOperation, metadata domain.DirectoryMappingAuditMetadata, now time.Time) error {
	event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: domain.AuditTargetDirectoryMapping, ID: mapping.ID}, operation, now)
	event.ProjectID = mapping.ProjectID
	event.Metadata = metadata
	return appendAuditEvent(ctx, tx, event)
}

func directoryEvidenceAudit(ctx context.Context, tx *sql.Tx, mappingID, projectID, principalID string, operation domain.AuditOperation, now time.Time) error {
	event := domain.NewAuditEvent(domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: domain.AuditRequestID(ctx)}, domain.AuditTarget{
		Kind: domain.AuditTargetDirectoryEvidence, ID: mappingID, PrincipalID: principalID,
	}, operation, now)
	event.ProjectID = projectID
	return appendAuditEvent(ctx, tx, event)
}

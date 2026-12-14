package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func (repo *DirectoryRepository) EffectiveDirectoryRoles(ctx context.Context, scope domain.DirectoryScope, issuers []string, principalID string, generation int64, projectIDs []string) (map[string]domain.ProjectMemberRole, error) {
	return repo.directoryRoles(ctx, scope, issuers, principalID, &generation, projectIDs)
}

func (repo *DirectoryRepository) DirectoryRoleProvenance(ctx context.Context, scope domain.DirectoryScope, issuers []string, projectID, principalID string) (domain.ProjectMemberRole, error) {
	roles, err := repo.directoryRoles(ctx, scope, issuers, principalID, nil, []string{projectID})
	return roles[projectID], err
}

func (repo *DirectoryRepository) directoryRoles(ctx context.Context, scope domain.DirectoryScope, issuers []string, principalID string, generation *int64, projectIDs []string) (map[string]domain.ProjectMemberRole, error) {
	rows, err := repo.db.QueryContext(ctx, `SELECT m.project_id,
		CASE WHEN bool_or(m.role='maintainer') THEN 'maintainer' ELSE 'viewer' END
		FROM directory_membership_evidence e
		JOIN directory_mappings m ON m.id=e.mapping_id AND m.revision=e.mapping_revision
		JOIN principals p ON p.id=e.principal_id AND p.kind='human' AND p.status='active'
		JOIN users u ON u.id=p.human_profile_id AND u.auth_generation=e.auth_generation
		WHERE m.registration_id=$1 AND m.provider=$2 AND m.tenant_id=$3
		  AND u.oidc_issuer=ANY($4::text[]) AND nullif(btrim(u.oidc_subject), '') IS NOT NULL
		  AND e.principal_id=$5 AND ($6::bigint IS NULL OR e.auth_generation=$6) AND m.project_id=ANY($7::uuid[])
		  AND e.expires_at > statement_timestamp()
		GROUP BY m.project_id`, scope.RegistrationID, scope.Provider, scope.TenantID, issuers, principalID, generation, projectIDs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	roles := make(map[string]domain.ProjectMemberRole)
	for rows.Next() {
		var projectID string
		var role domain.ProjectMemberRole
		if scanErr := rows.Scan(&projectID, &role); scanErr != nil {
			return nil, scanErr
		}
		roles[projectID] = role
	}
	return roles, rows.Err()
}

func (repo *DirectoryRepository) ListDirectoryMappings(ctx context.Context, scope domain.DirectoryScope, after string, limit int) ([]domain.DirectoryMapping, error) {
	rows, err := repo.db.QueryContext(ctx, `SELECT id,group_id,project_id,role,revision FROM directory_mappings
		WHERE registration_id=$1 AND provider=$2 AND tenant_id=$3 AND id > $4 ORDER BY id LIMIT $5`,
		scope.RegistrationID, scope.Provider, scope.TenantID, after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	mappings := make([]domain.DirectoryMapping, 0)
	for rows.Next() {
		mapping := domain.DirectoryMapping{DirectoryScope: scope}
		if scanErr := rows.Scan(&mapping.ID, &mapping.GroupID, &mapping.ProjectID, &mapping.Role, &mapping.Revision); scanErr != nil {
			return nil, scanErr
		}
		mappings = append(mappings, mapping)
	}
	return mappings, rows.Err()
}

func (repo *DirectoryRepository) GetDirectoryStatus(ctx context.Context, scope domain.DirectoryScope, issuers []string, mappingID, principalID string, stale time.Duration) (domain.DirectoryStatus, error) {
	var status domain.DirectoryStatus
	err := repo.db.QueryRowContext(ctx, `SELECT CASE
		WHEN u.id IS NULL THEN 'ineligible'
		WHEN e.observed_at IS NULL THEN 'unconfirmed'
		WHEN e.mapping_revision<>m.revision OR e.auth_generation<>u.auth_generation THEN 'invalidated'
		WHEN e.expires_at<=statement_timestamp() THEN 'expired'
		WHEN e.observed_at<=statement_timestamp()-$6*interval '1 microsecond' THEN 'stale'
		ELSE 'fresh' END, e.observed_at,e.expires_at,e.next_attempt_at,
		COALESCE(e.lease_until>statement_timestamp(), false)
		FROM directory_mappings m
		LEFT JOIN directory_membership_evidence e ON e.mapping_id=m.id AND e.principal_id=$5
		LEFT JOIN principals p ON p.id=$5 AND p.kind='human' AND p.status='active'
		LEFT JOIN users u ON u.id=p.human_profile_id AND u.oidc_issuer=ANY($7::text[]) AND nullif(btrim(u.oidc_subject), '') IS NOT NULL
		WHERE m.registration_id=$1 AND m.provider=$2 AND m.tenant_id=$3 AND m.id=$4`,
		scope.RegistrationID, scope.Provider, scope.TenantID, mappingID, principalID, stale.Microseconds(), issuers).
		Scan(&status.State, &status.ObservedAt, &status.ExpiresAt, &status.NextAttemptAt, &status.InProgress)
	if errors.Is(err, sql.ErrNoRows) {
		return status, repository.ErrDirectoryMappingNotFound
	}
	return status, err
}

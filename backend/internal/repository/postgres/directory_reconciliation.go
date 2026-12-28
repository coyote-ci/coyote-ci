package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func (repo *DirectoryRepository) ClaimDirectoryAttempts(ctx context.Context, scope domain.DirectoryScope, issuers []string, limit int, lease time.Duration) ([]domain.DirectoryAttempt, error) {
	if _, managed := domain.NativeAuthLifecycleFromContext(ctx); !managed {
		return claimDirectoryAttempts(ctx, repo.db, scope, issuers, limit, lease)
	}
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) ([]domain.DirectoryAttempt, error) {
		if fenceErr := fenceNativeAuth(ctx, tx, domain.InstallationIntentNormal, true); fenceErr != nil {
			return nil, fenceErr
		}
		return claimDirectoryAttempts(ctx, tx, scope, issuers, limit, lease)
	})
}

func claimDirectoryAttempts(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, scope domain.DirectoryScope, issuers []string, limit int, lease time.Duration) ([]domain.DirectoryAttempt, error) {
	rows, err := queryer.QueryContext(ctx, `WITH candidates AS MATERIALIZED (
		SELECT m.id AS mapping_id,m.group_id,m.project_id,m.role,m.revision,p.id AS principal_id,
		       u.oidc_issuer,u.oidc_subject,u.auth_generation
		FROM directory_mappings m
		CROSS JOIN principals p JOIN users u ON u.id=p.human_profile_id
		LEFT JOIN directory_membership_evidence e ON e.mapping_id=m.id AND e.principal_id=p.id
		WHERE m.registration_id=$1 AND m.provider=$2 AND m.tenant_id=$3
		  AND p.kind='human' AND p.status='active' AND u.oidc_issuer=ANY($4::text[])
		  AND (e.next_attempt_at IS NULL OR (e.next_attempt_at <= statement_timestamp()
		       AND (e.lease_until IS NULL OR e.lease_until <= statement_timestamp())))
		ORDER BY COALESCE(e.next_attempt_at, '-infinity'),m.id,p.id LIMIT $5
		FOR SHARE OF m SKIP LOCKED
		FOR KEY SHARE OF p SKIP LOCKED
	), claimed AS (
		INSERT INTO directory_membership_evidence AS e (mapping_id,principal_id,attempt_id,lease_until,next_attempt_at)
		SELECT mapping_id,principal_id,gen_random_uuid(),statement_timestamp()+$6*interval '1 microsecond',statement_timestamp()
		FROM candidates
		ON CONFLICT (mapping_id,principal_id) DO UPDATE SET attempt_id=excluded.attempt_id,lease_until=excluded.lease_until
		WHERE e.next_attempt_at <= statement_timestamp() AND (e.lease_until IS NULL OR e.lease_until <= statement_timestamp())
		RETURNING mapping_id,principal_id,attempt_id
	)
	SELECT c.mapping_id,c.group_id,c.project_id,c.role,c.revision,c.principal_id,
	       c.oidc_issuer,c.oidc_subject,c.auth_generation,a.attempt_id,statement_timestamp()
	FROM candidates c JOIN claimed a USING(mapping_id,principal_id)`, scope.RegistrationID, scope.Provider, scope.TenantID,
		issuers, limit, lease.Microseconds())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var attempts []domain.DirectoryAttempt
	for rows.Next() {
		var attempt domain.DirectoryAttempt
		mapping := &attempt.Mapping
		mapping.DirectoryScope = scope
		if scanErr := rows.Scan(&mapping.ID, &mapping.GroupID, &mapping.ProjectID, &mapping.Role, &mapping.Revision,
			&attempt.PrincipalID, &attempt.Issuer, &attempt.Subject, &attempt.AuthGeneration, &attempt.Token, &attempt.StartedAt); scanErr != nil {
			return nil, scanErr
		}
		attempts = append(attempts, attempt)
	}
	return attempts, rows.Err()
}

func (repo *DirectoryRepository) FinishDirectoryAttempt(ctx context.Context, attempt domain.DirectoryAttempt, verdict domain.DirectoryVerdict,
	refresh, stale, lifetime time.Duration) (bool, error) {
	return auditTransaction(ctx, repo.db, func(tx *sql.Tx) (bool, error) {
		principal, lockErr := lockHumanPrincipal(ctx, tx, attempt.PrincipalID)
		if errors.Is(lockErr, repository.ErrUserNotFound) {
			return false, nil
		}
		if lockErr != nil {
			return false, lockErr
		}
		mapping := attempt.Mapping
		var exists bool
		err := tx.QueryRowContext(ctx, `SELECT true FROM directory_mappings WHERE id=$1 AND revision=$2
			AND registration_id=$3 AND provider=$4 AND tenant_id=$5 AND group_id=$6 AND project_id=$7 AND role=$8 FOR SHARE`,
			mapping.ID, mapping.Revision, mapping.RegistrationID, mapping.Provider, mapping.TenantID, mapping.GroupID, mapping.ProjectID, mapping.Role).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var generation int64
		var issuer, subject sql.NullString
		if readErr := tx.QueryRowContext(ctx, `SELECT auth_generation,oidc_issuer,oidc_subject FROM users WHERE id=$1`, attempt.PrincipalID).
			Scan(&generation, &issuer, &subject); readErr != nil {
			return false, readErr
		}
		var observed, expires sql.NullTime
		var observedGeneration sql.NullInt64
		var lease time.Time
		if readErr := tx.QueryRowContext(ctx, `SELECT observed_at,expires_at,auth_generation,lease_until
			FROM directory_membership_evidence WHERE mapping_id=$1 AND principal_id=$2 AND attempt_id=$3 FOR UPDATE`,
			mapping.ID, attempt.PrincipalID, attempt.Token).Scan(&observed, &expires, &observedGeneration, &lease); readErr != nil {
			if errors.Is(readErr, sql.ErrNoRows) {
				return false, nil
			}
			return false, readErr
		}
		var now time.Time
		if timeErr := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); timeErr != nil {
			return false, timeErr
		}
		if !lease.After(now) {
			return false, nil
		}
		if principal.status != domain.PrincipalStatusActive || generation != attempt.AuthGeneration || !issuer.Valid || !subject.Valid ||
			issuer.String != attempt.Issuer || subject.String != attempt.Subject {
			return false, scheduleDirectoryAttempt(ctx, tx, attempt, now)
		}
		if verdict == domain.DirectoryUnknown || (verdict == domain.DirectoryPresent && !attempt.StartedAt.Add(lifetime).After(now)) {
			isStale := observedGeneration.Int64 == generation && observed.Valid && !observed.Time.Add(stale).After(now)
			return isStale, scheduleDirectoryAttempt(ctx, tx, attempt, now.Add(refresh))
		}
		if verdict == domain.DirectoryAbsent {
			return false, removeDirectoryEvidence(ctx, tx, mapping.ID, mapping.ProjectID, attempt.PrincipalID, expires, now, now.Add(refresh))
		}
		if verdict != domain.DirectoryPresent {
			return false, errors.New("invalid directory verdict")
		}
		if expires.Valid && !expires.Time.After(now) {
			if auditErr := directoryEvidenceAudit(ctx, tx, mapping.ID, mapping.ProjectID, attempt.PrincipalID, domain.AuditDirectoryEvidenceExpire, now); auditErr != nil {
				return false, auditErr
			}
		}
		if _, updateErr := tx.ExecContext(ctx, `UPDATE directory_membership_evidence SET attempt_id=NULL,lease_until=NULL,next_attempt_at=$3,
			mapping_revision=$4,auth_generation=$5,observed_at=$6,expires_at=$7 WHERE mapping_id=$1 AND principal_id=$2`,
			mapping.ID, attempt.PrincipalID, now.Add(refresh), mapping.Revision, generation, attempt.StartedAt, attempt.StartedAt.Add(lifetime)); updateErr != nil {
			return false, updateErr
		}
		if !expires.Valid || !expires.Time.After(now) || observedGeneration.Int64 != generation {
			return false, directoryEvidenceAudit(ctx, tx, mapping.ID, mapping.ProjectID, attempt.PrincipalID, domain.AuditDirectoryEvidenceConfirm, now)
		}
		return false, nil
	})
}

func scheduleDirectoryAttempt(ctx context.Context, tx *sql.Tx, attempt domain.DirectoryAttempt, next time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE directory_membership_evidence SET attempt_id=NULL,lease_until=NULL,next_attempt_at=$3
		WHERE mapping_id=$1 AND principal_id=$2`, attempt.Mapping.ID, attempt.PrincipalID, next)
	return err
}

func removeDirectoryEvidence(ctx context.Context, tx *sql.Tx, mappingID, projectID, principalID string, expires sql.NullTime, now, next time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE directory_membership_evidence SET attempt_id=NULL,lease_until=NULL,next_attempt_at=$3,
		mapping_revision=NULL,auth_generation=NULL,observed_at=NULL,expires_at=NULL WHERE mapping_id=$1 AND principal_id=$2`,
		mappingID, principalID, next); err != nil || !expires.Valid {
		return err
	}
	operation := domain.AuditDirectoryEvidenceRemove
	if !expires.Time.After(now) {
		operation = domain.AuditDirectoryEvidenceExpire
	}
	return directoryEvidenceAudit(ctx, tx, mappingID, projectID, principalID, operation, now)
}

func (repo *DirectoryRepository) ExpireDirectoryEvidence(ctx context.Context, scope domain.DirectoryScope, limit int) error {
	_, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (bool, error) {
		rows, queryErr := tx.QueryContext(ctx, `WITH expired AS MATERIALIZED (
			SELECT e.mapping_id,e.principal_id,m.project_id FROM directory_membership_evidence e
			JOIN directory_mappings m ON m.id=e.mapping_id WHERE m.registration_id=$1 AND m.provider=$2 AND m.tenant_id=$3
			AND e.expires_at <= statement_timestamp() ORDER BY e.expires_at,e.mapping_id,e.principal_id LIMIT $4
			FOR UPDATE OF e SKIP LOCKED
		) UPDATE directory_membership_evidence e SET mapping_revision=NULL,auth_generation=NULL,observed_at=NULL,expires_at=NULL
		FROM expired WHERE e.mapping_id=expired.mapping_id AND e.principal_id=expired.principal_id
		RETURNING e.mapping_id,expired.project_id,e.principal_id,statement_timestamp()`, scope.RegistrationID, scope.Provider, scope.TenantID, limit)
		if queryErr != nil {
			return false, queryErr
		}
		defer func() { _ = rows.Close() }()
		type expiredEvidence struct {
			mappingID, projectID, principalID string
			now                               time.Time
		}
		var expired []expiredEvidence
		for rows.Next() {
			var entry expiredEvidence
			if scanErr := rows.Scan(&entry.mappingID, &entry.projectID, &entry.principalID, &entry.now); scanErr != nil {
				return false, scanErr
			}
			expired = append(expired, entry)
		}
		if readErr := rows.Err(); readErr != nil {
			return false, readErr
		}
		for _, entry := range expired {
			if auditErr := directoryEvidenceAudit(ctx, tx, entry.mappingID, entry.projectID, entry.principalID, domain.AuditDirectoryEvidenceExpire, entry.now); auditErr != nil {
				return false, auditErr
			}
		}
		return true, nil
	})
	return err
}

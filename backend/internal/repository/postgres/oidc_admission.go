package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func (r *UserRepository) PinOIDCRegistration(ctx context.Context, pin domain.OIDCRegistrationPin) error {
	_, err := auditTransaction(ctx, r.db, func(tx *sql.Tx) (struct{}, error) {
		if lockErr := lockAuthProviderCatalog(ctx, tx, false); lockErr != nil {
			return struct{}{}, lockErr
		}
		return struct{}{}, pinOIDCRegistration(ctx, tx, pin)
	})
	return err
}

func pinOIDCRegistration(ctx context.Context, tx *sql.Tx, pin domain.OIDCRegistrationPin) error {
	var conflict bool
	if readErr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM directory_registrations
		WHERE registration_id = $1 AND (provider <> 'google_workspace' OR tenant_id <> $2 OR $3 <> 'https://accounts.google.com'))
		OR EXISTS (SELECT 1 FROM oidc_registrations WHERE issuer = $3 AND id <> $1)`,
		pin.RegistrationID, pin.DirectoryTenant, pin.Issuer).Scan(&conflict); readErr != nil {
		return readErr
	}
	if conflict {
		return repository.ErrOIDCRegistrationConflict
	}
	auditID := uuid.NewString()
	result, err := tx.ExecContext(ctx, `INSERT INTO oidc_registrations (id, audit_id, issuer, tenant, hosted_domain, directory_tenant)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (id) DO NOTHING`,
		pin.RegistrationID, auditID, pin.Issuer, pin.Tenant, pin.HostedDomain, pin.DirectoryTenant)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		var existing domain.OIDCRegistrationPin
		existing.RegistrationID = pin.RegistrationID
		if readErr := tx.QueryRowContext(ctx, `SELECT issuer, tenant, hosted_domain, directory_tenant FROM oidc_registrations WHERE id=$1`,
			pin.RegistrationID).Scan(&existing.Issuer, &existing.Tenant, &existing.HostedDomain, &existing.DirectoryTenant); readErr != nil {
			return readErr
		}
		if existing != pin {
			return repository.ErrOIDCRegistrationConflict
		}
		return nil
	}
	actor := domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: uuid.NewString()}
	if caller, found := domain.AuditActorFromContext(ctx); found {
		actor.RequestID = caller.RequestID
	}
	event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: domain.AuditTargetOIDCRegistration, ID: auditID}, domain.AuditOIDCRegistrationPin, time.Now().UTC())
	event.Metadata = domain.OIDCAdmissionAuditMetadata{RegistrationID: pin.RegistrationID}
	if auditErr := appendAuditEvent(ctx, tx, event); auditErr != nil {
		return auditErr
	}
	return nil
}

type oidcApprovalReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (r *UserRepository) ListOIDCRegistrationPins(ctx context.Context) ([]domain.OIDCRegistrationPin, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, issuer, tenant, hosted_domain, directory_tenant FROM oidc_registrations ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var pins []domain.OIDCRegistrationPin
	for rows.Next() {
		var pin domain.OIDCRegistrationPin
		if scanErr := rows.Scan(&pin.RegistrationID, &pin.Issuer, &pin.Tenant, &pin.HostedDomain, &pin.DirectoryTenant); scanErr != nil {
			return nil, scanErr
		}
		pins = append(pins, pin)
	}
	return pins, rows.Err()
}

func readOIDCApproval(ctx context.Context, reader oidcApprovalReader, id string) (*domain.OIDCApproval, error) {
	var approval domain.OIDCApproval
	err := reader.QueryRowContext(ctx, `SELECT registration_id, tenant, method, COALESCE(issuer,''), COALESCE(subject,'')
		FROM oidc_first_binding_approvals WHERE user_id=$1 AND NOT revoked`, id).
		Scan(&approval.RegistrationID, &approval.Tenant, &approval.Method, &approval.Issuer, &approval.Subject)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &approval, nil
}

func (r *UserRepository) GetOIDCApproval(ctx context.Context, id string) (*domain.OIDCApproval, error) {
	return readOIDCApproval(ctx, r.db, id)
}

func (r *UserRepository) SetOIDCApproval(ctx context.Context, id string, approval *domain.OIDCApproval, actor domain.AuditActor, now time.Time) error {
	_, err := auditTransaction(ctx, r.db, func(tx *sql.Tx) (struct{}, error) {
		if fenceErr := fenceNativeHumanAuth(ctx, tx); fenceErr != nil {
			return struct{}{}, fenceErr
		}
		if guardErr := rejectDesignatedLocalPrincipal(ctx, tx, id); guardErr != nil {
			return struct{}{}, guardErr
		}
		return struct{}{}, setOIDCApproval(ctx, tx, id, approval, actor, now)
	})
	return err
}

func setOIDCApproval(ctx context.Context, tx *sql.Tx, id string, approval *domain.OIDCApproval, actor domain.AuditActor, now time.Time) error {
	_, recovery := domain.LocalRecoveryIdentityFromContext(ctx)
	if recovery || actor.Origin == domain.AuditOriginLocalRecovery {
		if lockErr := lockHumanAdministratorSet(ctx, tx); lockErr != nil {
			return lockErr
		}
		if actorErr := checkLocalRecoveryUserMutation(ctx, tx, &actor, id); actorErr != nil {
			return actorErr
		}
	}
	principal, err := lockHumanPrincipal(ctx, tx, id)
	if err != nil {
		return err
	}
	current, err := readOIDCApproval(ctx, tx, id)
	if err != nil {
		return err
	}
	if recovery {
		intended := approval
		if intended == nil {
			intended = current
		}
		if principal.role != domain.GlobalRoleAdmin || (intended != nil && (intended.Method != "exact_subject" || intended.Subject == "")) {
			return domain.ErrLocalRecoveryState
		}
		if intended != nil {
			var pin domain.OIDCRegistrationPin
			if readErr := tx.QueryRowContext(ctx, `SELECT issuer FROM oidc_registrations WHERE id=$1 AND tenant=$2`, intended.RegistrationID, intended.Tenant).Scan(&pin.Issuer); errors.Is(readErr, sql.ErrNoRows) {
				return repository.ErrOIDCApprovalConflict
			} else if readErr != nil {
				return readErr
			}
			if !pin.AcceptsExactSubject(intended.Issuer, intended.Subject) {
				return repository.ErrOIDCApprovalConflict
			}
		}
	}
	operation := domain.AuditHumanOIDCApprove
	if approval == nil {
		if current == nil {
			return nil
		}
		if _, revokeErr := tx.ExecContext(ctx, `UPDATE oidc_first_binding_approvals SET revoked=TRUE, issuer=NULL, subject=NULL,
			method='verified_email' WHERE user_id=$1`, id); revokeErr != nil {
			return revokeErr
		}
		approval, operation = current, domain.AuditHumanOIDCRevoke
	} else {
		if principal.status != domain.PrincipalStatusActive {
			return repository.ErrInactiveHumanIdentity
		}
		if actor.Origin == domain.AuditOriginBootstrap && principal.role != domain.GlobalRoleAdmin {
			return repository.ErrOIDCApprovalConflict
		}
		var bound, revoked, subjectExists bool
		if readErr := tx.QueryRowContext(ctx, `SELECT oidc_issuer IS NOT NULL,
			EXISTS (SELECT 1 FROM oidc_first_binding_approvals WHERE user_id=$1 AND revoked),
			EXISTS (SELECT 1 FROM users WHERE oidc_issuer=$2 AND oidc_subject=$3)
			FROM users WHERE id=$1`, id, approval.Issuer, approval.Subject).Scan(&bound, &revoked, &subjectExists); readErr != nil {
			return readErr
		}
		if bound {
			return repository.ErrOIDCAlreadyBound
		}
		if revoked && actor.Origin == domain.AuditOriginBootstrap {
			return repository.ErrOIDCApprovalRevoked
		}
		if subjectExists || (current != nil && *current != *approval) {
			return repository.ErrOIDCApprovalConflict
		}
		if current != nil {
			return nil
		}
		if _, writeErr := tx.ExecContext(ctx, `INSERT INTO oidc_first_binding_approvals (user_id, registration_id, tenant, method, issuer, subject)
			VALUES ($1,$2,$3,$4,NULLIF($5,''),NULLIF($6,'')) ON CONFLICT (user_id) DO UPDATE
			SET registration_id=EXCLUDED.registration_id, tenant=EXCLUDED.tenant, method=EXCLUDED.method,
			issuer=EXCLUDED.issuer, subject=EXCLUDED.subject, revoked=FALSE`,
			id, approval.RegistrationID, approval.Tenant, approval.Method, approval.Issuer, approval.Subject); writeErr != nil {
			var pgErr *pgconn.PgError
			if errors.As(writeErr, &pgErr) && (pgErr.Code == "23503" || pgErr.ConstraintName == "oidc_first_binding_approval_subject_key") {
				return repository.ErrOIDCApprovalConflict
			}
			return writeErr
		}
	}
	event := domain.NewAuditEvent(actor, domain.PrincipalAuditTarget(id), operation, now)
	event.Metadata = domain.OIDCAdmissionAuditMetadata{RegistrationID: approval.RegistrationID, Method: approval.Method}
	if auditErr := appendAuditEvent(ctx, tx, event); auditErr != nil {
		return auditErr
	}
	return nil
}

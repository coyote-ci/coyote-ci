package postgres

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type InstallationBootstrapRepository struct{ db *sql.DB }

func NewInstallationBootstrapRepository(db *sql.DB) *InstallationBootstrapRepository {
	return &InstallationBootstrapRepository{db: db}
}

type bootstrapSlot struct {
	epoch                           int64
	code, session                   []byte
	codeExpiresAt, sessionExpiresAt sql.NullTime
}

type bootstrapResult struct {
	expiresAt time.Time
	eligible  bool
}

func (repo *InstallationBootstrapRepository) withSlot(ctx context.Context, policy domain.InstallationLifecyclePolicy, write bool,
	apply func(*sql.Tx, bootstrapSlot, time.Time) (time.Time, error)) (time.Time, bool, error) {
	return repo.withLifecycleSlot(ctx, policy, write, true, apply)
}

func (repo *InstallationBootstrapRepository) withLifecycleSlot(ctx context.Context, policy domain.InstallationLifecyclePolicy, write, shared bool,
	apply func(*sql.Tx, bootstrapSlot, time.Time) (time.Time, error)) (time.Time, bool, error) {
	result, err := auditTransaction(ctx, repo.db, func(tx *sql.Tx) (bootstrapResult, error) {
		state, lockErr := lockedInstallationLifecycle(ctx, tx, shared)
		if lockErr != nil {
			return bootstrapResult{}, lockErr
		}
		if state.ArmedEpoch == nil || *state.ArmedEpoch != policy.Epoch ||
			domain.ResolveInstallationLifecycle(policy, state.Record(), nil) != domain.InstallationCommissioned {
			return bootstrapResult{}, nil
		}
		if !shared {
			if _, lockErr := tx.ExecContext(ctx, selectInstallationLifecycle+` FOR UPDATE`); lockErr != nil {
				return bootstrapResult{}, lockErr
			}
		}
		query := `SELECT COALESCE(epoch, 0), code_digest, code_expires_at, session_digest, session_expires_at FROM installation_bootstrap WHERE singleton`
		if write {
			query += ` FOR UPDATE`
		} else {
			query += ` FOR SHARE`
		}
		var slot bootstrapSlot
		if scanErr := tx.QueryRowContext(ctx, query).Scan(&slot.epoch, &slot.code, &slot.codeExpiresAt, &slot.session, &slot.sessionExpiresAt); scanErr != nil {
			return bootstrapResult{}, scanErr
		}
		var now time.Time
		if clockErr := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); clockErr != nil {
			return bootstrapResult{}, clockErr
		}
		expiresAt, applyErr := apply(tx, slot, now)
		return bootstrapResult{expiresAt: expiresAt, eligible: true}, applyErr
	})
	return result.expiresAt, result.eligible, err
}

func (repo *InstallationBootstrapRepository) Issue(ctx context.Context, policy domain.InstallationLifecyclePolicy, digest [32]byte,
	ttl time.Duration, replace bool, actor domain.AuditActor) (time.Time, bool, error) {
	return repo.withSlot(ctx, policy, true, func(tx *sql.Tx, slot bootstrapSlot, now time.Time) (time.Time, error) {
		if !replace && slot.epoch == policy.Epoch && (now.Before(slot.codeExpiresAt.Time) || now.Before(slot.sessionExpiresAt.Time)) {
			return time.Time{}, nil
		}
		expiresAt := now.Add(ttl)
		if _, err := tx.ExecContext(ctx, `UPDATE installation_bootstrap SET epoch=$1, code_digest=$2, code_expires_at=$3,
			session_digest=NULL, session_expires_at=NULL WHERE singleton`, policy.Epoch, digest[:], expiresAt); err != nil {
			return time.Time{}, err
		}
		operation := domain.AuditInstallationSetupIssue
		if replace && slot.epoch == policy.Epoch {
			operation = domain.AuditInstallationSetupReplace
		}
		return expiresAt, auditBootstrap(ctx, tx, policy.Epoch, actor, operation, now)
	})
}

func (repo *InstallationBootstrapRepository) Redeem(ctx context.Context, policy domain.InstallationLifecyclePolicy, code, session [32]byte,
	ttl time.Duration, actor domain.AuditActor) (time.Time, bool, error) {
	return repo.withSlot(ctx, policy, true, func(tx *sql.Tx, slot bootstrapSlot, now time.Time) (time.Time, error) {
		if slot.epoch != policy.Epoch || !now.Before(slot.codeExpiresAt.Time) || subtle.ConstantTimeCompare(code[:], slot.code) != 1 {
			return time.Time{}, nil
		}
		expiresAt := now.Add(ttl)
		if _, err := tx.ExecContext(ctx, `UPDATE installation_bootstrap SET code_digest=NULL, code_expires_at=NULL,
			session_digest=$1, session_expires_at=$2 WHERE singleton`, session[:], expiresAt); err != nil {
			return time.Time{}, err
		}
		return expiresAt, auditBootstrap(ctx, tx, policy.Epoch, actor, domain.AuditInstallationSetupRedeem, now)
	})
}

func (repo *InstallationBootstrapRepository) Validate(ctx context.Context, policy domain.InstallationLifecyclePolicy, session [32]byte) (time.Time, bool, error) {
	return repo.withSession(ctx, policy, session, false, func(*sql.Tx, time.Time, time.Time) error { return nil })
}

func (repo *InstallationBootstrapRepository) withSession(ctx context.Context, policy domain.InstallationLifecyclePolicy, session [32]byte, write bool,
	apply func(tx *sql.Tx, now, expiresAt time.Time) error) (time.Time, bool, error) {
	return repo.withSlot(ctx, policy, write, func(tx *sql.Tx, slot bootstrapSlot, now time.Time) (time.Time, error) {
		if !slot.matchesSession(policy.Epoch, session, now) {
			return time.Time{}, nil
		}
		return slot.sessionExpiresAt.Time, apply(tx, now, slot.sessionExpiresAt.Time)
	})
}

func (slot bootstrapSlot) matchesSession(epoch int64, session [32]byte, now time.Time) bool {
	return slot.epoch == epoch && now.Before(slot.sessionExpiresAt.Time) && subtle.ConstantTimeCompare(session[:], slot.session) == 1
}

func auditBootstrap(ctx context.Context, tx *sql.Tx, epoch int64, actor domain.AuditActor, operation domain.AuditOperation, now time.Time) error {
	event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: domain.AuditTargetInstallation, ID: domain.InstallationAuditID}, operation, now)
	event.Metadata = domain.InstallationAuditMetadata{Epoch: epoch, Intent: string(domain.InstallationIntentNormal)}
	return appendAuditEvent(ctx, tx, event)
}

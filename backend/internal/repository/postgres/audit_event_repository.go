package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type AuditEventRepository struct{ db *sql.DB }

func NewAuditEventRepository(db *sql.DB) *AuditEventRepository {
	return &AuditEventRepository{db: db}
}

func auditTransaction[Result any](ctx context.Context, db *sql.DB, mutate func(*sql.Tx) (Result, error)) (Result, error) {
	var empty Result
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return empty, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := mutate(tx)
	if err != nil {
		return empty, err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return empty, commitErr
	}
	return result, nil
}

func appendResourceAudit(ctx context.Context, tx *sql.Tx, kind domain.AuditTargetKind, id, projectID string,
	operation domain.AuditOperation, now time.Time, audience domain.AuditAudience) error {
	actor, found := domain.AuditActorFromContext(ctx)
	if !found {
		return domain.ErrInvalidAuditEvent
	}
	event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: kind, ID: id}, operation, now)
	event.ProjectID, event.Audience = projectID, audience
	return appendAuditEvent(ctx, tx, event)
}

const auditFiltersSQL = `
	AND ($1::timestamptz IS NULL OR occurred_at >= $1)
	AND ($2::timestamptz IS NULL OR occurred_at < $2)
	AND ($3 = '' OR operation = $3) AND ($4 = '' OR outcome = $4)
	AND ($5 = '' OR actor_principal_id = NULLIF($5,'')::uuid)
	AND ($6 = '' OR target_id = NULLIF($6,'')::uuid)
	AND ($8 = '' OR (occurred_at, id) < ($7::timestamptz, NULLIF($8,'')::uuid))
	ORDER BY occurred_at DESC, id DESC LIMIT $9`

func auditTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value
}

func auditArgs(query repository.AuditQuery) []any {
	filters := query.Filters
	return []any{auditTime(filters.From), auditTime(filters.Until), filters.Operation, filters.Outcome,
		filters.ActorID, filters.TargetID, auditTime(query.After.OccurredAt), query.After.ID, query.Limit}
}

func (r *AuditEventRepository) ListProject(ctx context.Context, projectID string, query repository.AuditQuery) ([]repository.ProjectAuditRecord, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT occurred_at,id,project_id,operation,target_kind,target_id,
		COALESCE(target_principal_id::text,''),COALESCE(actor_principal_id::text,''),
		CASE WHEN metadata->>'before_role' IN ('owner','maintainer','viewer') THEN metadata->>'before_role' ELSE '' END,
		CASE WHEN metadata->>'after_role' IN ('owner','maintainer','viewer') THEN metadata->>'after_role' ELSE '' END,
		operation='project.update' AND (metadata @> '{"name_changed":true}'),
		operation='project.update' AND (metadata @> '{"slug_changed":true}'),
		operation='project.update' AND (metadata @> '{"description_changed":true}'),
		operation='project.update' AND (metadata @> '{"visibility_changed":true}')
		FROM audit_events WHERE project_id=$10::uuid AND audience='project'
		AND EXISTS (SELECT 1 FROM projects WHERE id=$10::uuid)`+auditFiltersSQL, append(auditArgs(query), projectID)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	records := make([]repository.ProjectAuditRecord, 0)
	for rows.Next() {
		var record repository.ProjectAuditRecord
		if scanErr := rows.Scan(&record.OccurredAt, &record.ID, &record.ProjectID, &record.Operation, &record.Target.Kind,
			&record.Target.ID, &record.Target.PrincipalID, &record.ActorPrincipalID, &record.Membership.Before, &record.Membership.After,
			&record.ProjectUpdate.NameChanged, &record.ProjectUpdate.SlugChanged, &record.ProjectUpdate.DescriptionChanged,
			&record.ProjectUpdate.VisibilityChanged); scanErr != nil {
			return nil, scanErr
		}
		records = append(records, record)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}
	if len(records) == 0 {
		var exists bool
		if lookupErr := r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE id=$1::uuid)`, projectID).Scan(&exists); lookupErr != nil {
			return nil, lookupErr
		}
		if !exists {
			return nil, repository.ErrProjectNotFound
		}
	}
	return records, nil
}

func (r *AuditEventRepository) ListSystem(ctx context.Context, query repository.AuditQuery) ([]repository.SystemAuditRecord, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT occurred_at,id,COALESCE(project_id::text,''),operation,
		target_kind,target_id,COALESCE(target_principal_id::text,''),COALESCE(actor_principal_id::text,''),
		COALESCE(actor_kind,''),actor_origin,COALESCE(actor_credential_id::text,''),request_id,outcome,audience,metadata
		FROM audit_events WHERE TRUE`+auditFiltersSQL, auditArgs(query)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	records := make([]repository.SystemAuditRecord, 0)
	for rows.Next() {
		var record repository.SystemAuditRecord
		if scanErr := rows.Scan(&record.OccurredAt, &record.ID, &record.ProjectID, &record.Operation, &record.Target.Kind,
			&record.Target.ID, &record.Target.PrincipalID, &record.Actor.PrincipalID, &record.Actor.Kind, &record.Actor.Origin,
			&record.Actor.CredentialID, &record.Actor.RequestID, &record.Outcome, &record.Audience, &record.Metadata); scanErr != nil {
			return nil, scanErr
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

func appendAuditEvent(ctx context.Context, tx *sql.Tx, event domain.AuditEvent) error {
	if err := event.Validate(); err != nil {
		return err
	}
	metadata := []byte("{}")
	if event.Metadata != nil {
		encoded, err := json.Marshal(event.Metadata)
		if err != nil {
			return err
		}
		metadata = encoded
	}
	var credentialID string
	if event.Target.Kind == domain.AuditTargetCredential {
		credentialID = event.Target.ID
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_events (id,actor_principal_id,target_principal_id,operation,
		outcome,occurred_at,request_id,project_id,credential_id,metadata,actor_kind,actor_origin,actor_credential_id,
		target_kind,target_id,audience) VALUES ($1,NULLIF($2,'')::uuid,NULLIF($3,'')::uuid,$4,$5,$6,$7,NULLIF($8,'')::uuid,
		NULLIF($9,'')::uuid,$10,NULLIF($11,''),$12,NULLIF($13,'')::uuid,$14,$15,$16)`,
		uuid.NewString(), event.Actor.PrincipalID, event.Target.PrincipalID, event.Operation, event.Outcome,
		event.OccurredAt, event.Actor.RequestID, event.ProjectID, credentialID, string(metadata),
		event.Actor.Kind, event.Actor.Origin, event.Actor.CredentialID, event.Target.Kind, event.Target.ID, event.Audience)
	return err
}

func recordAuditDenial(ctx context.Context, db *sql.DB, actor domain.AuditActor, principalID string,
	operation domain.AuditOperation, reason domain.AuditDenialReason) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
	defer cancel()
	event := domain.NewAuditEvent(actor, domain.PrincipalAuditTarget(principalID), operation, time.Now())
	event.Outcome, event.Metadata = "denied", domain.AuditDenialMetadata{Reason: reason}
	if err := appendBoundedAuditDenial(writeCtx, db, event); err != nil {
		slog.WarnContext(writeCtx, "audit denial persistence failed", "operation", operation, "reason", reason,
			"request_id", domain.AuditRequestID(domain.WithAuditRequestID(ctx, actor.RequestID)))
	}
}

func appendBoundedAuditDenial(ctx context.Context, db *sql.DB, event domain.AuditEvent) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	if lockErr := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(1129273684, 2)`).Scan(&locked); lockErr != nil || !locked {
		return lockErr
	}
	var recent bool
	if lookupErr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM audit_events
		WHERE occurred_at >= clock_timestamp() - interval '1 minute' AND operation=$1 AND outcome='denied')`, event.Operation).Scan(&recent); lookupErr != nil || recent {
		return lookupErr
	}
	if appendErr := appendAuditEvent(ctx, tx, event); appendErr != nil {
		return appendErr
	}
	return tx.Commit()
}

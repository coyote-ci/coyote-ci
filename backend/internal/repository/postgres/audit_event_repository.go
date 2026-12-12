package postgres

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func appendAuditEvent(ctx context.Context, tx *sql.Tx, event domain.AuditEvent) error {
	if err := event.ValidateMetadata(); err != nil {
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
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_events (id,actor_principal_id,target_principal_id,operation,
		outcome,occurred_at,request_id,project_id,credential_id,metadata) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		uuid.NewString(), event.Actor.PrincipalID, event.TargetPrincipalID, event.Operation, event.Outcome,
		event.OccurredAt, event.Actor.RequestID, event.ProjectID, event.CredentialID, string(metadata))
	return err
}

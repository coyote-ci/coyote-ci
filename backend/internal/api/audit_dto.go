package api

import (
	"encoding/json"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type AuditTargetResponse struct {
	Kind        domain.AuditTargetKind `json:"kind"`
	ID          string                 `json:"id"`
	PrincipalID string                 `json:"principal_id,omitempty"`
}

type AuditActorResponse struct {
	Kind         domain.AuditActorKind `json:"kind,omitempty"`
	Origin       domain.AuditOrigin    `json:"origin"`
	PrincipalID  string                `json:"principal_id,omitempty"`
	CredentialID string                `json:"credential_id,omitempty"`
}

type ProjectAuditEventResponse struct {
	ID               string                             `json:"id"`
	OccurredAt       time.Time                          `json:"occurred_at"`
	ProjectID        string                             `json:"project_id"`
	Operation        domain.AuditOperation              `json:"operation"`
	Target           AuditTargetResponse                `json:"target"`
	ActorPrincipalID string                             `json:"actor_principal_id,omitempty"`
	Membership       *domain.MembershipAuditMetadata    `json:"membership,omitempty"`
	ProjectUpdate    *domain.ProjectUpdateAuditMetadata `json:"project_update,omitempty"`
}

type SystemAuditEventResponse struct {
	ID         string                `json:"id"`
	OccurredAt time.Time             `json:"occurred_at"`
	ProjectID  string                `json:"project_id,omitempty"`
	Operation  domain.AuditOperation `json:"operation"`
	Target     AuditTargetResponse   `json:"target"`
	Actor      AuditActorResponse    `json:"actor"`
	RequestID  string                `json:"request_id"`
	Outcome    string                `json:"outcome"`
	Audience   domain.AuditAudience  `json:"audience"`
	Metadata   json.RawMessage       `json:"metadata" swaggertype:"object"`
}

type ProjectAuditPageResponse struct {
	Events     []ProjectAuditEventResponse `json:"events"`
	NextCursor string                      `json:"next_cursor,omitempty"`
}

type SystemAuditPageResponse struct {
	Events     []SystemAuditEventResponse `json:"events"`
	NextCursor string                     `json:"next_cursor,omitempty"`
}

type ProjectAuditEnvelope struct {
	Data ProjectAuditPageResponse `json:"data"`
}

type SystemAuditEnvelope struct {
	Data SystemAuditPageResponse `json:"data"`
}

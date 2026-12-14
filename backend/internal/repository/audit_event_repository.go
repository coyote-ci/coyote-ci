package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type AuditPosition struct {
	OccurredAt time.Time
	ID         string
}

type AuditFilters struct {
	From, Until       time.Time
	Operation         domain.AuditOperation
	Outcome           string
	ActorID, TargetID string
}

type AuditQuery struct {
	Filters AuditFilters
	After   AuditPosition
	Limit   int
}

type ProjectAuditRecord struct {
	AuditPosition
	ProjectID        string
	Operation        domain.AuditOperation
	Target           domain.AuditTarget
	ActorPrincipalID string
	Membership       domain.MembershipAuditMetadata
	ProjectUpdate    domain.ProjectUpdateAuditMetadata
}

type SystemAuditRecord struct {
	AuditPosition
	ProjectID string
	Operation domain.AuditOperation
	Target    domain.AuditTarget
	Actor     domain.AuditActor
	Outcome   string
	Audience  domain.AuditAudience
	Metadata  json.RawMessage
}

type AuditEventReader interface {
	ListSystem(context.Context, AuditQuery) ([]SystemAuditRecord, error)
	ListProject(context.Context, string, AuditQuery) ([]ProjectAuditRecord, error)
}

type ProjectAuditPatch struct {
	Name, Slug     *string
	Description    *string
	SetDescription bool
	IsPublic       *bool
	UpdatedAt      time.Time
}

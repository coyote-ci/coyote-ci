package repository

import (
	"context"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

var ErrUserNotFound = errors.New("user not found")
var ErrUserEmailConflict = errors.New("user email already exists")
var ErrInvalidHumanIdentity = errors.New("invalid human principal")
var ErrInactiveHumanIdentity = errors.New("inactive human principal")
var ErrLastActiveHumanAdministrator = errors.New("cannot remove the last active human administrator")
var ErrRecoveryAdministratorProtected = errors.New("cannot demote or disable the designated recovery administrator")
var ErrProjectMembershipNotFound = errors.New("project membership not found")
var ErrOIDCRegistrationConflict = errors.New("OIDC registration conflicts with its durable authority")
var ErrOIDCApprovalConflict = errors.New("OIDC first-binding approval conflicts with an existing approval or binding")
var ErrOIDCAlreadyBound = errors.New("human already has an OIDC binding")
var ErrOIDCApprovalRevoked = errors.New("bootstrap OIDC approval was explicitly revoked")

type UserPatch struct {
	ExpectedEmail  *string
	SetDisplayName bool
	DisplayName    *string
	GlobalRole     *domain.GlobalRole
	UpdatedAt      time.Time
	RequireActive  bool
	AuditActor     *domain.AuditActor
}

type UserRepository interface {
	ResolveOIDC(ctx context.Context, issuer, subject, email string, name *string, now time.Time, admission domain.OIDCAdmission) (domain.User, error)
	Create(ctx context.Context, user domain.User) (domain.User, error)
	CreateAudited(ctx context.Context, user domain.User, actor domain.AuditActor) (domain.User, error)
	GetByID(ctx context.Context, id string) (domain.User, error)
	GetByEmail(ctx context.Context, email string) (domain.User, error)
	List(ctx context.Context) ([]domain.User, error)
	Update(ctx context.Context, id string, patch UserPatch) (domain.User, error)
	SetHumanStatus(ctx context.Context, id string, status domain.PrincipalStatus, actor domain.AuditActor, now time.Time) (domain.User, error)
}

type OIDCAdmissionRepository interface {
	PinOIDCRegistration(context.Context, domain.OIDCRegistrationPin) error
	GetOIDCApproval(context.Context, string) (*domain.OIDCApproval, error)
	SetOIDCApproval(context.Context, string, *domain.OIDCApproval, domain.AuditActor, time.Time) error
}

type ProjectMembershipRepository interface {
	Upsert(ctx context.Context, membership domain.ProjectMembership, actor ...domain.AuditActor) (domain.ProjectMembership, error)
	Get(ctx context.Context, projectID string, principalID string) (domain.ProjectMembership, error)
	ListByPrincipalID(ctx context.Context, principalID string) ([]domain.ProjectMembership, error)
	ListByProjectID(ctx context.Context, projectID string) ([]domain.ProjectMembershipWithUser, error)
	Delete(ctx context.Context, projectID string, principalID string, actor ...domain.AuditActor) error
}

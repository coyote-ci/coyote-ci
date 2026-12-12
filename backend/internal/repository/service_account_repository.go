package repository

import (
	"context"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

var ErrServiceAccountNotFound = errors.New("service account was not found")
var ErrServiceAccountSlugConflict = errors.New("service account slug already exists")

type ServiceAccountRepository interface {
	Create(ctx context.Context, account domain.ServiceAccount, actor domain.AuditActor) (domain.ServiceAccount, error)
	Get(ctx context.Context, id string) (domain.ServiceAccount, error)
	List(ctx context.Context) ([]domain.ServiceAccount, error)
	ListGrants(ctx context.Context, id string) ([]domain.ProjectMembership, error)
	Update(ctx context.Context, id string, patch domain.ServiceAccountPatch, actor domain.AuditActor, now time.Time) (domain.ServiceAccount, error)
	SetActive(ctx context.Context, id string, active bool, actor domain.AuditActor, now time.Time) (domain.ServiceAccount, error)
	GrantViewer(ctx context.Context, id string, projectID string, actor domain.AuditActor, now time.Time) (domain.ProjectMembership, error)
	RemoveGrant(ctx context.Context, id string, projectID string, actor domain.AuditActor, now time.Time) error
}

package repository

import (
	"context"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

var ErrServiceAccountNotFound = errors.New("service account was not found")
var ErrServiceAccountSlugConflict = errors.New("service account slug already exists")

var ErrServiceAccountInactive = errors.New("service account is inactive")
var ErrServiceAccountCredentialNotFound = errors.New("service account credential was not found")
var ErrServiceAccountCredentialExpiration = errors.New("credential expiration must be in the future and within the configured maximum lifetime")

type ServiceAccountCredentialRepository interface {
	IssueCredential(context.Context, domain.ServiceAccountCredential, string, domain.AuditActor) (domain.ServiceAccountCredential, error)
	ListCredentials(context.Context, string) ([]domain.ServiceAccountCredential, error)
	RevokeCredential(context.Context, string, string, domain.AuditActor) error
	ResolveCredential(context.Context, string) (domain.ServiceAccountCredential, error)
	TouchCredentialLastUsed(context.Context, string, string) error
}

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

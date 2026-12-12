package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var ErrServiceAccountIDInvalid = errors.New("service account id must be a UUID")
var ErrServiceAccountProjectIDInvalid = errors.New("project id must be a UUID")
var ErrServiceAccountSlugInvalid = errors.New("slug must contain 1 to 63 lowercase letters, digits or single hyphens between words")
var ErrServiceAccountNameInvalid = errors.New("display_name must contain 1 to 120 characters")
var ErrServiceAccountDescriptionInvalid = errors.New("description must contain at most 1000 characters")
var ErrServiceAccountGrantRoleInvalid = errors.New("service account project role must be viewer")

var serviceAccountSlug = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type ServiceAccountService struct {
	accounts repository.ServiceAccountRepository
	now      func() time.Time
}

func NewServiceAccountService(accounts repository.ServiceAccountRepository) *ServiceAccountService {
	return &ServiceAccountService{accounts: accounts, now: time.Now}
}

func (service *ServiceAccountService) Create(ctx context.Context, slug string, name string, description *string, actor domain.AuditActor) (domain.ServiceAccount, error) {
	if len(slug) > 63 || !serviceAccountSlug.MatchString(slug) {
		return domain.ServiceAccount{}, ErrServiceAccountSlugInvalid
	}
	name = strings.TrimSpace(name)
	if name == "" || !validServiceAccountText(name, 120) {
		return domain.ServiceAccount{}, ErrServiceAccountNameInvalid
	}
	if description != nil && !validServiceAccountText(*description, 1000) {
		return domain.ServiceAccount{}, ErrServiceAccountDescriptionInvalid
	}
	return service.accounts.Create(ctx, domain.ServiceAccount{
		ID: uuid.NewString(), Slug: slug, DisplayName: name, Description: description, CreatedAt: service.now().UTC(),
	}, actor)
}

func (service *ServiceAccountService) List(ctx context.Context) ([]domain.ServiceAccount, error) {
	return service.accounts.List(ctx)
}

func (service *ServiceAccountService) Inspect(ctx context.Context, id string) (domain.ServiceAccount, []domain.ProjectMembership, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return domain.ServiceAccount{}, nil, ErrServiceAccountIDInvalid
	}
	account, err := service.accounts.Get(ctx, parsed.String())
	if err != nil {
		return domain.ServiceAccount{}, nil, err
	}
	grants, err := service.accounts.ListGrants(ctx, account.ID)
	return account, grants, err
}

func (service *ServiceAccountService) Update(ctx context.Context, id string, patch domain.ServiceAccountPatch, actor domain.AuditActor) (domain.ServiceAccount, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return domain.ServiceAccount{}, ErrServiceAccountIDInvalid
	}
	if patch.DisplayName != nil {
		name := strings.TrimSpace(*patch.DisplayName)
		if name == "" || !validServiceAccountText(name, 120) {
			return domain.ServiceAccount{}, ErrServiceAccountNameInvalid
		}
		patch.DisplayName = &name
	}
	if patch.DescriptionSet && patch.Description != nil && !validServiceAccountText(*patch.Description, 1000) {
		return domain.ServiceAccount{}, ErrServiceAccountDescriptionInvalid
	}
	return service.accounts.Update(ctx, parsed.String(), patch, actor, service.now().UTC())
}

func (service *ServiceAccountService) SetActive(ctx context.Context, id string, active bool, actor domain.AuditActor) (domain.ServiceAccount, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return domain.ServiceAccount{}, ErrServiceAccountIDInvalid
	}
	return service.accounts.SetActive(ctx, parsed.String(), active, actor, service.now().UTC())
}

func (service *ServiceAccountService) Grant(ctx context.Context, id string, projectID string, role string, actor domain.AuditActor) (domain.ProjectMembership, error) {
	id, projectID, err := parseGrantIDs(id, projectID)
	if err != nil {
		return domain.ProjectMembership{}, err
	}
	if role != string(domain.ProjectMemberRoleViewer) {
		return domain.ProjectMembership{}, ErrServiceAccountGrantRoleInvalid
	}
	return service.accounts.GrantViewer(ctx, id, projectID, actor, service.now().UTC())
}

func (service *ServiceAccountService) RemoveGrant(ctx context.Context, id string, projectID string, actor domain.AuditActor) error {
	id, projectID, err := parseGrantIDs(id, projectID)
	if err != nil {
		return err
	}
	return service.accounts.RemoveGrant(ctx, id, projectID, actor, service.now().UTC())
}

func parseGrantIDs(id string, projectID string) (string, string, error) {
	account, err := uuid.Parse(id)
	if err != nil {
		return "", "", ErrServiceAccountIDInvalid
	}
	project, err := uuid.Parse(projectID)
	if err != nil {
		return "", "", ErrServiceAccountProjectIDInvalid
	}
	return account.String(), project.String(), nil
}

func validServiceAccountText(value string, limit int) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && utf8.RuneCountInString(value) <= limit
}

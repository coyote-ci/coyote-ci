package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var ErrProjectIDRequired = errors.New("project id is required")
var ErrProjectNameRequired = errors.New("project name is required")
var ErrProjectSlugRequired = errors.New("project slug is required")
var ErrProjectSlugInvalid = errors.New("project slug must be lowercase kebab-case")
var ErrDefaultProjectDeleteForbidden = repository.ErrDefaultProjectDeleteForbidden

var projectSlugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type ProjectService struct {
	projects repository.ProjectRepository
	now      func() time.Time
}

type auditedProjectRepository interface {
	CreateAudited(context.Context, domain.Project, domain.AuditActor) (domain.Project, error)
	UpdateAudited(context.Context, string, repository.ProjectAuditPatch, domain.AuditActor) (domain.Project, error)
	DeleteAudited(context.Context, string, domain.AuditActor, time.Time) error
}

func NewProjectService(projects repository.ProjectRepository) *ProjectService {
	return &ProjectService{projects: projects, now: time.Now}
}

type CreateProjectInput struct {
	Name        string
	Slug        string
	Description *string
	IsPublic    bool
	AuditActor  domain.AuditActor
}

type UpdateProjectInput struct {
	Name        *string
	Slug        *string
	Description OptionalStringPatch
	IsPublic    *bool
	AuditActor  domain.AuditActor
}

func (s *ProjectService) CreateProject(ctx context.Context, input CreateProjectInput) (domain.Project, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return domain.Project{}, ErrProjectNameRequired
	}
	slug := normalizeProjectSlug(input.Slug)
	if slug == "" {
		return domain.Project{}, ErrProjectSlugRequired
	}
	if !projectSlugPattern.MatchString(slug) {
		return domain.Project{}, ErrProjectSlugInvalid
	}

	now := s.now().UTC()
	project := domain.Project{
		ID:          uuid.NewString(),
		Name:        name,
		Slug:        slug,
		Description: normalizeStringPtr(input.Description),
		IsPublic:    input.IsPublic,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if audited, ok := s.projects.(auditedProjectRepository); ok {
		return audited.CreateAudited(ctx, project, input.AuditActor)
	}
	return s.projects.Create(ctx, project)
}

func (s *ProjectService) GetProject(ctx context.Context, id string) (domain.Project, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return domain.Project{}, ErrProjectIDRequired
	}
	return s.projects.GetByID(ctx, trimmed)
}

func (s *ProjectService) GetProjectsByIDs(ctx context.Context, ids []string) ([]domain.Project, error) {
	return s.projects.GetByIDs(ctx, ids)
}

func (s *ProjectService) GetProjectBySlug(ctx context.Context, slug string) (domain.Project, error) {
	trimmed := normalizeProjectSlug(slug)
	if trimmed == "" {
		return domain.Project{}, ErrProjectSlugRequired
	}
	return s.projects.GetBySlug(ctx, trimmed)
}

func (s *ProjectService) ListProjects(ctx context.Context) ([]domain.Project, error) {
	return s.projects.List(ctx)
}

func (s *ProjectService) UpdateProject(ctx context.Context, id string, input UpdateProjectInput) (domain.Project, error) {
	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		return domain.Project{}, ErrProjectIDRequired
	}

	patch := repository.ProjectAuditPatch{SetDescription: input.Description.Set, Description: normalizeStringPtr(input.Description.Value),
		IsPublic: input.IsPublic, UpdatedAt: s.now().UTC()}
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" {
			return domain.Project{}, ErrProjectNameRequired
		}
		patch.Name = &name
	}
	if input.Slug != nil {
		slug := normalizeProjectSlug(*input.Slug)
		if slug == "" {
			return domain.Project{}, ErrProjectSlugRequired
		}
		if !projectSlugPattern.MatchString(slug) {
			return domain.Project{}, ErrProjectSlugInvalid
		}
		patch.Slug = &slug
	}
	if audited, ok := s.projects.(auditedProjectRepository); ok {
		return audited.UpdateAudited(ctx, trimmedID, patch, input.AuditActor)
	}
	current, err := s.projects.GetByID(ctx, trimmedID)
	if err != nil {
		return domain.Project{}, err
	}
	if patch.Name != nil {
		current.Name = *patch.Name
	}
	if patch.Slug != nil {
		current.Slug = *patch.Slug
	}
	if input.Description.Set {
		current.Description = patch.Description
	}
	if input.IsPublic != nil {
		current.IsPublic = *input.IsPublic
	}

	current.UpdatedAt = patch.UpdatedAt
	return s.projects.Update(ctx, current)
}

func (s *ProjectService) DeleteProject(ctx context.Context, id string) error {
	return s.DeleteProjectAudited(ctx, id, domain.AuditActor{})
}

func (s *ProjectService) DeleteProjectAudited(ctx context.Context, id string, actor domain.AuditActor) error {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return ErrProjectIDRequired
	}
	if audited, ok := s.projects.(auditedProjectRepository); ok {
		return audited.DeleteAudited(ctx, trimmed, actor, s.now().UTC())
	}
	project, err := s.projects.GetByID(ctx, trimmed)
	if err != nil {
		return err
	}
	if project.Slug == domain.DefaultProjectSlug {
		return ErrDefaultProjectDeleteForbidden
	}
	return s.projects.Delete(ctx, trimmed)
}

func normalizeProjectSlug(value string) string {
	return strings.TrimSpace(strings.ToLower(value))
}

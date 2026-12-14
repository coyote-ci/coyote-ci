package repository

import (
	"context"
	"errors"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type InitialJobBuildPlan struct {
	Build   domain.Build
	Steps   []domain.BuildStep
	Jobs    []domain.ExecutionJob
	Outputs []domain.ExecutionJobOutput
}

var ErrJobNotFound = errors.New("job not found")

type JobRepository interface {
	Create(ctx context.Context, job domain.Job) (domain.Job, error)
	Delete(ctx context.Context, id string) error
	FindByProjectIDAndName(ctx context.Context, projectID string, name string, limit int) ([]domain.Job, error)
	GetByIDs(ctx context.Context, ids []string) ([]domain.Job, error)
	List(ctx context.Context) ([]domain.Job, error)
	ListPaged(ctx context.Context, params ListParams) ([]domain.Job, error)
	ListByProjectID(ctx context.Context, projectID string) ([]domain.Job, error)
	ListPushEnabledByRepository(ctx context.Context, repositoryURL string) ([]domain.Job, error)
	ListPushEnabledByRepositoryID(ctx context.Context, repositoryID string) ([]domain.Job, error)
	ListPullRequestEnabledByRepositoryID(ctx context.Context, repositoryID string) ([]domain.Job, error)
	GetByID(ctx context.Context, id string) (domain.Job, error)
	Update(ctx context.Context, job domain.Job) (domain.Job, error)
}

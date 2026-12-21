package memory

import (
	"context"
	"sync"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type ExternalImageBuildRepository struct {
	mu     *sync.RWMutex
	jobs   *ExecutionJobRepository
	builds map[string]domain.ExternalImageBuild
	now    func() time.Time
}

func NewExternalImageBuildRepository() *ExternalImageBuildRepository {
	return newExternalImageBuildRepository(nil)
}

func newExternalImageBuildRepository(jobs *ExecutionJobRepository) *ExternalImageBuildRepository {
	mutex := &sync.RWMutex{}
	if jobs != nil {
		mutex = &jobs.mu
	}
	return &ExternalImageBuildRepository{mu: mutex, jobs: jobs, builds: map[string]domain.ExternalImageBuild{}, now: func() time.Time { return time.Now().UTC() }}
}

func (r *ExternalImageBuildRepository) CreateIntent(_ context.Context, build domain.ExternalImageBuild) (domain.ExternalImageBuild, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, found := r.builds[build.ExecutionJobID]; found {
		return cloneExternalImageBuild(existing), nil
	}
	now := r.now()
	if r.jobs != nil {
		job := r.jobs.jobsByID[build.ExecutionJobID]
		if job.Status != domain.ExecutionJobStatusRunning || job.ClaimToken == nil || job.ClaimExpiresAt == nil || !job.ClaimExpiresAt.After(now) {
			return domain.ExternalImageBuild{}, repository.ErrExternalImageBuildNotFound
		}
	}
	build.SubmissionState = domain.ExternalImageBuildSubmissionIntent
	build.CreatedAt = now
	build.UpdatedAt = build.CreatedAt
	r.builds[build.ExecutionJobID] = cloneExternalImageBuild(build)
	return cloneExternalImageBuild(build), nil
}

func (r *ExternalImageBuildRepository) GetByExecutionJobID(_ context.Context, executionJobID string) (domain.ExternalImageBuild, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	build, found := r.builds[executionJobID]
	if !found {
		return domain.ExternalImageBuild{}, repository.ErrExternalImageBuildNotFound
	}
	return cloneExternalImageBuild(build), nil
}

func (r *ExternalImageBuildRepository) Update(_ context.Context, build domain.ExternalImageBuild) (domain.ExternalImageBuild, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, found := r.builds[build.ExecutionJobID]; !found {
		return domain.ExternalImageBuild{}, repository.ErrExternalImageBuildNotFound
	}
	build.UpdatedAt = r.now()
	r.builds[build.ExecutionJobID] = cloneExternalImageBuild(build)
	return cloneExternalImageBuild(build), nil
}

func cloneExternalImageBuild(build domain.ExternalImageBuild) domain.ExternalImageBuild {
	build.ConsumedArtifacts = append([]domain.ImageBuildArtifact(nil), build.ConsumedArtifacts...)
	if build.SubmittedAt != nil {
		value := *build.SubmittedAt
		build.SubmittedAt = &value
	}
	return build
}

var _ repository.ExternalImageBuildRepository = (*ExternalImageBuildRepository)(nil)

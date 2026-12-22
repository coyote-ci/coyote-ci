package memory

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type JobRepository struct {
	mu               sync.RWMutex
	jobs             map[string]domain.Job
	scmConnections   *SCMConnectionRepository
	scmRegistrations *SCMRepositoryRegistrationRepository
	initialBuilds    *QueuedPlanRepository
}

func NewJobRepository() *JobRepository {
	return &JobRepository{jobs: map[string]domain.Job{}}
}

func (r *JobRepository) WithSCMBindings(connections *SCMConnectionRepository, registrations *SCMRepositoryRegistrationRepository, builds *QueuedPlanRepository) *JobRepository {
	r.scmConnections = connections
	r.scmRegistrations = registrations
	r.initialBuilds = builds
	if builds != nil {
		builds.jobDefinitions.Store(r)
	}
	return r
}

func (r *JobRepository) CreateAuthorizedSCMJob(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan, identity domain.RepositoryIdentitySnapshot) (domain.Job, domain.Build, error) {
	return r.createSCMJob(ctx, job, plan, identity, "")
}

func (r *JobRepository) CreateFencedSCMJob(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan, identity domain.RepositoryIdentitySnapshot, incarnation string) (domain.Job, domain.Build, error) {
	if incarnation == "" {
		return domain.Job{}, domain.Build{}, repository.ErrSCMProjectAccessDenied
	}
	return r.createSCMJob(ctx, job, plan, identity, incarnation)
}

func (r *JobRepository) createSCMJob(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan, identity domain.RepositoryIdentitySnapshot, incarnation string) (domain.Job, domain.Build, error) {
	if err := repository.ValidateInitialSCMJobBinding(job, plan, &identity); err != nil {
		return domain.Job{}, domain.Build{}, err
	}
	if r.scmConnections == nil || r.scmRegistrations == nil || (plan != nil && r.initialBuilds == nil) {
		return domain.Job{}, domain.Build{}, errors.New("SCM binding writer not configured")
	}
	var build domain.Build
	err := r.scmConnections.withSCMProjectAccess(ctx, job.ProjectID, identity, func() error {
		if incarnation != "" {
			if _, grantErr := r.scmConnections.projectConnectionIncarnationLocked(ctx, job.ProjectID, identity.SCMConnectionID, incarnation); grantErr != nil {
				return grantErr
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.scmRegistrations.mu.RLock()
		defer r.scmRegistrations.mu.RUnlock()
		if registrationErr := r.validateSCMRepositoryLocked(job.RepositoryURL, identity); registrationErr != nil {
			return registrationErr
		}
		if _, exists := r.jobs[job.ID]; job.ID == "" || exists {
			return errors.New("invalid job in initial execution plan")
		}
		if plan != nil {
			var planErr error
			build, planErr = r.initialBuilds.createQueuedPlan(plan.Build, plan.Steps, plan.Jobs, plan.Outputs)
			if planErr != nil {
				return planErr
			}
		}
		job.ArtifactTriggers = domain.NormalizeJobArtifactTriggers(job.ArtifactTriggers)
		r.jobs[job.ID] = job
		return nil
	})
	if err != nil {
		return domain.Job{}, domain.Build{}, err
	}
	return job, build, nil
}

func (r *JobRepository) validateSCMRepositoryLocked(cloneURL string, identity domain.RepositoryIdentitySnapshot) error {
	registration, found := r.scmRegistrations.repositories[identity.RegisteredRepositoryID]
	if !found || registration.Disabled || registration.ConnectionID != identity.SCMConnectionID || registration.ProviderRepositoryID != identity.ProviderRepositoryID {
		return repository.ErrSCMProjectAccessDenied
	}
	if cloneURL != registration.CloneURL {
		return repository.ErrSCMBindingChanged
	}
	return nil
}

func (r *JobRepository) CreateAuthorizedSCMJobBuild(ctx context.Context, admission repository.SCMJobBuildAdmission, plan repository.InitialJobBuildPlan) (domain.Build, error) {
	if validationErr := admission.ValidateBuild(plan.Build); validationErr != nil {
		return domain.Build{}, validationErr
	}
	if r.scmConnections == nil || r.scmRegistrations == nil || r.initialBuilds == nil {
		return domain.Build{}, errors.New("SCM build plan writer not configured")
	}
	var created domain.Build
	err := r.scmConnections.withSCMProjectAccess(ctx, admission.ProjectID, admission.Identity, func() error {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.withSCMJobBuildBindingLocked(admission, func() error {
			var planErr error
			created, planErr = r.initialBuilds.createQueuedPlan(plan.Build, plan.Steps, plan.Jobs, plan.Outputs)
			return planErr
		})
	})
	return created, err
}

func (r *JobRepository) withSCMJobBuildBindingLocked(admission repository.SCMJobBuildAdmission, persist func() error) error {
	if bindingErr := admission.ValidateJob(r.jobs[admission.JobID]); bindingErr != nil {
		return bindingErr
	}
	r.scmRegistrations.mu.RLock()
	defer r.scmRegistrations.mu.RUnlock()
	if registrationErr := r.validateSCMRepositoryLocked(admission.RepositoryURL, admission.Identity); registrationErr != nil {
		return registrationErr
	}
	return persist()
}

func (r *JobRepository) UpdateWithSCMBinding(ctx context.Context, id string, change *repository.SCMJobBindingChange, patch func(domain.Job) (domain.Job, error)) (domain.Job, error) {
	var updated domain.Job
	persist := func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		current, found := r.jobs[id]
		if !found {
			return repository.ErrJobNotFound
		}
		next, err := patch(current)
		if err != nil {
			return err
		}
		if bindingErr := change.Validate(current, next); bindingErr != nil {
			return bindingErr
		}
		if change != nil && change.Target != nil {
			r.scmRegistrations.mu.RLock()
			defer r.scmRegistrations.mu.RUnlock()
			if registrationErr := r.validateSCMRepositoryLocked(next.RepositoryURL, *change.Target); registrationErr != nil {
				return registrationErr
			}
		}
		next.ArtifactTriggers = domain.NormalizeJobArtifactTriggers(next.ArtifactTriggers)
		r.jobs[id], updated = next, next
		return nil
	}
	if change == nil || change.Target == nil {
		err := persist()
		return updated, err
	}
	if r.scmConnections == nil || r.scmRegistrations == nil {
		return domain.Job{}, errors.New("SCM binding writer not configured")
	}
	err := r.scmConnections.withSCMProjectAccess(ctx, change.ProjectID, *change.Target, persist)
	return updated, err
}

func (r *JobRepository) Create(_ context.Context, job domain.Job) (domain.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if job.ID == "" {
		job.ID = uuid.NewString()
	}
	job.ArtifactTriggers = domain.NormalizeJobArtifactTriggers(job.ArtifactTriggers)
	r.jobs[job.ID] = job
	return job, nil
}

func (r *JobRepository) Delete(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.jobs[id]; !ok {
		return repository.ErrJobNotFound
	}
	delete(r.jobs, id)
	return nil
}

func (r *JobRepository) List(_ context.Context) ([]domain.Job, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]domain.Job, 0, len(r.jobs))
	for _, job := range r.jobs {
		out = append(out, job)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})

	return out, nil
}

func (r *JobRepository) GetByIDs(_ context.Context, ids []string) ([]domain.Job, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	seen := make(map[string]struct{}, len(ids))
	out := make([]domain.Job, 0, len(ids))
	for _, id := range ids {
		trimmedID := strings.TrimSpace(id)
		if trimmedID == "" {
			continue
		}
		if _, ok := seen[trimmedID]; ok {
			continue
		}
		seen[trimmedID] = struct{}{}
		job, ok := r.jobs[trimmedID]
		if !ok {
			continue
		}
		out = append(out, job)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})

	return out, nil
}

func (r *JobRepository) ListPaged(ctx context.Context, params repository.ListParams) ([]domain.Job, error) {
	all, err := r.List(ctx)
	if err != nil {
		return nil, err
	}

	limit, offset := clampMemoryPageParams(params)
	if offset >= len(all) {
		return []domain.Job{}, nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end], nil
}

func (r *JobRepository) ListByProjectID(_ context.Context, projectID string) ([]domain.Job, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]domain.Job, 0)
	for _, job := range r.jobs {
		if job.ProjectID == projectID {
			out = append(out, job)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})

	return out, nil
}

func (r *JobRepository) FindByProjectIDAndName(_ context.Context, projectID string, name string, limit int) ([]domain.Job, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if limit <= 0 {
		limit = 1
	}

	out := make([]domain.Job, 0)
	for _, job := range r.jobs {
		if job.ProjectID != projectID || job.Name != name {
			continue
		}
		out = append(out, job)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})

	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *JobRepository) ListPushEnabledByRepository(_ context.Context, repositoryURL string) ([]domain.Job, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	normalizedRepo := normalizeRepositoryURLForMatch(repositoryURL)
	if normalizedRepo == "" {
		return []domain.Job{}, nil
	}

	out := make([]domain.Job, 0)
	for _, job := range r.jobs {
		if !job.Enabled || !job.PushEnabled || job.RepositoryID != nil {
			continue
		}
		if normalizeRepositoryURLForMatch(job.RepositoryURL) != normalizedRepo {
			continue
		}
		out = append(out, job)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})

	return out, nil
}

func (r *JobRepository) ListPushEnabledByRepositoryID(_ context.Context, repositoryID string) ([]domain.Job, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	repositoryID = strings.TrimSpace(repositoryID)
	if repositoryID == "" {
		return []domain.Job{}, nil
	}

	out := make([]domain.Job, 0)
	for _, job := range r.jobs {
		if !job.Enabled || !job.PushEnabled || job.RepositoryID == nil || strings.TrimSpace(*job.RepositoryID) != repositoryID {
			continue
		}
		out = append(out, job)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func (r *JobRepository) ListPullRequestEnabledByRepositoryID(_ context.Context, repositoryID string) ([]domain.Job, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	repositoryID = strings.TrimSpace(repositoryID)
	if repositoryID == "" {
		return []domain.Job{}, nil
	}

	out := make([]domain.Job, 0)
	for _, job := range r.jobs {
		if !job.Enabled || !job.PullRequestEnabled || job.RepositoryID == nil || strings.TrimSpace(*job.RepositoryID) != repositoryID {
			continue
		}
		out = append(out, job)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func normalizeRepositoryURLForMatch(value string) string {
	trimmed := strings.TrimSpace(strings.ToLower(value))
	if trimmed == "" {
		return ""
	}
	trimmed = strings.TrimSuffix(trimmed, "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	return trimmed
}

func (r *JobRepository) GetByID(_ context.Context, id string) (domain.Job, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	job, ok := r.jobs[id]
	if !ok {
		return domain.Job{}, repository.ErrJobNotFound
	}
	return job, nil
}

func (r *JobRepository) Update(_ context.Context, job domain.Job) (domain.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.jobs[job.ID]; !ok {
		return domain.Job{}, repository.ErrJobNotFound
	}
	job.ArtifactTriggers = domain.NormalizeJobArtifactTriggers(job.ArtifactTriggers)
	r.jobs[job.ID] = job
	return job, nil
}

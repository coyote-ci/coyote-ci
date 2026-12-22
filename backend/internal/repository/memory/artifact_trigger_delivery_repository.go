package memory

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type ArtifactTriggerDeliveryRepository struct {
	mu         sync.RWMutex
	deliveries map[string]domain.ArtifactTriggerDelivery
	index      map[string]string
	consumers  *JobRepository
	builds     *BuildRepository
	jobs       *ExecutionJobRepository
	outputs    *ExecutionJobOutputRepository
}

func NewArtifactBuildDeliveryRepository(consumers *JobRepository, builds *BuildRepository, jobs *ExecutionJobRepository, outputs *ExecutionJobOutputRepository) *ArtifactTriggerDeliveryRepository {
	r := NewArtifactTriggerDeliveryRepository()
	r.consumers, r.builds, r.jobs, r.outputs = consumers, builds, jobs, outputs
	return r
}

func (r *ArtifactTriggerDeliveryRepository) CreateArtifactBuild(ctx context.Context, id string, claim time.Time, plan repository.ArtifactBuildPlan) (domain.Build, error) {
	admission := plan.SCMAdmission
	if admission == nil {
		return r.createArtifactBuild(id, claim, plan)
	}
	if linked, found, linkErr := r.readLinkedBuild(ctx, id); found || linkErr != nil {
		return linked, linkErr
	}
	if validationErr := admission.ValidateBuild(plan.Build); validationErr != nil {
		return domain.Build{}, validationErr
	}
	if r.consumers == nil || r.consumers.scmConnections == nil || r.consumers.scmRegistrations == nil {
		return domain.Build{}, errors.New("SCM artifact build writer not configured")
	}
	var created domain.Build
	err := r.consumers.scmConnections.withSCMProjectAccess(ctx, admission.ProjectID, admission.Identity, func() error {
		var createErr error
		created, createErr = r.createArtifactBuild(id, claim, plan)
		return createErr
	})
	if errors.Is(err, repository.ErrSCMProjectAccessDenied) {
		if linked, found, linkErr := r.readLinkedBuild(ctx, id); found || linkErr != nil {
			return linked, linkErr
		}
	}
	return created, err
}

func (r *ArtifactTriggerDeliveryRepository) readLinkedBuild(ctx context.Context, id string) (domain.Build, bool, error) {
	delivery, err := r.GetByID(ctx, id)
	if err != nil || delivery.Status != domain.ArtifactTriggerDeliveryStatusQueued || delivery.QueuedBuildID == nil {
		return domain.Build{}, false, err
	}
	if r.builds == nil {
		return domain.Build{}, false, errors.New("artifact build repository not configured")
	}
	build, err := r.builds.GetByID(ctx, *delivery.QueuedBuildID)
	return build, true, err
}

func (r *ArtifactTriggerDeliveryRepository) createArtifactBuild(id string, claim time.Time, plan repository.ArtifactBuildPlan) (domain.Build, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delivery, ok := r.deliveries[id]
	if !ok {
		return domain.Build{}, repository.ErrArtifactTriggerDeliveryNotFound
	}
	if r.consumers == nil || r.builds == nil || r.jobs == nil || r.outputs == nil {
		return domain.Build{}, errors.New("artifact build repositories not configured")
	}
	if delivery.Status == domain.ArtifactTriggerDeliveryStatusQueued && delivery.QueuedBuildID != nil {
		r.builds.mu.RLock()
		defer r.builds.mu.RUnlock()
		linked, found := r.builds.builds[*delivery.QueuedBuildID]
		if !found {
			return domain.Build{}, repository.ErrBuildNotFound
		}
		return cloneBuildApplicationVersion(linked), nil
	}
	r.consumers.mu.RLock()
	defer r.consumers.mu.RUnlock()
	consumer := r.consumers.jobs[delivery.ConsumerJobID]
	if !plan.Matches(delivery, claim) {
		return domain.Build{}, repository.ErrArtifactTriggerDeliveryRetryNotClaimable
	}
	var created domain.Build
	persist := func() error {
		r.jobs.mu.Lock()
		defer r.jobs.mu.Unlock()
		r.builds.mu.Lock()
		defer r.builds.mu.Unlock()
		r.outputs.mu.Lock()
		defer r.outputs.mu.Unlock()
		writer := QueuedPlanRepository{BuildRepository: r.builds, jobs: r.jobs, outputs: r.outputs}
		var createErr error
		created, createErr = writer.createQueuedPlanLocked(plan.Build, plan.Steps, plan.Jobs, plan.Outputs)
		if createErr != nil {
			return createErr
		}
		delivery.QueuedBuildID, delivery.ErrorMessage, delivery.UpdatedAt, delivery.Status = &created.ID, nil, time.Now().UTC(), domain.ArtifactTriggerDeliveryStatusQueued
		r.deliveries[id] = delivery
		return nil
	}
	if plan.SCMAdmission != nil {
		err := r.consumers.withSCMJobBuildBindingLocked(*plan.SCMAdmission, persist)
		return created, err
	}
	if consumer.ProjectID != delivery.ProducerProjectID || !consumer.UpdatedAt.Equal(plan.ConsumerUpdatedAt) {
		return domain.Build{}, repository.ErrArtifactTriggerDeliveryRetryNotClaimable
	}
	if consumer.RepositoryID != nil || repository.HasSCMBuildIdentity(plan.Build) {
		return domain.Build{}, repository.ErrSCMProjectAccessDenied
	}
	err := persist()
	return created, err
}

func (r *ArtifactTriggerDeliveryRepository) FailPending(_ context.Context, id string, claim time.Time, message string) (domain.ArtifactTriggerDelivery, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delivery, ok := r.deliveries[id]
	if !ok {
		return delivery, repository.ErrArtifactTriggerDeliveryNotFound
	}
	if delivery.Status == domain.ArtifactTriggerDeliveryStatusPending && delivery.QueuedBuildID == nil && delivery.UpdatedAt.Equal(claim) {
		delivery.Status, delivery.ErrorMessage, delivery.UpdatedAt = domain.ArtifactTriggerDeliveryStatusFailed, &message, nextDeliveryTimestamp(delivery.UpdatedAt, time.Now().UTC())
		if strings.TrimSpace(message) == "" {
			delivery.ErrorMessage = nil
		}
		r.deliveries[id] = delivery
	}
	return delivery, nil
}

func NewArtifactTriggerDeliveryRepository() *ArtifactTriggerDeliveryRepository {
	return &ArtifactTriggerDeliveryRepository{
		deliveries: map[string]domain.ArtifactTriggerDelivery{},
		index:      map[string]string{},
	}
}

func (r *ArtifactTriggerDeliveryRepository) ListPendingAfter(_ context.Context, after string, limit int) ([]domain.ArtifactTriggerDelivery, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.builds == nil {
		return nil, errors.New("artifact build repositories not configured")
	}
	r.builds.mu.RLock()
	defer r.builds.mu.RUnlock()
	var pending []domain.ArtifactTriggerDelivery
	for _, delivery := range r.deliveries {
		if delivery.ID > after && delivery.Status == domain.ArtifactTriggerDeliveryStatusPending && delivery.QueuedBuildID == nil && domain.IsTerminalBuildStatus(r.builds.builds[delivery.ProducerBuildID].Status) {
			pending = append(pending, delivery)
		}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ID < pending[j].ID })
	return pending[:min(len(pending), limit)], nil
}

func (r *ArtifactTriggerDeliveryRepository) ClaimFailedForRetry(_ context.Context, id string, updatedAt time.Time) (domain.ArtifactTriggerDelivery, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delivery, ok := r.deliveries[strings.TrimSpace(id)]
	if !ok {
		return domain.ArtifactTriggerDelivery{}, repository.ErrArtifactTriggerDeliveryNotFound
	}
	if delivery.Status != domain.ArtifactTriggerDeliveryStatusFailed || delivery.QueuedBuildID != nil {
		return domain.ArtifactTriggerDelivery{}, repository.ErrArtifactTriggerDeliveryRetryNotClaimable
	}
	now := updatedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	delivery.Status = domain.ArtifactTriggerDeliveryStatusPending
	delivery.QueuedBuildID = nil
	delivery.ErrorMessage = nil
	delivery.UpdatedAt = nextDeliveryTimestamp(delivery.UpdatedAt, now)
	r.deliveries[delivery.ID] = delivery
	return delivery, nil
}

func nextDeliveryTimestamp(previous, now time.Time) time.Time {
	if !now.After(previous) {
		return previous.Add(time.Microsecond)
	}
	return now
}

func (r *ArtifactTriggerDeliveryRepository) Create(_ context.Context, delivery domain.ArtifactTriggerDelivery) (domain.ArtifactTriggerDelivery, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := artifactTriggerDeliveryKey(delivery.ArtifactID, delivery.ConsumerJobID)
	if _, exists := r.index[key]; exists {
		return domain.ArtifactTriggerDelivery{}, repository.ErrArtifactTriggerDeliveryDuplicate
	}
	return r.insertLocked(delivery), nil
}

func (r *ArtifactTriggerDeliveryRepository) insertLocked(delivery domain.ArtifactTriggerDelivery) domain.ArtifactTriggerDelivery {
	if delivery.ID == "" {
		delivery.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	if delivery.CreatedAt.IsZero() {
		delivery.CreatedAt = now
	}
	if delivery.UpdatedAt.IsZero() {
		delivery.UpdatedAt = delivery.CreatedAt
	}
	r.deliveries[delivery.ID] = delivery
	r.index[artifactTriggerDeliveryKey(delivery.ArtifactID, delivery.ConsumerJobID)] = delivery.ID
	return delivery
}

func (r *ArtifactTriggerDeliveryRepository) GetByArtifactIDAndConsumerJobID(_ context.Context, artifactID string, consumerJobID string) (domain.ArtifactTriggerDelivery, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	id, ok := r.index[artifactTriggerDeliveryKey(artifactID, consumerJobID)]
	if !ok {
		return domain.ArtifactTriggerDelivery{}, repository.ErrArtifactTriggerDeliveryNotFound
	}
	return r.deliveries[id], nil
}

func (r *ArtifactTriggerDeliveryRepository) ListByProducerBuildID(_ context.Context, producerBuildID string) ([]domain.ArtifactTriggerDelivery, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	trimmedProducerBuildID := strings.TrimSpace(producerBuildID)
	out := make([]domain.ArtifactTriggerDelivery, 0)
	for _, delivery := range r.deliveries {
		if delivery.ProducerBuildID != trimmedProducerBuildID {
			continue
		}
		out = append(out, delivery)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})

	return out, nil
}

func artifactTriggerDeliveryKey(artifactID string, consumerJobID string) string {
	return artifactID + "\x00" + consumerJobID
}

func (r *ArtifactTriggerDeliveryRepository) GetByID(_ context.Context, id string) (domain.ArtifactTriggerDelivery, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	delivery, ok := r.deliveries[strings.TrimSpace(id)]
	if !ok {
		return domain.ArtifactTriggerDelivery{}, repository.ErrArtifactTriggerDeliveryNotFound
	}
	return delivery, nil
}

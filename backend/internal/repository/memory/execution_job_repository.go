package memory

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type ExecutionJobRepository struct {
	bindings            map[string]repository.WorkloadBinding
	mu                  sync.RWMutex
	jobsByID            map[string]domain.ExecutionJob
	jobsByStep          map[string][]string
	jobsByBuild         map[string][]string
	builds              repository.BuildRepository
	externalImageBuilds *ExternalImageBuildRepository
}

type buildClaimOrder struct {
	priority int
	queuedAt time.Time
	status   domain.BuildStatus
	build    domain.Build
}

func NewExecutionJobRepository() *ExecutionJobRepository {
	jobs := &ExecutionJobRepository{
		bindings:    map[string]repository.WorkloadBinding{},
		jobsByID:    map[string]domain.ExecutionJob{},
		jobsByStep:  map[string][]string{},
		jobsByBuild: map[string][]string{},
	}
	jobs.externalImageBuilds = newExternalImageBuildRepository(jobs)
	return jobs
}

func (r *ExecutionJobRepository) ExternalImageBuilds() *ExternalImageBuildRepository {
	return r.externalImageBuilds
}

func (r *ExecutionJobRepository) SetBuildRepository(builds repository.BuildRepository) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if queued, ok := builds.(*QueuedPlanRepository); ok {
		builds = queued.BuildRepository
	}
	r.builds = builds
	if concrete, ok := builds.(*BuildRepository); ok && concrete != nil {
		concrete.executionJobs.Store(r)
	}
}

func (r *ExecutionJobRepository) VerifyWorkload(_ context.Context, jobID string, identity repository.WorkloadBinding, launchDigest string) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return repository.WorkloadClaim(r.jobsByID[jobID], r.bindings[jobID], identity, launchDigest, time.Now())
}

func (r *ExecutionJobRepository) BindWorkload(_ context.Context, jobID string, identity repository.WorkloadBinding, launchDigest string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	digest, err := repository.WorkloadClaim(r.jobsByID[jobID], r.bindings[jobID], identity, launchDigest, time.Now())
	if err != nil {
		return "", err
	}
	for otherID, other := range r.bindings {
		if otherID != jobID && other.Namespace == identity.Namespace && other.PodUID == identity.PodUID {
			return "", repository.ErrWorkloadDenied
		}
	}
	r.bindings[jobID] = identity
	return digest, nil
}

func (r *ExecutionJobRepository) CreateJobsForBuild(_ context.Context, jobs []domain.ExecutionJob) ([]domain.ExecutionJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if builds, ok := r.builds.(*BuildRepository); ok && builds != nil {
		builds.mu.RLock()
		defer builds.mu.RUnlock()
		for _, job := range jobs {
			build, exists := builds.builds[job.BuildID]
			if !exists {
				return nil, repository.ErrBuildNotFound
			}
			if domain.IsTerminalBuildStatus(build.Status) {
				return nil, repository.ErrInvalidBuildStatusTransition
			}
		}
	}
	return r.insertJobsLocked(jobs), nil
}

func (r *ExecutionJobRepository) insertJobsLocked(jobs []domain.ExecutionJob) []domain.ExecutionJob {
	out := make([]domain.ExecutionJob, 0, len(jobs))
	for _, job := range jobs {
		job.AttemptNumber = normalizeAttemptNumber(job.AttemptNumber)
		if strings.TrimSpace(job.NodeID) == "" {
			job.NodeID = domain.FallbackNodeID(job.StepIndex)
		}
		r.jobsByID[job.ID] = cloneExecutionJob(job)
		r.jobsByStep[job.StepID] = append(r.jobsByStep[job.StepID], job.ID)
		r.jobsByBuild[job.BuildID] = append(r.jobsByBuild[job.BuildID], job.ID)
		out = append(out, cloneExecutionJob(job))
	}

	r.sortBuildAndStepJobsLocked(jobs)
	return out
}

func (r *ExecutionJobRepository) sortBuildAndStepJobsLocked(jobs []domain.ExecutionJob) {
	buildSeen := map[string]struct{}{}
	stepSeen := map[string]struct{}{}

	for _, job := range jobs {
		if _, ok := buildSeen[job.BuildID]; !ok {
			buildSeen[job.BuildID] = struct{}{}
			ids := r.jobsByBuild[job.BuildID]
			sort.Slice(ids, func(i, j int) bool {
				left := r.jobsByID[ids[i]]
				right := r.jobsByID[ids[j]]
				if left.StepIndex == right.StepIndex {
					if left.AttemptNumber == right.AttemptNumber {
						if left.CreatedAt.Equal(right.CreatedAt) {
							return left.ID < right.ID
						}
						return left.CreatedAt.Before(right.CreatedAt)
					}
					return left.AttemptNumber < right.AttemptNumber
				}
				return left.StepIndex < right.StepIndex
			})
			r.jobsByBuild[job.BuildID] = ids
		}

		if _, ok := stepSeen[job.StepID]; !ok {
			stepSeen[job.StepID] = struct{}{}
			ids := r.jobsByStep[job.StepID]
			sort.Slice(ids, func(i, j int) bool {
				left := r.jobsByID[ids[i]]
				right := r.jobsByID[ids[j]]
				if left.AttemptNumber == right.AttemptNumber {
					if left.CreatedAt.Equal(right.CreatedAt) {
						return left.ID < right.ID
					}
					return left.CreatedAt.Before(right.CreatedAt)
				}
				return left.AttemptNumber < right.AttemptNumber
			})
			r.jobsByStep[job.StepID] = ids
		}
	}
}

func (r *ExecutionJobRepository) GetJobsByBuildID(_ context.Context, buildID string) ([]domain.ExecutionJob, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	ids := r.jobsByBuild[buildID]
	out := make([]domain.ExecutionJob, 0, len(ids))
	for _, id := range ids {
		out = append(out, cloneExecutionJob(r.jobsByID[id]))
	}
	return out, nil
}

func (r *ExecutionJobRepository) GetJobByID(_ context.Context, id string) (domain.ExecutionJob, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	job, ok := r.jobsByID[id]
	if !ok {
		return domain.ExecutionJob{}, repository.ErrExecutionJobNotFound
	}
	return cloneExecutionJob(job), nil
}

func (r *ExecutionJobRepository) GetJobByStepID(_ context.Context, stepID string) (domain.ExecutionJob, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	ids := r.jobsByStep[stepID]
	if len(ids) == 0 {
		return domain.ExecutionJob{}, repository.ErrExecutionJobNotFound
	}
	job := r.jobsByID[ids[len(ids)-1]]
	return cloneExecutionJob(job), nil
}

func (r *ExecutionJobRepository) ClaimNextRunnableJob(ctx context.Context, claim repository.StepClaim) (domain.ExecutionJob, bool, error) {
	r.mu.Lock()
	builds := r.builds
	candidates, buildIDs := r.claimCandidatesLocked(claim.ClaimedAt)
	r.mu.Unlock()

	if len(candidates) == 0 {
		return domain.ExecutionJob{}, false, nil
	}

	buildOrders, err := loadBuildClaimOrders(ctx, builds, buildIDs)
	if err != nil {
		return domain.ExecutionJob{}, false, err
	}
	sort.Slice(candidates, func(i, j int) bool {
		left := buildOrders[candidates[i].BuildID]
		right := buildOrders[candidates[j].BuildID]
		if left.priority != right.priority {
			return left.priority > right.priority
		}
		if !left.queuedAt.Equal(right.queuedAt) {
			return left.queuedAt.Before(right.queuedAt)
		}
		if candidates[i].CreatedAt.Equal(candidates[j].CreatedAt) {
			if candidates[i].StepIndex == candidates[j].StepIndex {
				if candidates[i].AttemptNumber == candidates[j].AttemptNumber {
					return candidates[i].ID < candidates[j].ID
				}
				return candidates[i].AttemptNumber < candidates[j].AttemptNumber
			}
			return candidates[i].StepIndex < candidates[j].StepIndex
		}
		return candidates[i].CreatedAt.Before(candidates[j].CreatedAt)
	})

	for _, candidate := range candidates {
		order := buildOrders[candidate.BuildID]
		buildStatus := order.status
		if buildStatus != domain.BuildStatusQueued && buildStatus != domain.BuildStatusRunning {
			continue
		}
		job, claimed, claimErr := r.claimExecutionCandidate(ctx, builds, order.build, candidate, claim, false)
		if claimErr != nil || claimed {
			return job, claimed, claimErr
		}
	}

	return domain.ExecutionJob{}, false, nil
}

func (r *ExecutionJobRepository) claimCandidatesLocked(now time.Time) ([]domain.ExecutionJob, map[string]struct{}) {
	candidates := make([]domain.ExecutionJob, 0)
	buildIDs := make(map[string]struct{})
	runnableByBuild := make(map[string]map[string]domain.ExecutionJob)
	for _, job := range r.jobsByID {
		latestByNode, ok := runnableByBuild[job.BuildID]
		if !ok {
			latestByNode = latestJobsByNodeID(r.jobsByBuild[job.BuildID], r.jobsByID)
			runnableByBuild[job.BuildID] = latestByNode
		}
		if !isClaimCandidate(job, latestByNode, now) {
			continue
		}
		candidates = append(candidates, job)
		buildIDs[job.BuildID] = struct{}{}
	}
	return candidates, buildIDs
}

func loadBuildClaimOrders(ctx context.Context, builds repository.BuildRepository, buildIDs map[string]struct{}) (map[string]buildClaimOrder, error) {
	orders := make(map[string]buildClaimOrder, len(buildIDs))
	for buildID := range buildIDs {
		orders[buildID] = defaultBuildClaimOrder()
	}
	if builds == nil {
		return orders, nil
	}
	for buildID := range buildIDs {
		build, err := builds.GetByID(ctx, buildID)
		if errors.Is(err, repository.ErrBuildNotFound) {
			delete(orders, buildID)
			continue
		}
		if err != nil {
			return nil, err
		}
		queuedAt := build.CreatedAt
		if build.QueuedAt != nil {
			queuedAt = *build.QueuedAt
		}
		orders[buildID] = buildClaimOrder{
			priority: domain.NormalizePriority(build.Priority),
			queuedAt: queuedAt,
			status:   build.Status,
			build:    build,
		}
	}
	return orders, nil
}

func defaultBuildClaimOrder() buildClaimOrder {
	return buildClaimOrder{priority: domain.DefaultPriority, status: domain.BuildStatusRunning}
}

func isClaimCandidate(job domain.ExecutionJob, latestByNode map[string]domain.ExecutionJob, now time.Time) bool {
	if !isJobRunnable(job, latestByNode) {
		return false
	}
	if job.Status == domain.ExecutionJobStatusQueued {
		return true
	}
	return job.Status == domain.ExecutionJobStatusRunning && job.ClaimExpiresAt != nil && !job.ClaimExpiresAt.After(now)
}

func (r *ExecutionJobRepository) ClaimJobByStepID(ctx context.Context, stepID string, claim repository.StepClaim) (domain.ExecutionJob, bool, error) {
	r.mu.RLock()
	ids := r.jobsByStep[stepID]
	if len(ids) == 0 {
		r.mu.RUnlock()
		return domain.ExecutionJob{}, false, repository.ErrExecutionJobNotFound
	}
	job, ok := r.jobsByID[ids[len(ids)-1]]
	builds := r.builds
	r.mu.RUnlock()
	if !ok {
		return domain.ExecutionJob{}, false, repository.ErrExecutionJobNotFound
	}
	var build domain.Build
	if builds != nil {
		var err error
		build, err = builds.GetByID(ctx, job.BuildID)
		if err != nil {
			return domain.ExecutionJob{}, false, err
		}
		if build.Status != domain.BuildStatusRunning {
			return cloneExecutionJob(job), false, nil
		}
	}
	return r.claimExecutionCandidate(ctx, builds, build, job, claim, true)
}

func executionBuildStore(builds repository.BuildRepository) *BuildRepository {
	if owner, ok := builds.(interface{ executionBuildStore() *BuildRepository }); ok {
		return owner.executionBuildStore()
	}
	return nil
}

func (r *ExecutionJobRepository) claimExecutionCandidate(ctx context.Context, builds repository.BuildRepository, build domain.Build, candidate domain.ExecutionJob, claim repository.StepClaim, byStep bool) (domain.ExecutionJob, bool, error) {
	var claimed domain.ExecutionJob
	store := executionBuildStore(builds)
	use := func(incarnation string, policyErr error) error {
		if policyErr != nil && !errors.Is(policyErr, repository.ErrSCMProjectAccessDenied) {
			return policyErr
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if store != nil {
			store.mu.RLock()
			defer store.mu.RUnlock()
			current, found := store.builds[build.ID]
			if !found || (current.Status != domain.BuildStatusRunning && (byStep || repository.HasSCMBuildIdentity(current) || current.Status != domain.BuildStatusQueued)) {
				return nil
			}
			if !repository.SameExecutionSCMIdentity(current, build) {
				return repository.ErrSCMBindingChanged
			}
		}
		job, found := r.jobsByID[candidate.ID]
		if !found {
			return nil
		}
		if byStep {
			ids := r.jobsByStep[job.StepID]
			reclaimable := job.Status == domain.ExecutionJobStatusRunning &&
				(!repository.HasSCMBuildIdentity(build) || (job.ClaimExpiresAt != nil && !job.ClaimExpiresAt.After(claim.ClaimedAt)))
			if ids[len(ids)-1] != job.ID || (job.Status != domain.ExecutionJobStatusQueued && !reclaimable) {
				return nil
			}
		} else if !isClaimCandidate(job, latestJobsByNodeID(r.jobsByBuild[job.BuildID], r.jobsByID), claim.ClaimedAt) {
			return nil
		}
		startDenied := policyErr != nil && job.Status == domain.ExecutionJobStatusQueued
		job.Status = domain.ExecutionJobStatusRunning
		job.ClaimedBy = &claim.WorkerID
		job.ClaimToken = &claim.ClaimToken
		job.ClaimExpiresAt = &claim.LeaseExpiresAt
		if job.StartedAt == nil {
			job.StartedAt = &claim.ClaimedAt
		}
		r.jobsByID[job.ID] = job
		claimed = cloneExecutionJob(job)
		claimed.SCMGrantIncarnation, claimed.SCMStartDenied = incarnation, startDenied
		return nil
	}
	if store != nil {
		err := store.withExecutionGrant(ctx, build, use)
		return claimed, claimed.ID != "", err
	}
	if repository.HasSCMBuildIdentity(build) {
		return domain.ExecutionJob{}, false, repository.ErrSCMProjectAccessDenied
	}
	err := use("", nil)
	return claimed, claimed.ID != "", err
}

func (r *ExecutionJobRepository) AuthorizeExecutionLaunch(ctx context.Context, buildID, jobID, claimToken, expectedIncarnation string, now time.Time) error {
	r.mu.RLock()
	builds := r.builds
	r.mu.RUnlock()
	if builds == nil {
		return repository.ErrExecutionLaunchStaleClaim
	}
	build, err := builds.GetByID(ctx, buildID)
	if err != nil || !repository.HasSCMBuildIdentity(build) {
		return err
	}
	store := executionBuildStore(builds)
	if store == nil {
		return repository.ErrSCMProjectAccessDenied
	}
	return store.withExecutionGrant(ctx, build, func(incarnation string, policyErr error) error {
		if policyErr != nil && !errors.Is(policyErr, repository.ErrSCMProjectAccessDenied) {
			return policyErr
		}
		r.mu.RLock()
		defer r.mu.RUnlock()
		store.mu.RLock()
		defer store.mu.RUnlock()
		current, found := store.builds[build.ID]
		job := r.jobsByID[jobID]
		if !found || current.Status != domain.BuildStatusRunning || job.BuildID != buildID || job.Status != domain.ExecutionJobStatusRunning ||
			claimToken == "" || readOptionalString(job.ClaimToken) != claimToken || job.ClaimExpiresAt == nil || !job.ClaimExpiresAt.After(now) {
			return repository.ErrExecutionLaunchStaleClaim
		}
		if !repository.SameExecutionSCMIdentity(current, build) {
			return repository.ErrSCMBindingChanged
		}
		if policyErr != nil || incarnation == "" || incarnation != expectedIncarnation {
			return repository.ErrSCMProjectAccessDenied
		}
		return nil
	})
}

func (r *ExecutionJobRepository) RenewJobLease(_ context.Context, jobID string, claimToken string, leaseExpiresAt time.Time) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	job, ok := r.jobsByID[jobID]
	if !ok {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
	}
	if domain.IsTerminalExecutionJobStatus(job.Status) {
		return cloneExecutionJob(job), repository.StepCompletionDuplicateTerminal, nil
	}
	if job.Status != domain.ExecutionJobStatusRunning {
		return cloneExecutionJob(job), repository.StepCompletionInvalidTransition, nil
	}
	if job.ClaimToken == nil || *job.ClaimToken != claimToken {
		return cloneExecutionJob(job), repository.StepCompletionStaleClaim, nil
	}

	job.ClaimExpiresAt = &leaseExpiresAt
	r.jobsByID[jobID] = job
	return cloneExecutionJob(job), repository.StepCompletionCompleted, nil
}

func (r *ExecutionJobRepository) UpdateJobTiming(_ context.Context, jobID string, claimToken string, timing domain.ExecutionTiming) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	job, ok := r.jobsByID[jobID]
	if !ok {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
	}
	if domain.IsTerminalExecutionJobStatus(job.Status) {
		return cloneExecutionJob(job), repository.StepCompletionDuplicateTerminal, nil
	}
	if job.Status != domain.ExecutionJobStatusRunning {
		return cloneExecutionJob(job), repository.StepCompletionInvalidTransition, nil
	}
	if job.ClaimToken == nil || *job.ClaimToken != claimToken {
		return cloneExecutionJob(job), repository.StepCompletionStaleClaim, nil
	}

	timing.CleanupTarget = nil
	job.Timing = cloneExecutionTiming(&timing)
	r.jobsByID[jobID] = job
	return cloneExecutionJob(job), repository.StepCompletionCompleted, nil
}

func (r *ExecutionJobRepository) GetJobTiming(_ context.Context, jobID string) (*domain.ExecutionTiming, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	job, ok := r.jobsByID[jobID]
	if !ok {
		return nil, repository.ErrExecutionJobNotFound
	}
	return cloneExecutionTiming(job.Timing), nil
}

func (r *ExecutionJobRepository) GetJobTimings(_ context.Context, jobIDs []string) (map[string]*domain.ExecutionTiming, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	timings := make(map[string]*domain.ExecutionTiming, len(jobIDs))
	for _, jobID := range jobIDs {
		job, ok := r.jobsByID[jobID]
		if !ok || job.Timing == nil {
			continue
		}
		timings[jobID] = cloneExecutionTiming(job.Timing)
	}
	return timings, nil
}

func (r *ExecutionJobRepository) CompleteJobSuccess(_ context.Context, jobID string, claimToken string, finishedAt time.Time, exitCode int, outputRefs []domain.ArtifactRef) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	job, outcome, err := r.completeJobLocked(jobID, claimToken, finishedAt, domain.ExecutionJobStatusSuccess, nil, nil, &exitCode, outputRefs, nil)
	return job, outcome, err
}

func (r *ExecutionJobRepository) CompleteSuccessfulStepAndJob(_ context.Context, request repository.CompleteSuccessfulStepAndJobRequest) (repository.CompleteStepResult, domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	job, ok := r.jobsByID[request.JobID]
	if !ok {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
	}
	if domain.IsTerminalExecutionJobStatus(job.Status) {
		return repository.CompleteStepResult{}, cloneExecutionJob(job), repository.StepCompletionDuplicateTerminal, nil
	}
	if job.Status != domain.ExecutionJobStatusRunning || job.ClaimToken == nil || *job.ClaimToken != request.ClaimToken || job.ClaimExpiresAt == nil || !job.ClaimExpiresAt.After(time.Now().UTC()) {
		return repository.CompleteStepResult{}, cloneExecutionJob(job), repository.StepCompletionStaleClaim, nil
	}
	builds, ok := r.builds.(*BuildRepository)
	if !ok || builds == nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrBuildNotFound
	}

	builds.mu.Lock()
	defer builds.mu.Unlock()

	stepResult, stepErr := builds.completeStepLocked(request.StepRequest, r, job.ID)
	if stepErr != nil || stepResult.Outcome != repository.StepCompletionCompleted {
		return stepResult, domain.ExecutionJob{}, stepResult.Outcome, stepErr
	}
	jobResult, outcome, jobErr := r.completeJobLocked(request.JobID, request.ClaimToken, request.FinishedAt, domain.ExecutionJobStatusSuccess, nil, nil, &request.ExitCode, nil, request.Diagnostic)
	return stepResult, jobResult, outcome, jobErr
}

func (r *ExecutionJobRepository) CompleteFailedStepAndJob(_ context.Context, request repository.CompleteFailedStepAndJobRequest) (repository.CompleteStepResult, domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	job, ok := r.jobsByID[request.JobID]
	if !ok {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
	}
	if domain.IsTerminalExecutionJobStatus(job.Status) {
		return repository.CompleteStepResult{}, cloneExecutionJob(job), repository.StepCompletionDuplicateTerminal, nil
	}
	if job.Status != domain.ExecutionJobStatusRunning || job.ClaimToken == nil || *job.ClaimToken != request.ClaimToken || job.ClaimExpiresAt == nil || !job.ClaimExpiresAt.After(time.Now().UTC()) {
		return repository.CompleteStepResult{}, cloneExecutionJob(job), repository.StepCompletionStaleClaim, nil
	}
	builds, ok := r.builds.(*BuildRepository)
	if !ok || builds == nil {
		return repository.CompleteStepResult{}, domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrBuildNotFound
	}

	builds.mu.Lock()
	defer builds.mu.Unlock()

	stepResult, stepErr := builds.completeStepLocked(request.StepRequest, r, job.ID)
	if stepErr != nil || stepResult.Outcome != repository.StepCompletionCompleted {
		return stepResult, domain.ExecutionJob{}, stepResult.Outcome, stepErr
	}
	message := request.ErrorMessage
	jobResult, outcome, jobErr := r.completeJobLocked(request.JobID, request.ClaimToken, request.FinishedAt, domain.ExecutionJobStatusFailed, &message, &request.FailureKind, request.ExitCode, nil, request.Diagnostic)
	if jobErr == nil && outcome == repository.StepCompletionCompleted && request.CleanupTarget != nil {
		if jobResult.Timing == nil {
			jobResult.Timing = &domain.ExecutionTiming{}
		}
		target := *request.CleanupTarget
		jobResult.Timing.CleanupTarget = &target
		r.jobsByID[request.JobID] = cloneExecutionJob(jobResult)
	}
	return stepResult, jobResult, outcome, jobErr
}

func (r *ExecutionJobRepository) CompleteJobFailure(_ context.Context, jobID string, claimToken string, finishedAt time.Time, errorMessage string, failureKind domain.ExecutionFailureKind, exitCode *int, outputRefs []domain.ArtifactRef) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	msg := errorMessage
	job, outcome, err := r.completeJobLocked(jobID, claimToken, finishedAt, domain.ExecutionJobStatusFailed, &msg, &failureKind, exitCode, outputRefs, nil)
	return job, outcome, err
}

func (r *ExecutionJobRepository) completeJobLocked(jobID string, claimToken string, finishedAt time.Time, status domain.ExecutionJobStatus, errorMessage *string, failureKind *domain.ExecutionFailureKind, exitCode *int, outputRefs []domain.ArtifactRef, diagnostic *domain.ExecutionDiagnostic) (domain.ExecutionJob, repository.StepCompletionOutcome, error) {
	job, ok := r.jobsByID[jobID]
	if !ok {
		return domain.ExecutionJob{}, repository.StepCompletionInvalidTransition, repository.ErrExecutionJobNotFound
	}
	if domain.IsTerminalExecutionJobStatus(job.Status) {
		return cloneExecutionJob(job), repository.StepCompletionDuplicateTerminal, nil
	}
	if job.Status != domain.ExecutionJobStatusRunning {
		return cloneExecutionJob(job), repository.StepCompletionInvalidTransition, nil
	}
	if job.ClaimToken == nil || *job.ClaimToken != claimToken {
		return cloneExecutionJob(job), repository.StepCompletionStaleClaim, nil
	}

	job.Status = status
	job.FinishedAt = &finishedAt
	job.ErrorMessage = errorMessage
	job.FailureKind = failureKind
	job.ExitCode = exitCode
	job.Diagnostic = cloneExecutionDiagnostic(diagnostic)
	job.OutputRefs = cloneArtifactRefs(outputRefs)
	job.ClaimToken = nil
	job.ClaimedBy = nil
	job.ClaimExpiresAt = nil
	r.jobsByID[jobID] = job
	return cloneExecutionJob(job), repository.StepCompletionCompleted, nil
}

func (r *ExecutionJobRepository) CancelJobsForBuild(_ context.Context, buildID string, reason string, canceledAt time.Time) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelJobsForBuildLocked(buildID, reason, canceledAt), nil
}

func (r *ExecutionJobRepository) cancelJobsForBuildLocked(buildID string, reason string, canceledAt time.Time) int {
	updated := 0
	for _, id := range r.jobsByBuild[buildID] {
		job, ok := r.jobsByID[id]
		if !ok || !domain.CanCancelExecutionJob(job.Status) {
			continue
		}
		job.Status = domain.ExecutionJobStatusCanceled
		job.FailureKind = nil
		job.ClaimToken = nil
		job.ClaimedBy = nil
		job.ClaimExpiresAt = nil
		if job.StartedAt == nil {
			started := canceledAt
			job.StartedAt = &started
		}
		if job.FinishedAt == nil {
			finished := canceledAt
			job.FinishedAt = &finished
		}
		if strings.TrimSpace(reason) != "" {
			message := strings.TrimSpace(reason)
			job.ErrorMessage = &message
		}
		r.jobsByID[id] = job
		updated++
	}

	return updated
}

func cloneExecutionJob(job domain.ExecutionJob) domain.ExecutionJob {
	if job.DependsOnNodeIDs != nil {
		job.DependsOnNodeIDs = append([]string(nil), job.DependsOnNodeIDs...)
	}
	if job.Command != nil {
		job.Command = append([]string(nil), job.Command...)
	}
	if job.Environment != nil {
		env := make(map[string]string, len(job.Environment))
		for k, v := range job.Environment {
			env[k] = v
		}
		job.Environment = env
	}
	if job.FailureKind != nil {
		value := *job.FailureKind
		job.FailureKind = &value
	}
	job.OutputRefs = cloneArtifactRefs(job.OutputRefs)
	job.Diagnostic = cloneExecutionDiagnostic(job.Diagnostic)
	job.Timing = cloneExecutionTiming(job.Timing)
	return job
}

func cloneExecutionDiagnostic(diagnostic *domain.ExecutionDiagnostic) *domain.ExecutionDiagnostic {
	if diagnostic == nil {
		return nil
	}
	cloned := *diagnostic
	cloned.Notices = append([]domain.ExecutionDiagnosticCode(nil), diagnostic.Notices...)
	if diagnostic.ExitCode != nil {
		value := *diagnostic.ExitCode
		cloned.ExitCode = &value
	}
	return &cloned
}

func cloneExecutionTiming(timing *domain.ExecutionTiming) *domain.ExecutionTiming {
	if timing == nil {
		return nil
	}
	clone := &domain.ExecutionTiming{Phases: make([]domain.ExecutionPhaseTiming, len(timing.Phases))}
	if timing.EvidenceUnavailableSince != nil {
		since := *timing.EvidenceUnavailableSince
		clone.EvidenceUnavailableSince = &since
	}
	if timing.CleanupTarget != nil {
		target := *timing.CleanupTarget
		clone.CleanupTarget = &target
	}
	if timing.ObservedAllocation != nil {
		observed := *timing.ObservedAllocation
		clone.ObservedAllocation = &observed
	}
	for index, phase := range timing.Phases {
		clone.Phases[index] = phase
		if phase.StartedAt != nil {
			startedAt := *phase.StartedAt
			clone.Phases[index].StartedAt = &startedAt
		}
		if phase.FinishedAt != nil {
			finishedAt := *phase.FinishedAt
			clone.Phases[index].FinishedAt = &finishedAt
		}
	}
	return clone
}

func latestJobsByNodeID(jobIDs []string, jobsByID map[string]domain.ExecutionJob) map[string]domain.ExecutionJob {
	latest := make(map[string]domain.ExecutionJob, len(jobIDs))
	for _, id := range jobIDs {
		job, ok := jobsByID[id]
		if !ok {
			continue
		}
		nodeID := strings.TrimSpace(job.NodeID)
		if nodeID == "" {
			nodeID = domain.FallbackNodeID(job.StepIndex)
		}
		existing, found := latest[nodeID]
		if !found || job.AttemptNumber > existing.AttemptNumber || (job.AttemptNumber == existing.AttemptNumber && job.CreatedAt.After(existing.CreatedAt)) {
			latest[nodeID] = job
		}
	}
	return latest
}

func isJobRunnable(job domain.ExecutionJob, latestByNode map[string]domain.ExecutionJob) bool {
	for _, dep := range job.DependsOnNodeIDs {
		upstream, ok := latestByNode[strings.TrimSpace(dep)]
		if !ok || upstream.Status != domain.ExecutionJobStatusSuccess {
			return false
		}
	}
	return true
}

func cloneArtifactRefs(in []domain.ArtifactRef) []domain.ArtifactRef {
	if len(in) == 0 {
		return []domain.ArtifactRef{}
	}
	out := make([]domain.ArtifactRef, len(in))
	copy(out, in)
	return out
}

func normalizeAttemptNumber(value int) int {
	if value < 1 {
		return 1
	}
	return value
}

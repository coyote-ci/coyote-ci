package build

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type RetryJobResult struct {
	Build domain.Build
	Job   domain.ExecutionJob
}

func (s *BuildService) RetryJob(ctx context.Context, jobID string) (RetryJobResult, error) {
	if s.executionJobRepo == nil {
		return RetryJobResult{}, ErrExecutionJobRepoNotConfigured
	}

	failedJob, err := s.executionJobRepo.GetJobByID(ctx, jobID)
	if err != nil {
		if errors.Is(err, repository.ErrExecutionJobNotFound) {
			return RetryJobResult{}, ErrExecutionJobNotFound
		}
		return RetryJobResult{}, err
	}
	if failedJob.Status != domain.ExecutionJobStatusFailed {
		return RetryJobResult{}, ErrExecutionJobNotRetryable
	}

	sourceBuild, err := s.buildRepo.GetByID(ctx, failedJob.BuildID)
	if err != nil {
		return RetryJobResult{}, mapRepoErr(err)
	}
	admission, err := s.checkReplayAccess(ctx, sourceBuild)
	if err != nil {
		return RetryJobResult{}, err
	}
	sourceSteps, err := s.buildRepo.GetStepsByBuildID(ctx, failedJob.BuildID)
	if err != nil {
		return RetryJobResult{}, mapRepoErr(err)
	}

	var sourceStep *domain.BuildStep
	for i := range sourceSteps {
		if sourceSteps[i].StepIndex == failedJob.StepIndex {
			step := sourceSteps[i]
			sourceStep = &step
			break
		}
	}
	if sourceStep == nil {
		return RetryJobResult{}, ErrInvalidRerunStepIndex
	}

	now := time.Now().UTC()
	rerunFrom := failedJob.StepIndex
	newBuild := buildAttemptFromSource(sourceBuild, now, &rerunFrom)
	newStep := cloneStepForAttempt(newBuild.ID, *sourceStep, 0)
	snapshot, snapshotErr := s.replayResources(sourceBuild, *sourceStep, failedJob)
	if snapshotErr != nil {
		return RetryJobResult{}, snapshotErr
	}
	if snapshot != nil || s.canAdmitReplay(ctx) {
		job := cloneRetryJobAttempt(failedJob, newBuild.ID, newStep, now)
		outputs, outputErr := s.outputsForReplay(ctx, map[string]string{failedJob.ID: job.ID}, newBuild.ID)
		if outputErr != nil {
			return RetryJobResult{}, outputErr
		}
		created, createErr := s.admitReplay(ctx, admission, newBuild, []domain.BuildStep{newStep}, []domain.ExecutionJob{job}, outputs)
		if createErr != nil {
			return RetryJobResult{}, createErr
		}
		logRetryQueued(created, job)
		return RetryJobResult{Build: created, Job: job}, nil
	}
	createdBuild, err := s.buildRepo.CreateQueuedBuild(ctx, newBuild, []domain.BuildStep{newStep})
	if err != nil {
		return RetryJobResult{}, err
	}

	newJob := cloneRetryJobAttempt(failedJob, createdBuild.ID, newStep, now)
	createdJobs, err := s.executionJobRepo.CreateJobsForBuild(ctx, []domain.ExecutionJob{newJob})
	if err != nil {
		return RetryJobResult{}, err
	}
	if len(createdJobs) == 0 {
		return RetryJobResult{}, repository.ErrExecutionJobNotFound
	}
	logRetryQueued(createdBuild, createdJobs[0])

	if cloneErr := s.cloneDeclaredOutputsForAttempts(ctx, map[string]string{failedJob.ID: createdJobs[0].ID}, createdBuild.ID); cloneErr != nil {
		return RetryJobResult{}, cloneErr
	}
	s.notifySCMBuildStatus(ctx, createdBuild)

	return RetryJobResult{Build: createdBuild, Job: createdJobs[0]}, nil
}

func logRetryQueued(build domain.Build, job domain.ExecutionJob) {
	identity := observability.ExecutionIdentity{
		BuildID: build.ID, StepID: job.StepID, JobID: job.ID, StepIndex: job.StepIndex,
		AttemptNumber: job.AttemptNumber,
	}
	observability.LogExecutionLifecycle("INFO", "execution_retry_queued", "control_plane", append(identity.Fields(),
		observability.LifecycleValue("trigger_kind", "retry"),
		observability.LifecycleValue("rerun_of_build_id", optionalStringValue(build.RerunOfBuildID)),
		observability.LifecycleValue("retry_of_job_id", optionalStringValue(job.RetryOfJobID)),
		observability.LifecycleValue("lineage_root_job_id", optionalStringValue(job.LineageRootJobID)),
	)...)
}

func logRerunQueued(build domain.Build) {
	observability.LogExecutionLifecycle("INFO", "build_queued", "control_plane",
		observability.LifecycleValue("build_id", build.ID),
		observability.LifecycleValue("trigger_kind", "rerun"),
		observability.LifecycleValue("rerun_of_build_id", optionalStringValue(build.RerunOfBuildID)),
	)
}

func (s *BuildService) RerunBuildFromStep(ctx context.Context, buildID string, stepIndex int) (domain.Build, error) {
	if s.executionJobRepo == nil {
		return domain.Build{}, ErrExecutionJobRepoNotConfigured
	}

	sourceBuild, err := s.buildRepo.GetByID(ctx, buildID)
	if err != nil {
		return domain.Build{}, mapRepoErr(err)
	}
	admission, err := s.checkReplayAccess(ctx, sourceBuild)
	if err != nil {
		return domain.Build{}, err
	}
	sourceSteps, err := s.buildRepo.GetStepsByBuildID(ctx, buildID)
	if err != nil {
		return domain.Build{}, mapRepoErr(err)
	}

	selectedSteps := make([]domain.BuildStep, 0)
	for _, step := range sourceSteps {
		if step.StepIndex >= stepIndex {
			selectedSteps = append(selectedSteps, step)
		}
	}
	if len(selectedSteps) == 0 {
		return domain.Build{}, ErrInvalidRerunStepIndex
	}
	sort.Slice(selectedSteps, func(i, j int) bool {
		return selectedSteps[i].StepIndex < selectedSteps[j].StepIndex
	})

	now := time.Now().UTC()
	rerunFrom := stepIndex
	newBuild := buildAttemptFromSource(sourceBuild, now, &rerunFrom)

	newSteps := make([]domain.BuildStep, 0, len(selectedSteps))
	originalStepByNewIndex := make(map[int]int, len(selectedSteps))
	for idx, sourceStep := range selectedSteps {
		cloned := cloneStepForAttempt(newBuild.ID, sourceStep, idx)
		newSteps = append(newSteps, cloned)
		originalStepByNewIndex[idx] = sourceStep.StepIndex
	}

	sourceJobs, err := s.executionJobRepo.GetJobsByBuildID(ctx, sourceBuild.ID)
	if err != nil {
		return domain.Build{}, err
	}
	latestJobByStep := latestJobsByStepIndex(sourceJobs)

	jobsToCreate := make([]domain.ExecutionJob, 0, len(newSteps))
	sourceToCreatedJobID := map[string]string{}
	profiled := false
	for _, step := range newSteps {
		originalIdx := originalStepByNewIndex[step.StepIndex]
		snapshot, snapshotErr := s.replayResources(sourceBuild, selectedSteps[step.StepIndex], latestJobByStep[originalIdx])
		if snapshotErr != nil {
			return domain.Build{}, snapshotErr
		}
		profiled = profiled || snapshot != nil
		if sourceJob, ok := latestJobByStep[originalIdx]; ok {
			cloned := cloneJobAttemptFromPrior(sourceJob, newBuild.ID, step, now)
			jobsToCreate = append(jobsToCreate, cloned)
			sourceToCreatedJobID[sourceJob.ID] = cloned.ID
			continue
		}

		fallback := fallbackRerunJobFromStep(newBuild, step, s.resolveExecutionImage(sourceBuild), now)
		jobsToCreate = append(jobsToCreate, fallback)
	}

	if profiled || s.canAdmitReplay(ctx) {
		outputs, outputErr := s.outputsForReplay(ctx, sourceToCreatedJobID, newBuild.ID)
		if outputErr != nil {
			return domain.Build{}, outputErr
		}
		created, admitErr := s.admitReplay(ctx, admission, newBuild, newSteps, jobsToCreate, outputs)
		if admitErr == nil {
			logRerunQueued(created)
		}
		return created, admitErr
	}
	createdBuild, err := s.buildRepo.CreateQueuedBuild(ctx, newBuild, newSteps)
	if err != nil {
		return domain.Build{}, err
	}
	_, createJobsErr := s.executionJobRepo.CreateJobsForBuild(ctx, jobsToCreate)
	if createJobsErr != nil {
		return domain.Build{}, createJobsErr
	}
	logRerunQueued(createdBuild)

	if cloneErr := s.cloneDeclaredOutputsForAttempts(ctx, sourceToCreatedJobID, createdBuild.ID); cloneErr != nil {
		return domain.Build{}, cloneErr
	}
	s.notifySCMBuildStatus(ctx, createdBuild)

	return createdBuild, nil
}

func (s *BuildService) RerunBuild(ctx context.Context, buildID string) (domain.Build, error) {
	sourceBuild, err := s.buildRepo.GetByID(ctx, buildID)
	if err != nil {
		return domain.Build{}, mapRepoErr(err)
	}
	sourceSteps, err := s.buildRepo.GetStepsByBuildID(ctx, buildID)
	if err != nil {
		return domain.Build{}, mapRepoErr(err)
	}
	validateErr := validateBuildRerunContext(sourceBuild, sourceSteps)
	if validateErr != nil {
		return domain.Build{}, validateErr
	}
	admission, err := s.checkReplayAccess(ctx, sourceBuild)
	if err != nil {
		return domain.Build{}, err
	}

	sort.Slice(sourceSteps, func(left, right int) bool {
		return sourceSteps[left].StepIndex < sourceSteps[right].StepIndex
	})

	now := time.Now().UTC()
	newBuild := buildAttemptFromSource(sourceBuild, now, nil)
	var sourceJobs []domain.ExecutionJob
	if s.executionJobRepo != nil {
		sourceJobs, err = s.executionJobRepo.GetJobsByBuildID(ctx, sourceBuild.ID)
		if err != nil {
			return domain.Build{}, err
		}
	}
	byStep := latestJobsByStepIndex(sourceJobs)
	profiled := false
	newSteps := make([]domain.BuildStep, 0, len(sourceSteps))
	for index, sourceStep := range sourceSteps {
		prior := byStep[sourceStep.StepIndex]
		if prior.ID != "" && prior.StepID != sourceStep.ID {
			return domain.Build{}, ErrBuildRerunUnavailable
		}
		snapshot, snapshotErr := s.replayResources(sourceBuild, sourceStep, prior)
		if snapshotErr != nil {
			return domain.Build{}, snapshotErr
		}
		step := cloneStepForAttempt(newBuild.ID, sourceStep, index)
		step.Resources = snapshot
		profiled = profiled || snapshot != nil
		newSteps = append(newSteps, step)
	}
	if profiled || s.canAdmitReplay(ctx) {
		jobs, planErr := s.executionPlanner.Plan(newBuild, newSteps, s.resolveExecutionImage(newBuild))
		if planErr != nil {
			return domain.Build{}, planErr
		}
		outputs, outputErr := s.declaredOutputsForBuild(newBuild, jobs)
		if outputErr != nil {
			return domain.Build{}, outputErr
		}
		created, admitErr := s.admitReplay(ctx, admission, newBuild, newSteps, jobs, outputs)
		if admitErr == nil {
			logRerunQueued(created)
		}
		return created, admitErr
	}

	createdBuild, err := s.buildRepo.CreateQueuedBuild(ctx, newBuild, newSteps)
	if err != nil {
		return domain.Build{}, err
	}
	createJobsErr := s.createDurableJobsForBuild(ctx, createdBuild, newSteps)
	if createJobsErr != nil {
		return domain.Build{}, createJobsErr
	}
	logRerunQueued(createdBuild)
	s.notifySCMBuildStatus(ctx, createdBuild)

	return createdBuild, nil
}

func validateBuildRerunContext(sourceBuild domain.Build, sourceSteps []domain.BuildStep) error {
	if strings.TrimSpace(sourceBuild.ID) == "" || strings.TrimSpace(sourceBuild.ProjectID) == "" {
		return ErrBuildRerunUnavailable
	}
	if !domain.IsTerminalBuildStatus(sourceBuild.Status) {
		return ErrInvalidBuildStatusTransition
	}
	if len(sourceSteps) == 0 {
		return ErrBuildRerunUnavailable
	}
	return nil
}

func (s *BuildService) RerunBuildFromJob(ctx context.Context, jobID string) (domain.Build, error) {
	if s.executionJobRepo == nil {
		return domain.Build{}, ErrExecutionJobRepoNotConfigured
	}
	job, err := s.executionJobRepo.GetJobByID(ctx, jobID)
	if err != nil {
		if errors.Is(err, repository.ErrExecutionJobNotFound) {
			return domain.Build{}, ErrExecutionJobNotFound
		}
		return domain.Build{}, err
	}
	return s.RerunBuildFromStep(ctx, job.BuildID, job.StepIndex)
}

func buildAttemptFromSource(source domain.Build, now time.Time, rerunFrom *int) domain.Build {
	attempt := maxInt(source.AttemptNumber, 1) + 1
	buildID := uuid.NewString()
	queuedAt := now
	build := domain.Build{
		ID:                     buildID,
		ProjectID:              source.ProjectID,
		JobID:                  cloneStringPtr(source.JobID),
		Priority:               domain.NormalizePriority(source.Priority),
		Status:                 domain.BuildStatusQueued,
		CreatedAt:              now,
		QueuedAt:               &queuedAt,
		CurrentStepIndex:       0,
		AttemptNumber:          attempt,
		RerunOfBuildID:         &source.ID,
		RerunFromStepIdx:       rerunFrom,
		PipelineConfigYAML:     cloneStringPtr(source.PipelineConfigYAML),
		PipelineName:           cloneStringPtr(source.PipelineName),
		PipelineSource:         cloneStringPtr(source.PipelineSource),
		PipelinePath:           cloneStringPtr(source.PipelinePath),
		Source:                 cloneSourceSpec(source.Source),
		RepoURL:                cloneStringPtr(source.RepoURL),
		Ref:                    cloneStringPtr(source.Ref),
		CommitSHA:              cloneStringPtr(source.CommitSHA),
		SourceRef:              cloneStringPtr(source.SourceRef),
		SourceSHA:              cloneStringPtr(source.SourceSHA),
		TriggerType:            domain.BuildTriggerTypeRerun,
		Trigger:                cloneBuildTrigger(source.Trigger),
		RequestedImageRef:      cloneStringPtr(source.RequestedImageRef),
		ResolvedImageRef:       cloneStringPtr(source.ResolvedImageRef),
		ImageSourceKind:        source.ImageSourceKind,
		ManagedImageID:         cloneStringPtr(source.ManagedImageID),
		ManagedImageVersionID:  cloneStringPtr(source.ManagedImageVersionID),
		SourceMode:             source.ReplaySourceMode(),
		RegisteredRepositoryID: cloneStringPtr(source.RegisteredRepositoryID),
		SCMConnectionID:        cloneStringPtr(source.SCMConnectionID),
		ProviderRepositoryID:   cloneStringPtr(source.ProviderRepositoryID),
	}
	return domain.NormalizeBuildMetadata(build)
}

func cloneBuildTrigger(source domain.BuildTrigger) domain.BuildTrigger {
	normalized := domain.NormalizeBuildTrigger(source)
	normalized.Deleted = cloneBoolPtr(source.Deleted)
	if source.ArtifactSizeBytes != nil {
		size := *source.ArtifactSizeBytes
		normalized.ArtifactSizeBytes = &size
	}
	return normalized
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneSourceSpec(spec *domain.SourceSpec) *domain.SourceSpec {
	if spec == nil {
		return nil
	}
	return domain.NewSourceSpec(spec.RepositoryURL, optionalStringValue(spec.Ref), optionalStringValue(spec.CommitSHA))
}

func cloneStepForAttempt(buildID string, sourceStep domain.BuildStep, newStepIndex int) domain.BuildStep {
	return domain.BuildStep{
		ID:                    uuid.NewString(),
		BuildID:               buildID,
		StepIndex:             newStepIndex,
		NodeID:                defaultValue(sourceStep.NodeID, domain.FallbackNodeID(newStepIndex)),
		GroupName:             cloneStringPtr(sourceStep.GroupName),
		DependsOnNodes:        append([]string(nil), sourceStep.DependsOnNodes...),
		Name:                  sourceStep.Name,
		ExecutionKind:         sourceStep.ExecutionKind,
		RemoteImageBuild:      cloneRemoteImageBuildSpec(sourceStep.RemoteImageBuild),
		Image:                 sourceStep.Image,
		Command:               sourceStep.Command,
		Args:                  append([]string(nil), sourceStep.Args...),
		Env:                   cloneEnv(sourceStep.Env),
		WorkingDir:            defaultValue(sourceStep.WorkingDir, "."),
		TimeoutSeconds:        maxInt(sourceStep.TimeoutSeconds, 0),
		ArtifactPaths:         append([]string(nil), sourceStep.ArtifactPaths...),
		Cache:                 sourceStep.Cache.Clone(),
		Status:                domain.BuildStepStatusPending,
		RequestedImageRef:     cloneStringPtr(sourceStep.RequestedImageRef),
		ResolvedImageRef:      cloneStringPtr(sourceStep.ResolvedImageRef),
		ImageSourceKind:       sourceStep.ImageSourceKind,
		ManagedImageID:        cloneStringPtr(sourceStep.ManagedImageID),
		ManagedImageVersionID: cloneStringPtr(sourceStep.ManagedImageVersionID),
	}
}

func cloneRetryJobAttempt(prior domain.ExecutionJob, newBuildID string, newStep domain.BuildStep, now time.Time) domain.ExecutionJob {
	return cloneJobAttempt(prior, newBuildID, newStep, maxInt(prior.AttemptNumber, 1)+1, &prior.ID, lineageRootFromPrior(prior), now)
}

func cloneJobAttemptFromPrior(prior domain.ExecutionJob, newBuildID string, newStep domain.BuildStep, now time.Time) domain.ExecutionJob {
	return cloneJobAttempt(prior, newBuildID, newStep, maxInt(prior.AttemptNumber, 1)+1, &prior.ID, lineageRootFromPrior(prior), now)
}

func lineageRootFromPrior(prior domain.ExecutionJob) *string {
	if prior.LineageRootJobID != nil && *prior.LineageRootJobID != "" {
		value := *prior.LineageRootJobID
		return &value
	}
	value := prior.ID
	return &value
}

func cloneJobAttempt(prior domain.ExecutionJob, newBuildID string, newStep domain.BuildStep, attemptNumber int, retryOfJobID *string, lineageRootJobID *string, now time.Time) domain.ExecutionJob {
	cloned := domain.ExecutionJob{
		ID:               uuid.NewString(),
		BuildID:          newBuildID,
		StepID:           newStep.ID,
		NodeID:           newStep.NodeID,
		Name:             prior.Name,
		StepIndex:        newStep.StepIndex,
		AttemptNumber:    maxInt(attemptNumber, 1),
		RetryOfJobID:     retryOfJobID,
		LineageRootJobID: lineageRootJobID,
		Status:           domain.ExecutionJobStatusQueued,
		QueueName:        prior.QueueName,
		Image:            prior.Image,
		WorkingDir:       defaultValue(prior.WorkingDir, "."),
		Command:          append([]string(nil), prior.Command...),
		Environment:      cloneEnv(prior.Environment),
		TimeoutSeconds:   prior.TimeoutSeconds,
		PipelineFilePath: prior.PipelineFilePath,
		ContextDir:       prior.ContextDir,
		Source:           prior.Source,
		SpecVersion:      prior.SpecVersion,
		SpecDigest:       prior.SpecDigest,
		ResolvedSpecJSON: prior.ResolvedSpecJSON,
		CreatedAt:        now,
		OutputRefs:       []domain.ArtifactRef{},
	}
	if cloned.Name == "" {
		cloned.Name = newStep.Name
	}
	if cloned.SpecDigest == nil {
		cloned.SpecDigest = domain.BuildSpecDigest(cloned.ResolvedSpecJSON)
	}
	return cloned
}

func fallbackRerunJobFromStep(build domain.Build, step domain.BuildStep, image string, now time.Time) domain.ExecutionJob {
	timeout := step.TimeoutSeconds
	command := append([]string{defaultValue(step.Command, "sh")}, append([]string(nil), step.Args...)...)
	sourceRef := plannerSourceRef(build.Source)
	source := domain.SourceSnapshotRef{
		RepositoryURL: plannerSourceRepositoryURL(build.Source, build.RepoURL),
		CommitSHA:     plannerSourceCommitSHA(build.Source, build.CommitSHA),
		RefName:       sourceRef,
	}
	spec := domain.ExecutionJobSpec{
		Version:          1,
		Image:            strings.TrimSpace(image),
		WorkingDir:       defaultValue(step.WorkingDir, "."),
		Command:          command,
		Environment:      cloneEnv(step.Env),
		TimeoutSeconds:   maxInt(timeout, 0),
		PipelineFilePath: optionalValue(build.PipelinePath),
		ContextDir:       plannerContextDirFromPipelinePath(build.PipelinePath),
		Source:           source,
	}
	specJSON, _ := spec.ToJSON()
	jobID := uuid.NewString()
	return domain.ExecutionJob{
		ID:               jobID,
		BuildID:          build.ID,
		StepID:           step.ID,
		Name:             step.Name,
		StepIndex:        step.StepIndex,
		AttemptNumber:    1,
		LineageRootJobID: &jobID,
		Status:           domain.ExecutionJobStatusQueued,
		Image:            spec.Image,
		WorkingDir:       spec.WorkingDir,
		Command:          command,
		Environment:      spec.Environment,
		TimeoutSeconds:   &timeout,
		PipelineFilePath: optionalPointer(spec.PipelineFilePath),
		ContextDir:       optionalPointer(spec.ContextDir),
		Source:           source,
		SpecVersion:      1,
		SpecDigest:       domain.BuildSpecDigest(specJSON),
		ResolvedSpecJSON: specJSON,
		CreatedAt:        now,
		OutputRefs:       []domain.ArtifactRef{},
	}
}

func latestJobsByStepIndex(jobs []domain.ExecutionJob) map[int]domain.ExecutionJob {
	out := map[int]domain.ExecutionJob{}
	for _, job := range jobs {
		current, exists := out[job.StepIndex]
		if !exists || job.AttemptNumber > current.AttemptNumber || (job.AttemptNumber == current.AttemptNumber && job.CreatedAt.After(current.CreatedAt)) {
			out[job.StepIndex] = job
		}
	}
	return out
}

func (s *BuildService) cloneDeclaredOutputsForAttempts(ctx context.Context, sourceToCreatedJobID map[string]string, newBuildID string) error {
	outputs, err := s.outputsForReplay(ctx, sourceToCreatedJobID, newBuildID)
	if err != nil || len(outputs) == 0 {
		return err
	}
	_, err = s.executionOutputRepo.CreateMany(ctx, outputs)
	return err
}

func (s *BuildService) outputsForReplay(ctx context.Context, sourceToCreatedJobID map[string]string, newBuildID string) ([]domain.ExecutionJobOutput, error) {
	if s.executionOutputRepo == nil || len(sourceToCreatedJobID) == 0 {
		return nil, nil
	}

	clonedOutputs := make([]domain.ExecutionJobOutput, 0)
	for sourceJobID, createdJobID := range sourceToCreatedJobID {
		sourceOutputs, err := s.executionOutputRepo.ListByJobID(ctx, sourceJobID)
		if err != nil {
			return nil, err
		}
		for _, output := range sourceOutputs {
			clonedOutputs = append(clonedOutputs, domain.ExecutionJobOutput{
				ID:           uuid.NewString(),
				JobID:        createdJobID,
				BuildID:      newBuildID,
				Name:         output.Name,
				Kind:         output.Kind,
				DeclaredPath: output.DeclaredPath,
				Status:       domain.ExecutionJobOutputStatusDeclared,
				CreatedAt:    time.Now().UTC(),
			})
		}
	}
	return clonedOutputs, nil
}

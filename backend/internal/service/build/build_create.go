package build

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/pipeline"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type CreateBuildInput struct {
	ProjectID          string
	JobID              *string
	Priority           int
	Steps              []CreateBuildStepInput
	Source             *CreateBuildSourceInput
	Trigger            *CreateBuildTriggerInput
	RepositoryIdentity *domain.RepositoryIdentitySnapshot
}

type CreateBuildSourceInput struct {
	RepositoryURL string
	Ref           string
	CommitSHA     string
}

type CreateBuildStepInput struct {
	Name           string
	Command        string
	Args           []string
	Env            map[string]string
	WorkingDir     string
	TimeoutSeconds int
}

type QueueBuildCustomStepInput struct {
	Name    string
	Command string
}

func (s *BuildService) CreateBuild(ctx context.Context, input CreateBuildInput) (domain.Build, error) {
	if input.RepositoryIdentity != nil {
		return domain.Build{}, repository.ErrSCMProjectAccessDenied
	}
	if input.ProjectID == "" {
		return domain.Build{}, ErrProjectIDRequired
	}
	if err := validateRequestedBuildPriority(input.Priority); err != nil {
		return domain.Build{}, err
	}

	sourceSpec, err := buildSourceSpecFromInput(input.Source)
	if err != nil {
		return domain.Build{}, err
	}

	build := domain.Build{
		ID:               uuid.NewString(),
		ProjectID:        input.ProjectID,
		JobID:            input.JobID,
		Priority:         domain.NormalizePriority(input.Priority),
		Status:           domain.BuildStatusPending,
		AttemptNumber:    1,
		CreatedAt:        time.Now().UTC(),
		CurrentStepIndex: 0,
		Source:           sourceSpec,
		RepoURL:          buildOptionalStringPtr(buildSourceRepositoryURL(sourceSpec)),
		Ref:              buildSourceRef(sourceSpec),
		CommitSHA:        buildSourceCommitSHA(sourceSpec),
		Trigger:          toDomainBuildTrigger(input.Trigger),
		ImageSourceKind:  domain.ImageSourceKindExternal,
	}
	build = domain.NormalizeBuildMetadata(build)
	if triggerErr := build.Trigger.Validate(); triggerErr != nil {
		return domain.Build{}, triggerErr
	}

	if len(input.Steps) > 0 {
		steps := make([]domain.BuildStep, 0, len(input.Steps))
		for idx, step := range input.Steps {
			normalized := normalizeCreateStepInput(step)
			name := strings.TrimSpace(normalized.Name)
			if name == "" {
				name = "step-" + strconv.Itoa(idx+1)
			}

			steps = append(steps, domain.BuildStep{
				ID:              uuid.NewString(),
				BuildID:         build.ID,
				StepIndex:       idx,
				Name:            name,
				Command:         normalized.Command,
				Args:            normalized.Args,
				Env:             normalized.Env,
				WorkingDir:      normalized.WorkingDir,
				TimeoutSeconds:  normalized.TimeoutSeconds,
				Status:          domain.BuildStepStatusPending,
				ImageSourceKind: domain.ImageSourceKindExternal,
			})
		}

		queuedBuild, createErr := s.buildRepo.CreateQueuedBuild(ctx, build, steps)
		if createErr != nil {
			return domain.Build{}, createErr
		}
		logManualBuild("build_created", queuedBuild)
		if durableJobsErr := s.createDurableJobsForBuild(ctx, queuedBuild, steps); durableJobsErr != nil {
			logBuildPlanningFailure(queuedBuild.ID)
			return domain.Build{}, fmt.Errorf("create execution jobs for build %s: %w", queuedBuild.ID, durableJobsErr)
		}
		s.notifySCMBuildStatus(ctx, queuedBuild)
		return queuedBuild, nil
	}

	createdBuild, err := s.buildRepo.Create(ctx, build)
	if err != nil {
		return domain.Build{}, err
	}
	logManualBuild("build_created", createdBuild)
	s.notifySCMBuildStatus(ctx, createdBuild)
	return createdBuild, nil
}

func logManualBuild(event string, build domain.Build, extra ...observability.LifecycleField) {
	if build.Trigger.Kind != domain.BuildTriggerKindManual {
		return
	}
	fields := []observability.LifecycleField{
		observability.LifecycleValue("build_id", build.ID),
		observability.LifecycleValue("trigger_kind", "manual"),
		observability.LifecycleValue("outcome", string(build.Status)),
	}
	observability.LogExecutionLifecycle("INFO", event, "control_plane", append(fields, extra...)...)
}

func logBuildPlanningFailure(buildID string) {
	observability.LogExecutionLifecycle("ERROR", "execution_plan_failed", "control_plane",
		observability.LifecycleValue("build_id", buildID),
		observability.LifecycleValue("reason", "durable_jobs_persist_failed"),
	)
}

var ErrSCMBuildPlanWriterRequired = errors.New("registered SCM builds require authorized atomic plan admission")

type JobBuildPlanWriter func(context.Context, repository.InitialJobBuildPlan) (domain.Build, error)

type CreatePipelineBuildInput struct {
	ProjectID          string
	JobID              *string
	Priority           int
	PipelineYAML       string
	PipelinePath       string
	Source             *CreateBuildSourceInput
	Trigger            *CreateBuildTriggerInput
	RepositoryIdentity *domain.RepositoryIdentitySnapshot
	PersistJobBuild    JobBuildPlanWriter
}

// CreateBuildFromPipeline parses, validates, and resolves pipeline YAML, then creates
// a queued build with canonical build steps. The raw YAML is snapshot-persisted on the build.
func (s *BuildService) CreateBuildFromPipeline(ctx context.Context, input CreatePipelineBuildInput) (domain.Build, error) {
	if admissionErr := validateSCMPlanWriter(input.RepositoryIdentity, input.Trigger, input.PersistJobBuild); admissionErr != nil {
		return domain.Build{}, admissionErr
	}
	if input.ProjectID == "" {
		return domain.Build{}, ErrProjectIDRequired
	}
	if err := validateRequestedBuildPriority(input.Priority); err != nil {
		return domain.Build{}, err
	}
	yamlText := strings.TrimSpace(input.PipelineYAML)
	if yamlText == "" {
		return domain.Build{}, ErrPipelineYAMLRequired
	}

	sourceSpec, err := buildSourceSpecFromInput(input.Source)
	if err != nil {
		return domain.Build{}, err
	}

	resolved, err := pipeline.LoadAndResolve([]byte(yamlText))
	if err != nil {
		return domain.Build{}, err
	}
	pipelinePath := strings.TrimSpace(input.PipelinePath)
	if pipelinePath != "" {
		resolved, err = resolveRepoStepWorkingDirs(pipelinePath, resolved)
		if err != nil {
			return domain.Build{}, err
		}
	}

	buildID := uuid.NewString()
	steps := pipelineStepsToDomain(buildID, resolved.Steps)

	pipelineName := resolved.Name
	var pipelineNamePtr *string
	if pipelineName != "" {
		pipelineNamePtr = &pipelineName
	}
	pipelineSource := pipelineSourceInline
	var pipelinePathPtr *string
	if pipelinePath != "" {
		pipelinePathPtr = &pipelinePath
	}

	build := domain.Build{
		ID:                 buildID,
		ProjectID:          input.ProjectID,
		JobID:              input.JobID,
		Priority:           domain.NormalizePriority(input.Priority),
		Status:             domain.BuildStatusQueued,
		AttemptNumber:      1,
		CreatedAt:          time.Now().UTC(),
		CurrentStepIndex:   0,
		PipelineConfigYAML: &yamlText,
		PipelineName:       pipelineNamePtr,
		PipelineSource:     &pipelineSource,
		PipelinePath:       pipelinePathPtr,
		Source:             sourceSpec,
		RepoURL:            buildOptionalStringPtr(buildSourceRepositoryURL(sourceSpec)),
		Ref:                buildSourceRef(sourceSpec),
		CommitSHA:          buildSourceCommitSHA(sourceSpec),
		Trigger:            toDomainBuildTrigger(input.Trigger),
		RequestedImageRef:  buildOptionalStringPtr(strings.TrimSpace(resolved.Image)),
		ImageSourceKind:    domain.ImageSourceKindExternal,
	}
	if identityErr := applyBuildRepositoryIdentity(&build, input.RepositoryIdentity); identityErr != nil {
		return domain.Build{}, identityErr
	}
	build = domain.NormalizeBuildMetadata(build)
	if triggerErr := build.Trigger.Validate(); triggerErr != nil {
		return domain.Build{}, triggerErr
	}

	return s.persistPipelineBuild(ctx, build, steps, input.Trigger, input.PersistJobBuild)
}

func (s *BuildService) persistPipelineBuild(ctx context.Context, build domain.Build, steps []domain.BuildStep, trigger *CreateBuildTriggerInput, persistJobBuild JobBuildPlanWriter) (domain.Build, error) {
	profiled := false
	for index := range steps {
		step := &steps[index]
		if step.ResourceProfile == "" {
			continue
		}
		profiled = true
		if s.executionBackend != "kubernetes" || step.ExecutionKind != domain.ExecutionKindShell || s.resourceProfiles == nil {
			return domain.Build{}, pipeline.ValidationErrors{{Field: step.Name + ".resource_profile", Message: "explicit resource profiles require configured Kubernetes command execution"}}
		}
		resources, resolveErr := s.resourceProfiles.Resolve(build.ProjectID, step.ResourceProfile)
		if resolveErr != nil {
			return domain.Build{}, pipeline.ValidationErrors{{Field: step.Name + ".resource_profile", Message: resolveErr.Error()}}
		}
		step.Resources = &resources
	}
	writer, atomic := s.buildRepo.(queuedPlanWriter)
	artifactAdmission := trigger != nil && trigger.PersistArtifactBuild != nil
	if persistJobBuild != nil || artifactAdmission || (atomic && s.executionJobRepo != nil && s.executionOutputRepo != nil) {
		jobs, err := s.executionPlanner.Plan(build, steps, s.resolveExecutionImage(build))
		if err != nil {
			return domain.Build{}, err
		}
		outputs, err := s.declaredOutputsForBuild(build, jobs)
		if err != nil {
			return domain.Build{}, err
		}
		var created domain.Build
		if persistJobBuild != nil {
			created, err = persistJobBuild(ctx, repository.InitialJobBuildPlan{Build: build, Steps: steps, Jobs: jobs, Outputs: outputs})
		} else if artifactAdmission {
			created, err = trigger.PersistArtifactBuild(ctx, repository.ArtifactBuildPlan{Build: build, Steps: steps, Jobs: jobs, Outputs: outputs})
		} else {
			created, err = writer.CreateQueuedPlan(ctx, build, steps, jobs, outputs)
		}
		if err == nil && created.ID == build.ID {
			logManualBuild("build_queued", created, observability.LifecycleNumber("execution_job_count", int64(len(jobs))))
			s.notifySCMBuildStatus(ctx, created)
		}
		return created, err
	}
	if profiled {
		return domain.Build{}, fmt.Errorf("resource profiles require atomic execution-plan admission")
	}
	queuedBuild, err := s.buildRepo.CreateQueuedBuild(ctx, build, steps)
	if err != nil {
		return domain.Build{}, err
	}
	logManualBuild("build_created", queuedBuild)
	if err := s.createDurableJobsForBuild(ctx, queuedBuild, steps); err != nil {
		logBuildPlanningFailure(queuedBuild.ID)
		return domain.Build{}, fmt.Errorf("create execution jobs for build %s: %w", queuedBuild.ID, err)
	}
	s.notifySCMBuildStatus(ctx, queuedBuild)
	return queuedBuild, nil
}

func validateSCMPlanWriter(identity *domain.RepositoryIdentitySnapshot, trigger *CreateBuildTriggerInput, persistJobBuild JobBuildPlanWriter) error {
	if identity == nil {
		return nil
	}
	if identity.Validate() != nil {
		return repository.ErrSCMProjectAccessDenied
	}
	if persistJobBuild == nil && (trigger == nil || trigger.PersistArtifactBuild == nil) {
		return ErrSCMBuildPlanWriterRequired
	}
	return nil
}

func applyBuildRepositoryIdentity(build *domain.Build, snapshot *domain.RepositoryIdentitySnapshot) error {
	if snapshot == nil {
		return nil
	}
	if err := snapshot.Validate(); err != nil {
		return err
	}
	registeredRepositoryID := strings.TrimSpace(snapshot.RegisteredRepositoryID)
	scmConnectionID := strings.TrimSpace(snapshot.SCMConnectionID)
	providerRepositoryID := strings.TrimSpace(snapshot.ProviderRepositoryID)
	build.RegisteredRepositoryID = &registeredRepositoryID
	build.SCMConnectionID = &scmConnectionID
	build.ProviderRepositoryID = &providerRepositoryID
	return build.ValidateRepositoryIdentitySnapshot()
}

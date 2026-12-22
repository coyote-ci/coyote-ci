package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
	webhooksvc "github.com/coyote-ci/coyote-ci/backend/internal/service/webhook"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var ErrJobNotFound = errors.New("job not found")
var ErrJobIDRequired = errors.New("job id is required")
var ErrJobNameRequired = errors.New("job name is required")
var ErrJobProjectIDRequired = errors.New("job project_id is required")
var ErrJobRepositorySourceRequired = errors.New("job repository_id or repository_url is required")
var ErrJobRepositoryAssignmentConflict = errors.New("job repository_id cannot be combined with repository_url")
var ErrJobRepositoryIDEmpty = errors.New("job repository_id cannot be empty")
var ErrJobRegisteredRepositoryDisabled = errors.New("job registered repository is disabled")
var ErrJobRegisteredRepositoryStoreNotConfigured = errors.New("job registered repository store not configured")
var ErrJobSourceTargetRequired = errors.New("job default_ref or default_commit_sha is required")
var ErrJobPipelineDefinitionRequired = errors.New("job pipeline_yaml or pipeline_path is required")
var ErrJobInvalidTriggerMode = errors.New("job trigger_mode must be one of branches, tags, branches_and_tags")
var ErrJobPriorityOutOfRange = errors.New("job priority must be between 1 and 10")
var ErrPushEventRepositoryURLRequired = errors.New("push event repository_url is required")
var ErrWebhookProviderRepositoryIDRequired = errors.New("webhook provider_repository_id is required")
var ErrPushEventRefRequired = errors.New("push event ref is required")
var ErrPushEventCommitSHARequired = errors.New("push event commit_sha is required")
var ErrJobNameAmbiguous = errors.New("job selector matched multiple jobs in project")
var ErrJobDisabled = errors.New("job is disabled")
var ErrJobRunRefRequired = errors.New("job run ref is required")
var ErrJobBuildServiceNotConfigured = errors.New("job build service not configured")
var ErrJobManagedImageConfigNotConfigured = errors.New("job managed image config repository not configured")
var ErrJobManagedImageNameRequired = errors.New("job managed image managed_image_name is required")
var ErrJobManagedImagePipelinePathRequired = errors.New("job managed image pipeline_path is required")
var ErrJobManagedImageWriteCredentialIDRequired = errors.New("job managed image write_credential_id is required")
var ErrJobArtifactTriggerProducerJobIDRequired = errors.New("job artifact_triggers producer_job_id is required")
var ErrJobArtifactTriggerPathRequired = errors.New("job artifact_triggers path is required")
var ErrJobArtifactTriggerSelfReference = errors.New("job artifact_triggers cannot reference the same job")
var ErrArtifactTriggerDeliveryQueuedBuildConflict = errors.New("artifact trigger delivery already references a downstream build")
var ErrArtifactTriggerDeliveryPendingRetryDeferred = errors.New("artifact trigger delivery pending recovery is not retryable in v1.3")
var ErrArtifactTriggerDeliveryRetryNotSupported = errors.New("artifact trigger delivery retry is not supported for this delivery state")

type JobService struct {
	jobRepo                   repository.JobRepository
	artifactTriggerDeliveries repository.ArtifactTriggerDeliveryRepository
	artifactAttemptTimeout    time.Duration
	projects                  repository.ProjectRepository
	registeredRepositories    repository.SCMRepositoryRegistrationRepository
	scmAccess                 scmProjectAccessReader
	scmDiscovery              *SCMAdminService
	managedImageConfigs       repository.JobManagedImageConfigRepository
	credentials               repository.SourceCredentialRepository
	buildService              *buildsvc.BuildService
}

func NewJobService(jobRepo repository.JobRepository, buildService *buildsvc.BuildService) *JobService {
	return &JobService{jobRepo: jobRepo, buildService: buildService, artifactAttemptTimeout: 2 * time.Minute}
}

func (s *JobService) WithProjectRepository(projects repository.ProjectRepository) *JobService {
	s.projects = projects
	return s
}

func (s *JobService) WithSCMDiscovery(discovery *SCMAdminService) *JobService {
	s.scmDiscovery = discovery
	return s
}

func (s *JobService) WithManagedImageConfigRepository(configs repository.JobManagedImageConfigRepository, credentials repository.SourceCredentialRepository) *JobService {
	s.managedImageConfigs = configs
	s.credentials = credentials
	return s
}

func (s *JobService) WithSCMRepositoryRegistrationRepository(repositories repository.SCMRepositoryRegistrationRepository) *JobService {
	s.registeredRepositories = repositories
	return s
}

type scmProjectAccessReader interface {
	HasProjectGrant(context.Context, string, string) (bool, error)
	GetByID(context.Context, string) (domain.SCMConnectionDetail, error)
}

func (s *JobService) WithSCMProjectAccess(access scmProjectAccessReader) *JobService {
	s.scmAccess = access
	return s
}

func (s *JobService) WithArtifactTriggerDeliveryRepository(deliveries repository.ArtifactTriggerDeliveryRepository) *JobService {
	s.artifactTriggerDeliveries = deliveries
	return s
}

type ManagedImageConfigInput struct {
	Enabled           bool
	ManagedImageName  string
	PipelinePath      string
	WriteCredentialID string
	BotBranchPrefix   *string
	CommitAuthorName  *string
	CommitAuthorEmail *string
}

type ManagedImageConfigPatch struct {
	Enabled           *bool
	ManagedImageName  *string
	PipelinePath      *string
	WriteCredentialID *string
	BotBranchPrefix   *string
	CommitAuthorName  *string
	CommitAuthorEmail *string
}

type CreateJobInput struct {
	ProjectID          string
	ProjectSlug        string
	Name               string
	Priority           *int
	RepositoryID       string
	RepositoryURL      string
	SCMRepository      *SCMJobRepositorySelector
	DefaultRef         string
	DefaultCommitSHA   string
	PushEnabled        *bool
	PullRequestEnabled *bool
	PushBranch         *string
	TriggerMode        *string
	BranchAllowlist    []string
	TagAllowlist       []string
	ArtifactTriggers   []domain.JobArtifactTrigger
	PipelineYAML       string
	PipelinePath       string
	ManagedImage       *ManagedImageConfigInput
	Enabled            *bool
}

type UpdateJobInput struct {
	Name               *string
	Priority           *int
	RepositoryIDSet    bool
	RepositoryID       *string
	RepositoryURL      *string
	DefaultRef         *string
	DefaultCommitSHA   *string
	PushEnabled        *bool
	PullRequestEnabled *bool
	PushBranch         *string
	TriggerMode        *string
	BranchAllowlist    *[]string
	TagAllowlist       *[]string
	ArtifactTriggers   *[]domain.JobArtifactTrigger
	PipelineYAML       *string
	PipelinePath       *string
	ManagedImageSet    bool
	ManagedImage       *ManagedImageConfigPatch
	Enabled            *bool
}

func (s *JobService) CreateJob(ctx context.Context, input CreateJobInput) (domain.Job, error) {
	normalized, err := normalizeCreateJobInput(input)
	if err != nil {
		return domain.Job{}, err
	}

	projectID, err := s.resolveProjectID(ctx, normalized.ProjectID, normalized.ProjectSlug)
	if err != nil {
		return domain.Job{}, err
	}

	var incarnation string
	if normalized.SCMRepository != nil {
		if s.scmDiscovery == nil {
			return domain.Job{}, errSCMProjectGrantsUnavailable
		}
		normalized.RepositoryID, incarnation, err = s.scmDiscovery.ResolveProjectJobRepository(ctx, projectID, *normalized.SCMRepository)
		if err != nil {
			return domain.Job{}, err
		}
	}
	repositoryID, repositoryURL, identity, err := s.resolveJobRepositorySource(ctx, projectID, normalized.RepositoryID, normalized.RepositoryURL)
	if err != nil {
		return domain.Job{}, err
	}
	normalized.RepositoryID = readStringPtr(repositoryID)
	normalized.RepositoryURL = repositoryURL

	if strings.TrimSpace(normalized.PipelineYAML) != "" {
		if validateErr := validatePipelineYAML(normalized.PipelineYAML); validateErr != nil {
			return domain.Job{}, validateErr
		}
	}

	var defaultCommitSHA *string
	if strings.TrimSpace(normalized.DefaultCommitSHA) != "" {
		v := strings.TrimSpace(normalized.DefaultCommitSHA)
		defaultCommitSHA = &v
	}
	var pipelinePath *string
	if strings.TrimSpace(normalized.PipelinePath) != "" {
		v := strings.TrimSpace(normalized.PipelinePath)
		pipelinePath = &v
	}

	if validateErr := validatePipelineDefinition(normalized.PipelineYAML, pipelinePath); validateErr != nil {
		return domain.Job{}, validateErr
	}

	enabled := true
	if normalized.Enabled != nil {
		enabled = *normalized.Enabled
	}
	pushEnabled := false
	if normalized.PushEnabled != nil {
		pushEnabled = *normalized.PushEnabled
	}
	pullRequestEnabled := false
	if normalized.PullRequestEnabled != nil {
		pullRequestEnabled = *normalized.PullRequestEnabled
	}
	var pushBranch *string
	if pushEnabled && normalized.PushBranch != nil {
		branch := normalizePushRef(*normalized.PushBranch)
		if branch != "" {
			pushBranch = &branch
		}
	}

	triggerMode := webhooksvc.NormalizeWebhookFilterMode(domain.JobTriggerMode(readStringPtr(normalized.TriggerMode)))
	branchAllowlist := normalizeBranchAllowlist(normalized.BranchAllowlist)
	if len(branchAllowlist) == 0 && pushBranch != nil {
		branchAllowlist = []string{*pushBranch}
	}
	tagAllowlist := normalizeTagAllowlist(normalized.TagAllowlist)

	now := time.Now().UTC()
	job := domain.Job{
		ID:                 uuid.NewString(),
		ProjectID:          projectID,
		Name:               normalized.Name,
		Priority:           normalizedPriority(normalized.Priority),
		RepositoryID:       repositoryID,
		RepositoryURL:      normalized.RepositoryURL,
		DefaultRef:         normalized.DefaultRef,
		DefaultCommitSHA:   defaultCommitSHA,
		PushEnabled:        pushEnabled,
		PullRequestEnabled: pullRequestEnabled,
		PushBranch:         pushBranch,
		TriggerMode:        triggerMode,
		BranchAllowlist:    branchAllowlist,
		TagAllowlist:       tagAllowlist,
		ArtifactTriggers:   domain.NormalizeJobArtifactTriggers(normalized.ArtifactTriggers),
		PipelineYAML:       normalized.PipelineYAML,
		PipelinePath:       pipelinePath,
		Enabled:            enabled,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	for _, trigger := range job.ArtifactTriggers {
		if trigger.ProducerJobID == job.ID {
			return domain.Job{}, ErrJobArtifactTriggerSelfReference
		}
	}

	var persistJob func(context.Context, domain.Job, *repository.InitialJobBuildPlan) (domain.Job, domain.Build, error)
	if incarnation != "" {
		writer, ok := s.jobRepo.(interface {
			CreateFencedSCMJob(context.Context, domain.Job, *repository.InitialJobBuildPlan, domain.RepositoryIdentitySnapshot, string) (domain.Job, domain.Build, error)
		})
		if !ok || identity == nil {
			return domain.Job{}, errors.New("fenced SCM binding writer not configured")
		}
		persistJob = func(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan) (domain.Job, domain.Build, error) {
			return writer.CreateFencedSCMJob(ctx, job, plan, *identity, incarnation)
		}
	} else if identity != nil {
		writer, ok := s.jobRepo.(interface {
			CreateAuthorizedSCMJob(context.Context, domain.Job, *repository.InitialJobBuildPlan, domain.RepositoryIdentitySnapshot) (domain.Job, domain.Build, error)
		})
		if !ok {
			return domain.Job{}, errors.New("SCM binding writer not configured")
		}
		persistJob = func(ctx context.Context, job domain.Job, plan *repository.InitialJobBuildPlan) (domain.Job, domain.Build, error) {
			return writer.CreateAuthorizedSCMJob(ctx, job, plan, *identity)
		}
	} else if writer, ok := s.jobRepo.(interface {
		CreateAudited(context.Context, domain.Job, *repository.InitialJobBuildPlan) (domain.Job, domain.Build, error)
	}); ok {
		persistJob = writer.CreateAudited
	}
	if persistJob != nil {
		if input.ManagedImage != nil && input.ManagedImage.Enabled {
			config, configErr := s.prepareManagedImageConfig(ctx, job, input.ManagedImage)
			if configErr != nil {
				return domain.Job{}, configErr
			}
			job.ManagedImageConfig = &config
		}
		if !job.Enabled {
			created, _, createErr := persistJob(ctx, job, nil)
			return created, createErr
		}
		var created domain.Job
		_, buildErr := s.createBuildForJobWithPlan(ctx, job, nil, identity, func(ctx context.Context, plan repository.InitialJobBuildPlan) (domain.Build, error) {
			stored, build, createErr := persistJob(ctx, job, &plan)
			created = stored
			return build, createErr
		})
		return created, buildErr
	}

	created, err := s.jobRepo.Create(ctx, job)
	if err != nil {
		return domain.Job{}, err
	}
	if input.ManagedImage != nil && input.ManagedImage.Enabled {
		config, err := s.upsertManagedImageConfig(ctx, created, input.ManagedImage)
		if err != nil {
			return domain.Job{}, err
		}
		created.ManagedImageConfig = &config
	}

	if !created.Enabled {
		return created, nil
	}

	_, createErr := s.createBuildForJob(ctx, created)
	if createErr != nil {
		if rollbackErr := s.rollbackCreatedJob(ctx, created); rollbackErr != nil {
			return domain.Job{}, fmt.Errorf("creating initial build: %w; rollback failed: %v", createErr, rollbackErr)
		}
		return domain.Job{}, createErr
	}

	return created, nil
}

func (s *JobService) rollbackCreatedJob(ctx context.Context, job domain.Job) error {
	if job.ManagedImageConfig != nil && s.managedImageConfigs != nil {
		if err := s.managedImageConfigs.DeleteByJobID(ctx, job.ID); err != nil && !errors.Is(err, repository.ErrJobManagedImageConfigNotFound) {
			return err
		}
	}
	if err := s.jobRepo.Delete(ctx, job.ID); err != nil && !errors.Is(err, repository.ErrJobNotFound) {
		return err
	}
	return nil
}

func (s *JobService) ListJobs(ctx context.Context) ([]domain.Job, error) {
	jobs, err := s.jobRepo.List(ctx)
	if err != nil {
		return nil, err
	}
	if enrichErr := s.attachLatestBuilds(ctx, jobs); enrichErr != nil {
		return nil, enrichErr
	}
	return jobs, nil
}

func (s *JobService) GetJobsByIDs(ctx context.Context, ids []string) ([]domain.Job, error) {
	return s.jobRepo.GetByIDs(ctx, ids)
}

func (s *JobService) GetRegisteredRepositoriesByIDs(ctx context.Context, ids []string) (map[string]domain.SCMRepositoryRegistration, error) {
	if s.registeredRepositories == nil || len(ids) == 0 {
		return map[string]domain.SCMRepositoryRegistration{}, nil
	}
	items, err := s.registeredRepositories.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	indexed := make(map[string]domain.SCMRepositoryRegistration, len(items))
	for _, item := range items {
		indexed[item.ID] = item
	}
	return indexed, nil
}

func (s *JobService) ListJobsPaged(ctx context.Context, params repository.ListParams) ([]domain.Job, error) {
	jobs, err := s.jobRepo.ListPaged(ctx, params)
	if err != nil {
		return nil, err
	}
	if enrichErr := s.attachLatestBuilds(ctx, jobs); enrichErr != nil {
		return nil, enrichErr
	}
	return jobs, nil
}

func (s *JobService) ListJobsByProject(ctx context.Context, projectID string) ([]domain.Job, error) {
	trimmedID := strings.TrimSpace(projectID)
	if trimmedID == "" {
		return nil, ErrProjectIDRequired
	}
	resolvedProjectID := trimmedID
	if s.projects != nil {
		var err error
		resolvedProjectID, err = s.resolveProjectID(ctx, trimmedID, "")
		if err != nil {
			return nil, err
		}
	}
	jobs, err := s.jobRepo.ListByProjectID(ctx, resolvedProjectID)
	if err != nil {
		return nil, err
	}
	if enrichErr := s.attachLatestBuilds(ctx, jobs); enrichErr != nil {
		return nil, enrichErr
	}
	return jobs, nil
}

func (s *JobService) attachLatestBuilds(ctx context.Context, jobs []domain.Job) error {
	if s.buildService == nil {
		return nil
	}
	if len(jobs) == 0 {
		return nil
	}

	jobIDs := make([]string, 0, len(jobs))
	for i := range jobs {
		jobIDs = append(jobIDs, jobs[i].ID)
	}

	latestBuilds, err := s.buildService.ListLatestBuildsByJobIDs(ctx, jobIDs)
	if err != nil {
		return err
	}

	for i := range jobs {
		build, ok := latestBuilds[jobs[i].ID]
		if !ok {
			jobs[i].LatestBuild = nil
			continue
		}
		jobs[i].LatestBuild = &domain.JobBuildSummary{
			ID:           build.ID,
			BuildNumber:  build.BuildNumber,
			Status:       build.Status,
			CreatedAt:    build.CreatedAt,
			FinishedAt:   build.FinishedAt,
			ErrorMessage: build.ErrorMessage,
		}
	}

	return nil
}

func (s *JobService) ListBuildsByJobID(ctx context.Context, jobID string) ([]domain.Build, error) {
	if s.buildService == nil {
		return nil, ErrJobBuildServiceNotConfigured
	}
	return s.buildService.ListBuildsByJobID(ctx, jobID)
}

func (s *JobService) ResolveProjectID(ctx context.Context, projectID string, projectSlug string) (string, error) {
	return s.resolveProjectID(ctx, projectID, projectSlug)
}

func (s *JobService) GetJob(ctx context.Context, id string) (domain.Job, error) {
	if strings.TrimSpace(id) == "" {
		return domain.Job{}, ErrJobIDRequired
	}

	job, err := s.jobRepo.GetByID(ctx, strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, repository.ErrJobNotFound) {
			return domain.Job{}, ErrJobNotFound
		}
		return domain.Job{}, err
	}
	if err := s.attachManagedImageConfig(ctx, &job); err != nil {
		return domain.Job{}, err
	}

	return job, nil
}

func (s *JobService) ResolveJobByProjectAndName(ctx context.Context, projectID string, name string) (domain.Job, error) {
	trimmedProjectID := strings.TrimSpace(projectID)
	if trimmedProjectID == "" {
		return domain.Job{}, ErrProjectIDRequired
	}
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return domain.Job{}, ErrJobNameRequired
	}
	if s.projects != nil {
		if _, err := s.projects.GetByID(ctx, trimmedProjectID); err != nil {
			return domain.Job{}, err
		}
	}

	matches, err := s.jobRepo.FindByProjectIDAndName(ctx, trimmedProjectID, trimmedName, 2)
	if err != nil {
		return domain.Job{}, err
	}
	if len(matches) == 0 {
		return domain.Job{}, ErrJobNotFound
	}
	if len(matches) > 1 {
		return domain.Job{}, ErrJobNameAmbiguous
	}

	job := matches[0]
	if err := s.attachManagedImageConfig(ctx, &job); err != nil {
		return domain.Job{}, err
	}
	enriched := []domain.Job{job}
	if err := s.attachLatestBuilds(ctx, enriched); err != nil {
		return domain.Job{}, err
	}
	return enriched[0], nil
}

func (s *JobService) UpdateJob(ctx context.Context, id string, input UpdateJobInput) (domain.Job, error) {
	var change *repository.SCMJobBindingChange
	var replacedID *string
	var replacedURL string
	if input.RepositoryIDSet {
		current, lookupErr := s.jobRepo.GetByID(ctx, strings.TrimSpace(id))
		if errors.Is(lookupErr, repository.ErrJobNotFound) {
			return domain.Job{}, ErrJobNotFound
		}
		if lookupErr != nil {
			return domain.Job{}, lookupErr
		}
		var identity *domain.RepositoryIdentitySnapshot
		var resolveErr error
		replacedID, replacedURL, identity, resolveErr = s.resolveUpdatedJobRepositorySource(ctx, current, input)
		if resolveErr != nil {
			return domain.Job{}, resolveErr
		}
		change = &repository.SCMJobBindingChange{ProjectID: current.ProjectID, PreviousRepositoryID: readStringPtr(current.RepositoryID), Target: identity}
	}
	patch := func(current domain.Job) (domain.Job, error) {
		if input.RepositoryIDSet {
			if readStringPtr(replacedID) == readStringPtr(current.RepositoryID) && replacedID != nil {
				return applyJobUpdate(current, input, current.RepositoryID, current.RepositoryURL)
			}
			return applyJobUpdate(current, input, replacedID, replacedURL)
		}
		repositoryURL := current.RepositoryURL
		if input.RepositoryURL != nil {
			if current.RepositoryID != nil {
				return domain.Job{}, ErrJobRepositoryAssignmentConflict
			}
			repositoryURL = strings.TrimSpace(*input.RepositoryURL)
		}
		return applyJobUpdate(current, input, current.RepositoryID, repositoryURL)
	}
	if writer, ok := s.jobRepo.(interface {
		UpdateAudited(context.Context, string, *repository.SCMJobBindingChange, func(domain.Job) (domain.Job, error)) (domain.Job, error)
	}); ok {
		if input.ManagedImageSet {
			if credentialErr := s.validateManagedImagePatchCredential(ctx, input.ManagedImage); credentialErr != nil {
				return domain.Job{}, credentialErr
			}
		}
		updated, err := writer.UpdateAudited(ctx, strings.TrimSpace(id), change, func(current domain.Job) (domain.Job, error) {
			next, patchErr := patch(current)
			if patchErr != nil || !input.ManagedImageSet {
				return next, patchErr
			}
			config, configErr := s.prepareManagedImagePatch(next, input.ManagedImage)
			next.ManagedImageConfig = config
			return next, configErr
		})
		if errors.Is(err, repository.ErrJobNotFound) {
			return domain.Job{}, ErrJobNotFound
		}
		return updated, err
	}
	var updated domain.Job
	var err error
	if writer, ok := s.jobRepo.(interface {
		UpdateWithSCMBinding(context.Context, string, *repository.SCMJobBindingChange, func(domain.Job) (domain.Job, error)) (domain.Job, error)
	}); ok {
		updated, err = writer.UpdateWithSCMBinding(ctx, strings.TrimSpace(id), change, patch)
	} else {
		if change != nil {
			return domain.Job{}, errors.New("SCM binding writer not configured")
		}
		job, lookupErr := s.GetJob(ctx, id)
		if lookupErr != nil {
			return domain.Job{}, lookupErr
		}
		job, patchErr := patch(job)
		if patchErr != nil {
			return domain.Job{}, patchErr
		}
		updated, err = s.jobRepo.Update(ctx, job)
	}
	if err != nil {
		if errors.Is(err, repository.ErrJobNotFound) {
			return domain.Job{}, ErrJobNotFound
		}
		return domain.Job{}, err
	}
	if input.ManagedImageSet {
		config, configErr := s.patchManagedImageConfig(ctx, updated, input.ManagedImage)
		if configErr != nil {
			return domain.Job{}, configErr
		}
		updated.ManagedImageConfig = config
	} else if attachErr := s.attachManagedImageConfig(ctx, &updated); attachErr != nil {
		return domain.Job{}, attachErr
	}
	return updated, nil
}

func applyJobUpdate(job domain.Job, input UpdateJobInput, repositoryID *string, repositoryURL string) (domain.Job, error) {
	if input.Name != nil {
		job.Name = strings.TrimSpace(*input.Name)
	}
	if input.Priority != nil {
		if !domain.ValidPriority(*input.Priority) {
			return domain.Job{}, ErrJobPriorityOutOfRange
		}
		job.Priority = *input.Priority
	}
	job.RepositoryID = repositoryID
	job.RepositoryURL = repositoryURL
	if input.DefaultRef != nil {
		job.DefaultRef = strings.TrimSpace(*input.DefaultRef)
	}
	if input.DefaultCommitSHA != nil {
		commit := strings.TrimSpace(*input.DefaultCommitSHA)
		if commit == "" {
			job.DefaultCommitSHA = nil
		} else {
			job.DefaultCommitSHA = &commit
		}
	}
	if input.PushEnabled != nil {
		job.PushEnabled = *input.PushEnabled
	}
	if input.PullRequestEnabled != nil {
		job.PullRequestEnabled = *input.PullRequestEnabled
	}
	if input.PushBranch != nil {
		branch := normalizePushRef(*input.PushBranch)
		if branch == "" {
			job.PushBranch = nil
		} else {
			job.PushBranch = &branch
		}
	}
	if input.TriggerMode != nil {
		if !isValidTriggerMode(*input.TriggerMode) {
			return domain.Job{}, ErrJobInvalidTriggerMode
		}
		mode := webhooksvc.NormalizeWebhookFilterMode(domain.JobTriggerMode(strings.TrimSpace(*input.TriggerMode)))
		job.TriggerMode = mode
	}
	if input.BranchAllowlist != nil {
		job.BranchAllowlist = normalizeBranchAllowlist(*input.BranchAllowlist)
	}
	if input.TagAllowlist != nil {
		job.TagAllowlist = normalizeTagAllowlist(*input.TagAllowlist)
	}
	if input.ArtifactTriggers != nil {
		if validateErr := validateRawArtifactTriggers(*input.ArtifactTriggers); validateErr != nil {
			return domain.Job{}, validateErr
		}
		job.ArtifactTriggers = domain.NormalizeJobArtifactTriggers(*input.ArtifactTriggers)
	}
	// If push has been explicitly disabled and no new push branch was provided,
	// clear any existing branch filter to avoid leaving stale configuration.
	if input.PushEnabled != nil && !*input.PushEnabled && input.PushBranch == nil {
		job.PushBranch = nil
	}
	if len(job.BranchAllowlist) == 0 && job.PushBranch != nil {
		job.BranchAllowlist = []string{*job.PushBranch}
	}
	if input.PipelineYAML != nil {
		job.PipelineYAML = strings.TrimSpace(*input.PipelineYAML)
	}
	if input.PipelinePath != nil {
		path := strings.TrimSpace(*input.PipelinePath)
		if path == "" {
			job.PipelinePath = nil
		} else {
			job.PipelinePath = &path
		}
	}
	if input.Enabled != nil {
		job.Enabled = *input.Enabled
	}
	for _, trigger := range job.ArtifactTriggers {
		if trigger.ProducerJobID == job.ID {
			return domain.Job{}, ErrJobArtifactTriggerSelfReference
		}
	}

	if validateErr := validateJobRequiredFields(job); validateErr != nil {
		return domain.Job{}, validateErr
	}
	if strings.TrimSpace(job.PipelineYAML) != "" {
		if validateErr := validatePipelineYAML(job.PipelineYAML); validateErr != nil {
			return domain.Job{}, validateErr
		}
	}
	if validateErr := validatePipelineDefinition(job.PipelineYAML, job.PipelinePath); validateErr != nil {
		return domain.Job{}, validateErr
	}

	job.UpdatedAt = time.Now().UTC()
	return job, nil
}

func (s *JobService) resolveJobRepositorySource(ctx context.Context, projectID, repositoryID, repositoryURL string) (*string, string, *domain.RepositoryIdentitySnapshot, error) {
	trimmedRepositoryID := strings.TrimSpace(repositoryID)
	trimmedRepositoryURL := strings.TrimSpace(repositoryURL)
	if trimmedRepositoryID != "" && trimmedRepositoryURL != "" {
		return nil, "", nil, ErrJobRepositoryAssignmentConflict
	}
	if trimmedRepositoryID != "" {
		return s.resolveAuthorizedJobRepository(ctx, projectID, trimmedRepositoryID)
	}
	if trimmedRepositoryURL == "" {
		return nil, "", nil, ErrJobRepositorySourceRequired
	}
	return nil, trimmedRepositoryURL, nil, nil
}

func (s *JobService) resolveUpdatedJobRepositorySource(ctx context.Context, job domain.Job, input UpdateJobInput) (*string, string, *domain.RepositoryIdentitySnapshot, error) {
	if input.RepositoryID == nil {
		return s.resolveJobRepositorySource(ctx, job.ProjectID, "", readStringPtr(input.RepositoryURL))
	}
	if input.RepositoryURL != nil {
		return nil, "", nil, ErrJobRepositoryAssignmentConflict
	}
	repositoryID := strings.TrimSpace(*input.RepositoryID)
	if repositoryID == "" {
		return nil, "", nil, ErrJobRepositoryIDEmpty
	}
	if parsedID, parseErr := uuid.Parse(repositoryID); parseErr == nil {
		repositoryID = parsedID.String()
	}
	if repositoryID == readStringPtr(job.RepositoryID) {
		return job.RepositoryID, job.RepositoryURL, nil, nil
	}
	return s.resolveAuthorizedJobRepository(ctx, job.ProjectID, repositoryID)
}

func (s *JobService) resolveAuthorizedJobRepository(ctx context.Context, projectID, repositoryID string) (*string, string, *domain.RepositoryIdentitySnapshot, error) {
	parsedID, parseErr := uuid.Parse(repositoryID)
	if parseErr != nil {
		return nil, "", nil, repository.ErrSCMProjectAccessDenied
	}
	if s.registeredRepositories == nil || s.scmAccess == nil {
		return nil, "", nil, errors.New("SCM project access not configured")
	}
	registration, err := s.registeredRepositories.GetByID(ctx, parsedID.String())
	if errors.Is(err, repository.ErrSCMRepositoryRegistrationNotFound) || (err == nil && registration.Disabled) {
		return nil, "", nil, repository.ErrSCMProjectAccessDenied
	}
	if err != nil {
		return nil, "", nil, err
	}
	identity := domain.RepositoryIdentitySnapshot{RegisteredRepositoryID: registration.ID, SCMConnectionID: registration.ConnectionID, ProviderRepositoryID: registration.ProviderRepositoryID}
	if registration.ID != parsedID.String() || identity.Validate() != nil {
		return nil, "", nil, repository.ErrSCMProjectAccessDenied
	}
	granted, err := s.scmAccess.HasProjectGrant(ctx, projectID, identity.SCMConnectionID)
	if err != nil {
		return nil, "", nil, err
	}
	if !granted {
		return nil, "", nil, repository.ErrSCMProjectAccessDenied
	}
	connection, err := s.scmAccess.GetByID(ctx, identity.SCMConnectionID)
	if errors.Is(err, repository.ErrSCMConnectionNotFound) || (err == nil && (!connection.Connection.Enabled || connection.Connection.ID != identity.SCMConnectionID)) {
		return nil, "", nil, repository.ErrSCMProjectAccessDenied
	}
	if err != nil {
		return nil, "", nil, err
	}
	return &registration.ID, registration.CloneURL, &identity, nil
}

func trimmedStringPtr(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func (s *JobService) RunJobNow(ctx context.Context, id string, ref *string) (domain.Build, error) {
	job, err := s.GetJob(ctx, id)
	if err != nil {
		return domain.Build{}, err
	}
	if !job.Enabled {
		return domain.Build{}, ErrJobDisabled
	}
	if ref != nil {
		trimmedRef := strings.TrimSpace(*ref)
		if trimmedRef == "" {
			return domain.Build{}, ErrJobRunRefRequired
		}
		job.DefaultRef = trimmedRef
		job.DefaultCommitSHA = nil
	}

	return s.createBuildForJob(ctx, job)
}

func (s *JobService) createBuildForJob(ctx context.Context, job domain.Job) (domain.Build, error) {
	return s.createBuildForJobWithTrigger(ctx, job, nil)
}

func (s *JobService) createBuildForJobWithTrigger(ctx context.Context, job domain.Job, trigger *buildsvc.CreateBuildTriggerInput) (domain.Build, error) {
	return s.createBuildForJobWithPlan(ctx, job, trigger, nil, nil)
}

func (s *JobService) createBuildForJobWithPlan(ctx context.Context, job domain.Job, trigger *buildsvc.CreateBuildTriggerInput, identity *domain.RepositoryIdentitySnapshot, persistJobBuild buildsvc.JobBuildPlanWriter) (domain.Build, error) {
	if s.buildService == nil {
		return domain.Build{}, ErrJobBuildServiceNotConfigured
	}

	if persistJobBuild == nil {
		var identityErr error
		identity, identityErr = s.buildRepositoryIdentity(ctx, job)
		if identityErr != nil {
			return domain.Build{}, identityErr
		}
		if identity != nil {
			admission := scmJobBuildAdmission(job, *identity)
			if trigger != nil && trigger.PersistArtifactBuild != nil {
				withAdmission := *trigger
				persistArtifact := trigger.PersistArtifactBuild
				withAdmission.PersistArtifactBuild = func(ctx context.Context, plan repository.ArtifactBuildPlan) (domain.Build, error) {
					plan.SCMAdmission = &admission
					return persistArtifact(ctx, plan)
				}
				trigger = &withAdmission
			} else {
				persistJobBuild, identityErr = s.scmJobBuildWriter(admission)
				if identityErr != nil {
					return domain.Build{}, identityErr
				}
			}
		}
	}

	var build domain.Build
	var err error
	if strings.TrimSpace(job.PipelineYAML) != "" {
		build, err = s.buildService.CreateBuildFromPipeline(ctx, buildsvc.CreatePipelineBuildInput{
			ProjectID:          job.ProjectID,
			JobID:              &job.ID,
			Priority:           job.Priority,
			PipelineYAML:       job.PipelineYAML,
			PipelinePath:       readStringPtr(job.PipelinePath),
			Trigger:            trigger,
			RepositoryIdentity: identity,
			PersistJobBuild:    persistJobBuild,
			Source: &buildsvc.CreateBuildSourceInput{
				RepositoryURL: job.RepositoryURL,
				Ref:           job.DefaultRef,
				CommitSHA:     readStringPtr(job.DefaultCommitSHA),
			},
		})
	} else if job.PipelinePath != nil && strings.TrimSpace(*job.PipelinePath) != "" {
		build, err = s.buildService.CreateBuildFromRepo(ctx, buildsvc.CreateRepoBuildInput{
			ProjectID:          job.ProjectID,
			JobID:              &job.ID,
			Priority:           job.Priority,
			RepoURL:            job.RepositoryURL,
			Ref:                job.DefaultRef,
			CommitSHA:          readStringPtr(job.DefaultCommitSHA),
			PipelinePath:       strings.TrimSpace(*job.PipelinePath),
			Trigger:            trigger,
			RepositoryIdentity: identity,
			PersistJobBuild:    persistJobBuild,
		})
	} else {
		build, err = s.buildService.CreateBuildFromPipeline(ctx, buildsvc.CreatePipelineBuildInput{
			ProjectID:          job.ProjectID,
			JobID:              &job.ID,
			Priority:           job.Priority,
			PipelineYAML:       job.PipelineYAML,
			Trigger:            trigger,
			RepositoryIdentity: identity,
			PersistJobBuild:    persistJobBuild,
			Source: &buildsvc.CreateBuildSourceInput{
				RepositoryURL: job.RepositoryURL,
				Ref:           job.DefaultRef,
				CommitSHA:     readStringPtr(job.DefaultCommitSHA),
			},
		})
	}
	if err != nil {
		return domain.Build{}, err
	}

	return build, nil
}

func (s *JobService) buildRepositoryIdentity(ctx context.Context, job domain.Job) (*domain.RepositoryIdentitySnapshot, error) {
	if job.RepositoryID == nil {
		return nil, nil
	}
	_, cloneURL, identity, err := s.resolveAuthorizedJobRepository(ctx, job.ProjectID, *job.RepositoryID)
	if err != nil {
		return nil, err
	}
	if identity.RegisteredRepositoryID != *job.RepositoryID || cloneURL != job.RepositoryURL {
		return nil, repository.ErrSCMBindingChanged
	}
	return identity, nil
}

func scmJobBuildAdmission(job domain.Job, identity domain.RepositoryIdentitySnapshot) repository.SCMJobBuildAdmission {
	return repository.SCMJobBuildAdmission{JobID: job.ID, ProjectID: job.ProjectID, RepositoryURL: job.RepositoryURL, UpdatedAt: job.UpdatedAt, Identity: identity}
}

func (s *JobService) scmJobBuildWriter(admission repository.SCMJobBuildAdmission) (buildsvc.JobBuildPlanWriter, error) {
	writer, ok := s.jobRepo.(interface {
		CreateAuthorizedSCMJobBuild(context.Context, repository.SCMJobBuildAdmission, repository.InitialJobBuildPlan) (domain.Build, error)
	})
	if !ok {
		return nil, buildsvc.ErrSCMBuildPlanWriterRequired
	}
	return func(ctx context.Context, plan repository.InitialJobBuildPlan) (domain.Build, error) {
		return writer.CreateAuthorizedSCMJobBuild(ctx, admission, plan)
	}, nil
}

func (s *JobService) queueArtifactTriggerDelivery(ctx context.Context, delivery domain.ArtifactTriggerDelivery, producerBuild domain.Build, artifact domain.BuildArtifact, consumerJob domain.Job) (domain.ArtifactTriggerDelivery, error) {
	artifactSizeBytes := artifact.SizeBytes
	_, queueErr := s.createBuildForJobWithTrigger(ctx, consumerJob, &buildsvc.CreateBuildTriggerInput{
		PersistArtifactBuild: func(ctx context.Context, plan repository.ArtifactBuildPlan) (domain.Build, error) {
			if err := ctx.Err(); err != nil {
				return domain.Build{}, err
			}
			plan.ConsumerUpdatedAt = consumerJob.UpdatedAt
			created, err := s.artifactTriggerDeliveries.CreateArtifactBuild(ctx, delivery.ID, delivery.UpdatedAt, plan)
			if err != nil && !errors.Is(err, repository.ErrArtifactBuildCommitUnknown) {
				return domain.Build{}, errors.Join(repository.ErrArtifactBuildNotCommitted, err)
			}
			if err == nil && created.ID == plan.Build.ID {
				observability.LogExecutionLifecycle("INFO", "build_queued", "control_plane",
					observability.LifecycleValue("build_id", created.ID),
					observability.LifecycleValue("trigger_kind", "artifact"),
					observability.LifecycleValue("artifact_trigger_delivery_id", delivery.ID),
					observability.LifecycleValue("producer_build_id", producerBuild.ID),
					observability.LifecycleNumber("execution_job_count", int64(len(plan.Jobs))),
				)
			}
			return created, err
		},
		Kind:                   string(domain.BuildTriggerKindArtifact),
		ProducerProjectID:      producerBuild.ProjectID,
		ProducerJobID:          strings.TrimSpace(readStringPtr(producerBuild.JobID)),
		ProducerBuildID:        producerBuild.ID,
		ArtifactID:             artifact.ID,
		ArtifactPath:           artifact.LogicalPath,
		ArtifactName:           artifact.Name,
		ArtifactSizeBytes:      &artifactSizeBytes,
		ArtifactChecksumSHA256: readStringPtr(artifact.ChecksumSHA256),
	})
	if queueErr != nil {
		if artifactAttemptInterrupted(ctx, queueErr) {
			return delivery, errors.Join(ctx.Err(), queueErr)
		}
		var updated domain.ArtifactTriggerDelivery
		var updateErr error
		if errors.Is(queueErr, repository.ErrArtifactBuildCommitUnknown) {
			updated, updateErr = s.artifactTriggerDeliveries.GetByID(ctx, delivery.ID)
		} else {
			reason := queueErr.Error()
			if errors.Is(queueErr, repository.ErrSCMProjectAccessDenied) {
				reason = repository.ErrSCMProjectAccessDenied.Error()
			} else if errors.Is(queueErr, repository.ErrSCMBindingChanged) {
				reason = repository.ErrSCMBindingChanged.Error()
			}
			updated, updateErr = s.artifactTriggerDeliveries.FailPending(ctx, delivery.ID, delivery.UpdatedAt, reason)
		}
		if updateErr != nil {
			return domain.ArtifactTriggerDelivery{}, errors.Join(queueErr, updateErr)
		}
		if updated.Status == domain.ArtifactTriggerDeliveryStatusQueued && updated.QueuedBuildID != nil {
			return updated, nil
		}
		return updated, queueErr
	}
	return s.artifactTriggerDeliveries.GetByID(ctx, delivery.ID)
}

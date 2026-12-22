package repository

import (
	"context"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type InitialJobBuildPlan struct {
	Build   domain.Build
	Steps   []domain.BuildStep
	Jobs    []domain.ExecutionJob
	Outputs []domain.ExecutionJobOutput
}

type SCMJobBuildAdmission struct {
	JobID         string
	ProjectID     string
	RepositoryURL string
	UpdatedAt     time.Time
	Identity      domain.RepositoryIdentitySnapshot
}

func HasSCMBuildIdentity(build domain.Build) bool {
	return build.SourceMode == domain.BuildSourceRegisteredSCM || build.RegisteredRepositoryID != nil || build.SCMConnectionID != nil || build.ProviderRepositoryID != nil
}

var ErrBuildReplaySourceUnknown = errors.New("historical build source identity could not be verified; start a fresh run")
var ErrBuildReplayCommitUnknown = errors.New("build replay commit outcome unknown")

func SetAdmittedBuildSourceMode(build *domain.Build) error {
	if build.SourceMode == domain.BuildSourceUnknown {
		build.SourceMode = domain.BuildSourceURLOnly
		if HasSCMBuildIdentity(*build) {
			build.SourceMode = domain.BuildSourceRegisteredSCM
		}
	}
	if build.ReplaySourceMode() == domain.BuildSourceUnknown {
		return ErrSCMProjectAccessDenied
	}
	return nil
}

type BuildReplayAdmission struct {
	SourceID      string
	ProjectID     string
	JobID         string
	RepositoryURL string
	Mode          domain.BuildSourceMode
	Identity      domain.RepositoryIdentitySnapshot
}

func NewBuildReplayAdmission(source domain.Build) (BuildReplayAdmission, error) {
	admission := BuildReplayAdmission{
		SourceID: source.ID, ProjectID: source.ProjectID, JobID: optionalBuildIdentity(source.JobID),
		RepositoryURL: optionalBuildIdentity(source.RepoURL), Mode: source.ReplaySourceMode(),
	}
	switch admission.Mode {
	case domain.BuildSourceURLOnly:
	case domain.BuildSourceRegisteredSCM:
		if admission.ProjectID == "" {
			return BuildReplayAdmission{}, ErrBuildReplaySourceUnknown
		}
		admission.Identity = domain.RepositoryIdentitySnapshot{
			RegisteredRepositoryID: *source.RegisteredRepositoryID,
			SCMConnectionID:        *source.SCMConnectionID, ProviderRepositoryID: *source.ProviderRepositoryID,
		}
	default:
		return BuildReplayAdmission{}, ErrBuildReplaySourceUnknown
	}
	return admission, nil
}

func (admission BuildReplayAdmission) ValidateSource(source domain.Build) error {
	current, err := NewBuildReplayAdmission(source)
	if err != nil || current != admission {
		return ErrSCMBindingChanged
	}
	return nil
}

func (admission BuildReplayAdmission) ValidateBuild(build domain.Build) error {
	if build.RerunOfBuildID == nil || *build.RerunOfBuildID != admission.SourceID {
		return ErrSCMBindingChanged
	}
	build.ID = admission.SourceID
	return admission.ValidateSource(build)
}

func ValidateURLOnlyBuildReplay(source, build domain.Build) error {
	admission, err := NewBuildReplayAdmission(source)
	if err != nil {
		return err
	}
	if admission.Mode != domain.BuildSourceURLOnly {
		return ErrSCMProjectAccessDenied
	}
	if modeErr := SetAdmittedBuildSourceMode(&build); modeErr != nil {
		return modeErr
	}
	return admission.ValidateBuild(build)
}

func optionalBuildIdentity(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (admission SCMJobBuildAdmission) ValidateBuild(build domain.Build) error {
	identity := admission.Identity
	if identity.Validate() != nil || build.RegisteredRepositoryID == nil || *build.RegisteredRepositoryID != identity.RegisteredRepositoryID ||
		build.SCMConnectionID == nil || *build.SCMConnectionID != identity.SCMConnectionID ||
		build.ProviderRepositoryID == nil || *build.ProviderRepositoryID != identity.ProviderRepositoryID {
		return ErrSCMProjectAccessDenied
	}
	if build.RerunOfBuildID != nil || build.JobID == nil || *build.JobID != admission.JobID || build.ProjectID != admission.ProjectID ||
		build.RepoURL == nil || *build.RepoURL != admission.RepositoryURL {
		return ErrSCMBindingChanged
	}
	return nil
}

func (admission SCMJobBuildAdmission) ValidateJob(job domain.Job) error {
	if job.ID != admission.JobID || job.ProjectID != admission.ProjectID || !job.Enabled ||
		!job.UpdatedAt.Equal(admission.UpdatedAt) || jobRepositoryID(job) != admission.Identity.RegisteredRepositoryID || job.RepositoryURL != admission.RepositoryURL {
		return ErrSCMBindingChanged
	}
	return nil
}

type SCMJobBindingChange struct {
	ProjectID            string
	PreviousRepositoryID string
	Target               *domain.RepositoryIdentitySnapshot
}

func (change *SCMJobBindingChange) Validate(current, next domain.Job) error {
	if next.ID != current.ID || next.ProjectID != current.ProjectID {
		return ErrSCMBindingChanged
	}
	previousID, nextID := jobRepositoryID(current), jobRepositoryID(next)
	if change != nil && (change.ProjectID != current.ProjectID || change.PreviousRepositoryID != previousID) {
		return ErrSCMBindingChanged
	}
	if change != nil && change.Target != nil && (nextID == "" || change.Target.RegisteredRepositoryID != nextID) {
		return ErrSCMProjectAccessDenied
	}
	if previousID != nextID && nextID != "" && (change == nil || change.Target == nil) {
		return ErrSCMProjectAccessDenied
	}
	if previousID == nextID && nextID != "" && next.RepositoryURL != current.RepositoryURL {
		return ErrSCMBindingChanged
	}
	return nil
}

func ValidateInitialSCMJobBinding(job domain.Job, plan *InitialJobBuildPlan, identity *domain.RepositoryIdentitySnapshot) error {
	if job.Enabled != (plan != nil) || (plan != nil && (plan.Build.RerunOfBuildID != nil || plan.Build.JobID == nil || *plan.Build.JobID != job.ID || plan.Build.ProjectID != job.ProjectID)) {
		return domain.ErrInvalidAuditEvent
	}
	if identity == nil {
		if jobRepositoryID(job) != "" || (plan != nil && HasSCMBuildIdentity(plan.Build)) {
			return ErrSCMProjectAccessDenied
		}
		return nil
	}
	if jobRepositoryID(job) != identity.RegisteredRepositoryID || identity.Validate() != nil {
		return ErrSCMProjectAccessDenied
	}
	if plan != nil {
		build := plan.Build
		if build.RegisteredRepositoryID == nil || *build.RegisteredRepositoryID != identity.RegisteredRepositoryID ||
			build.SCMConnectionID == nil || *build.SCMConnectionID != identity.SCMConnectionID ||
			build.ProviderRepositoryID == nil || *build.ProviderRepositoryID != identity.ProviderRepositoryID {
			return ErrSCMProjectAccessDenied
		}
		if build.RepoURL == nil || *build.RepoURL != job.RepositoryURL {
			return ErrSCMBindingChanged
		}
	}
	return nil
}

func jobRepositoryID(job domain.Job) string {
	if job.RepositoryID == nil {
		return ""
	}
	return *job.RepositoryID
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

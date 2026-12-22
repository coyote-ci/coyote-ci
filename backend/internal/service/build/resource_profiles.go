package build

import (
	"context"
	"fmt"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/pipeline"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type ResourceProfiles interface {
	Resolve(projectID, name string) (domain.ExecutionResources, error)
	AuthorizeReplay(projectID string, prior domain.ExecutionResources) error
}

type queuedPlanWriter interface {
	CreateQueuedPlan(context.Context, domain.Build, []domain.BuildStep, []domain.ExecutionJob, []domain.ExecutionJobOutput) (domain.Build, error)
}

type buildReplayWriter interface {
	CheckBuildReplayAccess(context.Context, repository.BuildReplayAdmission) error
	CreateBuildReplay(context.Context, repository.BuildReplayAdmission, repository.InitialJobBuildPlan) (domain.Build, error)
}

func (s *BuildService) replayResources(build domain.Build, step domain.BuildStep, job domain.ExecutionJob) (*domain.ExecutionResources, error) {
	snapshot, err := job.ResourceSnapshot()
	if err != nil {
		return nil, fmt.Errorf("%w: %v; start a fresh build", ErrBuildRerunUnavailable, err)
	}
	requested, resolveErr := pipeline.ResourceProfileForNode(build.PipelineConfigYAML, step.NodeID)
	if resolveErr != nil {
		return nil, fmt.Errorf("%w: cannot replay step %q; start a fresh build: %v", ErrBuildRerunUnavailable, step.Name, resolveErr)
	}
	if (snapshot == nil && requested != "") || (snapshot != nil && (snapshot.Profile != requested || job.BuildID != build.ID || job.StepID != step.ID || job.NodeID != step.NodeID)) {
		return nil, fmt.Errorf("%w: step %q lacks its admitted resource snapshot; start a fresh build", ErrBuildRerunUnavailable, step.Name)
	}
	if snapshot == nil {
		return nil, nil
	}
	if s.resourceProfiles == nil || s.executionBackend != "kubernetes" {
		return nil, fmt.Errorf("%w: cannot replay profiled execution on this backend; start a fresh build", ErrBuildRerunUnavailable)
	}
	if authErr := s.resourceProfiles.AuthorizeReplay(build.ProjectID, *snapshot); authErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrBuildRerunUnavailable, authErr)
	}
	return snapshot, nil
}

func (s *BuildService) checkReplayAccess(ctx context.Context, source domain.Build) (repository.BuildReplayAdmission, error) {
	admission, err := repository.NewBuildReplayAdmission(source)
	if err != nil {
		return admission, fmt.Errorf("%w: %w", ErrBuildRerunUnavailable, err)
	}
	if writer, ok := s.buildRepo.(buildReplayWriter); ok {
		return admission, writer.CheckBuildReplayAccess(ctx, admission)
	}
	if admission.Mode == domain.BuildSourceRegisteredSCM {
		return admission, fmt.Errorf("SCM build replay requires atomic admission")
	}
	return admission, nil
}

func (s *BuildService) canAdmitReplay(ctx context.Context) bool {
	if _, ok := s.buildRepo.(buildReplayWriter); ok {
		return true
	}
	_, attributed := domain.AuditActorFromContext(ctx)
	_, atomic := s.buildRepo.(queuedPlanWriter)
	return attributed && atomic
}

func (s *BuildService) admitReplay(ctx context.Context, admission repository.BuildReplayAdmission, build domain.Build, steps []domain.BuildStep, jobs []domain.ExecutionJob, outputs []domain.ExecutionJobOutput) (domain.Build, error) {
	var created domain.Build
	var err error
	if writer, ok := s.buildRepo.(buildReplayWriter); ok {
		created, err = writer.CreateBuildReplay(ctx, admission, repository.InitialJobBuildPlan{Build: build, Steps: steps, Jobs: jobs, Outputs: outputs})
	} else if writer, ok := s.buildRepo.(queuedPlanWriter); ok && admission.Mode == domain.BuildSourceURLOnly {
		created, err = writer.CreateQueuedPlan(ctx, build, steps, jobs, outputs)
	} else {
		return domain.Build{}, fmt.Errorf("replay requires atomic execution-plan admission")
	}
	if err == nil {
		s.notifySCMBuildStatus(ctx, created)
	}
	return created, err
}

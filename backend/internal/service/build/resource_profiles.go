package build

import (
	"context"
	"fmt"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/pipeline"
)

type ResourceProfiles interface {
	Resolve(projectID, name string) (domain.ExecutionResources, error)
	AuthorizeReplay(projectID string, prior domain.ExecutionResources) error
}

type queuedPlanWriter interface {
	CreateQueuedPlan(context.Context, domain.Build, []domain.BuildStep, []domain.ExecutionJob, []domain.ExecutionJobOutput) (domain.Build, error)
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

func (s *BuildService) canAdmitAuditedReplay(ctx context.Context) bool {
	_, attributed := domain.AuditActorFromContext(ctx)
	_, atomic := s.buildRepo.(queuedPlanWriter)
	return attributed && atomic
}

func (s *BuildService) admitReplay(ctx context.Context, build domain.Build, steps []domain.BuildStep, jobs []domain.ExecutionJob, outputs []domain.ExecutionJobOutput) (domain.Build, error) {
	writer, ok := s.buildRepo.(queuedPlanWriter)
	if !ok {
		return domain.Build{}, fmt.Errorf("profiled replay requires atomic execution-plan admission")
	}
	created, err := writer.CreateQueuedPlan(ctx, build, steps, jobs, outputs)
	if err == nil {
		s.notifySCMBuildStatus(ctx, created)
	}
	return created, err
}

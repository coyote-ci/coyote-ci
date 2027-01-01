package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/pipeline"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/workspace"
)

var ErrWorkspaceHelperArtifactInvalidInput = errors.New("invalid workspace helper artifact input")

type WorkspaceHelperArtifactScope struct {
	StepID   string   `json:"step_id,omitempty"`
	Patterns []string `json:"patterns"`
}

type WorkspaceHelperArtifactPlan struct {
	Collect bool                           `json:"collect"`
	Scopes  []WorkspaceHelperArtifactScope `json:"scopes"`
}

type WorkspaceHelperArtifactServiceConfig struct {
	CapabilityAuthorizer WorkspacePrepareCapabilityAuthorizer
	ExecutionJobs        workspacePrepareExecutionJobRepository
	Builds               workspaceHelperCacheBuildRepository
	Artifacts            repository.ArtifactPublicationRepository
	Collector            *artifact.Collector
	Provider             domain.StorageProvider
}

type WorkspaceHelperArtifactService struct {
	capabilities  WorkspacePrepareCapabilityAuthorizer
	executionJobs workspacePrepareExecutionJobRepository
	builds        workspaceHelperCacheBuildRepository
	artifacts     repository.ArtifactPublicationRepository
	collector     *artifact.Collector
	provider      domain.StorageProvider
}

func NewWorkspaceHelperArtifactService(config WorkspaceHelperArtifactServiceConfig) (*WorkspaceHelperArtifactService, error) {
	if config.CapabilityAuthorizer == nil || config.ExecutionJobs == nil || config.Builds == nil || config.Artifacts == nil || config.Collector == nil {
		return nil, errors.New("workspace helper artifact service requires capability, execution job, build, artifact repository, and collector")
	}
	if config.Provider == "" {
		config.Provider = domain.StorageProviderFilesystem
	}
	return &WorkspaceHelperArtifactService{capabilities: config.CapabilityAuthorizer, executionJobs: config.ExecutionJobs, builds: config.Builds, artifacts: config.Artifacts, collector: config.Collector, provider: config.Provider}, nil
}

func (s *WorkspaceHelperArtifactService) Plan(ctx context.Context, capabilityToken, executionJobID, podUID string, buildSucceeded bool) (WorkspaceHelperArtifactPlan, error) {
	build, job, due, err := s.authorizeAndResolve(ctx, capabilityToken, executionJobID, podUID, buildSucceeded)
	if err != nil || !due {
		return WorkspaceHelperArtifactPlan{Collect: false}, err
	}
	return artifactPlanForJob(build, job, s.builds, ctx, buildSucceeded)
}

func (s *WorkspaceHelperArtifactService) Upload(ctx context.Context, capabilityToken, executionJobID, podUID, stepID, logicalPath string, buildSucceeded bool, source io.Reader) error {
	build, job, due, err := s.authorizeAndResolve(ctx, capabilityToken, executionJobID, podUID, buildSucceeded)
	if err != nil {
		return err
	}
	if !due || source == nil {
		return ErrWorkspaceHelperArtifactInvalidInput
	}
	scopes, planErr := artifactScopesForJob(build, job, s.builds, ctx, buildSucceeded)
	if planErr != nil {
		return planErr
	}
	if !scopeMatchesArtifact(scopes, stepID, logicalPath) {
		return ErrWorkspaceHelperArtifactInvalidInput
	}
	existing, listErr := s.artifacts.ListByBuildID(ctx, build.ID)
	if listErr != nil {
		return listErr
	}
	for _, item := range existing {
		if item.LogicalPath != logicalPath {
			continue
		}
		if strings.TrimSpace(stepID) == "" || (item.StepID != nil && *item.StepID == stepID) {
			return nil
		}
	}
	collected, collectErr := s.collector.CollectReader(ctx, artifact.CollectReaderRequest{BuildID: build.ID, StepID: stepID, LogicalPath: logicalPath, Source: source})
	if collectErr != nil {
		return collectErr
	}
	var persistedStepID *string
	if strings.TrimSpace(stepID) != "" {
		value := strings.TrimSpace(stepID)
		persistedStepID = &value
	}
	declaration, declarationErr := s.artifactDeclarationForJob(ctx, build, job, collected.LogicalPath)
	if declarationErr != nil {
		return declarationErr
	}
	artifactType := declaration.Type
	if artifactType == "" {
		artifactType = domain.InferArtifactType(collected.LogicalPath, collected.ContentType)
	}
	capability, authErr := s.capabilities.Authorize(ctx, capabilityToken, executionJobID, podUID, domain.WorkspaceHelperRoleArtifactCollect)
	if authErr != nil {
		return authErr
	}
	fenced, ok := s.artifacts.(interface {
		CreateIfClaimed(context.Context, domain.BuildArtifact, string, string) (domain.BuildArtifact, error)
	})
	if !ok {
		return errors.New("artifact repository lacks claim-conditional publication")
	}
	_, createErr := fenced.CreateIfClaimed(ctx, domain.BuildArtifact{ID: collected.GeneratedID, BuildID: job.BuildID, StepID: persistedStepID, Name: declaration.Name, LogicalPath: collected.LogicalPath, ArtifactType: artifactType, StorageKey: collected.StorageKey, StorageProvider: s.provider, SizeBytes: collected.SizeBytes, ContentType: collected.ContentType, ChecksumSHA256: collected.ChecksumSHA256, TargetPlatform: declaration.Platform, CreatedAt: time.Now().UTC()}, executionJobID, capability.ClaimDigest)
	if errors.Is(createErr, repository.ErrArtifactConflict) {
		return nil
	}
	return createErr
}

func (s *WorkspaceHelperArtifactService) artifactDeclarationForJob(ctx context.Context, build domain.Build, job domain.ExecutionJob, logicalPath string) (domain.ArtifactDeclaration, error) {
	if build.PipelineConfigYAML == nil || strings.TrimSpace(*build.PipelineConfigYAML) == "" {
		return domain.ArtifactDeclaration{}, nil
	}
	steps, stepsErr := s.builds.GetStepsByBuildID(ctx, build.ID)
	if stepsErr != nil {
		return domain.ArtifactDeclaration{}, stepsErr
	}
	declarations, err := artifactDeclarationsForJob(build, job, steps)
	if err != nil {
		return domain.ArtifactDeclaration{}, err
	}
	return matchingArtifactDeclaration(declarations, logicalPath), nil
}

func artifactDeclarationsForJob(build domain.Build, job domain.ExecutionJob, steps []domain.BuildStep) ([]domain.ArtifactDeclaration, error) {
	if build.PipelineConfigYAML == nil || strings.TrimSpace(*build.PipelineConfigYAML) == "" {
		return nil, nil
	}
	workingDir := ""
	for _, buildStep := range steps {
		if buildStep.ID == job.StepID {
			workingDir = buildStep.WorkingDir
			break
		}
	}
	resolved, err := pipeline.LoadAndResolve([]byte(*build.PipelineConfigYAML))
	if err != nil {
		return nil, err
	}
	var declarations []domain.ArtifactDeclaration
	for _, step := range resolved.Steps {
		if step.NodeID != job.NodeID {
			continue
		}
		for _, declaration := range step.ArtifactDecls {
			declarationPath, pathErr := workspaceArtifactPath(workingDir, declaration.Path)
			if pathErr != nil {
				return nil, pathErr
			}
			declaration.Path = declarationPath
			declarations = append(declarations, declaration)
		}
	}
	return declarations, nil
}

func matchingArtifactDeclaration(declarations []domain.ArtifactDeclaration, logicalPath string) domain.ArtifactDeclaration {
	for _, declaration := range declarations {
		if artifact.MatchPathPattern(declaration.Path, logicalPath) {
			return declaration
		}
	}
	return domain.ArtifactDeclaration{}
}

func (s *WorkspaceHelperArtifactService) authorizeAndResolve(ctx context.Context, token, executionJobID, podUID string, buildSucceeded bool) (domain.Build, domain.ExecutionJob, bool, error) {
	if _, err := s.capabilities.Authorize(ctx, token, strings.TrimSpace(executionJobID), strings.TrimSpace(podUID), domain.WorkspaceHelperRoleArtifactCollect); err != nil {
		return domain.Build{}, domain.ExecutionJob{}, false, err
	}
	job, err := s.executionJobs.GetJobByID(ctx, strings.TrimSpace(executionJobID))
	if err != nil {
		return domain.Build{}, domain.ExecutionJob{}, false, err
	}
	build, err := s.builds.GetByID(ctx, job.BuildID)
	if err != nil {
		return domain.Build{}, domain.ExecutionJob{}, false, err
	}
	steps, err := s.builds.GetStepsByBuildID(ctx, build.ID)
	if err != nil {
		return domain.Build{}, domain.ExecutionJob{}, false, err
	}
	return build, job, artifactCollectionDue(steps, job, buildSucceeded), nil
}

func artifactCollectionDue(steps []domain.BuildStep, job domain.ExecutionJob, buildSucceeded bool) bool {
	if buildSucceeded {
		return true
	}
	for _, step := range steps {
		if step.ID == job.StepID || domain.IsTerminalStepStatus(step.Status) {
			continue
		}
		if step.StepIndex < job.StepIndex {
			return false
		}
	}
	return true
}

func artifactPlanForJob(build domain.Build, job domain.ExecutionJob, builds workspaceHelperCacheBuildRepository, ctx context.Context, buildSucceeded bool) (WorkspaceHelperArtifactPlan, error) {
	scopes, err := artifactScopesForJob(build, job, builds, ctx, buildSucceeded)
	if err != nil {
		return WorkspaceHelperArtifactPlan{}, err
	}
	return WorkspaceHelperArtifactPlan{Collect: len(scopes) > 0, Scopes: scopes}, nil
}

func artifactScopesForJob(build domain.Build, job domain.ExecutionJob, builds workspaceHelperCacheBuildRepository, ctx context.Context, buildSucceeded bool) ([]WorkspaceHelperArtifactScope, error) {
	steps, err := builds.GetStepsByBuildID(ctx, build.ID)
	if err != nil {
		return nil, err
	}
	return artifactScopesForSnapshot(build, job, steps, buildSucceeded)
}

func artifactScopesForSnapshot(build domain.Build, job domain.ExecutionJob, steps []domain.BuildStep, buildSucceeded bool) ([]WorkspaceHelperArtifactScope, error) {
	scopes, err := artifactScopesForSteps(build, steps)
	if err == nil && buildSucceeded {
		scopes = scopesForSuccessfulJob(scopes, job, steps)
	}
	return scopes, err
}

func scopesForSuccessfulJob(scopes []WorkspaceHelperArtifactScope, job domain.ExecutionJob, steps []domain.BuildStep) []WorkspaceHelperArtifactScope {
	filtered := make([]WorkspaceHelperArtifactScope, 0, len(scopes))
	for _, scope := range scopes {
		if scope.StepID == job.StepID {
			filtered = append(filtered, scope)
		}
	}
	for _, step := range steps {
		if step.ID != job.StepID && (step.StepIndex > job.StepIndex || !domain.IsTerminalStepStatus(step.Status)) {
			return filtered
		}
	}
	for _, scope := range scopes {
		if scope.StepID == "" {
			filtered = append(filtered, scope)
		}
	}
	return filtered
}

func artifactScopesForSteps(build domain.Build, steps []domain.BuildStep) ([]WorkspaceHelperArtifactScope, error) {
	scopes := make([]WorkspaceHelperArtifactScope, 0, len(steps)+1)
	for _, step := range steps {
		if len(step.ArtifactPaths) > 0 {
			patterns := make([]string, 0, len(step.ArtifactPaths))
			for _, artifactPath := range step.ArtifactPaths {
				workspacePath, pathErr := workspaceArtifactPath(step.WorkingDir, artifactPath)
				if pathErr != nil {
					return nil, fmt.Errorf("step %q artifact path: %w", step.ID, pathErr)
				}
				patterns = append(patterns, workspacePath)
			}
			scopes = append(scopes, WorkspaceHelperArtifactScope{StepID: step.ID, Patterns: patterns})
		}
	}
	if build.PipelineConfigYAML == nil || strings.TrimSpace(*build.PipelineConfigYAML) == "" {
		return scopes, nil
	}
	resolved, err := pipeline.LoadAndResolve([]byte(*build.PipelineConfigYAML))
	if err != nil {
		return nil, err
	}
	if len(resolved.Artifacts.Paths) > 0 {
		scopes = append(scopes, WorkspaceHelperArtifactScope{Patterns: append([]string(nil), resolved.Artifacts.Paths...)})
	}
	return scopes, nil
}

func workspaceArtifactPath(workingDir, artifactPath string) (string, error) {
	normalizedWorkingDir := strings.TrimSpace(workingDir)
	if normalizedWorkingDir == "" || normalizedWorkingDir == "." {
		normalizedWorkingDir = ""
	} else if err := workspace.New("", "").ValidateArtifactPath(normalizedWorkingDir); err != nil {
		return "", fmt.Errorf("invalid working directory %q: %w", workingDir, err)
	}
	if err := workspace.New("", "").ValidateArtifactPath(artifactPath); err != nil {
		return "", err
	}
	resolved := path.Clean(path.Join(normalizedWorkingDir, strings.ReplaceAll(strings.TrimSpace(artifactPath), "\\", "/")))
	if err := workspace.New("", "").ValidateArtifactPath(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func scopeMatchesArtifact(scopes []WorkspaceHelperArtifactScope, stepID, logicalPath string) bool {
	for _, scope := range scopes {
		if strings.TrimSpace(scope.StepID) != strings.TrimSpace(stepID) {
			continue
		}
		for _, pattern := range scope.Patterns {
			if artifact.MatchPathPattern(pattern, logicalPath) {
				return true
			}
		}
	}
	return false
}

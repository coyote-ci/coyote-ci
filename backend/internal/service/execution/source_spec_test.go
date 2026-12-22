package execution

import (
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func TestSourceSpecFromBuild_PreservesCompleteRepositoryIdentity(t *testing.T) {
	registeredRepositoryID := "repository-a"
	connectionID := "connection-a"
	providerRepositoryID := "100"
	repositoryURL := " https://github.com/acme/repository.git "
	ref := " main "
	build := domain.Build{
		ProjectID:              "project-a",
		Source:                 domain.NewSourceSpec(repositoryURL, ref, ""),
		RegisteredRepositoryID: &registeredRepositoryID,
		SCMConnectionID:        &connectionID,
		ProviderRepositoryID:   &providerRepositoryID,
	}

	spec := SourceSpecFromBuild(build)
	if !spec.HasSource || spec.ProjectID != build.ProjectID || spec.RepositoryURL != "https://github.com/acme/repository.git" || spec.Ref != "main" {
		t.Fatalf("unexpected source spec: %+v", spec)
	}
	if spec.RepositoryIdentity == nil || spec.RepositoryIdentity.RegisteredRepositoryID != "repository-a" || spec.RepositoryIdentity.SCMConnectionID != "connection-a" || spec.RepositoryIdentity.ProviderRepositoryID != "100" {
		t.Fatalf("expected persisted repository identity, got %+v", spec.RepositoryIdentity)
	}
}

func TestSourceSpecFromBuild_DoesNotTreatPartialRepositoryIdentityAsURLOnly(t *testing.T) {
	repositoryURL := "https://github.com/acme/repository.git"
	registeredRepositoryID := "repository-a"
	build := domain.Build{RepoURL: &repositoryURL, RegisteredRepositoryID: &registeredRepositoryID}

	spec := SourceSpecFromBuild(build)
	if !spec.HasSource || spec.RepositoryIdentity == nil || spec.RepositoryIdentity.Validate() == nil {
		t.Fatalf("expected incomplete registered source, got %+v", spec)
	}
}

func TestSourceSpecFromBuild_PreservesIdentityWithoutSourceSpec(t *testing.T) {
	repositoryURL := "https://github.com/acme/repository.git"
	ref := "main"
	registeredRepositoryID := "repository-a"
	connectionID := "connection-a"
	providerRepositoryID := "100"
	build := domain.Build{ProjectID: "project-a", RepoURL: &repositoryURL, Ref: &ref, RegisteredRepositoryID: &registeredRepositoryID, SCMConnectionID: &connectionID, ProviderRepositoryID: &providerRepositoryID}

	spec := SourceSpecFromBuild(build)
	if !spec.HasSource || spec.RepositoryIdentity == nil || spec.RepositoryIdentity.ProviderRepositoryID != "100" {
		t.Fatalf("expected legacy source fields and complete identity, got %+v", spec)
	}
}

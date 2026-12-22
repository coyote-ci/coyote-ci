package execution

import (
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type ResolvedBuildSourceSpec struct {
	ProjectID          string
	RepositoryURL      string
	Ref                string
	CommitSHA          string
	RepositoryIdentity *domain.RepositoryIdentitySnapshot
	HasSource          bool
}

func SourceSpecFromBuild(build domain.Build) ResolvedBuildSourceSpec {
	result := ResolvedBuildSourceSpec{ProjectID: build.ProjectID}
	if identity, required, _ := repository.ExecutionSCMIdentity(build); required {
		result.RepositoryIdentity = &identity
	}
	if build.Source != nil {
		result.RepositoryURL = strings.TrimSpace(build.Source.RepositoryURL)
		result.Ref = readOptionalString(build.Source.Ref)
		result.CommitSHA = readOptionalString(build.Source.CommitSHA)
	} else {
		result.RepositoryURL = readOptionalString(build.RepoURL)
		result.Ref = readOptionalString(build.Ref)
		result.CommitSHA = readOptionalString(build.CommitSHA)
	}
	result.HasSource = result.RepositoryURL != "" || result.RepositoryIdentity != nil
	return result
}

func readOptionalString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

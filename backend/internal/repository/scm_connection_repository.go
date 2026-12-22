package repository

import (
	"context"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

var ErrSCMConnectionNotFound = errors.New("scm connection not found")
var ErrSCMProjectAccessDenied = errors.New("SCM repository is unavailable to this project")
var ErrSCMBindingChanged = errors.New("job repository binding changed; retry the request")
var ErrSCMConnectionConflict = errors.New("scm connection conflict")
var ErrSCMGitHubAppRegistrationNotFound = errors.New("github app registration not found")
var ErrSCMGitHubAppRegistrationConflict = errors.New("github app registration conflict")
var ErrSCMGitHubAppInstallationConflict = errors.New("github app installation conflict")

type SCMProjectConnectionGrantRepository interface {
	ListProjectGrants(ctx context.Context, connectionID string) ([]domain.SCMProjectConnectionGrant, error)
	HasProjectGrant(ctx context.Context, projectID, connectionID string) (bool, error)
	GrantProjectAudited(ctx context.Context, grant domain.SCMProjectConnectionGrant) (domain.SCMProjectConnectionGrant, bool, error)
	RevokeProjectAudited(ctx context.Context, projectID, connectionID string, now time.Time) error
}

type SCMConnectionRepository interface {
	CreateGitHubAppRegistration(ctx context.Context, registration domain.GitHubAppRegistration) (domain.GitHubAppRegistration, error)
	ListGitHubAppRegistrations(ctx context.Context) ([]domain.GitHubAppRegistration, error)
	GetGitHubAppRegistrationByID(ctx context.Context, id string) (domain.GitHubAppRegistration, error)
	CreateGitHubAppInstallationConnection(ctx context.Context, detail domain.SCMConnectionDetail) (domain.SCMConnectionDetail, error)
	GetGitHubAppInstallationConnection(ctx context.Context, registrationID string, installationID string) (domain.SCMConnectionDetail, error)
	List(ctx context.Context) ([]domain.SCMConnectionDetail, error)
	GetByID(ctx context.Context, id string) (domain.SCMConnectionDetail, error)
	SetEnabled(ctx context.Context, id string, enabled bool, updatedAt time.Time) (domain.SCMConnectionDetail, error)
	UpdateHealth(ctx context.Context, id string, status domain.SCMConnectionHealthStatus, summary *string, checkedAt time.Time, updatedAt time.Time) (domain.SCMConnectionDetail, error)
}

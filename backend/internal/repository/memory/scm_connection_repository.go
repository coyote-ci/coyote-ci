package memory

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type SCMConnectionRepository struct {
	mu                         sync.RWMutex
	connections                map[string]domain.SCMConnection
	githubAppRegistrations     map[string]domain.GitHubAppRegistration
	githubAppInstallations     map[string]domain.GitHubAppInstallation
	registrationIndexByAppHost map[string]string
	installationIndex          map[string]string
	projectGrants              map[[2]string]domain.SCMProjectConnectionGrant
	grantIncarnations          map[[2]string]string
	grantAudit                 []domain.AuditEvent
	grantProjects              interface {
		GetByID(context.Context, string) (domain.Project, error)
	}
}

func NewSCMConnectionRepository() *SCMConnectionRepository {
	return &SCMConnectionRepository{
		connections:                map[string]domain.SCMConnection{},
		githubAppRegistrations:     map[string]domain.GitHubAppRegistration{},
		githubAppInstallations:     map[string]domain.GitHubAppInstallation{},
		registrationIndexByAppHost: map[string]string{},
		installationIndex:          map[string]string{},
		projectGrants:              map[[2]string]domain.SCMProjectConnectionGrant{},
		grantIncarnations:          map[[2]string]string{},
	}
}

func (r *SCMConnectionRepository) WithGrantProjects(projects interface {
	GetByID(context.Context, string) (domain.Project, error)
}) *SCMConnectionRepository {
	r.grantProjects = projects
	return r
}

func (r *SCMConnectionRepository) ListProjectGrants(ctx context.Context, connectionID string) ([]domain.SCMProjectConnectionGrant, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, found := r.connections[connectionID]; !found {
		return nil, repository.ErrSCMConnectionNotFound
	}
	grants := []domain.SCMProjectConnectionGrant{}
	for _, grant := range r.projectGrants {
		if grant.ConnectionID != connectionID {
			continue
		}
		if projectErr := r.checkGrantProject(ctx, grant.ProjectID); errors.Is(projectErr, repository.ErrProjectNotFound) {
			continue
		} else if projectErr != nil {
			return nil, projectErr
		}
		grants = append(grants, grant)
	}
	sort.Slice(grants, func(left, right int) bool { return grants[left].ProjectID < grants[right].ProjectID })
	return grants, nil
}

func (r *SCMConnectionRepository) HasProjectGrant(ctx context.Context, projectID, connectionID string) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, found := r.projectGrants[[2]string{projectID, connectionID}]; !found {
		return false, nil
	}
	err := r.checkGrantProject(ctx, projectID)
	if errors.Is(err, repository.ErrProjectNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (r *SCMConnectionRepository) ListProjectConnections(ctx context.Context, projectID string, limit int, offset int64) ([]domain.SCMConnection, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	items := make([]domain.SCMConnection, 0)
	if err := r.checkGrantProject(ctx, projectID); errors.Is(err, repository.ErrProjectNotFound) {
		return items, nil
	} else if err != nil {
		return nil, err
	}
	for key := range r.projectGrants {
		connection := r.connections[key[1]]
		if key[0] == projectID && connection.Enabled && connection.Provider == domain.SCMProviderGitHub {
			items = append(items, connection)
		}
	}
	sort.Slice(items, func(left, right int) bool { return items[left].ID < items[right].ID })
	start := min(int64(len(items)), offset)
	return items[start:min(int64(len(items)), start+int64(limit))], nil
}

func (r *SCMConnectionRepository) AuthorizeProjectConnection(ctx context.Context, projectID, connectionID, expected string) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.projectConnectionIncarnationLocked(ctx, projectID, connectionID, expected)
}

func (r *SCMConnectionRepository) projectConnectionIncarnationLocked(ctx context.Context, projectID, connectionID, expected string) (string, error) {
	incarnation := r.grantIncarnations[[2]string{projectID, connectionID}]
	if !r.connections[connectionID].Enabled || incarnation == "" || (expected != "" && expected != incarnation) {
		return "", repository.ErrSCMProjectAccessDenied
	}
	if err := r.checkGrantProject(ctx, projectID); errors.Is(err, repository.ErrProjectNotFound) {
		return "", repository.ErrSCMProjectAccessDenied
	} else if err != nil {
		return "", err
	}
	return incarnation, nil
}

func (r *SCMConnectionRepository) withSCMProjectAccess(ctx context.Context, projectID string, identity domain.RepositoryIdentitySnapshot, persist func() error) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if err := r.checkSCMProjectAccessLocked(ctx, projectID, identity); err != nil {
		return err
	}
	return persist()
}

func (r *SCMConnectionRepository) checkSCMProjectAccessLocked(ctx context.Context, projectID string, identity domain.RepositoryIdentitySnapshot) error {
	if identity.Validate() != nil || !r.connections[identity.SCMConnectionID].Enabled {
		return repository.ErrSCMProjectAccessDenied
	}
	if _, granted := r.projectGrants[[2]string{projectID, identity.SCMConnectionID}]; !granted {
		return repository.ErrSCMProjectAccessDenied
	}
	if err := r.checkGrantProject(ctx, projectID); errors.Is(err, repository.ErrProjectNotFound) {
		return repository.ErrSCMProjectAccessDenied
	} else if err != nil {
		return err
	}
	return nil
}

func (r *SCMConnectionRepository) GrantProjectAudited(ctx context.Context, grant domain.SCMProjectConnectionGrant) (domain.SCMProjectConnectionGrant, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkGrantParents(ctx, grant.ProjectID, grant.ConnectionID); err != nil {
		return domain.SCMProjectConnectionGrant{}, false, err
	}
	key := [2]string{grant.ProjectID, grant.ConnectionID}
	if current, found := r.projectGrants[key]; found {
		return current, false, nil
	}
	grant.CreatedAt = grant.CreatedAt.UTC()
	if err := r.recordGrantAudit(ctx, grant.ProjectID, grant.ConnectionID, domain.AuditSCMProjectConnectionGrant, grant.CreatedAt); err != nil {
		return domain.SCMProjectConnectionGrant{}, false, err
	}
	r.projectGrants[key] = grant
	r.grantIncarnations[key] = uuid.NewString()
	return grant, true, nil
}

func (r *SCMConnectionRepository) RevokeProjectAudited(ctx context.Context, projectID, connectionID string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkGrantParents(ctx, projectID, connectionID); err != nil {
		return err
	}
	key := [2]string{projectID, connectionID}
	if _, found := r.projectGrants[key]; !found {
		return nil
	}
	if err := r.recordGrantAudit(ctx, projectID, connectionID, domain.AuditSCMProjectConnectionRevoke, now); err != nil {
		return err
	}
	delete(r.projectGrants, key)
	delete(r.grantIncarnations, key)
	return nil
}

func (r *SCMConnectionRepository) checkGrantParents(ctx context.Context, projectID, connectionID string) error {
	if _, found := r.connections[connectionID]; !found {
		return repository.ErrSCMConnectionNotFound
	}
	return r.checkGrantProject(ctx, projectID)
}

func (r *SCMConnectionRepository) checkGrantProject(ctx context.Context, projectID string) error {
	if r.grantProjects == nil {
		return repository.ErrProjectNotFound
	}
	_, err := r.grantProjects.GetByID(ctx, projectID)
	return err
}

func (r *SCMConnectionRepository) recordGrantAudit(ctx context.Context, projectID, connectionID string, operation domain.AuditOperation, now time.Time) error {
	actor, found := domain.AuditActorFromContext(ctx)
	if !found {
		return domain.ErrInvalidAuditEvent
	}
	event := domain.NewAuditEvent(actor, domain.AuditTarget{Kind: domain.AuditTargetSCMProjectConnectionGrant, ID: connectionID}, operation, now)
	event.ProjectID = projectID
	if err := event.Validate(); err != nil {
		return err
	}
	r.grantAudit = append(r.grantAudit, event)
	return nil
}

func (r *SCMConnectionRepository) CreateGitHubAppRegistration(_ context.Context, registration domain.GitHubAppRegistration) (domain.GitHubAppRegistration, error) {
	registration = registration.Normalize()
	if err := registration.Validate(); err != nil {
		return domain.GitHubAppRegistration{}, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.githubAppRegistrations[registration.ID]; exists {
		return domain.GitHubAppRegistration{}, repository.ErrSCMGitHubAppRegistrationConflict
	}
	key := githubAppRegistrationIndexKey(registration.AppID, registration.APIBaseURL, registration.WebBaseURL)
	if _, exists := r.registrationIndexByAppHost[key]; exists {
		return domain.GitHubAppRegistration{}, repository.ErrSCMGitHubAppRegistrationConflict
	}
	r.githubAppRegistrations[registration.ID] = registration
	r.registrationIndexByAppHost[key] = registration.ID
	return registration, nil
}

func (r *SCMConnectionRepository) ListGitHubAppRegistrations(_ context.Context) ([]domain.GitHubAppRegistration, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	items := make([]domain.GitHubAppRegistration, 0, len(r.githubAppRegistrations))
	for _, registration := range r.githubAppRegistrations {
		items = append(items, registration)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].ID < items[j].ID
		}
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	return items, nil
}

func (r *SCMConnectionRepository) GetGitHubAppRegistrationByID(_ context.Context, id string) (domain.GitHubAppRegistration, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	registration, ok := r.githubAppRegistrations[id]
	if !ok {
		return domain.GitHubAppRegistration{}, repository.ErrSCMGitHubAppRegistrationNotFound
	}
	return registration, nil
}

func (r *SCMConnectionRepository) CreateGitHubAppInstallationConnection(_ context.Context, detail domain.SCMConnectionDetail) (domain.SCMConnectionDetail, error) {
	detail = detail.Normalize()
	if err := detail.Validate(); err != nil {
		return domain.SCMConnectionDetail{}, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.connections[detail.Connection.ID]; exists {
		return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionConflict
	}

	registration := *detail.GitHubAppRegistration
	storedRegistration, ok := r.githubAppRegistrations[registration.ID]
	if !ok {
		return domain.SCMConnectionDetail{}, repository.ErrSCMGitHubAppRegistrationNotFound
	}
	registration = storedRegistration

	installation := *detail.GitHubAppInstallation
	installationKey := installationIndexKey(registration.ID, installation.InstallationID)
	if _, exists := r.installationIndex[installationKey]; exists {
		return domain.SCMConnectionDetail{}, repository.ErrSCMGitHubAppInstallationConflict
	}

	connection := detail.Connection
	r.connections[connection.ID] = connection
	r.githubAppInstallations[connection.ID] = installation
	r.installationIndex[installationKey] = connection.ID

	return domain.SCMConnectionDetail{Connection: connection, GitHubAppRegistration: &registration, GitHubAppInstallation: &installation}, nil
}

func (r *SCMConnectionRepository) GetGitHubAppInstallationConnection(_ context.Context, registrationID string, installationID string) (domain.SCMConnectionDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	connectionID, ok := r.installationIndex[installationIndexKey(registrationID, installationID)]
	if !ok {
		return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionNotFound
	}
	return r.detailLocked(connectionID), nil
}

func (r *SCMConnectionRepository) List(_ context.Context) ([]domain.SCMConnectionDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	items := make([]domain.SCMConnectionDetail, 0, len(r.connections))
	for _, connection := range r.connections {
		items = append(items, r.detailLocked(connection.ID))
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Connection.CreatedAt.Equal(items[j].Connection.CreatedAt) {
			return items[i].Connection.ID < items[j].Connection.ID
		}
		return items[i].Connection.CreatedAt.After(items[j].Connection.CreatedAt)
	})
	return items, nil
}

func (r *SCMConnectionRepository) GetByID(_ context.Context, id string) (domain.SCMConnectionDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.connections[id]; !ok {
		return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionNotFound
	}
	return r.detailLocked(id), nil
}

func (r *SCMConnectionRepository) SetEnabled(_ context.Context, id string, enabled bool, updatedAt time.Time) (domain.SCMConnectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	connection, ok := r.connections[id]
	if !ok {
		return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionNotFound
	}
	connection.Enabled = enabled
	connection.UpdatedAt = updatedAt.UTC()
	r.connections[id] = connection
	return r.detailLocked(id), nil
}

func (r *SCMConnectionRepository) UpdateHealth(_ context.Context, id string, status domain.SCMConnectionHealthStatus, summary *string, checkedAt time.Time, updatedAt time.Time) (domain.SCMConnectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	connection, ok := r.connections[id]
	if !ok {
		return domain.SCMConnectionDetail{}, repository.ErrSCMConnectionNotFound
	}
	connection.HealthStatus = status
	connection.HealthSummary = summary
	checkedAtUTC := checkedAt.UTC()
	connection.LastHealthCheckedAt = &checkedAtUTC
	connection.UpdatedAt = updatedAt.UTC()
	r.connections[id] = connection
	return r.detailLocked(id), nil
}

func (r *SCMConnectionRepository) detailLocked(connectionID string) domain.SCMConnectionDetail {
	connection := r.connections[connectionID]
	installation, ok := r.githubAppInstallations[connectionID]
	if !ok {
		return domain.SCMConnectionDetail{Connection: connection}
	}
	registration := r.githubAppRegistrations[installation.AppRegistrationID]
	return domain.SCMConnectionDetail{Connection: connection, GitHubAppRegistration: &registration, GitHubAppInstallation: &installation}
}

func githubAppRegistrationIndexKey(appID string, apiBaseURL string, webBaseURL string) string {
	return appID + "|" + apiBaseURL + "|" + webBaseURL
}

func installationIndexKey(appRegistrationID string, installationID string) string {
	return appRegistrationID + "|" + installationID
}

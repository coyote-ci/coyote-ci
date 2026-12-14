package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var ErrDirectoryDisabled = errors.New("directory integration is disabled")
var ErrInvalidDirectoryMapping = errors.New("invalid directory mapping")

type DirectoryAdministrationStore interface {
	ListDirectoryMappings(context.Context, domain.DirectoryScope, string, int) ([]domain.DirectoryMapping, error)
	CreateMapping(context.Context, domain.DirectoryMapping, domain.AuditActor, time.Time) (domain.DirectoryMapping, error)
	ChangeMappingRole(context.Context, domain.DirectoryScope, string, int64, domain.ProjectMemberRole, domain.AuditActor, time.Time) (domain.DirectoryMapping, error)
	DeleteMapping(context.Context, domain.DirectoryScope, string, int64, domain.AuditActor, time.Time) error
	GetDirectoryStatus(context.Context, domain.DirectoryScope, []string, string, string, time.Duration) (domain.DirectoryStatus, error)
	DirectoryRoleProvenance(context.Context, domain.DirectoryScope, []string, string, string) (domain.ProjectMemberRole, error)
}

const DirectoryMappingPageSize = 100

type DirectoryAdministration struct {
	store   DirectoryAdministrationStore
	manual  *ProjectMembershipService
	scope   domain.DirectoryScope
	issuers []string
	stale   time.Duration
}

func NewDirectoryAdministration(manual *ProjectMembershipService, store DirectoryAdministrationStore, scope domain.DirectoryScope, issuers []string, stale time.Duration) *DirectoryAdministration {
	return &DirectoryAdministration{manual: manual, store: store, scope: scope, issuers: issuers, stale: stale}
}

func (service *DirectoryAdministration) Enabled() bool { return service.store != nil }

func (service *DirectoryAdministration) List(ctx context.Context, after string) ([]domain.DirectoryMapping, string, error) {
	if !service.Enabled() {
		return nil, "", nil
	}
	mappings, err := service.store.ListDirectoryMappings(ctx, service.scope, after, DirectoryMappingPageSize+1)
	if err != nil || len(mappings) <= DirectoryMappingPageSize {
		return mappings, "", err
	}
	return mappings[:DirectoryMappingPageSize], mappings[DirectoryMappingPageSize-1].ID, nil
}

func (service *DirectoryAdministration) Create(ctx context.Context, projectID, groupID string, role domain.ProjectMemberRole, actor domain.AuditActor) (domain.DirectoryMapping, error) {
	if !service.Enabled() {
		return domain.DirectoryMapping{}, ErrDirectoryDisabled
	}
	invalidGroupID := strings.IndexFunc(groupID, func(char rune) bool {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '_', char == '-':
			return false
		default:
			return true
		}
	}) >= 0
	if groupID == "" || len(groupID) > 256 || invalidGroupID || !domain.IsDirectoryProjectRole(role) {
		return domain.DirectoryMapping{}, ErrInvalidDirectoryMapping
	}
	return service.store.CreateMapping(ctx, domain.DirectoryMapping{DirectoryScope: service.scope, GroupID: groupID, ProjectID: projectID, Role: role}, actor, time.Now().UTC())
}

func (service *DirectoryAdministration) Update(ctx context.Context, id string, revision int64, role domain.ProjectMemberRole, actor domain.AuditActor) (domain.DirectoryMapping, error) {
	if !service.Enabled() {
		return domain.DirectoryMapping{}, ErrDirectoryDisabled
	}
	if revision <= 0 || !domain.IsDirectoryProjectRole(role) {
		return domain.DirectoryMapping{}, ErrInvalidDirectoryMapping
	}
	return service.store.ChangeMappingRole(ctx, service.scope, id, revision, role, actor, time.Now().UTC())
}

func (service *DirectoryAdministration) Delete(ctx context.Context, id string, revision int64, actor domain.AuditActor) error {
	if !service.Enabled() {
		return ErrDirectoryDisabled
	}
	if revision <= 0 {
		return ErrInvalidDirectoryMapping
	}
	return service.store.DeleteMapping(ctx, service.scope, id, revision, actor, time.Now().UTC())
}

func (service *DirectoryAdministration) Status(ctx context.Context, mappingID, principalID string) (domain.DirectoryStatus, error) {
	if !service.Enabled() {
		return domain.DirectoryStatus{State: "disabled"}, nil
	}
	return service.store.GetDirectoryStatus(ctx, service.scope, service.issuers, mappingID, principalID, service.stale)
}

func (service *DirectoryAdministration) Provenance(ctx context.Context, projectID, principalID string) (manual, directory domain.ProjectMemberRole, err error) {
	membership, lookupErr := service.manual.GetProjectMembership(ctx, projectID, principalID)
	if lookupErr != nil && !errors.Is(lookupErr, repository.ErrProjectMembershipNotFound) {
		return "", "", lookupErr
	}
	if service.Enabled() {
		directory, err = service.store.DirectoryRoleProvenance(ctx, service.scope, service.issuers, projectID, principalID)
	}
	return membership.Role, directory, err
}

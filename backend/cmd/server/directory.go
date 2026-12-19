package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/googledirectory"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type directoryProjectRoles struct {
	*service.ProjectMembershipService
	store   effectiveDirectoryStore
	scope   domain.DirectoryScope
	issuers []string
}

func (roles directoryProjectRoles) DirectoryProjectRoles(ctx context.Context, principalID string, generation int64, projectIDs []string) (map[string]domain.ProjectMemberRole, error) {
	return roles.store.EffectiveDirectoryRoles(ctx, roles.scope, roles.issuers, principalID, generation, projectIDs)
}

type effectiveDirectoryStore struct {
	*postgres.DirectoryRepository
	login *auth.OIDCLoginFlow
}

func (store effectiveDirectoryStore) registrationEffective(ctx context.Context, scope domain.DirectoryScope) bool {
	if store.login == nil {
		return false
	}
	snapshot, err := store.login.Snapshot(ctx)
	if err != nil {
		return false
	}
	registration, found := snapshot.Registration(scope.RegistrationID)
	_, tenant := registration.DirectoryRegistration()
	return found && registration.Kind() == auth.ProviderKindOIDC && tenant != "" && tenant == scope.TenantID
}

func (store effectiveDirectoryStore) EffectiveDirectoryRoles(ctx context.Context, scope domain.DirectoryScope, issuers []string, principalID string, generation int64, projectIDs []string) (map[string]domain.ProjectMemberRole, error) {
	if !store.registrationEffective(ctx, scope) {
		return nil, nil
	}
	return store.DirectoryRepository.EffectiveDirectoryRoles(ctx, scope, issuers, principalID, generation, projectIDs)
}

func (store effectiveDirectoryStore) DirectoryRoleProvenance(ctx context.Context, scope domain.DirectoryScope, issuers []string, projectID, principalID string) (domain.ProjectMemberRole, error) {
	if !store.registrationEffective(ctx, scope) {
		return "", nil
	}
	return store.DirectoryRepository.DirectoryRoleProvenance(ctx, scope, issuers, projectID, principalID)
}

func (store effectiveDirectoryStore) ClaimDirectoryAttempts(ctx context.Context, scope domain.DirectoryScope, issuers []string, limit int, lease time.Duration) ([]domain.DirectoryAttempt, error) {
	if !store.registrationEffective(ctx, scope) {
		return nil, nil
	}
	return store.DirectoryRepository.ClaimDirectoryAttempts(ctx, scope, issuers, limit, lease)
}

func configureDirectory(ctx context.Context, login *auth.OIDCLoginFlow, db *sql.DB) (*service.DirectoryReconciler, *postgres.DirectoryRepository, error) {
	settings, err := config.LoadDirectory()
	if err != nil || !settings.Enabled {
		return nil, nil, err
	}
	if login == nil {
		return nil, nil, errors.New("directory reconciliation requires OIDC mode with a tenant-pinned Google Workspace registration")
	}
	store := postgres.NewDirectoryRepository(db)
	pin, pinErr := store.PinnedGoogleRegistration(ctx, settings.RegistrationID)
	if pinErr != nil {
		if settings.RegistrationID == "" && errors.Is(pinErr, sql.ErrNoRows) {
			return nil, nil, errors.New("set COYOTE_DIRECTORY_REGISTRATION_ID to the pinned Google Workspace registration")
		}
		return nil, nil, errors.New("directory reconciliation requires a durable Google Workspace registration pin")
	}
	registration, registrationErr := auth.NewOIDCRegistration(auth.OIDCRegistrationConfig{ID: pin.RegistrationID, IssuerURL: pin.Issuer,
		GoogleHostedDomain: pin.HostedDomain, DirectoryTenantID: pin.DirectoryTenant})
	_, tenant := registration.DirectoryRegistration()
	if registrationErr != nil || tenant == "" {
		return nil, nil, errors.New("directory reconciliation requires OIDC mode with a tenant-pinned Google Workspace registration")
	}
	client, clientErr := googledirectory.DelegatedHTTPClient(ctx, settings.ServiceAccount, settings.DelegatedAdmin)
	if clientErr != nil {
		return nil, nil, clientErr
	}
	provider, providerErr := googledirectory.New(registration, client)
	if providerErr != nil {
		return nil, nil, providerErr
	}
	pinCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if pinErr := store.PinScope(pinCtx, provider.Scope()); pinErr != nil {
		if errors.Is(pinErr, postgres.ErrDirectoryScopeConflict) {
			return nil, nil, pinErr
		}
		return nil, nil, errors.New("could not pin directory registration; verify database schema 70 and availability")
	}
	return &service.DirectoryReconciler{Provider: provider, Store: effectiveDirectoryStore{DirectoryRepository: store, login: login}, Issuers: registration.DirectoryIssuers(),
		Refresh: settings.Refresh, Stale: settings.Stale, Expiry: settings.Expiry}, store, nil
}

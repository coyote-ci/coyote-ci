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
	store   *postgres.DirectoryRepository
	scope   domain.DirectoryScope
	issuers []string
	login   *auth.OIDCLoginFlow
}

func (roles directoryProjectRoles) DirectoryProjectRoles(ctx context.Context, principalID string, generation int64, projectIDs []string) (map[string]domain.ProjectMemberRole, error) {
	if roles.login != nil && roles.login.IsDynamic() {
		snapshot, err := roles.login.Snapshot(ctx)
		if err != nil {
			return nil, nil
		}
		registration, found := snapshot.Registration(roles.scope.RegistrationID)
		_, tenant := registration.DirectoryRegistration()
		if !found || registration.Kind() != auth.ProviderKindOIDC || tenant == "" || tenant != roles.scope.TenantID {
			return nil, nil
		}
	}
	return roles.store.EffectiveDirectoryRoles(ctx, roles.scope, roles.issuers, principalID, generation, projectIDs)
}

func configureDirectory(ctx context.Context, login *auth.OIDCLoginFlow, db *sql.DB) (*service.DirectoryReconciler, *postgres.DirectoryRepository, error) {
	settings, err := config.LoadDirectory()
	if err != nil || !settings.Enabled {
		return nil, nil, err
	}
	if login == nil {
		return nil, nil, errors.New("directory reconciliation requires OIDC mode with a tenant-pinned Google Workspace registration")
	}
	registration, found := login.Registration(settings.RegistrationID)
	store := postgres.NewDirectoryRepository(db)
	if login.IsDynamic() {
		pin, pinErr := store.PinnedGoogleRegistration(ctx, settings.RegistrationID)
		if pinErr == nil {
			registration, pinErr = auth.NewOIDCRegistration(auth.OIDCRegistrationConfig{ID: settings.RegistrationID, IssuerURL: pin.Issuer,
				GoogleHostedDomain: pin.HostedDomain, DirectoryTenantID: pin.DirectoryTenant})
		}
		found = pinErr == nil
	} else if settings.RegistrationID == "" {
		registration, found = login.LegacyRegistration()
	}
	_, tenant := registration.DirectoryRegistration()
	if !found || registration.Kind() != auth.ProviderKindOIDC || tenant == "" {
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
	return &service.DirectoryReconciler{Provider: provider, Store: store, Issuers: registration.DirectoryIssuers(),
		Refresh: settings.Refresh, Stale: settings.Stale, Expiry: settings.Expiry}, store, nil
}

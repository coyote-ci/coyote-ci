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
}

func (roles directoryProjectRoles) DirectoryProjectRoles(ctx context.Context, principalID string, generation int64, projectIDs []string) (map[string]domain.ProjectMemberRole, error) {
	return roles.store.EffectiveDirectoryRoles(ctx, roles.scope, roles.issuers, principalID, generation, projectIDs)
}

func oidcRegistrationConfig(cfg config.Config) auth.OIDCRegistrationConfig {
	return auth.OIDCRegistrationConfig{
		ID: cfg.OIDCRegistrationID, IssuerURL: cfg.OIDCIssuerURL,
		GoogleHostedDomain: cfg.OIDCGoogleHostedDomain, DirectoryTenantID: cfg.OIDCDirectoryTenantID,
	}
}

func configureDirectory(ctx context.Context, cfg config.Config, mode auth.Mode, db *sql.DB) (*service.DirectoryReconciler, *postgres.DirectoryRepository, error) {
	settings, err := config.LoadDirectory()
	if err != nil || !settings.Enabled {
		return nil, nil, err
	}
	registration, registrationErr := auth.NewOIDCRegistration(oidcRegistrationConfig(cfg))
	_, tenant := registration.DirectoryRegistration()
	if mode != auth.ModeOIDC || registrationErr != nil || tenant == "" {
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
	store := postgres.NewDirectoryRepository(db)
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

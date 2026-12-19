package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type catalogValues = service.ApplicationConfigurationValues[domain.AuthProviderCatalog]

func configureAuthProviderRuntime(ctx context.Context, cfg config.Config, mode auth.Mode, users *postgres.UserRepository,
	userService *service.UserService, attempts auth.OIDCLoginStore, store *postgres.AuthProviderCatalogRepository) (*auth.OIDCLoginFlow, bool, error) {
	if mode != auth.ModeOIDC {
		return nil, false, nil
	}
	recovery, err := config.LoadAuthProviderRecovery()
	if err != nil {
		return nil, false, err
	}
	if recovery == nil {
		flow, legacyErr := configureOIDCRuntime(ctx, cfg, mode, users, userService, attempts)
		return flow, false, legacyErr
	}
	if !strings.HasPrefix(cfg.PublicURL, "https://") {
		return nil, true, errors.New("dynamic authentication requires an HTTPS public origin")
	}
	policy, err := config.LoadApplicationConfigurationPolicy()
	if err != nil {
		return nil, true, err
	}
	outbound := auth.OIDCOutboundPolicy{ExtraOrigins: recovery.AllowedOrigins}
	build := func(values catalogValues, revision [32]byte) (*auth.OIDCLoginFlow, error) {
		configs, registrations, buildErr := auth.CatalogOIDCProviders(values.Settings, values.Credentials, cfg.PublicURL, outbound)
		if buildErr != nil {
			return nil, buildErr
		}
		return auth.NewCatalogOIDCLoginFlow(configs, registrations, revision, attempts, outbound), nil
	}
	catalog, err := service.NewAuthProviderCatalog(store, policy, config.LoadApplicationConfigurationKeyring, *recovery,
		func(values catalogValues) error {
			_, _, validationErr := auth.CatalogOIDCProviders(values.Settings, values.Credentials, cfg.PublicURL, outbound)
			return validationErr
		}, func(ctx context.Context, values catalogValues) error {
			flow, discoveryErr := build(values, [32]byte{})
			if discoveryErr != nil {
				return discoveryErr
			}
			return flow.ValidateDiscovery(ctx)
		}, func(settings domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
			return auth.CatalogOIDCPins(settings, cfg.PublicURL, outbound)
		})
	if err != nil {
		return nil, true, err
	}
	baseline, err := catalog.Recovery(ctx)
	if err != nil {
		return nil, true, err
	}
	defer clearCatalogCredentials(baseline)
	recoveryFlow, err := build(baseline, [32]byte{})
	if err != nil {
		return nil, true, err
	}
	registration, found := recoveryFlow.Registration(recovery.Provider.ID)
	if !found {
		return nil, true, domain.ErrApplicationConfigurationInvalid
	}
	if err := store.DesignateRecovery(ctx, recovery.Administrator, registration.Pin()); err != nil {
		return nil, true, errors.New("authentication recovery requires the designated active bound administrator and matching authority; verify schema 74")
	}
	flow := auth.NewDynamicOIDCLoginFlow(cfg.PublicURL, func(ctx context.Context) (*auth.OIDCLoginFlow, error) {
		values, revision, resolveErr := catalog.ResolveLogin(ctx)
		if resolveErr != nil {
			return nil, resolveErr
		}
		defer clearCatalogCredentials(values)
		return build(values, revision)
	})
	userService.WithCatalogOIDCAdmission(users, func(ctx context.Context, id string, approval domain.OIDCApproval, actor domain.AuditActor, now time.Time) error {
		snapshot, resolveErr := flow.Snapshot(ctx)
		if resolveErr != nil {
			return resolveErr
		}
		registration, found := snapshot.Registration(approval.RegistrationID)
		if !found || !registration.ValidateApproval(approval) {
			return service.ErrInvalidOIDCApproval
		}
		return store.SetCatalogApproval(ctx, catalog.RevisionPolicy(), snapshot.CatalogRevision(), id, approval, actor, now)
	}, func(ctx context.Context, evidence domain.AuthProviderAdmission, now time.Time) (domain.User, error) {
		return store.Admit(ctx, catalog.RevisionPolicy(), evidence, now)
	})
	return flow, true, nil
}

func clearCatalogCredentials(values catalogValues) {
	for _, credential := range values.Credentials {
		clear(credential)
	}
}

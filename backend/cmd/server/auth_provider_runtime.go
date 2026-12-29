package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
)

type catalogValues = service.ApplicationConfigurationValues[domain.AuthProviderCatalog]

type nativeAuthentication struct {
	descriptor          domain.LocalRecoveryDescriptorIdentity
	recovery            *service.LocalAuthRecovery
	disableOrdinaryOIDC bool
	login               *auth.OIDCLoginFlow
	providers           *service.AuthProviderAdministration
}

func managedNativeAuthResolver(db *sql.DB, policy domain.InstallationLifecyclePolicy, descriptor *domain.LocalRecoveryDescriptorIdentity) func(context.Context) service.NativeAuthLifecycle {
	lifecycle := postgres.NewInstallationLifecycleRepository(db, nil)
	recovery := postgres.NewLocalAuthRecoveryRepository(db)
	return func(ctx context.Context) service.NativeAuthLifecycle {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		record, err := lifecycle.Status(readCtx)
		state := domain.ResolveInstallationLifecycle(policy, record.Record(), err)
		if state == domain.InstallationRecovering && (descriptor == nil || recovery.ValidateDescriptor(readCtx, *descriptor) != nil) {
			state = domain.InstallationBlocked
		}
		return service.NativeAuthLifecycle{Policy: policy, State: state}
	}
}

func configureNativeAuthentication(ctx context.Context, cfg config.Config, db *sql.DB, users *postgres.UserRepository,
	userService *service.UserService, attempts *postgres.OIDCLoginRepository) (nativeAuthentication, error) {
	policy, err := config.LoadApplicationConfigurationPolicy()
	if err != nil {
		return nativeAuthentication{}, err
	}
	recoveryRepo := postgres.NewLocalAuthRecoveryRepository(db)
	descriptor, identity, err := acceptedRecoveryDescriptor(ctx, recoveryRepo)
	if err != nil {
		return nativeAuthentication{}, err
	}
	configured := nativeAuthentication{descriptor: identity, disableOrdinaryOIDC: !policy.AllowsApplication()}
	if policy.AllowsLocalRecovery() {
		configured.recovery = service.NewLocalAuthRecovery(recoveryRepo, descriptor, auth.VerifyRecoveryPassword)
	}
	if cleanupErr := cleanOIDCLoginRequests(ctx, attempts); cleanupErr != nil {
		return nativeAuthentication{}, errors.New("could not verify OIDC login request storage; verify database availability and migrations for this release")
	}
	configured.login, configured.providers = configureAuthProviderRuntime(cfg, policy, users, userService, attempts,
		postgres.NewAuthProviderCatalogRepository(db, users))
	return configured, nil
}

func acceptedRecoveryDescriptor(ctx context.Context, recoveryRepo *postgres.LocalAuthRecoveryRepository) (config.LocalAuthRecovery, domain.LocalRecoveryDescriptorIdentity, error) {
	descriptor, err := config.LoadMountedLocalAuthRecovery()
	if err != nil {
		return config.LocalAuthRecovery{}, domain.LocalRecoveryDescriptorIdentity{}, err
	}
	identity := domain.LocalRecoveryDescriptorIdentity{AdministratorID: descriptor.AdministratorID,
		Generation: descriptor.Generation, Fingerprint: descriptor.Fingerprint()}
	if validateErr := recoveryRepo.ValidateDescriptor(ctx, identity); validateErr != nil {
		return config.LocalAuthRecovery{}, domain.LocalRecoveryDescriptorIdentity{}, errors.New("local authentication recovery is not initialized or does not match the mounted descriptor; verify migrations for this release and the accepted descriptor generation")
	}
	return descriptor, identity, nil
}

func validateArmedNativeStartup(ctx context.Context, cfg config.Config, db *sql.DB) error {
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, _, descriptorErr := acceptedRecoveryDescriptor(readCtx, postgres.NewLocalAuthRecoveryRepository(db)); descriptorErr != nil {
		return descriptorErr
	}
	secret, err := cfg.SessionSecretValue()
	if err != nil {
		return fmt.Errorf("failed to resolve session secret: %w", err)
	}
	sessions, err := configureNativeSessions(cfg, secret)
	if err != nil {
		return err
	}
	if _, originErr := handler.NewLocalAuthRecoveryHandler(nil, sessions, cfg.PublicURL); originErr != nil {
		return errors.New("native authentication requires a canonical HTTPS public origin")
	}
	return nil
}

func configureNativeSessions(cfg config.Config, secret string) (*auth.CookieSessionManager, error) {
	sameSite, err := auth.ParseSameSite(cfg.SessionCookieSameSite)
	if err != nil {
		return nil, fmt.Errorf("invalid session cookie same-site setting: %w", err)
	}
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{
		Secret: secret, CookieName: cfg.SessionCookieName, Secure: true, SameSite: sameSite,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to configure sessions: %w", err)
	}
	return sessions, nil
}

func configureAuthProviderRuntime(cfg config.Config, policy config.ApplicationConfigurationPolicy, users *postgres.UserRepository,
	userService *service.UserService, attempts auth.OIDCLoginStore, store *postgres.AuthProviderCatalogRepository) (*auth.OIDCLoginFlow, *service.AuthProviderAdministration) {
	userService.WithRecoveryOIDCRegistrationPins(users.ListOIDCRegistrationPins)
	outbound := auth.OIDCOutboundPolicy{}
	build := func(values catalogValues, revision [32]byte) (*auth.OIDCLoginFlow, error) {
		configs, registrations, err := auth.CatalogOIDCProviders(values.Settings, values.Credentials, cfg.PublicURL, outbound)
		if err != nil {
			return nil, err
		}
		return auth.NewCatalogOIDCLoginFlow(configs, registrations, revision, attempts, outbound), nil
	}
	catalog := service.NewLocalAuthProviderCatalog(store, policy, config.LoadApplicationConfigurationKeyring,
		func(values catalogValues) error {
			_, err := build(values, [32]byte{})
			return err
		}, func(settings domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
			return auth.CatalogOIDCPins(settings, cfg.PublicURL, outbound)
		})
	return wireAuthProviderRuntime(cfg, users, userService, store, catalog, build)
}

func wireAuthProviderRuntime(cfg config.Config, users *postgres.UserRepository, userService *service.UserService,
	store *postgres.AuthProviderCatalogRepository, catalog *service.AuthProviderCatalog,
	build func(catalogValues, [32]byte) (*auth.OIDCLoginFlow, error)) (*auth.OIDCLoginFlow, *service.AuthProviderAdministration) {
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
	admin := service.NewAuthProviderAdministration(catalog, store, providerVerificationOAuth(build), os.Getenv("COYOTE_APPLICATION_CONFIG_MODE"), cfg.PublicURL)
	return flow, admin
}

func providerVerificationOAuth(build func(catalogValues, [32]byte) (*auth.OIDCLoginFlow, error)) service.AuthProviderVerificationOAuth {
	return service.AuthProviderVerificationOAuth{
		Discover: func(ctx context.Context, values catalogValues) (map[string][32]byte, error) {
			candidate, buildErr := build(values, [32]byte{})
			if buildErr != nil {
				return nil, buildErr
			}
			return candidate.DiscoverVerificationEndpoints(ctx)
		},
		Begin: func(ctx context.Context, values catalogValues, revision [32]byte, id uuid.UUID, providerID string) (domain.AuthProviderVerificationStart, error) {
			candidate, buildErr := build(values, revision)
			if buildErr != nil {
				return domain.AuthProviderVerificationStart{}, buildErr
			}
			return candidate.BeginVerification(ctx, id, providerID)
		},
		Complete: func(ctx context.Context, values catalogValues, attempt domain.AuthProviderVerificationAttempt, response url.Values) (string, string, error) {
			candidate, buildErr := build(values, attempt.Correlation.Revision)
			if buildErr != nil {
				return "", "", buildErr
			}
			identity, exchangeErr := candidate.CompleteVerification(ctx, attempt, response)
			if exchangeErr != nil || !identity.Admission.TenantVerified {
				return "", "", domain.ErrApplicationConfigurationInvalid
			}
			return identity.Issuer, identity.Subject, nil
		},
	}
}

func clearCatalogCredentials(values catalogValues) {
	for _, credential := range values.Credentials {
		clear(credential)
	}
}

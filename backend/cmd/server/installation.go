package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
)

var (
	errInstallationUsage      = errors.New("usage: server installation {status|commission --epoch N|adopt --epoch N|accept-recovery --epoch N|arm --epoch N --expect commissioned|initialized|recovering|issue-setup-code --epoch N [--replace]}")
	errInstallationPolicy     = errors.New("installation command requires the matching deployment mode and epoch")
	errInstallationDatabase   = errors.New("installation command requires available PostgreSQL with the installation lifecycle migration applied")
	errInstallationDescriptor = errors.New("commissioning and adoption require a mounted native recovery descriptor accepted by PostgreSQL")
)

func parseInstallationCommand(args []string, mode, configuredEpoch string) (domain.AuditOperation, int64, domain.InstallationLifecycleState, error) {
	if len(args) == 1 && args[0] == "status" {
		return "", 0, "", nil
	}
	if len(args) < 3 || args[1] != "--epoch" || (args[0] != "arm" && len(args) != 3) {
		return "", 0, "", errInstallationUsage
	}
	var operation domain.AuditOperation
	var requiredMode string
	var expected domain.InstallationLifecycleState
	switch args[0] {
	case "commission":
		operation, requiredMode = domain.AuditInstallationCommission, "deployment"
	case "adopt":
		operation, requiredMode = domain.AuditInstallationAdopt, "application"
	case "issue-setup-code":
		operation, requiredMode = domain.AuditInstallationSetupIssue, "application"
	case "accept-recovery":
		operation, requiredMode = domain.AuditInstallationAcceptRecovery, "recovery"
	case "arm":
		if len(args) != 5 || args[3] != "--expect" {
			return "", 0, "", errInstallationUsage
		}
		operation = domain.AuditInstallationArm
		expected = domain.InstallationLifecycleState(args[4])
		switch expected {
		case domain.InstallationCommissioned, domain.InstallationInitialized:
			requiredMode = "application"
		case domain.InstallationRecovering:
			requiredMode = "recovery"
		default:
			return "", 0, "", errInstallationUsage
		}
	default:
		return "", 0, "", errInstallationUsage
	}
	epoch, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil || epoch <= 0 || strconv.FormatInt(epoch, 10) != args[2] {
		return "", 0, "", errInstallationUsage
	}
	policy, err := config.ParseApplicationConfigurationPolicy(mode, configuredEpoch)
	if err != nil || mode != requiredMode || policy.Epoch() != epoch {
		return "", 0, "", errInstallationPolicy
	}
	return operation, epoch, expected, nil
}

func runInstallationCommand(ctx context.Context, args []string, output io.Writer) error {
	replace := len(args) == 4 && args[0] == "issue-setup-code" && args[3] == "--replace"
	if replace {
		args = args[:3]
	}
	operation, epoch, expected, err := parseInstallationCommand(args, os.Getenv("COYOTE_APPLICATION_CONFIG_MODE"), os.Getenv("COYOTE_APPLICATION_CONFIG_EPOCH"))
	if err != nil {
		return err
	}
	cfg := config.Load()
	if (operation == domain.AuditInstallationArm || operation == domain.AuditInstallationSetupIssue) && auth.ParseMode(cfg.AuthMode) != auth.ModeOIDC {
		return errInstallationPolicy
	}
	var identity domain.LocalRecoveryDescriptorIdentity
	if operation == domain.AuditInstallationArm || operation == domain.AuditInstallationCommission || operation == domain.AuditInstallationAdopt {
		descriptor, descriptorErr := config.LoadMountedLocalAuthRecovery()
		if descriptorErr != nil {
			return errInstallationDescriptor
		}
		identity = domain.LocalRecoveryDescriptorIdentity{AdministratorID: descriptor.AdministratorID,
			Generation: descriptor.Generation, Fingerprint: descriptor.Fingerprint()}
	}
	dsn, err := cfg.DatabaseURL()
	if err != nil {
		return errInstallationDatabase
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return errInstallationDatabase
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if operation == domain.AuditInstallationSetupIssue {
		policy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: epoch, Intent: domain.InstallationIntentNormal}
		setup := service.NewInstallationBootstrap(postgres.NewInstallationBootstrapRepository(db), policy)
		code, issueErr := setup.Issue(ctx, replace)
		if issueErr != nil {
			return issueErr
		}
		if _, writeErr := fmt.Fprintln(output, code); writeErr != nil {
			return errors.New("could not deliver setup code; rerun with --replace using protected output")
		}
		return nil
	}
	repo := postgres.NewInstallationLifecycleRepository(db, func(catalog domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
		return auth.CatalogOIDCPins(catalog, cfg.PublicURL, auth.OIDCOutboundPolicy{})
	})
	var state postgres.InstallationLifecycle
	if operation == "" {
		state, err = repo.Status(ctx)
	} else {
		requestID, idErr := uuid.NewRandom()
		if idErr != nil {
			return errors.New("could not generate an installation audit request ID")
		}
		actor := domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: requestID.String()}
		if operation == domain.AuditInstallationArm {
			state, err = repo.Arm(ctx, epoch, expected, identity, actor)
		} else {
			state, err = repo.Record(ctx, operation, epoch, identity, actor)
		}
	}
	switch {
	case errors.Is(err, domain.ErrLocalRecoveryState):
		return errInstallationDescriptor
	case errors.Is(err, postgres.ErrInstallationConflict), errors.Is(err, postgres.ErrInstallationNotFresh), errors.Is(err, postgres.ErrInstallationNotAdoptable):
		return err
	case err != nil:
		return errInstallationDatabase
	}
	return writeInstallationStatus(output, state)
}

func writeInstallationStatus(output io.Writer, state postgres.InstallationLifecycle) error {
	status := "unclassified"
	switch {
	case state.Intent == "recovery":
		status = "recovery_recorded"
	case state.CompletedAt != nil:
		status = "initialized"
	case state.Epoch > 0:
		status = "commissioned"
	}
	if _, err := fmt.Fprintf(output, "Installation: %s\n", status); err != nil {
		return err
	}
	if state.Epoch > 0 {
		if _, err := fmt.Fprintf(output, "Accepted epoch: %d\n", state.Epoch); err != nil {
			return err
		}
	}
	if state.CompletedAt != nil {
		if _, err := fmt.Fprintf(output, "Completed at: %s\n", state.CompletedAt.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	if state.ArmedEpoch != nil {
		_, err := fmt.Fprintf(output, "Accepted intent: %s\nEnforcement: armed (epoch %d)\n", state.Intent, *state.ArmedEpoch)
		return err
	}
	if state.Epoch > 0 {
		if _, err := fmt.Fprintf(output, "Accepted intent: %s\n", state.Intent); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(output, "Enforcement: unarmed. Lifecycle records do not control running replicas.")
	return err
}

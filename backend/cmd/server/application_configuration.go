package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
)

const applicationRotationPageSize = 64
const applicationRotationAttempts = 4
const applicationRotationTimeout = 30 * time.Minute

var (
	errApplicationRotationUsage     = errors.New("usage: server application-config rotate [--verify-only]")
	errApplicationRotationDatabase  = errors.New("application configuration rotation database unavailable")
	errApplicationRotationRequestID = errors.New("application configuration rotation incomplete: could not generate an audit request ID")
	errApplicationRotationList      = errors.New("application configuration rotation incomplete: could not list stored credentials")
	errApplicationRotationRead      = errors.New("application configuration rotation incomplete: could not read a stored credential")
	errApplicationRotationReadKey   = errors.New("application configuration rotation incomplete: a required read key is missing from the keyring")
	errApplicationRotationDecrypt   = errors.New("application configuration rotation incomplete: a stored credential envelope is malformed or failed authentication")
	errApplicationRotationEncrypt   = errors.New("application configuration rotation incomplete: could not encrypt a credential with the write key")
	errApplicationRotationWrite     = errors.New("application configuration rotation incomplete: could not commit a credential rewrite and its audit event")
	errApplicationRotationConflicts = errors.New("application configuration rotation incomplete: concurrent credential changes exhausted the retry limit")
	errApplicationRotationVerify    = errors.New("application configuration rotation incomplete: could not verify stored key IDs")
	errApplicationRotationCanceled  = errors.New("application configuration rotation incomplete: canceled")
	errApplicationRotationDeadline  = errors.New("application configuration rotation incomplete: deadline exceeded")
	errApplicationRotationRemaining = errors.New("application configuration rotation incomplete: live envelopes still use a non-write key")
	errApplicationRotationOutput    = errors.New("application configuration rotation status output unavailable")
)

type applicationRotationStore interface {
	ListNonWriteKey(context.Context, string, *postgres.ApplicationCredentialLocation, int) ([]postgres.ApplicationCredentialLocation, error)
	Get(context.Context, postgres.ApplicationCredentialLocation) (domain.StoredApplicationCredential, error)
	Reencrypt(context.Context, postgres.ApplicationCredentialLocation, uuid.UUID, domain.EncryptedApplicationCredential, time.Time) error
	HasNonWriteKey(context.Context, string) (bool, error)
}

func runApplicationConfigurationCommand(ctx context.Context, args []string, output io.Writer) error {
	if len(args) == 0 || len(args) > 2 || args[0] != "rotate" || (len(args) == 2 && args[1] != "--verify-only") {
		return errApplicationRotationUsage
	}
	ctx, cancel := context.WithTimeout(ctx, applicationRotationTimeout)
	defer cancel()
	ring, err := config.LoadApplicationConfigurationKeyring()
	if err != nil {
		return err
	}
	databaseURL, err := config.Load().DatabaseURL()
	if err != nil {
		return errApplicationRotationDatabase
	}
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return errApplicationRotationDatabase
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	connectCtx, stopConnect := context.WithTimeout(ctx, 30*time.Second)
	pingErr := db.PingContext(connectCtx)
	stopConnect()
	if pingErr != nil {
		return errApplicationRotationDatabase
	}
	return runApplicationCredentialRotation(ctx, postgres.NewApplicationCredentialRotationRepository(db), ring, len(args) == 2, output)
}

func runApplicationCredentialRotation(ctx context.Context, store applicationRotationStore, ring *secret.CredentialCipher, verifyOnly bool, output io.Writer) error {
	if !verifyOnly {
		requestID, err := uuid.NewRandom()
		if err != nil {
			return errApplicationRotationRequestID
		}
		if _, printErr := fmt.Fprintf(output, "application configuration rotation request_id=%s\n", requestID); printErr != nil {
			return errApplicationRotationOutput
		}
		ctx = domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: requestID.String()})
		if rotateErr := rotateApplicationCredentials(ctx, store, ring); rotateErr != nil {
			return rotateErr
		}
	}
	remaining, err := store.HasNonWriteKey(ctx, ring.WriteKeyID())
	if err != nil || ctx.Err() != nil {
		return applicationRotationFailure(ctx, errApplicationRotationVerify)
	}
	if remaining {
		return errApplicationRotationRemaining
	}
	if _, printErr := fmt.Fprintln(output, "application configuration key IDs verified"); printErr != nil {
		return errApplicationRotationOutput
	}
	return nil
}

func rotateApplicationCredentials(ctx context.Context, store applicationRotationStore, ring *secret.CredentialCipher) error {
	var after *postgres.ApplicationCredentialLocation
	for ctx.Err() == nil {
		locations, err := store.ListNonWriteKey(ctx, ring.WriteKeyID(), after, applicationRotationPageSize)
		if err != nil {
			return applicationRotationFailure(ctx, errApplicationRotationList)
		}
		if len(locations) == 0 {
			return nil
		}
		for _, location := range locations {
			if rotateErr := rotateApplicationCredential(ctx, store, ring, location); rotateErr != nil {
				return rotateErr
			}
		}
		after = &locations[len(locations)-1]
	}
	return applicationRotationFailure(ctx, errApplicationRotationList)
}

func rotateApplicationCredential(ctx context.Context, store applicationRotationStore, ring *secret.CredentialCipher, location postgres.ApplicationCredentialLocation) error {
	for attempt := 0; attempt < applicationRotationAttempts && ctx.Err() == nil; attempt++ {
		stored, err := store.Get(ctx, location)
		if errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
			return nil
		}
		if err != nil {
			return applicationRotationFailure(ctx, errApplicationRotationRead)
		}
		if stored.Envelope.KeyID == ring.WriteKeyID() {
			return nil
		}
		plaintext, err := ring.Decrypt(location.GroupID, location.Slot, stored.Envelope)
		if errors.Is(err, secret.ErrCredentialReadKeyUnavailable) {
			return errApplicationRotationReadKey
		}
		if err != nil {
			return errApplicationRotationDecrypt
		}
		envelope, err := ring.Encrypt(location.GroupID, location.Slot, plaintext)
		clear(plaintext)
		if err != nil {
			return errApplicationRotationEncrypt
		}
		writeErr := store.Reencrypt(ctx, location, stored.StorageGeneration, envelope, time.Now())
		if writeErr == nil {
			return nil
		}
		if !errors.Is(writeErr, domain.ErrApplicationConfigurationConflict) {
			return applicationRotationFailure(ctx, errApplicationRotationWrite)
		}
	}
	return applicationRotationFailure(ctx, errApplicationRotationConflicts)
}

func applicationRotationFailure(ctx context.Context, failure error) error {
	switch ctx.Err() {
	case context.Canceled:
		return errApplicationRotationCanceled
	case context.DeadlineExceeded:
		return errApplicationRotationDeadline
	default:
		return failure
	}
}

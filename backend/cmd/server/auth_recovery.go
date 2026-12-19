package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"golang.org/x/term"
)

var (
	errAuthRecoveryUsage            = errors.New("usage: server auth-recovery {hash --output <new-file>|initialize [--upgrade]|apply-generation}")
	errAuthRecoveryTerminal         = errors.New("recovery password input requires a working interactive terminal")
	errAuthRecoveryInput            = errors.New("invalid or interrupted recovery password input")
	errAuthRecoveryMismatch         = errors.New("recovery passwords do not match")
	errAuthRecoveryOutput           = errors.New("could not save recovery password hash to a new protected file")
	errAuthRecoveryIncompleteOutput = errors.New("recovery password hash output may be incomplete; do not use it, and retry with a new output path")
	errAuthRecoveryDatabase         = errors.New("local authentication recovery requires an available, migrated PostgreSQL database")
)

func dispatchAuthRecoveryCommand(ctx context.Context, args []string, promptPassword func() ([]byte, error)) error {
	if len(args) > 0 && args[0] == "hash" {
		return runAuthRecoveryCommand(args, promptPassword)
	}
	initialize := len(args) == 1 && args[0] == "initialize"
	upgrade := len(args) == 2 && args[0] == "initialize" && args[1] == "--upgrade"
	apply := len(args) == 1 && args[0] == "apply-generation"
	if !initialize && !upgrade && !apply {
		return errAuthRecoveryUsage
	}
	descriptor, err := config.LoadMountedLocalAuthRecovery()
	if err != nil {
		return err
	}
	dsn, err := config.Load().DatabaseURL()
	if err != nil {
		return errAuthRecoveryDatabase
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return errAuthRecoveryDatabase
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	identity := domain.LocalRecoveryDescriptorIdentity{
		AdministratorID: descriptor.AdministratorID, Generation: descriptor.Generation, Fingerprint: descriptor.Fingerprint(),
	}
	requestID, err := uuid.NewRandom()
	if err != nil {
		return errAuthRecoveryDatabase
	}
	actor := domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: requestID.String()}
	repo := postgres.NewLocalAuthRecoveryRepository(db)
	if apply {
		err = repo.ApplyGeneration(ctx, identity, actor)
	} else {
		err = repo.Initialize(ctx, identity, upgrade, actor)
	}
	if err == nil || errors.Is(err, domain.ErrLocalRecoveryState) || errors.Is(err, domain.ErrLocalRecoveryNotInitialized) {
		return err
	}
	return errAuthRecoveryDatabase
}

func runAuthRecoveryCommand(args []string, promptPassword func() ([]byte, error)) error {
	if len(args) != 3 || args[0] != "hash" || args[1] != "--output" || args[2] == "" || strings.HasPrefix(args[2], "-") {
		return errAuthRecoveryUsage
	}
	password, err := promptPassword()
	defer clear(password)
	if err != nil {
		return err
	}
	hash, err := auth.HashRecoveryPassword(password)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(args[2], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errAuthRecoveryOutput
	}
	return writeAuthRecoveryHash(file, hash)
}

func writeAuthRecoveryHash(file interface {
	io.WriteCloser
	Truncate(int64) error
}, hash string) error {
	written, writeErr := io.WriteString(file, hash+"\n")
	writeFailed := writeErr != nil || written != len(hash)+1
	if writeFailed {
		_ = file.Truncate(0)
	}
	closeErr := file.Close()
	if writeFailed || closeErr != nil {
		return errAuthRecoveryIncompleteOutput
	}
	return nil
}

func promptAuthRecoveryPassword(input *os.File, prompts io.Writer) ([]byte, error) {
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(interrupts)
	fd := int(input.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, errAuthRecoveryTerminal
	}
	finished := make(chan struct{})
	restored := make(chan error)
	go func() {
		var interrupted os.Signal
		select {
		case interrupted = <-interrupts:
		case <-finished:
		}
		restoreErr := term.Restore(fd, state)
		if terminated, ok := interrupted.(syscall.Signal); ok {
			os.Exit(128 + int(terminated))
		}
		restored <- restoreErr
	}()
	password, promptErr := confirmAuthRecoveryPassword(func(prompt string) ([]byte, error) {
		if _, printErr := io.WriteString(prompts, prompt); printErr != nil {
			return nil, errAuthRecoveryTerminal
		}
		line, readErr := readAuthRecoveryPasswordLine(input)
		if _, printErr := io.WriteString(prompts, "\r\n"); printErr != nil {
			clear(line)
			return nil, errAuthRecoveryTerminal
		}
		return line, readErr
	})
	close(finished)
	if restoreErr := <-restored; restoreErr != nil {
		clear(password)
		return nil, errAuthRecoveryTerminal
	}
	return password, promptErr
}

func confirmAuthRecoveryPassword(readPassword func(string) ([]byte, error)) ([]byte, error) {
	password, err := readPassword("Recovery password: ")
	if err != nil {
		clear(password)
		return nil, err
	}
	confirmation, err := readPassword("Confirm recovery password: ")
	defer clear(confirmation)
	if err != nil {
		clear(password)
		return nil, err
	}
	if subtle.ConstantTimeCompare(password, confirmation) != 1 {
		clear(password)
		return nil, errAuthRecoveryMismatch
	}
	return password, nil
}

func readAuthRecoveryPasswordLine(reader io.Reader) ([]byte, error) {
	password := make([]byte, 0, auth.MaxRecoveryPasswordBytes)
	var input [1]byte
	defer clear(input[:])
	invalid := false
readLine:
	for {
		if _, readErr := io.ReadFull(reader, input[:]); readErr != nil {
			break
		}
		switch input[0] {
		case '\r', '\n':
			if !invalid {
				return password, nil
			}
			break readLine
		case 3, 4:
			break readLine
		case '\b', 127:
			if len(password) > 0 {
				_, size := utf8.DecodeLastRune(password)
				clear(password[len(password)-size:])
				password = password[:len(password)-size]
			}
		default:
			if input[0] < ' ' || len(password) == cap(password) {
				invalid = true
			} else if !invalid {
				password = append(password, input[0])
			}
		}
	}
	clear(password)
	return nil, errAuthRecoveryInput
}

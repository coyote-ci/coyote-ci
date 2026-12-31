package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/google/uuid"
)

const evidenceTokenRoot = "/var/run/secrets/coyote/execution"
const evidenceObserverDrain = 20 * time.Second

func runExecutionEvidenceCommand(ctx context.Context, action string) error {
	switch action {
	case "install":
		return installEvidenceLauncher("/app/execution-launcher", executionprotocol.LauncherPath)
	case "observe":
		endpoint := os.Getenv("COYOTE_EXECUTION_EVIDENCE_ORIGIN")
		var trust []byte
		if path := os.Getenv("COYOTE_EXECUTION_EVIDENCE_CA_FILE"); path != "" {
			var err error
			trust, err = os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("load execution evidence CA: %w", err)
			}
			if len(trust) == 0 {
				return errors.New("configured execution evidence CA is empty")
			}
		}
		client, err := executionprotocol.NewClient(endpoint, trust)
		if err != nil {
			return err
		}
		return runExecutionObserver(ctx, executionprotocol.SocketPath, &executionObserver{
			client: client, jobID: os.Getenv(workspaceHelperExecutionJobID), podUID: os.Getenv(workspaceHelperPodUID),
			readToken: func(role domain.WorkspaceHelperRole) (string, error) {
				token, readErr := os.ReadFile(filepath.Join(evidenceTokenRoot, string(role), "token"))
				return strings.TrimSpace(string(token)), readErr
			},
		})
	default:
		return errors.New("unknown execution evidence helper command")
	}
}

func installEvidenceLauncher(source, destination string) error {
	file, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	staging, err := os.CreateTemp(filepath.Dir(destination), ".launcher-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(staging.Name()) }()
	_, copyErr := io.Copy(staging, file)
	modeErr := staging.Chmod(0555)
	closeErr := staging.Close()
	if err = errors.Join(copyErr, modeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(staging.Name(), destination)
}

type executionObserverClient interface {
	Exchange(context.Context, string, executionprotocol.ExchangeRequest) (string, error)
	Launch(context.Context, string, executionprotocol.LaunchRequest) (domain.ExecutionLaunchGrant, error)
	Observe(context.Context, string, domain.ExecutionEvidenceFact) error
}

type executionObserver struct {
	client    executionObserverClient
	jobID     string
	podUID    string
	readToken func(domain.WorkspaceHelperRole) (string, error)
}

func runExecutionObserver(ctx context.Context, path string, observer *executionObserver) error {
	if uuid.Validate(observer.jobID) != nil || observer.podUID == "" {
		return errors.New("execution observer requires execution job and Pod identity")
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	if err = os.Chmod(path, 0666); err != nil {
		return err
	}
	// Bound startup in case the launcher exits before connecting.
	if err = listener.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		return err
	}
	connection, err := listener.AcceptUnix()
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	if err = listener.Close(); err != nil {
		return err
	}
	return observer.serve(ctx, connection, uuid.NewString(), evidenceObserverDrain)
}

func (observer *executionObserver) serve(ctx context.Context, connection net.Conn, requestID string, drainLimit time.Duration) error {
	handoff, cancelHandoff := context.WithTimeout(ctx, executionprotocol.DeliveryLimit)
	defer cancelHandoff()
	launch := executionprotocol.LaunchRequest{RequestID: requestID}
	var launchCapability, observationCapability string
	if err := observer.deliver(handoff, domain.WorkspaceHelperRoleEvidenceLaunch, false, &launchCapability, func(attempt context.Context, token string) error {
		_, err := observer.client.Launch(attempt, token, launch)
		return err
	}); err != nil {
		return fmt.Errorf("execution launch was not acknowledged: %w", err)
	}
	if err := observer.deliver(handoff, domain.WorkspaceHelperRoleEvidenceObserve, false, &observationCapability, nil); err != nil {
		return fmt.Errorf("execution observation could not be authorized before handoff: %w", err)
	}
	if err := handoff.Err(); err != nil {
		return err
	}
	deadline, _ := handoff.Deadline()
	if err := connection.SetWriteDeadline(deadline); err != nil {
		return err
	}
	if _, err := connection.Write([]byte{executionprotocol.LocalGrant}); err != nil {
		return fmt.Errorf("execution grant committed but launcher handoff failed: %w", err)
	}
	cancelHandoff()
	if err := connection.SetWriteDeadline(time.Time{}); err != nil {
		return err
	}
	observations, cancelObservations := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelObservations()
	stopDrain := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(drainLimit)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancelObservations()
			_ = connection.Close()
		case <-observations.Done():
		}
	})
	defer stopDrain()
	decoder := json.NewDecoder(io.LimitReader(connection, executionprotocol.MaxLocalFacts*executionprotocol.MaxPayload+1))
	decoder.DisallowUnknownFields()
	started, terminal, failed := false, false, false
	for {
		var fact domain.ExecutionEvidenceFact
		err := decoder.Decode(&fact)
		if errors.Is(err, io.EOF) {
			if !terminal && !failed {
				return errors.New("launcher disconnected without an authoritative command result")
			}
			_, err = connection.Write([]byte{executionprotocol.LocalAck})
			return err
		}
		if err != nil {
			return err
		}
		switch {
		case !fact.Valid() || failed:
			return errors.New("invalid launcher observation")
		case !started && fact.Kind == domain.EvidenceCommandStarted:
			started = true
		case started && !terminal && fact.IsCommandTerminal():
			terminal = true
		case fact.Kind == domain.EvidenceSupervisorFailed && ((!started && fact.Phase == domain.EvidenceBeforeCommand) ||
			(started && !terminal && fact.Phase == domain.EvidenceDuringCommand) || (terminal && fact.Phase == domain.EvidenceAfterCommand)):
			failed = true
		default:
			return errors.New("unexpected launcher observation order")
		}
		if err = observer.deliver(observations, domain.WorkspaceHelperRoleEvidenceObserve, true, &observationCapability, func(attempt context.Context, token string) error {
			return observer.client.Observe(attempt, token, fact)
		}); err != nil {
			return fmt.Errorf("execution observation was not acknowledged: %w", err)
		}
	}
}

func (observer *executionObserver) deliver(parent context.Context, role domain.WorkspaceHelperRole, renewObservation bool, capability *string, send func(context.Context, string) error) error {
	ctx, cancel := context.WithTimeout(parent, executionprotocol.DeliveryLimit)
	defer cancel()
	for attempt := 0; ; attempt++ {
		var err error
		if *capability == "" {
			projected, readErr := observer.readToken(role)
			if readErr != nil {
				return readErr
			}
			var exchanged string
			exchanged, err = observer.client.Exchange(ctx, projected, executionprotocol.ExchangeRequest{ExecutionJobID: observer.jobID, PodUID: observer.podUID, Role: role, RenewObservation: renewObservation})
			if err == nil {
				*capability = exchanged
			}
		}
		if err == nil && send != nil {
			err = send(ctx, *capability)
		}
		if err == nil {
			return nil
		}
		var status *executionprotocol.StatusError
		var network *net.OpError
		switch {
		case errors.As(err, &status):
			expired := *capability != "" && role == domain.WorkspaceHelperRoleEvidenceObserve && status.Status == http.StatusUnauthorized && status.Code == executionprotocol.CapabilityExpiredCode
			if expired || (status.Status == http.StatusTooEarly && status.Code == "execution_claim_transition") {
				*capability = ""
			}
			if !expired && status.Status != http.StatusTooEarly && status.Status != http.StatusTooManyRequests && status.Status != http.StatusBadGateway &&
				status.Status != http.StatusServiceUnavailable && status.Status != http.StatusGatewayTimeout {
				return err
			}
		case errors.As(err, &network), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, context.DeadlineExceeded):
		default:
			return err
		}
		if attempt >= 5 {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(100 * time.Millisecond << attempt):
		}
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"golang.org/x/sys/unix"
)

const handoffLimit = 45 * time.Second
const localWriteLimit = 5 * time.Second
const localAckLimit = executionprotocol.MaxLocalFacts*executionprotocol.DeliveryLimit + localWriteLimit

func main() {
	result, err := launch(os.Args[1:], executionprotocol.SocketPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(result)
}

func launch(args []string, socketPath string) (int, error) {
	if len(args) < 2 || args[1] == "" {
		return 125, errors.New("execution launcher needs a timeout in seconds and a command")
	}
	seconds, err := strconv.ParseInt(args[0], 10, 32)
	if err != nil || seconds < 0 {
		return 125, errors.New("invalid execution launcher timeout")
	}
	if err = isolateLauncher(); err != nil {
		return 125, err
	}
	termination := []os.Signal{unix.SIGTERM, unix.SIGINT, unix.SIGHUP, unix.SIGQUIT, unix.SIGUSR1, unix.SIGUSR2}
	notices := make(chan os.Signal, 16)
	signal.Notify(notices, append(termination, unix.SIGCHLD)...)
	defer signal.Stop(notices)
	ctx, stop := signal.NotifyContext(context.Background(), termination...)
	defer stop()
	connection, err := awaitGrant(ctx, socketPath)
	if err != nil {
		return 125, err
	}
	defer func() { _ = connection.Close() }()
	if ctx.Err() != nil {
		return 125, ctx.Err()
	}
	stop()
	facts := make(chan domain.ExecutionEvidenceFact, executionprotocol.MaxLocalFacts)
	reported := make(chan error, 1)
	go func() { reported <- reportLocalFacts(connection, facts) }()
	result, superviseErr := supervise(args[1:], time.Duration(seconds)*time.Second, notices, func(fact domain.ExecutionEvidenceFact) error {
		select {
		case facts <- fact:
			return nil
		default:
			return errors.New("too many execution observations")
		}
	})
	close(facts)
	return result, errors.Join(superviseErr, <-reported)
}

func reportLocalFacts(connection *net.UnixConn, facts <-chan domain.ExecutionEvidenceFact) error {
	encoder := json.NewEncoder(connection)
	for fact := range facts {
		if err := connection.SetWriteDeadline(time.Now().Add(localWriteLimit)); err != nil {
			return err
		}
		if err := encoder.Encode(fact); err != nil {
			return err
		}
	}
	if err := connection.CloseWrite(); err != nil {
		return err
	}
	if err := connection.SetReadDeadline(time.Now().Add(localAckLimit)); err != nil {
		return err
	}
	return readLocalByte(connection, executionprotocol.LocalAck)
}

func awaitGrant(parent context.Context, path string) (*net.UnixConn, error) {
	ctx, cancel := context.WithTimeout(parent, handoffLimit)
	defer cancel()
	dialer := net.Dialer{}
	for {
		dialed, err := dialer.DialContext(ctx, "unix", path)
		if err == nil {
			connection, ok := dialed.(*net.UnixConn)
			if !ok {
				_ = dialed.Close()
				return nil, errors.New("execution observer connection is not a Unix socket")
			}
			deadline, _ := ctx.Deadline()
			if readErr := connection.SetReadDeadline(deadline); readErr != nil {
				_ = connection.Close()
				return nil, readErr
			}
			stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
			readErr := readLocalByte(connection, executionprotocol.LocalGrant)
			stop()
			if readErr != nil {
				_ = connection.Close()
				return nil, fmt.Errorf("execution launcher handoff failed: %w", readErr)
			}
			return connection, nil
		}
		if !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ECONNREFUSED) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for execution observer: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func readLocalByte(reader io.Reader, expected byte) error {
	var marker [1]byte
	if _, err := io.ReadFull(reader, marker[:]); err != nil {
		return err
	}
	if marker[0] != expected {
		return errors.New("unexpected execution observer response")
	}
	return nil
}

func supervise(args []string, timeout time.Duration, notices <-chan os.Signal, report func(domain.ExecutionEvidenceFact) error) (int, error) {
	if os.Getpid() != 1 {
		return 125, errors.New("refusing to supervise outside a private PID namespace")
	}
	command := exec.Command(args[0], args[1:]...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	if err := command.Start(); err != nil {
		return 125, errors.Join(err, report(domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: domain.EvidenceBeforeCommand, ObservedAt: time.Now().UTC()}))
	}
	defer func() { _ = command.Process.Release() }()
	startErr := report(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: time.Now().UTC()})
	status, enforced, err := waitCommand(command.Process, notices, deadline)
	if err != nil {
		failureErr := report(domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: domain.EvidenceDuringCommand, ObservedAt: time.Now().UTC()})
		return 125, errors.Join(startErr, err, failureErr, quiesce())
	}
	fact, result := commandResult(status, enforced, time.Now().UTC())
	resultErr := report(fact)
	if reapErr := quiesce(); reapErr != nil {
		failureErr := report(domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: domain.EvidenceAfterCommand, ObservedAt: time.Now().UTC()})
		return 125, errors.Join(startErr, resultErr, reapErr, failureErr)
	}
	readyErr := report(domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: time.Now().UTC()})
	return result, errors.Join(startErr, resultErr, readyErr)
}

func waitCommand(process *os.Process, notices <-chan os.Signal, deadline <-chan time.Time) (unix.WaitStatus, bool, error) {
	return waitForCommand(process.Pid, notices, deadline, process.Kill, unix.Kill, unix.Wait4)
}

func waitForCommand(commandPID int, notices <-chan os.Signal, deadline <-chan time.Time, killLeader func() error, signalGroup func(int, unix.Signal) error, reap func(int, *unix.WaitStatus, int, *unix.Rusage) (int, error)) (unix.WaitStatus, bool, error) {
	enforced := false
	for {
		var status unix.WaitStatus
		pid, err := reap(-1, &status, unix.WNOHANG, nil)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return 0, false, fmt.Errorf("wait for command: %w", err)
		}
		if pid == commandPID {
			return status, enforced, nil
		}
		if pid > 0 || err != nil {
			continue
		}
		select {
		case notice := <-notices:
			if sig, ok := notice.(unix.Signal); ok && sig != unix.SIGCHLD {
				if signalErr := signalGroup(-commandPID, sig); signalErr != nil && !errors.Is(signalErr, unix.ESRCH) {
					return 0, false, fmt.Errorf("forward %s to command group: %w", sig, signalErr)
				}
			}
		case <-deadline:
			killErr := killLeader()
			if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) && !errors.Is(killErr, unix.ESRCH) {
				return 0, false, fmt.Errorf("enforce command timeout: %w", killErr)
			}
			enforced = killErr == nil
			if groupErr := signalGroup(-commandPID, unix.SIGKILL); groupErr != nil && !errors.Is(groupErr, unix.ESRCH) {
				return 0, false, fmt.Errorf("enforce command group timeout: %w", groupErr)
			}
			deadline = nil
		}
	}
}

func commandResult(status unix.WaitStatus, enforced bool, now time.Time) (domain.ExecutionEvidenceFact, int) {
	if status.Exited() {
		exitCode := status.ExitStatus()
		return domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &exitCode, ObservedAt: now}, exitCode
	}
	kind, result := domain.EvidenceCommandSignaled, 128+int(status.Signal())
	if enforced && status.Signal() == unix.SIGKILL {
		kind, result = domain.EvidenceCommandTimedOut, 124
	}
	return domain.ExecutionEvidenceFact{Kind: kind, Signal: int(status.Signal()), ObservedAt: now}, result
}

func quiesce() error {
	deadline := time.Now().Add(time.Second)
	for {
		if err := unix.Kill(-1, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("stop command descendants: %w", err)
		}
		pid, err := unix.Wait4(-1, nil, unix.WNOHANG, nil)
		if errors.Is(err, unix.ECHILD) {
			return nil
		}
		if err != nil && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("reap command descendants: %w", err)
		}
		if time.Now().After(deadline) {
			return errors.New("command descendants did not quiesce before launcher exit")
		}
		if pid == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"golang.org/x/sys/unix"
)

func TestSupervisedCommandFacts(t *testing.T) {
	if os.Getpid() != 1 {
		t.Skip("requires its own Linux PID namespace")
	}
	notices := make(chan os.Signal, 16)
	signal.Notify(notices, unix.SIGTERM, unix.SIGCHLD)
	defer signal.Stop(notices)
	for _, scenario := range []struct {
		name    string
		args    []string
		timeout time.Duration
		cancel  bool
		kind    domain.ExecutionEvidenceKind
		status  int
		signal  int
	}{
		{name: "ordinary success", args: []string{"/bin/sh", "-c", "exit 0"}, kind: domain.EvidenceCommandExited},
		{name: "literal 124", args: []string{"/bin/sh", "-c", "exit 124"}, kind: domain.EvidenceCommandExited, status: 124},
		{name: "literal 127", args: []string{"/bin/sh", "-c", "exit 127"}, kind: domain.EvidenceCommandExited, status: 127},
		{name: "missing executable", args: []string{"/no-command"}, kind: domain.EvidenceSupervisorFailed, status: 125},
		{name: "non-executable target", args: []string{"/etc/passwd"}, kind: domain.EvidenceSupervisorFailed, status: 125},
		{name: "not PID 1, default TERM applies", args: []string{"/bin/sh", "-c", `kill -TERM "$$"`}, kind: domain.EvidenceCommandSignaled, status: 143, signal: 15},
		{name: "external TERM forwarded", args: []string{"/bin/sh", "-c", ":; while :; do :; done"}, cancel: true, kind: domain.EvidenceCommandSignaled, status: 143, signal: 15},
		{name: "child KILL", args: []string{"/bin/sh", "-c", `kill -KILL "$$"`}, kind: domain.EvidenceCommandSignaled, status: 137, signal: 9},
		{name: "enforced timeout", args: []string{"/bin/sh", "-c", "while :; do :; done"}, timeout: 50 * time.Millisecond, kind: domain.EvidenceCommandTimedOut, status: 124, signal: 9},
		{name: "detached descendant", args: []string{"/bin/sh", "-c", `setsid sh -c 'while :; do :; done' & exit 0`}, kind: domain.EvidenceCommandExited},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var facts []domain.ExecutionEvidenceFact
			status, err := supervise(scenario.args, scenario.timeout, notices, func(fact domain.ExecutionEvidenceFact) error {
				facts = append(facts, fact)
				if scenario.cancel && fact.Kind == domain.EvidenceCommandStarted {
					return unix.Kill(os.Getpid(), unix.SIGTERM)
				}
				return nil
			})
			if status != scenario.status || (err != nil) != (scenario.kind == domain.EvidenceSupervisorFailed) {
				t.Fatalf("status=%d error=%v facts=%+v", status, err, facts)
			}
			if scenario.kind != domain.EvidenceSupervisorFailed && (len(facts) != 3 || facts[2].Kind != domain.EvidenceWorkspaceQuiesced ||
				!facts[2].Valid() || facts[2].ObservedAt.Before(facts[1].ObservedAt)) {
				t.Fatalf("expected terminal result followed by readiness: %+v", facts)
			}
			terminalIndex := 0
			if scenario.kind != domain.EvidenceSupervisorFailed {
				terminalIndex = 1
			}
			fact := facts[terminalIndex]
			if fact.Kind != scenario.kind || fact.Signal != scenario.signal || !fact.Valid() {
				t.Fatalf("wrong terminal observation: %+v", fact)
			}
			if scenario.kind == domain.EvidenceSupervisorFailed {
				if len(facts) != 1 || fact.Phase != domain.EvidenceBeforeCommand {
					t.Fatalf("invalid pre-start evidence: %+v", facts)
				}
			} else if facts[0].Kind != domain.EvidenceCommandStarted || fact.ObservedAt.Before(facts[0].ObservedAt) {
				t.Fatalf("expected ordered start and terminal evidence: %+v", facts)
			}
			if _, waitErr := unix.Wait4(-1, nil, unix.WNOHANG, nil); !errors.Is(waitErr, unix.ECHILD) {
				t.Fatalf("descendants still present: %v", waitErr)
			}
		})
	}
}

func TestSuperviseReportsUnknownCommandResultOnWaitFailure(t *testing.T) {
	if os.Getpid() != 1 {
		t.Skip("requires its own Linux PID namespace")
	}
	var facts []domain.ExecutionEvidenceFact
	status, err := supervise([]string{"/bin/sh", "-c", "exit 0"}, 0, nil, func(fact domain.ExecutionEvidenceFact) error {
		facts = append(facts, fact)
		if fact.Kind == domain.EvidenceCommandStarted {
			for {
				_, waitErr := unix.Wait4(-1, nil, 0, nil)
				if !errors.Is(waitErr, unix.EINTR) {
					return waitErr
				}
			}
		}
		return nil
	})
	if status != 125 || !errors.Is(err, unix.ECHILD) || len(facts) != 2 || facts[0].Kind != domain.EvidenceCommandStarted {
		t.Fatalf("status=%d error=%v facts=%+v", status, err, facts)
	}
	failure := facts[1]
	if failure.Kind != domain.EvidenceSupervisorFailed || failure.Phase != domain.EvidenceDuringCommand || !failure.Valid() {
		t.Fatalf("expected supervisor failure without a command result: %+v", failure)
	}
}

func TestWaitForCommandSignalErrors(t *testing.T) {
	const commandPID = 42
	for _, scenario := range []struct {
		name      string
		forward   bool
		leaderErr error
		groupErr  error
		wantErr   error
		enforced  bool
	}{
		{name: "forward denied", forward: true, groupErr: unix.EPERM, wantErr: unix.EPERM},
		{name: "forward exit race", forward: true, groupErr: unix.ESRCH},
		{name: "timeout leader denied", leaderErr: unix.EPERM, wantErr: unix.EPERM},
		{name: "timeout group denied", groupErr: unix.EPERM, wantErr: unix.EPERM},
		{name: "timeout leader already done", leaderErr: os.ErrProcessDone, groupErr: unix.ESRCH},
		{name: "timeout leader exit race", leaderErr: unix.ESRCH, groupErr: unix.ESRCH},
		{name: "timeout enforced, group gone", groupErr: unix.ESRCH, enforced: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var notices chan os.Signal
			var deadline chan time.Time
			wantSignal := unix.SIGKILL
			if scenario.forward {
				wantSignal = unix.SIGTERM
				notices = make(chan os.Signal, 1)
				notices <- wantSignal
			} else {
				deadline = make(chan time.Time, 1)
				deadline <- time.Now()
			}
			waitCalls, groupCalls := 0, 0
			waitStatus := unix.WaitStatus(unix.SIGKILL)
			status, enforced, err := waitForCommand(commandPID, notices, deadline, func() error {
				return scenario.leaderErr
			}, func(pid int, sig unix.Signal) error {
				groupCalls++
				if pid != -commandPID || sig != wantSignal {
					t.Fatalf("unexpected signal: pid=%d signal=%v", pid, sig)
				}
				return scenario.groupErr
			}, func(_ int, status *unix.WaitStatus, _ int, _ *unix.Rusage) (int, error) {
				waitCalls++
				if waitCalls == 1 {
					return 0, nil
				}
				*status = waitStatus
				return commandPID, nil
			})
			if !errors.Is(err, scenario.wantErr) || enforced != scenario.enforced {
				t.Fatalf("status=%v enforced=%t error=%v", status, enforced, err)
			}
			if scenario.leaderErr == unix.EPERM && groupCalls != 0 || scenario.leaderErr != unix.EPERM && groupCalls != 1 {
				t.Fatalf("unexpected group signal count: %d", groupCalls)
			}
			if scenario.wantErr != nil && (waitCalls != 1 || status != 0) || scenario.wantErr == nil && (waitCalls != 2 || status != waitStatus) {
				t.Fatalf("unexpected wait count or status: calls=%d status=%v", waitCalls, status)
			}
		})
	}
}

func TestLauncherHandoffDoesNotReconnect(t *testing.T) {
	for _, marker := range []byte{executionprotocol.LocalGrant, 0} {
		path := filepath.Join(t.TempDir(), "control.sock")
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		served := make(chan error, 1)
		go func() {
			connection, acceptErr := listener.AcceptUnix()
			if acceptErr != nil {
				served <- acceptErr
				return
			}
			defer func() { _ = connection.Close() }()
			_, writeErr := connection.Write([]byte{marker})
			served <- writeErr
		}()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		connection, err := awaitGrant(ctx, path)
		cancel()
		if connection != nil {
			_ = connection.Close()
		}
		if serveErr := <-served; serveErr != nil {
			t.Fatal(serveErr)
		}
		if (err == nil) != (marker == executionprotocol.LocalGrant) {
			t.Fatalf("marker %d: unexpected result: %v", marker, err)
		}
	}
}

func TestLauncherCommandAndPersistenceHandoff(t *testing.T) {
	for _, args := range [][]string{nil, {"invalid", "sh"}, {"-1", "sh"}, {"1", ""}} {
		if status, err := launch(args, ""); status != 125 || err == nil {
			t.Fatalf("invalid launcher arguments accepted: %v, %d, %v", args, status, err)
		}
	}
	if os.Getpid() != 1 {
		t.Skip("requires its own Linux PID namespace")
	}
	for _, ack := range []bool{true, false} {
		name := "acknowledged"
		if !ack {
			name = "acknowledgement_lost"
		}
		t.Run(name, func(t *testing.T) { testLauncherPersistenceHandoff(t, ack) })
	}
}

func testLauncherPersistenceHandoff(t *testing.T, ack bool) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "launcher-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	path := filepath.Join(root, "control.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	t.Chdir(root)
	t.Setenv("COYOTE_LAUNCHER_TEST_ENV", "kept")
	observed := make(chan []domain.ExecutionEvidenceFact, 1)
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.AcceptUnix()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer func() { _ = connection.Close() }()
		if _, writeErr := connection.Write([]byte{executionprotocol.LocalGrant}); writeErr != nil {
			serverErr <- writeErr
			return
		}
		var facts []domain.ExecutionEvidenceFact
		decoder := json.NewDecoder(connection)
		for {
			var fact domain.ExecutionEvidenceFact
			readErr := decoder.Decode(&fact)
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				serverErr <- readErr
				return
			}
			facts = append(facts, fact)
		}
		observed <- facts
		if !ack {
			serverErr <- nil
			return
		}
		_, ackErr := connection.Write([]byte{executionprotocol.LocalAck})
		serverErr <- ackErr
	}()
	status, err := launch([]string{"0", "/bin/sh", "-ec", `test "$0" = supplied; test "$COYOTE_LAUNCHER_TEST_ENV" = kept; test "$PWD" = "$1"; exit 19`, "supplied", root}, path)
	if status != 19 || (ack && err != nil) || (!ack && !errors.Is(err, io.EOF)) {
		t.Fatalf("launcher lost command configuration or acknowledgement: %d %v", status, err)
	}
	if err = <-serverErr; err != nil {
		t.Fatal(err)
	}
	facts := <-observed
	if len(facts) != 3 || facts[0].Kind != domain.EvidenceCommandStarted || facts[1].Kind != domain.EvidenceCommandExited || facts[1].ExitCode == nil || *facts[1].ExitCode != 19 || facts[2].Kind != domain.EvidenceWorkspaceQuiesced {
		t.Fatalf("unexpected observations: %+v", facts)
	}
}

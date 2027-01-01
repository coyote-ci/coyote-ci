package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	workspacepkg "github.com/coyote-ci/coyote-ci/backend/internal/workspace"
	"github.com/google/uuid"
)

type observerBridgeAuthority struct {
	observed chan domain.ExecutionEvidenceFact
	started  func()
}

func (observerBridgeAuthority) Exchange(_ context.Context, token, jobID, podUID string, role domain.WorkspaceHelperRole, renewObservation bool) (string, error) {
	if token != "projected-"+string(role) || uuid.Validate(jobID) != nil || podUID != "local-pod" || renewObservation {
		return "", errors.New("unexpected projected identity")
	}
	return "capability-" + string(role), nil
}

func (observerBridgeAuthority) GrantLaunch(_ context.Context, token, requestID string) (domain.ExecutionLaunchGrant, error) {
	if token != "capability-evidence-launch" || uuid.Validate(requestID) != nil {
		return domain.ExecutionLaunchGrant{}, errors.New("unexpected launch grant request")
	}
	return domain.ExecutionLaunchGrant{RequestID: requestID, RuntimeInstanceID: "local-runtime", AuthorizedAt: time.Now().UTC()}, nil
}

func (authority observerBridgeAuthority) ReportObservation(_ context.Context, token string, fact domain.ExecutionEvidenceFact) error {
	if token != "capability-evidence-observe" {
		return errors.New("unexpected observation capability")
	}
	authority.observed <- fact
	if fact.Kind == domain.EvidenceCommandStarted && authority.started != nil {
		authority.started()
	}
	return nil
}

func TestExecutionObserverLinuxLauncherBridge(t *testing.T) {
	path := os.Getenv("COYOTE_TEST_EXECUTION_SOCKET")
	if path == "" {
		t.Skip("requires a separate Linux launcher container and shared control socket")
	}
	expectLoss := os.Getenv("COYOTE_TEST_EXECUTION_LAUNCHER_LOSS") == "1"
	expectDeletion := os.Getenv("COYOTE_TEST_EXECUTION_POD_DELETION") == "1"
	expectTimeout := os.Getenv("COYOTE_TEST_EXECUTION_LAUNCHER_TIMEOUT") == "1"
	authority := observerBridgeAuthority{observed: make(chan domain.ExecutionEvidenceFact, 3)}
	if expectLoss {
		authority.started = func() { t.Log("command start persisted") }
	}
	server := httptest.NewTLSServer(handler.ExecutionEvidenceHandler{Authority: authority})
	defer server.Close()
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := executionprotocol.NewClient(server.URL, root)
	if err != nil {
		t.Fatal(err)
	}
	limit, expectedExit := 15*time.Second, 124
	parent := t.Context()
	var terminationMarker <-chan error
	if expectDeletion {
		limit, expectedExit = time.Minute, 37
		termination, stop := signal.NotifyContext(parent, syscall.SIGTERM)
		defer stop()
		parent = termination
		marked := make(chan error, 1)
		terminationMarker = marked
		stopMarker := context.AfterFunc(termination, func() {
			marked <- os.WriteFile(path+".draining", nil, 0600)
		})
		defer stopMarker()
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	err = runExecutionObserver(ctx, path, &executionObserver{client: client, jobID: uuid.NewString(), podUID: "local-pod", readToken: func(role domain.WorkspaceHelperRole) (string, error) {
		return "projected-" + string(role), nil
	}})
	if expectLoss {
		if err == nil || !strings.Contains(err.Error(), "without an authoritative command result") || len(authority.observed) != 1 ||
			(<-authority.observed).Kind != domain.EvidenceCommandStarted {
			t.Fatalf("launcher loss produced an unexpected outcome: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if expectDeletion {
		if parent.Err() == nil {
			t.Fatal("observer completed without receiving Pod shutdown")
		}
		select {
		case markerErr := <-terminationMarker:
			if markerErr != nil {
				t.Fatal(markerErr)
			}
		case <-t.Context().Done():
			t.Fatal("observer did not mark Pod shutdown")
		}
	}
	if len(authority.observed) != 3 {
		t.Fatalf("expected start, terminal, and quiescence observations, got %d", len(authority.observed))
	}
	started, terminal := <-authority.observed, <-authority.observed
	if started.Kind != domain.EvidenceCommandStarted {
		t.Fatalf("missing command start across the bridge: %+v", started)
	}
	if expectTimeout {
		if terminal.Kind != domain.EvidenceCommandTimedOut || terminal.ExitCode != nil || terminal.Signal != int(syscall.SIGKILL) {
			t.Fatalf("expected enforced timeout across the bridge, got %+v", terminal)
		}
	} else if terminal.Kind != domain.EvidenceCommandExited || terminal.ExitCode == nil || *terminal.ExitCode != expectedExit {
		t.Fatalf("expected literal exit %d across the bridge, got %+v", expectedExit, terminal)
	}
	if quiesced := <-authority.observed; quiesced.Kind != domain.EvidenceWorkspaceQuiesced || quiesced.ObservedAt.Before(terminal.ObservedAt) {
		t.Fatalf("missing workspace quiescence after terminal observation: %+v", quiesced)
	}
}

type observerClientFixture struct {
	launches     []executionprotocol.LaunchRequest
	observed     []domain.ExecutionEvidenceFact
	exchanges    []executionprotocol.ExchangeRequest
	exchangeErr  func(int) error
	launchError  func(attempt int) error
	observeErr   func(attempt int) error
	afterCommand func(start, drain context.Context, terminal domain.ExecutionEvidenceFact) error
}

func (client *observerClientFixture) Exchange(_ context.Context, projected string, request executionprotocol.ExchangeRequest) (string, error) {
	if projected != "projected-"+string(request.Role) || request.PodUID != "pod" || uuid.Validate(request.ExecutionJobID) != nil {
		return "", errors.New("wrong projected identity")
	}
	client.exchanges = append(client.exchanges, request)
	if client.exchangeErr != nil {
		if err := client.exchangeErr(len(client.exchanges)); err != nil {
			return "", err
		}
	}
	return "capability-" + string(request.Role), nil
}

func (client *observerClientFixture) Launch(_ context.Context, capability string, request executionprotocol.LaunchRequest) (domain.ExecutionLaunchGrant, error) {
	if capability != "capability-evidence-launch" {
		return domain.ExecutionLaunchGrant{}, errors.New("wrong launch authority")
	}
	client.launches = append(client.launches, request)
	if client.launchError != nil {
		if err := client.launchError(len(client.launches)); err != nil {
			return domain.ExecutionLaunchGrant{}, err
		}
	}
	return domain.ExecutionLaunchGrant{RequestID: request.RequestID}, nil
}

func (client *observerClientFixture) Observe(_ context.Context, capability string, fact domain.ExecutionEvidenceFact) error {
	if capability != "capability-evidence-observe" {
		return errors.New("wrong observation authority")
	}
	client.observed = append(client.observed, fact)
	if client.observeErr != nil {
		return client.observeErr(len(client.observed))
	}
	return nil
}

func openObserverFixture(t *testing.T, client *observerClientFixture) (*net.UnixConn, <-chan error, string) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "coyote-evidence-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	path := filepath.Join(root, "control.sock")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	observer := &executionObserver{client: client, jobID: uuid.NewString(), podUID: "pod", afterCommand: client.afterCommand, readToken: func(role domain.WorkspaceHelperRole) (string, error) {
		return "projected-" + string(role), nil
	}}
	result := make(chan error, 1)
	go func() { result <- runExecutionObserver(ctx, path, observer) }()
	for ctx.Err() == nil {
		connection, dialErr := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
		if dialErr == nil {
			deadline, _ := ctx.Deadline()
			if deadlineErr := connection.SetDeadline(deadline); deadlineErr != nil {
				t.Fatal(deadlineErr)
			}
			t.Cleanup(func() { _ = connection.Close() })
			return connection, result, path
		}
		select {
		case runErr := <-result:
			t.Fatalf("observer stopped before handoff: %v", runErr)
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatal("observer listener not reachable")
	return nil, nil, ""
}

func readObserverMarker(t *testing.T, connection *net.UnixConn, want byte) {
	t.Helper()
	var marker [1]byte
	if _, err := io.ReadFull(connection, marker[:]); err != nil || marker[0] != want {
		t.Fatalf("marker = %d, want %d: %v", marker[0], want, err)
	}
}

func TestExecutionObserverShutdownBoundsHandoffAndDrain(t *testing.T) {
	for _, released := range []bool{false, true} {
		name := "pending handoff"
		if released {
			name = "stalled observation stream"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fixture := &observerClientFixture{}
			if !released {
				fixture.launchError = func(int) error {
					cancel()
					return nil
				}
			}
			observer := &executionObserver{client: fixture, jobID: uuid.NewString(), podUID: "pod", readToken: func(role domain.WorkspaceHelperRole) (string, error) {
				return "projected-" + string(role), nil
			}}
			server, launcher := net.Pipe()
			defer func() { _ = launcher.Close() }()
			result := make(chan error, 1)
			go func() {
				defer func() { _ = server.Close() }()
				result <- observer.serve(ctx, server, uuid.NewString(), 10*time.Millisecond)
			}()
			if err := launcher.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			var marker [1]byte
			if released {
				if _, err := io.ReadFull(launcher, marker[:]); err != nil || marker[0] != executionprotocol.LocalGrant {
					t.Fatalf("handoff did not complete: marker=%d err=%v", marker[0], err)
				}
				cancel()
			}
			if _, err := io.ReadFull(launcher, marker[:]); !errors.Is(err, io.EOF) {
				t.Fatalf("expected shutdown to close the connection, got %v", err)
			}
			if err := <-result; err == nil || (!released && !errors.Is(err, context.Canceled)) {
				t.Fatalf("unexpected observer shutdown result: %v", err)
			}
		})
	}
}

func TestExecutionObserverRetryKeepsOriginalHandoffAndFacts(t *testing.T) {
	client := &observerClientFixture{
		launchError: func(attempt int) error {
			if attempt == 1 {
				return io.EOF
			}
			return nil
		},
		observeErr: func(attempt int) error {
			if attempt == 1 {
				return &executionprotocol.StatusError{Status: http.StatusTooEarly, Code: "execution_claim_transition"}
			}
			return nil
		},
	}
	connection, result, path := openObserverFixture(t, client)
	readObserverMarker(t, connection, executionprotocol.LocalGrant)
	if other, err := net.Dial("unix", path); err == nil {
		_ = other.Close()
		t.Fatal("observer accepted another launch connection")
	}
	encoder := json.NewEncoder(connection)
	started := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: time.Now().UTC()}
	terminal := domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandSignaled, Signal: 15, ObservedAt: started.ObservedAt.Add(time.Nanosecond)}
	quiesced := domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: terminal.ObservedAt.Add(time.Nanosecond)}
	if err := errors.Join(encoder.Encode(started), encoder.Encode(terminal), encoder.Encode(quiesced), connection.CloseWrite()); err != nil {
		t.Fatal(err)
	}
	readObserverMarker(t, connection, executionprotocol.LocalAck)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if len(client.launches) != 2 || client.launches[0] != client.launches[1] || len(client.observed) != 4 || len(client.exchanges) != 3 ||
		client.observed[0] != started || client.observed[1] != started || client.observed[2] != terminal || client.observed[3] != quiesced {
		t.Fatalf("unstable retry: %+v %+v %+v", client.launches, client.observed, client.exchanges)
	}
}

func TestExecutionObserverRetainsOnlyUsableObservationAuthority(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		failure     *executionprotocol.StatusError
		reviewLimit int
		wantReviews int
		wantAck     bool
	}{
		{name: "retained through token review loss", reviewLimit: 2, wantReviews: 2, wantAck: true},
		{name: "expired and renewed", failure: &executionprotocol.StatusError{Status: http.StatusUnauthorized, Code: executionprotocol.CapabilityExpiredCode}, reviewLimit: 3, wantReviews: 3, wantAck: true},
		{name: "expired and renewal denied", failure: &executionprotocol.StatusError{Status: http.StatusUnauthorized, Code: executionprotocol.CapabilityExpiredCode}, reviewLimit: 2, wantReviews: 3},
		{name: "invalid capability is not renewed", failure: &executionprotocol.StatusError{Status: http.StatusUnauthorized, Code: "workload_rejected"}, reviewLimit: 3, wantReviews: 2},
		{name: "deletion after grant denies initial observation exchange", reviewLimit: 1, wantReviews: 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			client := &observerClientFixture{
				exchangeErr: func(attempt int) error {
					if attempt > scenario.reviewLimit {
						return &executionprotocol.StatusError{Status: http.StatusUnauthorized, Code: "workload_rejected"}
					}
					return nil
				},
				observeErr: func(attempt int) error {
					if attempt == 2 && scenario.failure != nil {
						return scenario.failure
					}
					return nil
				},
			}
			connection, result, _ := openObserverFixture(t, client)
			if scenario.reviewLimit > 1 {
				readObserverMarker(t, connection, executionprotocol.LocalGrant)
				encoder := json.NewEncoder(connection)
				started := time.Now().UTC()
				if err := errors.Join(
					encoder.Encode(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: started}),
					encoder.Encode(domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandSignaled, ObservedAt: started.Add(time.Second), Signal: 15}),
				); err != nil {
					t.Fatal(err)
				}
				if scenario.wantAck {
					if err := errors.Join(
						encoder.Encode(domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: started.Add(2 * time.Second)}),
						connection.CloseWrite(),
					); err != nil {
						t.Fatal(err)
					}
				}
			}
			if scenario.wantAck {
				readObserverMarker(t, connection, executionprotocol.LocalAck)
			} else {
				var marker [1]byte
				count, readErr := io.ReadFull(connection, marker[:])
				if count != 0 || (!errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.ECONNRESET)) {
					t.Fatalf("expected connection close without an ACK, read %d bytes (marker %d): %v", count, marker[0], readErr)
				}
			}
			if err := <-result; (err == nil) != scenario.wantAck || len(client.exchanges) != scenario.wantReviews || len(client.launches) != 1 {
				t.Fatalf("exchanges=%v grants=%v error=%v", client.exchanges, client.launches, err)
			}
			for index, exchange := range client.exchanges {
				if exchange.RenewObservation != (index >= 2) {
					t.Fatalf("unexpected renewal flag on exchange %d: %+v", index, exchange)
				}
			}
		})
	}
}

func TestExecutionObserverDoesNotAckUncommittedOrMissingFacts(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		launch            bool
		fact              domain.ExecutionEvidenceKind
		phase             domain.ExecutionSupervisorPhase
		rejectObservation bool
		want              string
	}{
		{name: "grant failed", want: "launch was not acknowledged"},
		{name: "launcher lost before observation", launch: true, want: "without an authoritative command result"},
		{name: "launcher lost after start", launch: true, fact: domain.EvidenceCommandStarted, want: "without an authoritative command result"},
		{name: "readiness before terminal result", launch: true, fact: domain.EvidenceWorkspaceQuiesced, want: "unexpected launcher observation order"},
		{name: "invalid observation order", launch: true, fact: domain.EvidenceCommandSignaled, want: "unexpected launcher observation order"},
		{name: "supervisor failure missing start", launch: true, fact: domain.EvidenceSupervisorFailed, phase: domain.EvidenceDuringCommand, want: "unexpected launcher observation order"},
		{name: "persistence failed", launch: true, fact: domain.EvidenceCommandStarted, rejectObservation: true, want: "observation was not acknowledged"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			reject := &executionprotocol.StatusError{Status: http.StatusConflict}
			client := &observerClientFixture{}
			if scenario.rejectObservation {
				client.observeErr = func(int) error { return reject }
			}
			if !scenario.launch {
				client.launchError = func(int) error { return reject }
			}
			connection, result, _ := openObserverFixture(t, client)
			if scenario.launch {
				readObserverMarker(t, connection, executionprotocol.LocalGrant)
				if scenario.fact != "" {
					fact := domain.ExecutionEvidenceFact{Kind: scenario.fact, Phase: scenario.phase, ObservedAt: time.Now().UTC()}
					if scenario.fact == domain.EvidenceCommandSignaled {
						fact.Signal = 9
					}
					if err := json.NewEncoder(connection).Encode(fact); err != nil {
						t.Fatal(err)
					}
				}
				if err := connection.CloseWrite(); err != nil {
					t.Fatal(err)
				}
			}
			if err := <-result; err == nil || !strings.Contains(err.Error(), scenario.want) {
				t.Fatalf("unexpected result: %v", err)
			}
			var marker [1]byte
			if _, err := io.ReadFull(connection, marker[:]); !errors.Is(err, io.EOF) {
				t.Fatalf("failure acknowledged: marker=%d err=%v", marker[0], err)
			}
		})
	}
}

func TestExecutionObserverAcknowledgesSupervisorFailureWithoutReplacingCommandResult(t *testing.T) {
	for _, phase := range []domain.ExecutionSupervisorPhase{domain.EvidenceBeforeCommand, domain.EvidenceDuringCommand, domain.EvidenceAfterCommand} {
		t.Run(string(phase), func(t *testing.T) {
			client := &observerClientFixture{}
			connection, result, _ := openObserverFixture(t, client)
			readObserverMarker(t, connection, executionprotocol.LocalGrant)
			started := time.Now().UTC()
			var facts []domain.ExecutionEvidenceFact
			if phase != domain.EvidenceBeforeCommand {
				facts = append(facts, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandStarted, ObservedAt: started})
			}
			if phase == domain.EvidenceAfterCommand {
				code := 0
				facts = append(facts, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code, ObservedAt: started.Add(time.Second)})
			}
			facts = append(facts, domain.ExecutionEvidenceFact{Kind: domain.EvidenceSupervisorFailed, Phase: phase, ObservedAt: started.Add(2 * time.Second)})
			encoder := json.NewEncoder(connection)
			for _, fact := range facts {
				if err := encoder.Encode(fact); err != nil {
					t.Fatal(err)
				}
			}
			if closeErr := connection.CloseWrite(); closeErr != nil {
				t.Fatal(closeErr)
			}
			readObserverMarker(t, connection, executionprotocol.LocalAck)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if len(client.observed) != len(facts) || client.observed[len(facts)-1] != facts[len(facts)-1] {
				t.Fatalf("unexpected observations: %+v", client.observed)
			}
			if phase != domain.EvidenceBeforeCommand && client.observed[0] != facts[0] {
				t.Fatalf("missing command start: %+v", client.observed)
			}
			if phase == domain.EvidenceAfterCommand && (client.observed[1].ExitCode == nil || *client.observed[1].ExitCode != 0) {
				t.Fatalf("supervisor failure replaced the command exit: %+v", client.observed)
			}
		})
	}
}

func TestExecutionObserverOnlyPublishesAfterDurableWorkspaceQuiescence(t *testing.T) {
	for _, readiness := range []domain.ExecutionEvidenceKind{"", domain.EvidenceWorkspaceQuiesced, domain.EvidenceSupervisorFailed} {
		t.Run("readiness="+string(readiness), func(t *testing.T) {
			copies := 0
			client := &observerClientFixture{}
			client.afterCommand = func(_, _ context.Context, terminal domain.ExecutionEvidenceFact) error {
				copies++
				if !terminal.CommandSucceeded() || client.observed[len(client.observed)-1].Kind != domain.EvidenceWorkspaceQuiesced {
					return errors.New("publication began before durable workspace quiescence")
				}
				return nil
			}
			connection, result, _ := openObserverFixture(t, client)
			readObserverMarker(t, connection, executionprotocol.LocalGrant)
			now, code := time.Now().UTC(), 0
			facts := []domain.ExecutionEvidenceFact{{Kind: domain.EvidenceCommandStarted, ObservedAt: now}, {Kind: domain.EvidenceCommandExited, ObservedAt: now, ExitCode: &code}}
			if readiness != "" {
				fact := domain.ExecutionEvidenceFact{Kind: readiness, ObservedAt: now}
				if readiness == domain.EvidenceSupervisorFailed {
					fact.Phase = domain.EvidenceAfterCommand
				}
				facts = append(facts, fact)
			}
			for _, fact := range facts {
				if encodeErr := json.NewEncoder(connection).Encode(fact); encodeErr != nil {
					t.Fatal(encodeErr)
				}
			}
			if closeErr := connection.CloseWrite(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if readiness != "" {
				readObserverMarker(t, connection, executionprotocol.LocalAck)
			}
			err := <-result
			if readiness == "" && (err == nil || !strings.Contains(err.Error(), "without workspace readiness or supervisor failure")) {
				t.Fatalf("terminal-only EOF did not report missing readiness: %v", err)
			}
			if (err != nil) != (readiness == "") || (copies == 1) != (readiness == domain.EvidenceWorkspaceQuiesced) {
				t.Fatalf("unexpected observer outcome: %v, publication callbacks=%d", err, copies)
			}
		})
	}
}

func TestInstallEvidenceLauncherIsRepeatable(t *testing.T) {
	root := t.TempDir()
	source, destination := filepath.Join(root, "managed"), filepath.Join(root, "launcher")
	if err := os.WriteFile(source, []byte("binary"), 0700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := installEvidenceLauncher(source, destination); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(destination)
		if err != nil || info.Mode().Perm() != 0555 {
			t.Fatalf("expected immutable executable: %v", err)
		}
	}
	if err := installEvidenceLauncher(filepath.Join(root, "missing"), destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected source loss result: %v", err)
	}
	if data, err := os.ReadFile(destination); err != nil || string(data) != "binary" {
		t.Fatalf("repeated setup changed the launcher: %v", err)
	}
}

func TestTimedLauncherReceiptVerifiesCheckpointAndOutput(t *testing.T) {
	root := t.TempDir()
	source, destination := filepath.Join(root, "managed"), filepath.Join(root, "launcher")
	if writeErr := os.WriteFile(source, []byte("trusted launcher"), 0755); writeErr != nil {
		t.Fatal(writeErr)
	}
	jobID := uuid.NewString()
	denied := errors.New("preparation denied")
	if _, err := timedLauncherReceipt(jobID, "pod-1", source, destination, func() error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("expected preparation denial, got %v", err)
	}
	for _, path := range []string{destination, destination + ".receipt"} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("denied preparation touched %s: %v", path, statErr)
		}
	}
	first, err := timedLauncherReceipt(jobID, "pod-1", source, destination, func() error { return nil })
	if err != nil || first.Outcome != domain.EvidenceSucceeded || !first.Valid() {
		t.Fatalf("first receipt = %+v, %v", first, err)
	}
	replay := func(podUID string) (domain.ExecutionEvidenceFact, error) {
		return timedLauncherReceipt(jobID, podUID, source, destination, func() error {
			t.Fatal("checkpoint replay requested new preparation admission")
			return denied
		})
	}
	repeated, repeatErr := replay("pod-1")
	if repeatErr != nil || repeated != first {
		t.Fatalf("repeat changed the receipt: %+v, %v", repeated, repeatErr)
	}
	if _, wrongPodErr := replay("pod-2"); wrongPodErr == nil {
		t.Fatal("another Pod reused a checkpoint")
	}
	if chmodErr := os.Chmod(destination, 0755); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if _, wrongModeErr := replay("pod-1"); wrongModeErr == nil {
		t.Fatal("checkpoint masked an invalid executable mode")
	}
	if writeErr := os.WriteFile(destination, []byte("wrong launcher"), 0755); writeErr != nil {
		t.Fatal(writeErr)
	}
	if chmodErr := os.Chmod(destination, 0555); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if _, wrongDigestErr := replay("pod-1"); wrongDigestErr == nil {
		t.Fatal("checkpoint masked unexpected executable bytes")
	}
	if removeErr := os.Remove(destination + ".receipt"); removeErr != nil {
		t.Fatal(removeErr)
	}
	if _, missingErr := replay("pod-1"); missingErr == nil {
		t.Fatal("existing launcher was reinstalled without a checkpoint")
	}
}

func TestTimedLauncherPreparationAuthorizesBeforeInstall(t *testing.T) {
	root := t.TempDir()
	source, destination := filepath.Join(root, "managed"), filepath.Join(root, "launcher")
	if writeErr := os.WriteFile(source, []byte("trusted launcher"), 0755); writeErr != nil {
		t.Fatal(writeErr)
	}
	var starts atomic.Int32
	exchanges := make(chan executionprotocol.ExchangeRequest, 8)
	reports := make(chan domain.ExecutionEvidenceFact, 8)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case executionprotocol.ExchangePath:
			var exchange executionprotocol.ExchangeRequest
			if decodeErr := json.NewDecoder(request.Body).Decode(&exchange); decodeErr != nil {
				t.Error(decodeErr)
			}
			exchanges <- exchange
			if !exchange.RenewObservation {
				if _, statErr := os.Lstat(destination); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("launcher present before starting authorization: %v", statErr)
				}
				if starts.Add(1) == 1 {
					writer.WriteHeader(http.StatusConflict)
					return
				}
			}
			_ = json.NewEncoder(writer).Encode(executionprotocol.ExchangeResponse{Capability: "timeout"})
		case executionprotocol.OperationPath:
			var fact domain.ExecutionEvidenceFact
			if decodeErr := json.NewDecoder(request.Body).Decode(&fact); decodeErr != nil {
				t.Error(decodeErr)
			}
			reports <- fact
			writer.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	trust := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := executionprotocol.NewClient(server.URL, trust)
	if err != nil {
		t.Fatal(err)
	}
	observer := &executionObserver{client: client, jobID: uuid.NewString(), podUID: "pod-1", readToken: func(role domain.WorkspaceHelperRole) (string, error) { return string(role), nil }}
	if prepareErr := observer.prepareTimedLauncher(t.Context(), client, source, destination); prepareErr == nil || len(reports) != 0 {
		t.Fatalf("denied preparation reported a receipt: %v", prepareErr)
	}
	for range 2 {
		if prepareErr := observer.prepareTimedLauncher(t.Context(), client, source, destination); prepareErr != nil {
			t.Fatal(prepareErr)
		}
	}
	if len(exchanges) != 3 || len(reports) != 2 {
		t.Fatalf("unexpected exchanges or reports: %d, %d", len(exchanges), len(reports))
	}
	for _, renewal := range []bool{false, false, true} {
		if exchange := <-exchanges; exchange.Role != domain.WorkspaceHelperRoleEvidenceTimeout || exchange.RenewObservation != renewal {
			t.Fatalf("unexpected timeout exchange: %+v", exchange)
		}
	}
	first, replay := <-reports, <-reports
	if first != replay || first.Operation != domain.EvidenceTimeoutPrepare || first.Outcome != domain.EvidenceSucceeded || !first.Valid() {
		t.Fatalf("unexpected or changed timeout receipt: %+v, %+v", first, replay)
	}
}

func TestExecutionWorkspacePreparationCheckpoint(t *testing.T) {
	for _, mutation := range []string{"pod", "output", "missing", "symlink", "oversized"} {
		t.Run(mutation, func(t *testing.T) {
			root, state := t.TempDir(), t.TempDir()
			path := filepath.Join(state, "workspace.json")
			jobID, pod := uuid.NewString(), "pod"
			restores := 0
			restore := func() (string, error) {
				restores++
				return strings.Repeat("a", 64), os.WriteFile(filepath.Join(root, "file"), []byte("workspace"), 0600)
			}
			first, err := workspacePreparationReceipt(t.Context(), jobID, pod, root, path, restore)
			if err != nil || !first.Valid() {
				t.Fatalf("first preparation: %+v, %v", first, err)
			}
			prior, repeatErr := workspacePreparationReceipt(t.Context(), jobID, pod, root, path, restore)
			if repeatErr != nil || prior != first || restores != 1 {
				t.Fatalf("preparation replay changed receipt or restored again: %+v, %v, calls=%d", prior, repeatErr, restores)
			}
			var mutateErr error
			switch mutation {
			case "pod":
				pod = "other-pod"
			case "output":
				mutateErr = os.WriteFile(filepath.Join(root, "file"), []byte("tampered"), 0600)
			case "missing":
				mutateErr = os.Remove(path)
			case "symlink":
				backup := path + ".backup"
				if moveErr := os.Rename(path, backup); moveErr != nil {
					t.Fatal(moveErr)
				}
				mutateErr = os.Symlink(backup, path)
			case "oversized":
				mutateErr = os.WriteFile(path, make([]byte, executionprotocol.MaxPayload+1), 0600)
			}
			if mutateErr != nil {
				t.Fatal(mutateErr)
			}
			if _, rejectErr := workspacePreparationReceipt(t.Context(), jobID, pod, root, path, restore); rejectErr == nil || restores != 1 {
				t.Fatalf("unverifiable preparation was replayed: error=%v restores=%d", rejectErr, restores)
			}
		})
	}
}

func TestExecutionCachePreparationCheckpoint(t *testing.T) {
	for _, outcome := range []domain.ExecutionEvidenceOutcome{domain.EvidenceSucceeded, domain.EvidenceSkipped, domain.EvidenceWarning} {
		t.Run(string(outcome), func(t *testing.T) {
			workspace, cache, state := t.TempDir(), t.TempDir(), t.TempDir()
			if writeErr := os.WriteFile(filepath.Join(workspace, "package-lock.json"), []byte("original fingerprint"), 0600); writeErr != nil {
				t.Fatal(writeErr)
			}
			helper, err := newExecutionCacheHelper(`{"config":{"preset":"node","policy":"pull-push"},"working_dir":"."}`, workspace, cache, state)
			if err != nil {
				t.Fatal(err)
			}
			jobID, pod := uuid.NewString(), "pod"
			component := helper.components[0]
			root, checkpoint := helper.paths(0, component.Name)
			calls := 0
			restore := func(string) (domain.ExecutionEvidenceFact, error) {
				calls++
				fact := domain.ExecutionEvidenceFact{Outcome: outcome}
				if outcome == domain.EvidenceSkipped {
					fact.SkipReason = domain.EvidenceCacheMiss
				}
				return fact, os.WriteFile(filepath.Join(root, "download"), []byte("data"), 0600)
			}
			first, prepareErr := helper.prepareComponent(t.Context(), jobID, pod, component, root, checkpoint, restore)
			if prepareErr != nil || first.Outcome != outcome || first.CacheKey == "" || first.InputDigest == "" {
				t.Fatalf("cache preparation: %+v, %v", first, prepareErr)
			}
			files, listErr := os.ReadDir(root)
			if listErr != nil || (len(files) == 1) != (outcome == domain.EvidenceSucceeded) {
				t.Fatalf("unexpected cache mount after %s: %v, %v", outcome, files, listErr)
			}
			prior, repeatErr := helper.prepareComponent(t.Context(), jobID, pod, component, root, checkpoint, restore)
			if repeatErr != nil || prior != first || calls != 1 {
				t.Fatalf("cache preparation replay: %+v, %v, restores=%d", prior, repeatErr, calls)
			}
			if writeErr := os.WriteFile(filepath.Join(workspace, "package-lock.json"), []byte("new fingerprint"), 0600); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, mismatchErr := helper.prepareComponent(t.Context(), jobID, pod, component, root, checkpoint, restore); mismatchErr == nil || calls != 1 {
				t.Fatalf("inconsistent cache key was accepted: %v, restores=%d", mismatchErr, calls)
			}
			if removeErr := os.Remove(checkpoint); removeErr != nil {
				t.Fatal(removeErr)
			}
			if _, missingErr := helper.prepareComponent(t.Context(), jobID, pod, component, root, checkpoint, restore); missingErr == nil || calls != 1 {
				t.Fatalf("cache mount was prepared again without a checkpoint: %v, restores=%d", missingErr, calls)
			}
		})
	}
}

func TestExecutionCachePreparationWithoutGoSum(t *testing.T) {
	workspace, cache, state := t.TempDir(), t.TempDir(), t.TempDir()
	if writeErr := os.WriteFile(filepath.Join(workspace, "go.mod"), []byte("module example.com/project\n\ngo 1.27\n"), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	helper, err := newExecutionCacheHelper(`{"config":{"preset":"go"},"working_dir":".","image":"golang:1.27"}`, workspace, cache, state)
	if err != nil {
		t.Fatal(err)
	}
	component := helper.components[0]
	if component.Name != "go-module" {
		t.Fatalf("expected go-module component, got %s", component.Name)
	}
	root, checkpoint := helper.paths(0, component.Name)
	jobID, podUID := uuid.NewString(), "pod"
	prepare := func() (domain.ExecutionEvidenceFact, error) {
		return helper.prepareComponent(t.Context(), jobID, podUID, component, root, checkpoint, func(key string) (domain.ExecutionEvidenceFact, error) {
			t.Fatalf("cache restore requested without go.sum: %q", key)
			return domain.ExecutionEvidenceFact{}, nil
		})
	}
	fact, prepareErr := prepare()
	if prepareErr != nil || fact.Outcome != domain.EvidenceSkipped || fact.SkipReason != domain.EvidenceCacheFingerprintMissing || fact.CacheKey != "" || fact.InputDigest == "" || !fact.Valid() {
		t.Fatalf("missing fingerprint did not produce a nonfatal receipt: %+v, %v", fact, prepareErr)
	}
	entries, listErr := os.ReadDir(root)
	if listErr != nil || len(entries) != 0 {
		t.Fatalf("expected an empty cache mount, got %v, %v", entries, listErr)
	}
	if replay, replayErr := prepare(); replayErr != nil || replay != fact {
		t.Fatalf("skip receipt changed on replay: %+v, %v", replay, replayErr)
	}
	fingerprint := filepath.Join(workspace, "go.sum")
	if mkdirErr := os.Mkdir(fingerprint, 0700); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	var pathErr *os.PathError
	if _, replayErr := prepare(); !errors.As(replayErr, &pathErr) || pathErr.Path != fingerprint {
		t.Fatalf("fingerprint read error was not preserved: %v", replayErr)
	}
	if removeErr := os.Remove(fingerprint); removeErr != nil {
		t.Fatal(removeErr)
	}
	if writeErr := os.WriteFile(filepath.Join(root, "unexpected"), []byte("content"), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, replayErr := prepare(); replayErr == nil {
		t.Fatal("checkpoint replay accepted a changed cache mount")
	}
}

func TestExecutionPublicationLostAcknowledgmentDoesNotReplayUpload(t *testing.T) {
	for _, cache := range []bool{false, true} {
		name, uploadPath, receiptPath, role := "workspace", executionprotocol.WorkspacePublishPath, executionprotocol.WorkspaceReceiptPath, domain.WorkspaceHelperRoleEvidencePublish
		if cache {
			name, uploadPath, receiptPath, role = "cache", executionprotocol.CacheSavePath, executionprotocol.CacheReceiptPath, domain.WorkspaceHelperRoleEvidenceCacheSave
		}
		t.Run(name, func(t *testing.T) {
			jobID := uuid.NewString()
			start, cancelStart := context.WithCancel(t.Context())
			defer cancelStart()
			var uploads, reads atomic.Int32
			admitted := make(chan string, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				identity := request.Header.Get(executionprotocol.UploadDigestHeader) + request.Header.Get(executionprotocol.CacheRequestHeader)
				switch request.URL.Path {
				case executionprotocol.ExchangePath:
					var exchange executionprotocol.ExchangeRequest
					if decodeErr := json.NewDecoder(request.Body).Decode(&exchange); decodeErr != nil || exchange.Role != role || exchange.ExecutionJobID != jobID {
						t.Errorf("unexpected exchange: %+v, %v", exchange, decodeErr)
					}
					_ = json.NewEncoder(writer).Encode(executionprotocol.ExchangeResponse{Capability: "current-capability"})
				case uploadPath:
					if uploads.Add(1) != 1 {
						t.Error("publication body was replayed")
						http.Error(writer, "duplicate upload", http.StatusConflict)
						return
					}
					if length, readErr := io.Copy(io.Discard, request.Body); readErr != nil || length == 0 || identity == "" {
						t.Errorf("publication body not delivered: %d, %v", length, readErr)
					}
					admitted <- identity
					cancelStart()
					writer.WriteHeader(http.StatusOK)
				case receiptPath:
					reads.Add(1)
					select {
					case want := <-admitted:
						if identity != want {
							t.Errorf("recovery changed the publication identity: got %q want %q", identity, want)
						}
					default:
						t.Error("receipt read without a prior upload")
					}
					if length, readErr := io.Copy(io.Discard, request.Body); readErr != nil || length != 0 {
						t.Errorf("receipt lookup carried a body: %d, %v", length, readErr)
					}
					if !cache {
						_ = json.NewEncoder(writer).Encode(domain.WorkspaceRevision{ID: domain.WorkspaceRevisionIDForExecutionJob(jobID), Status: domain.WorkspaceRevisionStatusPublished})
						return
					}
					var cacheRequest executionprotocol.CacheRequest
					if decodeErr := json.Unmarshal([]byte(identity), &cacheRequest); decodeErr != nil {
						t.Error(decodeErr)
					}
					_ = json.NewEncoder(writer).Encode(domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheSave,
						Outcome: domain.EvidenceSucceeded, ObservedAt: time.Now().UTC(), Component: cacheRequest.Component, CacheKey: cacheRequest.Key,
						InputDigest: cacheRequest.Digest, CacheClaimDigest: domain.ExecutionJobClaimDigest(cacheRequest.PublicationID)})
				default:
					http.NotFound(writer, request)
				}
			}))
			defer server.Close()
			trust := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			client, err := executionprotocol.NewClient(server.URL, trust)
			if err != nil {
				t.Fatal(err)
			}
			observer := &executionObserver{client: client, jobID: jobID, podUID: "pod", readToken: func(domain.WorkspaceHelperRole) (string, error) { return "projected", nil }}
			root := t.TempDir()
			drain, cancelDrain := context.WithTimeout(t.Context(), time.Second*5)
			defer cancelDrain()
			if cache {
				err = observer.publishCacheComponent(start, drain, client, "initial", root, "node", "node:"+strings.Repeat("a", 64))
			} else {
				code := 0
				err = observer.publishWorkspace(start, drain, client, root, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code})
			}
			if err != nil || uploads.Load() != 1 || reads.Load() != 1 || start.Err() != context.Canceled {
				t.Fatalf("recovery failed: %v, uploads=%d reads=%d canceled=%v", err, uploads.Load(), reads.Load(), start.Err())
			}
		})
	}
}

func TestExecutionInitTransfersAndReceiptsHTTPS(t *testing.T) {
	source := t.TempDir()
	if writeErr := os.WriteFile(filepath.Join(source, "package-lock.json"), []byte("workspace fingerprint"), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if writeErr := os.WriteFile(filepath.Join(source, "go.mod"), []byte("module example.com/project\n\ngo 1.27\n"), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	archive, publication, err := workspacepkg.ArchiveDirectory(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(archive)
	if closeErr := errors.Join(err, archive.Close()); closeErr != nil {
		t.Fatal(closeErr)
	}
	metadata, err := json.Marshal(publication)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name    string
		status  int
		outcome domain.ExecutionEvidenceOutcome
	}{
		{"hit", http.StatusOK, domain.EvidenceSucceeded}, {"miss", http.StatusNotFound, domain.EvidenceSkipped},
		{"unavailable", http.StatusServiceUnavailable, domain.EvidenceWarning}, {"invalid archive", http.StatusOK, domain.EvidenceWarning},
		{"denied", http.StatusForbidden, domain.EvidenceFailed}, {"no go.sum", http.StatusNotFound, domain.EvidenceSkipped},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var workspaceOpens, cacheOpens, cacheSaves atomic.Int32
			reports := make(chan domain.ExecutionEvidenceFact, 8)
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case executionprotocol.ExchangePath:
					var exchange executionprotocol.ExchangeRequest
					if decodeErr := json.NewDecoder(request.Body).Decode(&exchange); decodeErr != nil {
						t.Error(decodeErr)
					}
					_ = json.NewEncoder(writer).Encode(executionprotocol.ExchangeResponse{Capability: string(exchange.Role)})
				case executionprotocol.OperationPath:
					var fact domain.ExecutionEvidenceFact
					if decodeErr := json.NewDecoder(request.Body).Decode(&fact); decodeErr != nil {
						t.Error(decodeErr)
					}
					reports <- fact
					writer.WriteHeader(http.StatusNoContent)
				case executionprotocol.WorkspacePreparePath:
					workspaceOpens.Add(1)
					writer.Header().Set(executionprotocol.ArchiveMetadataHeader, string(metadata))
					_, _ = writer.Write(data)
				case executionprotocol.CacheRestorePath:
					cacheOpens.Add(1)
					if scenario.status != http.StatusOK {
						writer.WriteHeader(scenario.status)
						_ = json.NewEncoder(writer).Encode(map[string]string{"code": "cache_miss"})
						return
					}
					writer.Header().Set(executionprotocol.ArchiveMetadataHeader, string(metadata))
					if scenario.name == "invalid archive" {
						_, _ = writer.Write([]byte("not the promised archive"))
						return
					}
					_, _ = writer.Write(data)
				case executionprotocol.CacheSavePath:
					cacheSaves.Add(1)
					var payload executionprotocol.CacheRequest
					if decodeErr := json.Unmarshal([]byte(request.Header.Get(executionprotocol.CacheRequestHeader)), &payload); decodeErr != nil {
						t.Error(decodeErr)
					}
					if size, readErr := io.Copy(io.Discard, request.Body); readErr != nil || size != payload.Size {
						t.Errorf("cache archive size=%d, want=%d, err=%v", size, payload.Size, readErr)
					}
					_ = json.NewEncoder(writer).Encode(domain.ExecutionEvidenceFact{Kind: domain.EvidenceOperationReceipt, Operation: domain.EvidenceCacheSave,
						Outcome: domain.EvidenceSucceeded, Component: payload.Component, CacheKey: payload.Key, InputDigest: payload.Digest,
						CacheClaimDigest: domain.ExecutionJobClaimDigest(payload.PublicationID), ObservedAt: time.Now().UTC()})
				default:
					http.NotFound(writer, request)
				}
			}))
			defer server.Close()
			trust := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			client, clientErr := executionprotocol.NewClient(server.URL, trust)
			if clientErr != nil {
				t.Fatal(clientErr)
			}
			observer := &executionObserver{client: client, jobID: uuid.NewString(), podUID: "pod", readToken: func(role domain.WorkspaceHelperRole) (string, error) { return string(role), nil }}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			workspace, state, cacheRoot := t.TempDir(), t.TempDir(), t.TempDir()
			workspaceCheckpoint := filepath.Join(state, "workspace.json")
			for range 2 {
				if prepareErr := observer.prepareWorkspace(ctx, client, workspace, workspaceCheckpoint); prepareErr != nil {
					t.Fatal(prepareErr)
				}
			}
			first, replay := <-reports, <-reports
			if first != replay || workspaceOpens.Load() != 1 || first.InputDigest != strings.TrimPrefix(publication.ContentDigest, "sha256:") {
				t.Fatalf("workspace replay changed receipt: first=%+v replay=%+v prepares=%d", first, replay, workspaceOpens.Load())
			}
			plan := `{"config":{"preset":"node"},"working_dir":"."}`
			if scenario.name == "no go.sum" {
				plan = `{"config":{"preset":"go"},"working_dir":".","image":"golang:1.27"}`
			}
			helper, createErr := newExecutionCacheHelper(plan, workspace, cacheRoot, state)
			if createErr != nil {
				t.Fatal(createErr)
			}
			for range 2 {
				if prepareErr := helper.prepare(ctx, observer, client); (prepareErr != nil) != (scenario.outcome == domain.EvidenceFailed) {
					t.Fatalf("cache preparation error=%v for %s", prepareErr, scenario.outcome)
				}
			}
			if scenario.name == "no go.sum" {
				if len(reports) != 4 || cacheOpens.Load() != 0 {
					t.Fatalf("expected four preparation reports and no restores, got %d reports and %d restores", len(reports), cacheOpens.Load())
				}
				module, build := <-reports, <-reports
				if module != <-reports || build != <-reports {
					t.Fatal("missing-fingerprint preparation receipts changed on replay")
				}
				for index, fact := range []domain.ExecutionEvidenceFact{module, build} {
					root, _ := helper.paths(index, fact.Component)
					entries, listErr := os.ReadDir(root)
					if fact.Operation != domain.EvidenceCacheRestore || fact.Component != helper.components[index].Name ||
						fact.Outcome != domain.EvidenceSkipped || fact.SkipReason != domain.EvidenceCacheFingerprintMissing || !fact.Valid() || listErr != nil || len(entries) != 0 {
						t.Fatalf("invalid empty-mount receipt: %+v, entries=%v, err=%v", fact, entries, listErr)
					}
				}
				code := 0
				if saveErr := helper.save(ctx, ctx, observer, client, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code, ObservedAt: time.Now().UTC()}); saveErr != nil {
					t.Fatal(saveErr)
				}
				if len(reports) != 2 || cacheSaves.Load() != 0 {
					t.Fatalf("expected two save skips and no uploads, got %d reports and %d uploads", len(reports), cacheSaves.Load())
				}
				for _, component := range helper.components {
					if fact := <-reports; fact.Operation != domain.EvidenceCacheSave || fact.Component != component.Name ||
						fact.Outcome != domain.EvidenceSkipped || fact.SkipReason != domain.EvidenceCacheFingerprintMissing || !fact.Valid() {
						t.Fatalf("invalid save skip: %+v", fact)
					}
				}
				return
			}
			first, replay = <-reports, <-reports
			if first != replay || cacheOpens.Load() != 1 || first.Outcome != scenario.outcome {
				t.Fatalf("cache preparation replay: first=%+v replay=%+v restores=%d", first, replay, cacheOpens.Load())
			}
			code := 7
			if scenario.outcome == domain.EvidenceSucceeded {
				code = 0
			}
			if saveErr := helper.save(ctx, ctx, observer, client, domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code, ObservedAt: time.Now().UTC()}); saveErr != nil {
				t.Fatal(saveErr)
			}
			if code == 0 && cacheSaves.Load() != 1 {
				t.Fatal("successful quiesced cache component was not saved")
			}
			if code != 0 && (cacheSaves.Load() != 0 || (<-reports).SkipReason != domain.EvidenceCommandFailed) {
				t.Fatal("unsuccessful command did not skip cache save")
			}
		})
	}
}

func TestExecutionObserverConfigurationFailsClosed(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		action string
		origin string
		bundle string
		want   string
	}{
		{name: "unknown command", action: "invalid", want: "unknown execution evidence helper command"},
		{name: "plaintext", action: "observe", origin: "http://legacy.internal", want: "requires a trusted HTTPS origin"},
		{name: "missing trust bundle", action: "observe", origin: "https://coyote.internal", bundle: "missing", want: "load execution evidence CA"},
		{name: "invalid workload identity", action: "observe", origin: "https://coyote.internal", want: "requires execution job and Pod identity"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("COYOTE_EXECUTION_EVIDENCE_ORIGIN", scenario.origin)
			bundle := ""
			if scenario.bundle != "" {
				bundle = filepath.Join(t.TempDir(), scenario.bundle)
			}
			t.Setenv("COYOTE_EXECUTION_EVIDENCE_CA_FILE", bundle)
			t.Setenv(workspaceHelperExecutionJobID, "")
			handled, err := runWorkspaceHelperCommand(t.Context(), []string{"execution-evidence", scenario.action})
			if !handled || err == nil || !strings.Contains(err.Error(), scenario.want) {
				t.Fatalf("handled=%t error=%v want %q", handled, err, scenario.want)
			}
		})
	}
}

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
	"syscall"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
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
	if len(authority.observed) != 2 {
		t.Fatalf("expected start and terminal observations, got %d", len(authority.observed))
	}
	started, terminal := <-authority.observed, <-authority.observed
	if started.Kind != domain.EvidenceCommandStarted || terminal.Kind != domain.EvidenceCommandExited || terminal.ExitCode == nil || *terminal.ExitCode != expectedExit {
		t.Fatalf("expected literal exit %d across the bridge, got %+v and %+v", expectedExit, started, terminal)
	}
}

type observerClientFixture struct {
	launches    []executionprotocol.LaunchRequest
	observed    []domain.ExecutionEvidenceFact
	exchanges   []executionprotocol.ExchangeRequest
	exchangeErr func(int) error
	launchError func(attempt int) error
	observeErr  func(attempt int) error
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
	observer := &executionObserver{client: client, jobID: uuid.NewString(), podUID: "pod", readToken: func(role domain.WorkspaceHelperRole) (string, error) {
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
	if err := errors.Join(encoder.Encode(started), encoder.Encode(terminal), connection.CloseWrite()); err != nil {
		t.Fatal(err)
	}
	readObserverMarker(t, connection, executionprotocol.LocalAck)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if len(client.launches) != 2 || client.launches[0] != client.launches[1] || len(client.observed) != 3 || len(client.exchanges) != 3 ||
		client.observed[0] != started || client.observed[1] != started || client.observed[2] != terminal {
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
					connection.CloseWrite(),
				); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.wantAck {
				readObserverMarker(t, connection, executionprotocol.LocalAck)
			} else {
				var marker [1]byte
				if _, err := io.ReadFull(connection, marker[:]); !errors.Is(err, io.EOF) {
					t.Fatalf("failed authorization received marker %d: %v", marker[0], err)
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
		name   string
		launch bool
		fact   domain.ExecutionEvidenceKind
		phase  domain.ExecutionSupervisorPhase
		want   string
	}{
		{name: "grant failed", want: "launch was not acknowledged"},
		{name: "launcher lost before observation", launch: true, want: "without an authoritative command result"},
		{name: "invalid observation order", launch: true, fact: domain.EvidenceCommandSignaled, want: "unexpected launcher observation order"},
		{name: "supervisor failure missing start", launch: true, fact: domain.EvidenceSupervisorFailed, phase: domain.EvidenceDuringCommand, want: "unexpected launcher observation order"},
		{name: "persistence failed", launch: true, fact: domain.EvidenceCommandStarted, want: "observation was not acknowledged"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			reject := &executionprotocol.StatusError{Status: http.StatusConflict}
			client := &observerClientFixture{observeErr: func(int) error { return reject }}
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

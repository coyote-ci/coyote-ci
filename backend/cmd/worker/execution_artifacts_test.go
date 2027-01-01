package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/executionprotocol"
	"github.com/google/uuid"
)

type artifactScannerClient struct {
	plan       domain.ExecutionArtifactPlan
	scope      domain.ExecutionArtifactScope
	admissions []domain.ExecutionArtifactUpload
	seals      []domain.ExecutionArtifactSeal
	failures   []domain.ExecutionArtifactScopeRef
	upload     func(context.Context, domain.ExecutionArtifactUpload, io.Reader) (domain.ExecutionArtifactAck, error)
	readAck    func(domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error)
	scopeCalls int
}

func (client *artifactScannerClient) ArtifactPlan(context.Context, string) (domain.ExecutionArtifactPlan, error) {
	return client.plan, nil
}
func (client *artifactScannerClient) ArtifactScope(_ context.Context, _ string, request domain.ExecutionArtifactScopeRequest) (domain.ExecutionArtifactScope, error) {
	client.scopeCalls++
	if request != client.scope.ExecutionArtifactScopeRequest {
		return domain.ExecutionArtifactScope{}, errors.New("scope is outside frozen plan")
	}
	return client.scope, nil
}
func (client *artifactScannerClient) ArtifactAdmit(_ context.Context, _ string, upload domain.ExecutionArtifactUpload) error {
	client.admissions = append(client.admissions, upload)
	return nil
}
func (client *artifactScannerClient) ArtifactUpload(ctx context.Context, _ string, upload domain.ExecutionArtifactUpload, source io.Reader) (domain.ExecutionArtifactAck, error) {
	return client.upload(ctx, upload, source)
}
func (client *artifactScannerClient) ArtifactAck(_ context.Context, _ string, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	return client.readAck(upload)
}
func (client *artifactScannerClient) ArtifactSeal(_ context.Context, _ string, seal domain.ExecutionArtifactSeal) error {
	client.seals = append(client.seals, seal)
	return nil
}
func (client *artifactScannerClient) ArtifactFail(_ context.Context, _ string, scope domain.ExecutionArtifactScopeRef) error {
	client.failures = append(client.failures, scope)
	return nil
}

func newArtifactScannerFixture() (*executionObserver, *artifactScannerClient) {
	digest := strings.Repeat("a", 64)
	return &executionObserver{client: &observerClientFixture{}, jobID: uuid.NewString(), podUID: "pod", readToken: func(role domain.WorkspaceHelperRole) (string, error) {
		return "projected-" + string(role), nil
	}}, &artifactScannerClient{
		plan: domain.ExecutionArtifactPlan{Digest: digest, ScopeCount: 1},
		scope: domain.ExecutionArtifactScope{ExecutionArtifactScopeRequest: domain.ExecutionArtifactScopeRequest{PlanDigest: digest},
			ExecutionArtifactDefinition: domain.ExecutionArtifactDefinition{Patterns: []string{"**"}}},
	}
}

func artifactScanFile(t *testing.T, root, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionArtifactScannerAccountsForItsOwnObservations(t *testing.T) {
	root := t.TempDir()
	artifactScanFile(t, root, "b", "second")
	artifactScanFile(t, root, "a", "")
	if err := os.Symlink(filepath.Join(root, "b"), filepath.Join(root, "skip")); err != nil {
		t.Fatal(err)
	}
	observer, client := newArtifactScannerFixture()
	var recovered int
	client.upload = func(_ context.Context, upload domain.ExecutionArtifactUpload, source io.Reader) (domain.ExecutionArtifactAck, error) {
		if body, err := io.ReadAll(source); err != nil || int64(len(body)) != upload.Size {
			t.Fatalf("uploaded wrong bytes: %q %v", body, err)
		}
		return domain.ExecutionArtifactAck{}, io.ErrUnexpectedEOF
	}
	client.readAck = func(upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
		recovered++
		return domain.ExecutionArtifactAck{ExecutionArtifactUpload: upload, ArtifactID: uuid.NewString()}, nil
	}
	if err := observer.collectArtifacts(t.Context(), t.Context(), client, root); err != nil {
		t.Fatal(err)
	}
	digest := domain.NewExecutionArtifactDigest("entries")
	for index, spec := range []struct{ path, content string }{{"a", ""}, {"b", "second"}} {
		sum := sha256.Sum256([]byte(spec.content))
		entry := domain.ExecutionArtifactEntry{Ordinal: int64(index), Size: int64(len(spec.content)), LogicalPath: spec.path, Checksum: hex.EncodeToString(sum[:])}
		domain.AppendExecutionArtifactEntry(digest, entry)
		if len(client.admissions) != 2 || client.admissions[index].ExecutionArtifactEntry != entry {
			t.Fatalf("observations did not match expected workspace entries: %+v", client.admissions)
		}
	}
	if recovered != 2 || len(client.seals) != 1 || len(client.failures) != 0 || client.seals[0].Count != 2 || client.seals[0].Digest != domain.ExecutionArtifactDigestHex(digest) {
		t.Fatalf("invalid ordered seal or recovery: %+v, recoveries=%d", client.seals, recovered)
	}
}

func TestExecutionArtifactScannerSpillsLargeDirectoryInOrdinalOrder(t *testing.T) {
	workspace := t.TempDir()
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	const fileCount = 3*artifactDirectoryChunk + 1
	for index := fileCount - 1; index >= 0; index-- {
		artifactScanFile(t, workspace, fmt.Sprintf("file-%04d", index), "")
	}
	if err := os.Mkdir(filepath.Join(workspace, "out"), 0700); err != nil {
		t.Fatal(err)
	}
	artifactScanFile(t, workspace, "a\nb", "")
	artifactScanFile(t, workspace, "out/z", "")
	artifactScanFile(t, workspace, "out.txt", "")
	want := []string{"a\nb"}
	for index := range fileCount {
		want = append(want, fmt.Sprintf("file-%04d", index))
	}
	want = append(want, "out/z", "out.txt")
	for _, abort := range []bool{false, true} {
		observer, client := newArtifactScannerFixture()
		client.upload = func(_ context.Context, upload domain.ExecutionArtifactUpload, _ io.Reader) (domain.ExecutionArtifactAck, error) {
			if upload.Ordinal == 0 {
				entries, err := os.ReadDir(scratch)
				if err != nil || len(entries) != 1 {
					t.Fatalf("expected a private spill directory during upload: %v, %v", entries, err)
				}
			}
			if abort {
				return domain.ExecutionArtifactAck{}, &executionprotocol.StatusError{Status: http.StatusConflict}
			}
			return domain.ExecutionArtifactAck{ExecutionArtifactUpload: upload, ArtifactID: uuid.NewString()}, nil
		}
		scanErr := observer.collectArtifacts(t.Context(), t.Context(), client, workspace)
		if entries, scratchErr := os.ReadDir(scratch); scratchErr != nil || len(entries) != 0 {
			t.Fatalf("spill files were not cleaned up: %v, %v", entries, scratchErr)
		}
		if abort {
			if scanErr == nil || len(client.seals) != 0 || len(client.failures) != 1 || len(client.admissions) != 1 {
				t.Fatalf("failed upload did not abort traversal: %v, admissions=%d, seals=%v, failures=%v", scanErr, len(client.admissions), client.seals, client.failures)
			}
			continue
		}
		if scanErr != nil || len(client.seals) != 1 || client.seals[0].Count != int64(len(want)) || len(client.admissions) != len(want) {
			t.Fatalf("large directory did not seal: %v, admissions=%d, seals=%v", scanErr, len(client.admissions), client.seals)
		}
		for index, upload := range client.admissions {
			if upload.Ordinal != int64(index) || upload.LogicalPath != want[index] {
				t.Fatalf("entry %d: got (%d, %q), want %q", index, upload.Ordinal, upload.LogicalPath, want[index])
			}
		}
	}
}

func TestExecutionArtifactScannerOnlySealsCleanTraversal(t *testing.T) {
	for _, name := range []string{"empty plan", "empty scope", "prior seal", "bad scope", "missing root", "invalid path", "mismatched ack", "denied upload", "interrupted"} {
		t.Run(name, func(t *testing.T) {
			observer, client := newArtifactScannerFixture()
			root := t.TempDir()
			start, cancelStart := context.WithCancel(t.Context())
			defer cancelStart()
			client.upload = func(ctx context.Context, upload domain.ExecutionArtifactUpload, _ io.Reader) (domain.ExecutionArtifactAck, error) {
				switch name {
				case "mismatched ack":
					upload.Checksum = strings.Repeat("b", 64)
				case "denied upload":
					return domain.ExecutionArtifactAck{}, &executionprotocol.StatusError{Status: http.StatusConflict}
				case "interrupted":
					cancelStart()
					if ctx.Err() != nil {
						t.Fatal("admitted upload did not get a drain context")
					}
				}
				return domain.ExecutionArtifactAck{ExecutionArtifactUpload: upload, ArtifactID: uuid.NewString()}, nil
			}
			var wantScopes, wantSeals, wantFailures, wantAdmissions = 1, 0, 0, 0
			switch name {
			case "empty plan":
				client.plan.ScopeCount, wantScopes = 0, 0
			case "empty scope":
				wantSeals = 1
			case "prior seal":
				client.scope.Seal = &domain.ExecutionArtifactSummary{}
			case "bad scope":
				client.scope.Patterns = nil
			case "missing root":
				root, wantFailures = filepath.Join(root, "missing"), 1
			case "invalid path":
				artifactScanFile(t, root, "space ", "data")
				wantFailures = 1
			default:
				artifactScanFile(t, root, "a", "data")
				artifactScanFile(t, root, "b", "untouched")
				wantFailures, wantAdmissions = 1, 1
			}
			err := observer.collectArtifacts(start, t.Context(), client, root)
			if (err != nil) != (wantFailures > 0 || name == "bad scope") || client.scopeCalls != wantScopes || len(client.seals) != wantSeals || len(client.failures) != wantFailures || len(client.admissions) != wantAdmissions {
				t.Fatalf("scan outcome: err=%v scopes=%d seals=%d failures=%d uploads=%d", err, client.scopeCalls, len(client.seals), len(client.failures), len(client.admissions))
			}
			if wantSeals == 1 && (client.seals[0].Count != 0 || client.seals[0].Digest != domain.ExecutionArtifactDigestHex(domain.NewExecutionArtifactDigest("entries"))) {
				t.Fatalf("invalid zero-output seal: %+v", client.seals[0])
			}
		})
	}
}

func TestExecutionArtifactObserverRequiresDurableQuiescenceAfterFailure(t *testing.T) {
	for _, readiness := range []domain.ExecutionEvidenceKind{"", domain.EvidenceWorkspaceQuiesced, domain.EvidenceSupervisorFailed} {
		t.Run("readiness="+string(readiness), func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "coyote-artifact-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			address := &net.UnixAddr{Name: filepath.Join(root, "control.sock"), Net: "unix"}
			listener, err := net.ListenUnix("unix", address)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			launcher, err := net.DialUnix("unix", nil, address)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = launcher.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			if deadlineErr := launcher.SetDeadline(deadline); deadlineErr != nil {
				t.Fatal(deadlineErr)
			}
			connection, err := listener.AcceptUnix()
			if err != nil {
				t.Fatal(err)
			}
			observer, scanner := newArtifactScannerFixture()
			observations, ok := observer.client.(*observerClientFixture)
			if !ok {
				t.Fatalf("unexpected observer client type: %T", observer.client)
			}
			var stages []string
			observer.afterCommand = func(_, _ context.Context, _ domain.ExecutionEvidenceFact) error {
				stages = append(stages, "workspace")
				return nil
			}
			observer.afterQuiescence = func(start, drain context.Context) error {
				stages = append(stages, "artifacts")
				if last := observations.observed[len(observations.observed)-1]; last.Kind != domain.EvidenceWorkspaceQuiesced {
					return errors.New("collection ran without durable quiescence")
				}
				return observer.collectArtifacts(start, drain, scanner, root)
			}
			observer.afterArtifacts = func(_, _ context.Context, _ domain.ExecutionEvidenceFact) {
				stages = append(stages, "cache")
			}
			result := make(chan error, 1)
			go func() {
				defer func() { _ = connection.Close() }()
				result <- observer.serve(ctx, connection, uuid.NewString(), time.Second)
			}()
			readObserverMarker(t, launcher, executionprotocol.LocalGrant)
			now, code := time.Now().UTC(), 17
			facts := []domain.ExecutionEvidenceFact{{Kind: domain.EvidenceCommandStarted, ObservedAt: now}, {Kind: domain.EvidenceCommandExited, ObservedAt: now, ExitCode: &code}}
			if readiness != "" {
				fact := domain.ExecutionEvidenceFact{Kind: readiness, ObservedAt: now}
				if readiness == domain.EvidenceSupervisorFailed {
					fact.Phase = domain.EvidenceAfterCommand
				}
				facts = append(facts, fact)
			}
			encoder := json.NewEncoder(launcher)
			for _, fact := range facts {
				if encodeErr := encoder.Encode(fact); encodeErr != nil {
					t.Fatal(encodeErr)
				}
			}
			if closeErr := launcher.CloseWrite(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if readiness != "" {
				readObserverMarker(t, launcher, executionprotocol.LocalAck)
			}
			if runErr := <-result; (runErr != nil) != (readiness == "") || (len(scanner.seals) == 1) != (readiness == domain.EvidenceWorkspaceQuiesced) {
				t.Fatalf("unexpected collection outcome: seals=%+v err=%v", scanner.seals, runErr)
			}
			wantStages := ""
			switch readiness {
			case domain.EvidenceWorkspaceQuiesced:
				wantStages = "workspace,artifacts,cache"
			case domain.EvidenceSupervisorFailed:
				wantStages = "workspace,cache"
			}
			if got := strings.Join(stages, ","); got != wantStages {
				t.Fatalf("post-command order: got %q, want %q", got, wantStages)
			}
		})
	}
}

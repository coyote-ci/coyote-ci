package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	workspacepkg "github.com/coyote-ci/coyote-ci/backend/internal/workspace"
)

func TestBoundedHelperRetry(t *testing.T) {
	calls := 0
	err := retryHelperOperation(t.Context(), func(context.Context) error {
		calls++
		if calls == 1 {
			return helperHTTPError("publish", 425)
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatal(calls, err)
	}
	calls = 0
	err = retryHelperOperation(t.Context(), func(context.Context) error { calls++; return helperHTTPError("publish", 401) })
	if err == nil || calls != 1 {
		t.Fatal(calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := retryHelperOperation(ctx, func(context.Context) error { return errLeaseTransition }); err != context.Canceled {
		t.Fatal(err)
	}
	deadline, stop := context.WithTimeout(t.Context(), 1)
	defer stop()
	if err := retryHelperOperation(deadline, func(context.Context) error { return errLeaseTransition }); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
}

func TestDownloadAndRestoreWorkspace(t *testing.T) {
	sourceRoot := t.TempDir()
	if writeErr := os.WriteFile(filepath.Join(sourceRoot, "input.txt"), []byte("prepared"), 0o644); writeErr != nil {
		t.Fatalf("write source file: %v", writeErr)
	}
	archive, publication, archiveErr := workspacepkg.ArchiveDirectory(context.Background(), sourceRoot)
	if archiveErr != nil {
		t.Fatalf("archive source: %v", archiveErr)
	}
	defer func() { _ = archive.Close() }()
	payload, readErr := io.ReadAll(archive)
	if readErr != nil {
		t.Fatalf("read archive: %v", readErr)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/internal/workspace-helper/prepare" || r.Header.Get("Authorization") != "Bearer capability" {
			t.Errorf("unexpected prepare request path=%s authorization=%q", r.URL.Path, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Digest", publication.ContentDigest)
		w.Header().Set("Content-Length", ""+strconv.FormatInt(int64(len(payload)), 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	destination := filepath.Join(t.TempDir(), "workspace")
	if restoreErr := downloadAndRestoreWorkspace(context.Background(), server.URL, "capability", "execution-job", "pod", destination); restoreErr != nil {
		t.Fatalf("download and restore: %v", restoreErr)
	}
	contents, readErr := os.ReadFile(filepath.Join(destination, "input.txt"))
	if readErr != nil {
		t.Fatalf("read restored file: %v", readErr)
	}
	if string(contents) != "prepared" {
		t.Fatalf("restored contents = %q, want prepared", contents)
	}
}

func TestRunWorkspacePrepareExchangesCapabilityAndRestoresWorkspace(t *testing.T) {
	archive, publication := workspacePrepareArchiveForTest(t, "prepared")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/internal/workspace-helper/capabilities":
			if r.Header.Get("Authorization") != "Bearer projected-token" {
				t.Fatalf("exchange authorization = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"data":{"capability":"prepare-capability"}}`))
		case "/api/internal/workspace-helper/prepare":
			if r.Header.Get("Authorization") != "Bearer prepare-capability" {
				t.Fatalf("prepare authorization = %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Digest", publication.ContentDigest)
			w.Header().Set("Content-Length", strconv.FormatInt(int64(len(archive)), 10))
			_, _ = w.Write(archive)
		default:
			t.Fatalf("unexpected request path %q", r.URL.Path)
		}
	}))
	defer server.Close()
	tokenPath := filepath.Join(t.TempDir(), "projected-token")
	if writeErr := os.WriteFile(tokenPath, []byte("projected-token\n"), 0o600); writeErr != nil {
		t.Fatalf("write projected token: %v", writeErr)
	}
	destination := filepath.Join(t.TempDir(), "workspace")
	terminationPath := filepath.Join(t.TempDir(), "termination-log")
	t.Setenv(workspaceHelperAPIURL, server.URL)
	t.Setenv(workspaceHelperTokenPath, tokenPath)
	t.Setenv(workspaceHelperExecutionJobID, "execution-job")
	t.Setenv(workspaceHelperPodUID, "pod")
	t.Setenv(workspaceHelperDestination, destination)
	if prepareErr := runWorkspacePrepareCommand(t.Context(), terminationPath); prepareErr != nil {
		t.Fatalf("run workspace prepare: %v", prepareErr)
	}
	if _, statErr := os.Stat(terminationPath); !os.IsNotExist(statErr) {
		t.Fatalf("successful prepare must not write a diagnostic: %v", statErr)
	}
	contents, readErr := os.ReadFile(filepath.Join(destination, "input.txt"))
	if readErr != nil || string(contents) != "prepared" {
		t.Fatalf("restored contents=%q err=%v", contents, readErr)
	}
}

func TestWorkspacePrepareCapabilityConnectionTimeoutTerminationDiagnostic(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if writeErr := os.WriteFile(tokenPath, []byte("projected-secret"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	destination := filepath.Join(t.TempDir(), "workspace")
	terminationPath := filepath.Join(t.TempDir(), "termination-log")
	t.Setenv(workspaceHelperAPIURL, "http://internal-node.example:8080")
	t.Setenv(workspaceHelperTokenPath, tokenPath)
	t.Setenv(workspaceHelperExecutionJobID, "job")
	t.Setenv(workspaceHelperPodUID, "pod")
	t.Setenv(workspaceHelperDestination, destination)
	dials := 0
	transport := &http.Transport{DialContext: func(_ context.Context, network, address string) (net.Conn, error) {
		dials++
		if address != "internal-node.example:8080" {
			t.Errorf("unexpected dial target: %q", address)
		}
		return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("%w: projected-secret\n", os.ErrDeadlineExceeded)}
	}}
	previous := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: transport}
	t.Cleanup(func() { http.DefaultClient = previous })

	prepareErr := runWorkspacePrepareCommand(t.Context(), terminationPath)
	message, readErr := os.ReadFile(terminationPath)
	if prepareErr == nil || prepareErr.Error() != workspacepkg.PrepareCapabilityConnectTimeout.Message() || readErr != nil || string(message) != string(workspacepkg.PrepareCapabilityConnectTimeout) || dials != 1 {
		t.Fatalf("err=%v termination=%q readErr=%v dials=%d", prepareErr, message, readErr, dials)
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("failed acquisition must not materialize workspace: %v", statErr)
	}
}

func TestWorkspacePrepareDownloadAllowsOnlyControlledErrorCodes(t *testing.T) {
	for _, test := range []struct {
		name, body string
		want       workspacepkg.PrepareDiagnostic
	}{
		{"revision", `{"error":{"code":"workspace_revision_unavailable","message":"signed-url-secret"}}`, workspacepkg.PrepareRevisionUnavailable},
		{"checkout", `{"error":{"code":"workspace_source_checkout_failed","message":"provider-token"}}`, workspacepkg.PrepareSourceCheckoutFailed},
		{"unknown", `{"error":{"code":"arbitrary-secret"}}`, workspacepkg.PrepareDownloadFailed},
		{"oversized", strings.Repeat(" ", 1024) + `{"error":{"code":"workspace_revision_unavailable"}}`, workspacepkg.PrepareDownloadFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			if restoreErr := downloadAndRestoreWorkspace(t.Context(), server.URL, "capability", "job", "pod", t.TempDir()); restoreErr == nil || restoreErr.Error() != test.want.Message() {
				t.Fatalf("got %v, want %q", restoreErr, test.want.Message())
			}
		})
	}
}

func TestRunWorkspacePrepareRejectsMissingConfiguration(t *testing.T) {
	t.Setenv(workspaceHelperAPIURL, "")
	for _, test := range []struct {
		name          string
		missingParent bool
	}{
		{name: "writes fallback"},
		{name: "unwritable path", missingParent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if test.missingParent {
				root = filepath.Join(root, "missing")
			}
			terminationPath := filepath.Join(root, "termination-log")
			want := workspacepkg.PrepareUnexpectedFailure
			if prepareErr := runWorkspacePrepareCommand(t.Context(), terminationPath); prepareErr == nil || prepareErr.Error() != want.Message() {
				t.Fatalf("expected safe configuration error, got %v", prepareErr)
			}
			message, readErr := os.ReadFile(terminationPath)
			if test.missingParent {
				if !os.IsNotExist(readErr) {
					t.Fatalf("expected missing termination log, got %v", readErr)
				}
			} else if readErr != nil || string(message) != string(want) {
				t.Fatalf("termination diagnostic=%q readErr=%v", message, readErr)
			}
		})
	}
}

func TestRunWorkspacePrepareRejectsUnreadableAndEmptyTokens(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		tokenPath string
		token     string
	}{
		{name: "unreadable", tokenPath: filepath.Join(t.TempDir(), "missing-token")},
		{name: "empty", tokenPath: filepath.Join(t.TempDir(), "token"), token: " \n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.token != "" {
				if writeErr := os.WriteFile(testCase.tokenPath, []byte(testCase.token), 0o600); writeErr != nil {
					t.Fatalf("write token: %v", writeErr)
				}
			}
			t.Setenv(workspaceHelperAPIURL, "http://example.test")
			t.Setenv(workspaceHelperTokenPath, testCase.tokenPath)
			t.Setenv(workspaceHelperExecutionJobID, "job")
			t.Setenv(workspaceHelperPodUID, "pod")
			t.Setenv(workspaceHelperDestination, filepath.Join(t.TempDir(), "workspace"))
			if prepareErr := runWorkspacePrepare(context.Background()); prepareErr == nil {
				t.Fatal("expected token error")
			}
		})
	}
}

func TestExchangeWorkspacePrepareCapabilityRejectsFailedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	if _, exchangeErr := exchangeWorkspacePrepareCapability(context.Background(), server.URL, "projected", "job", "pod"); exchangeErr == nil {
		t.Fatal("expected exchange failure")
	}
}

func TestExchangeWorkspacePrepareCapabilityRejectsInvalidResponses(t *testing.T) {
	for _, responseBody := range []string{"{", `{"data":{}}`} {
		t.Run(responseBody, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(responseBody))
			}))
			defer server.Close()
			if _, exchangeErr := exchangeWorkspacePrepareCapability(context.Background(), server.URL, "projected", "job", "pod"); exchangeErr == nil {
				t.Fatal("expected invalid exchange response error")
			}
		})
	}
}

func TestDownloadAndRestoreWorkspaceRejectsMissingIntegrityMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("archive"))
	}))
	defer server.Close()
	if restoreErr := downloadAndRestoreWorkspace(context.Background(), server.URL, "capability", "job", "pod", filepath.Join(t.TempDir(), "workspace")); restoreErr == nil {
		t.Fatal("expected missing metadata error")
	}
}

func TestDownloadAndRestoreWorkspaceRejectsHTTPFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	if restoreErr := downloadAndRestoreWorkspace(context.Background(), server.URL, "capability", "job", "pod", filepath.Join(t.TempDir(), "workspace")); restoreErr == nil {
		t.Fatal("expected HTTP failure")
	}
}

func TestDownloadAndRestoreWorkspaceRejectsAuthoritativeDigestMismatch(t *testing.T) {
	_, publicationA := workspacePrepareArchiveForTest(t, "source-a")
	archiveB, publicationB := workspacePrepareArchiveForTest(t, "source-b")
	if publicationA.ContentDigest == publicationB.ContentDigest {
		t.Fatal("expected distinct archive digests")
	}
	server := workspacePrepareServerForTest(t, archiveB, publicationA.ContentDigest, int64(len(archiveB)))
	defer server.Close()
	destination := filepath.Join(t.TempDir(), "workspace")
	if restoreErr := downloadAndRestoreWorkspace(context.Background(), server.URL, "capability", "execution-job", "pod", destination); restoreErr == nil || restoreErr.Error() != workspacepkg.PrepareRestoreFailed.Message() {
		t.Fatal("expected digest mismatch")
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("destination was promoted: %v", statErr)
	}
}

func TestDownloadAndRestoreWorkspaceRejectsAuthoritativeSizeMismatch(t *testing.T) {
	archive, publication := workspacePrepareArchiveForTest(t, "source")
	server := workspacePrepareServerForTest(t, archive, publication.ContentDigest, int64(len(archive))+1)
	defer server.Close()
	destination := filepath.Join(t.TempDir(), "workspace")
	if restoreErr := downloadAndRestoreWorkspace(context.Background(), server.URL, "capability", "execution-job", "pod", destination); restoreErr == nil || restoreErr.Error() != workspacepkg.PrepareDownloadFailed.Message() {
		t.Fatal("expected size mismatch")
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("destination was promoted: %v", statErr)
	}
}

func workspacePrepareArchiveForTest(t *testing.T, contents string) ([]byte, domain.WorkspaceRevisionPublication) {
	t.Helper()
	sourceRoot := t.TempDir()
	if writeErr := os.WriteFile(filepath.Join(sourceRoot, "input.txt"), []byte(contents), 0o644); writeErr != nil {
		t.Fatalf("write source file: %v", writeErr)
	}
	archive, publication, archiveErr := workspacepkg.ArchiveDirectory(context.Background(), sourceRoot)
	if archiveErr != nil {
		t.Fatalf("archive source: %v", archiveErr)
	}
	defer func() { _ = archive.Close() }()
	payload, readErr := io.ReadAll(archive)
	if readErr != nil {
		t.Fatalf("read archive: %v", readErr)
	}
	return payload, publication
}

func workspacePrepareServerForTest(t *testing.T, archive []byte, digest string, size int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Digest", digest)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archive)
	}))
}

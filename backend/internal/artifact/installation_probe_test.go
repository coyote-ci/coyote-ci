package artifact

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

func TestInstallationFilesystemProbe(t *testing.T) {
	root := t.TempDir()
	store := NewFilesystemStore(root)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := store.ProbeInstallationAccess(ctx); err == nil {
		t.Fatal("canceled probe succeeded")
	}
	if err := NewFilesystemStore(filepath.Join(root, "missing")).ProbeInstallationAccess(t.Context()); err == nil {
		t.Fatal("probe created a missing deployment resource")
	}
	for range 2 {
		if err := store.ProbeInstallationAccess(t.Context()); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatalf("probe left files: %v (%v)", entries, err)
		}
	}
	reserved := filepath.Join(root, installationProbeKey)
	if err := os.WriteFile(reserved, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.ProbeInstallationAccess(t.Context()); err == nil {
		t.Fatal("probe accepted an occupied key")
	}
	if contents, err := os.ReadFile(reserved); err != nil || string(contents) != "existing" {
		t.Fatalf("probe modified existing data: %q (%v)", contents, err)
	}
}

func TestInstallationGCSProbe(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		body         string
		deleteStatus int
		wantFailure  bool
	}{
		{name: "success", body: installationProbeContents, deleteStatus: http.StatusNoContent},
		{name: "read_mismatch", body: "wrong", deleteStatus: http.StatusNoContent, wantFailure: true},
		{name: "cleanup_denied", body: installationProbeContents, deleteStatus: http.StatusForbidden, wantFailure: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var writes, reads, deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				query := request.URL.Query()
				switch request.Method {
				case http.MethodPost:
					writes.Add(1)
					if query.Get("ifGenerationMatch") != "0" {
						t.Error("probe write is not create-only")
					}
					response.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(response, `{"name":"prefix/%s","bucket":"bucket","generation":"42","crc32c":"ObrTfg=="}`, installationProbeKey)
				case http.MethodGet:
					reads.Add(1)
					if query.Get("generation") != "42" {
						t.Error("probe did not read its generation")
					}
					_, _ = fmt.Fprint(response, scenario.body)
				case http.MethodDelete:
					deletes.Add(1)
					if query.Get("generation") != "42" {
						t.Error("probe did not delete its generation")
					}
					response.WriteHeader(scenario.deleteStatus)
				default:
					t.Errorf("unexpected probe request: %s", request.Method)
				}
			}))
			defer server.Close()
			client, err := storage.NewClient(t.Context(), option.WithEndpoint(server.URL), option.WithoutAuthentication(), storage.WithJSONReads())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			store, storeErr := NewGCSStore(client, GCSStoreConfig{Bucket: "bucket", Prefix: "prefix"})
			if storeErr != nil {
				t.Fatal(storeErr)
			}
			if probeErr := store.ProbeInstallationAccess(t.Context()); (probeErr != nil) != scenario.wantFailure {
				t.Fatalf("probe error = %v, want failure %v", probeErr, scenario.wantFailure)
			}
			if writes.Load() != 1 || reads.Load() != 1 || deletes.Load() != 1 {
				t.Fatalf("requests: writes %d, reads %d, deletes %d", writes.Load(), reads.Load(), deletes.Load())
			}
		})
	}
}

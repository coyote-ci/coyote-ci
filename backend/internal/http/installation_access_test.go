package http

import (
	nethttp "net/http"
	"net/http/httptest"
	"testing"
)

func TestInstallationAccessProbeOnlyUntilConfirmed(t *testing.T) {
	confirmed := false
	gate := GateInstallationAccess(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusNoContent)
	}), func() bool { return confirmed }, "/healthz", "/api/readyz")
	for _, test := range []struct {
		method, path string
		probe        bool
	}{
		{"GET", "/healthz", true}, {"HEAD", "/api/readyz", true},
		{"POST", "/healthz", false}, {"GET", "/healthz/extra", false},
		{"GET", "/%68ealthz", false}, {"GET", "/api/../healthz", false},
		{"GET", "/api/public/projects", false}, {"GET", "/api/builds", false},
		{"POST", "/api/internal/workspace-helper/capabilities", false},
		{"POST", "/api/internal/workspace-helper/publish", false},
		{"POST", "/api/events/push", false}, {"POST", "/api/webhooks/github/apps/fixture", false},
		{"GET", "/debug/vars", false}, {"GET", "/swagger/doc.json", false},
		{"GET", "/auth/recovery/login", false}, {"POST", "/api/setup", false}, {"POST", "/mcp", false},
	} {
		req := httptest.NewRequest(test.method, test.path, nil)
		response := httptest.NewRecorder()
		gate.ServeHTTP(response, req)
		if test.probe && response.Code != nethttp.StatusNoContent || !test.probe && (response.Code != nethttp.StatusServiceUnavailable || response.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("%s %s: unexpected response %d", test.method, test.path, response.Code)
		}
	}
	confirmed = true
	response := httptest.NewRecorder()
	gate.ServeHTTP(response, httptest.NewRequest("GET", "/api/builds", nil))
	if response.Code != nethttp.StatusNoContent {
		t.Fatalf("confirmed installation did not reach handler: %d", response.Code)
	}
}

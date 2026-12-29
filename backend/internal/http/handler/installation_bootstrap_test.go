package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type setupSessionStub struct {
	code, cookie string
	expires      time.Time
	err          error
}

func (stub *setupSessionStub) Redeem(_ context.Context, code string) (string, time.Time, error) {
	stub.code = code
	return "setup-token", stub.expires, stub.err
}

func (stub *setupSessionStub) Validate(_ context.Context, cookie string) (time.Time, error) {
	stub.cookie = cookie
	return stub.expires, stub.err
}

func TestInstallationSetupHTTP(t *testing.T) {
	const origin = "https://ci.example"
	stub := &setupSessionStub{expires: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	for _, invalid := range []string{"http://ci.example", "https://ci.example/path", "https://user@ci.example", "https://%"} {
		if _, err := NewInstallationSetupHandler(stub, invalid); err == nil {
			t.Fatal("accepted invalid public origin")
		}
	}
	for _, row := range []struct {
		name, method, path, body, host, contentType string
		origins, cookies                            []string
		err                                         error
		want                                        int
	}{
		{name: "unknown path", path: "/api/setup/config", want: 503},
		{name: "encoded path", path: "/api/setup/%73ession", want: 503},
		{name: "query", path: InstallationSetupPath + "?secret=value", want: 503},
		{name: "empty query", path: InstallationSetupPath + "?", want: 503},
		{name: "wrong host", host: "proxy.internal", want: 403},
		{name: "missing origin", method: "POST", want: 403},
		{name: "cross origin", method: "POST", origins: []string{"https://other.example"}, want: 403},
		{name: "duplicate origin", method: "POST", origins: []string{origin, origin}, want: 403},
		{name: "null origin", method: "POST", origins: []string{"null"}, want: 403},
		{name: "no preflight", method: "OPTIONS", want: 405},
		{name: "form rejected", method: "POST", origins: []string{origin}, contentType: "application/x-www-form-urlencoded", want: 400},
		{name: "bad input", method: "POST", origins: []string{origin}, body: `{"unknown":"test"}`, want: 400},
		{name: "null input", method: "POST", origins: []string{origin}, body: `{"code":null}`, want: 400},
		{name: "duplicate code", method: "POST", origins: []string{origin}, body: `{"code":"test","code":"test"}`, want: 400},
		{name: "trailing JSON", method: "POST", origins: []string{origin}, body: `{"code":"test"}{}`, want: 400},
		{name: "oversized", method: "POST", origins: []string{origin}, body: `{"code":"` + strings.Repeat("x", 256) + `"}`, want: 400},
		{name: "denied redemption", method: "POST", origins: []string{origin}, body: `{"code":"test"}`, err: service.ErrInstallationSetupCredential, want: 401},
		{name: "redeem", method: "POST", origins: []string{origin}, body: `{"code":"test"}`, want: 204},
		{name: "ordinary credentials ignored", cookies: []string{"coyote_session=ordinary", "coyote_recovery=recovery"}, want: 401},
		{name: "ambiguous cookie", cookies: []string{setupCookieName + "=first", setupCookieName + "=second"}, want: 401},
		{name: "stale cookie", cookies: []string{setupCookieName + "=test"}, err: service.ErrInstallationSetupCredential, want: 401},
		{name: "unavailable", cookies: []string{setupCookieName + "=test"}, err: errors.New("internal secret"), want: 503},
		{name: "valid session", cookies: []string{setupCookieName + "=test"}, want: 200},
	} {
		t.Run(row.name, func(t *testing.T) {
			stub.err, stub.code, stub.cookie = row.err, "", ""
			handler, err := NewInstallationSetupHandler(stub, origin)
			if err != nil {
				t.Fatal(err)
			}
			if row.path == "" {
				row.path = InstallationSetupPath
			}
			request := httptest.NewRequest(row.method, origin+row.path, strings.NewReader(row.body))
			if row.host != "" {
				request.Host = row.host
			}
			if row.contentType == "" {
				row.contentType = "application/json"
			}
			request.Header.Set("Content-Type", row.contentType)
			request.Header.Set("Authorization", "Bearer not-a-setup-credential")
			request.Header.Set("X-Forwarded-Host", "ci.example")
			request.Header["Origin"] = row.origins
			request.Header["Cookie"] = row.cookies
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != row.want || response.Header().Get("Cache-Control") != "no-store" ||
				response.Header().Get("Access-Control-Allow-Origin") != "" || strings.Contains(response.Body.String(), "internal secret") {
				t.Fatalf("unexpected status or unsafe response: %d", response.Code)
			}
			cookies := response.Result().Cookies()
			switch row.want {
			case 204:
				if len(cookies) != 1 || stub.code != "test" {
					t.Fatal("redemption did not produce exactly one cookie")
				}
				cookie := cookies[0]
				if cookie.Name != setupCookieName || cookie.Value != "setup-token" || cookie.Path != "/" || cookie.Domain != "" ||
					!cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || !cookie.Expires.Equal(stub.expires) {
					t.Fatal("incorrect setup cookie attributes")
				}
			case 200:
				var body installationSetupSessionResponse
				if decodeErr := json.NewDecoder(response.Body).Decode(&body); decodeErr != nil || !body.ExpiresAt.Equal(stub.expires) || stub.cookie != "test" {
					t.Fatal("invalid setup session response")
				}
			default:
				if len(cookies) != 0 {
					t.Fatal("rejected request issued a cookie")
				}
			}
		})
	}
}

func TestInstallationSetupThrottle(t *testing.T) {
	handler, err := NewInstallationSetupHandler(&setupSessionStub{}, "https://ci.example")
	if err != nil {
		t.Fatal(err)
	}
	for index := range 21 {
		request := httptest.NewRequest("GET", "https://ci.example"+InstallationSetupPath, nil)
		request.RemoteAddr = fmt.Sprintf("192.0.2.1:%d", 1000+index)
		request.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", index+1))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if index < 20 && response.Code != 401 || index == 20 && (response.Code != 429 || response.Header().Get("Retry-After") != "10") {
			t.Fatalf("unexpected direct-peer throttle at request %d: %d", index, response.Code)
		}
	}
	throttle := setupThrottle{seed: maphash.MakeSeed()}
	now := time.Now()
	seen := make(map[uint64]bool)
	for index := 0; len(seen) < 7; index++ {
		peer := fmt.Sprintf("2001:db8::%x", index)
		bucket := maphash.String(throttle.seed, peer) % 256
		if seen[bucket] {
			continue
		}
		seen[bucket] = true
		for range 20 {
			if throttle.allow("["+peer+"]:443", now) != (len(seen) <= 6) {
				t.Fatal("global budget did not cover multiple ingress peers")
			}
		}
	}
	if !throttle.allow("[2001:db8::1]:443", now.Add(setupRateWindow)) {
		t.Fatal("global and peer counters did not reset at the next window")
	}
}

package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestInstallationManagedSession(t *testing.T) {
	manager := newCookieSessionManagerForTest(t, time.Now())
	requestContext := func(epoch int64, intent domain.InstallationIntent, state domain.InstallationLifecycleState) context.Context {
		return service.WithNativeAuthLifecycle(context.Background(), service.NativeAuthLifecycle{
			Policy: domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: epoch, Intent: intent}, State: state,
		})
	}
	ordinary := requestContext(8, domain.InstallationIntentNormal, domain.InstallationInitialized)
	recovery := requestContext(8, domain.InstallationIntentRecovery, domain.InstallationRecovering)
	legacy := context.Background()
	ordinaryResponse, recoveryResponse, legacyResponse := httptest.NewRecorder(), httptest.NewRecorder(), httptest.NewRecorder()
	if err := manager.CreateOIDCSession(ordinary, ordinaryResponse, "human", 3); err != nil {
		t.Fatal(err)
	}
	identity := domain.LocalRecoverySessionIdentity{UserID: "recovery", AuthGeneration: 4, CredentialGeneration: 2}
	if err := manager.CreateRecoverySession(recovery, recoveryResponse, identity); err != nil {
		t.Fatal(err)
	}
	if err := manager.CreateSession(legacyResponse, "human", 3); err != nil {
		t.Fatal(err)
	}
	if err := manager.CreateOIDCSession(recovery, httptest.NewRecorder(), "human", 3); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("ordinary issuance in recovery: %v", err)
	}
	if err := manager.CreateRecoverySession(ordinary, httptest.NewRecorder(), identity); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("recovery issuance in normal intent: %v", err)
	}
	for _, test := range []struct {
		name     string
		ctx      context.Context
		response *httptest.ResponseRecorder
		valid    bool
	}{
		{"ordinary", ordinary, ordinaryResponse, true},
		{"recovery", recovery, recoveryResponse, true},
		{"legacy", legacy, legacyResponse, true},
		{"legacy rejects managed", legacy, ordinaryResponse, false},
		{"managed rejects legacy", ordinary, legacyResponse, false},
		{"stale epoch", requestContext(9, domain.InstallationIntentNormal, domain.InstallationInitialized), ordinaryResponse, false},
		{"same epoch resume", ordinary, recoveryResponse, false},
		{"ordinary class in recovery", recovery, ordinaryResponse, false},
		{"blocked", requestContext(8, domain.InstallationIntentNormal, domain.InstallationBlocked), ordinaryResponse, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/me", nil).WithContext(test.ctx)
			req.AddCookie(test.response.Result().Cookies()[0])
			if _, err := manager.Session(req); (err == nil) != test.valid {
				t.Fatalf("valid = %v, got %v", test.valid, err)
			}
		})
	}
}

func TestNewCookieSessionManager_DefaultsAndValidation(t *testing.T) {
	_, err := NewCookieSessionManager(CookieSessionConfig{})
	if err == nil || err.Error() != "session secret is required" {
		t.Fatalf("expected missing secret error, got %v", err)
	}

	_, err = NewCookieSessionManager(CookieSessionConfig{
		Secret:   "test-session-secret",
		Secure:   false,
		SameSite: http.SameSiteNoneMode,
	})
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if err.Error() != "SameSite=None requires a Secure session cookie" {
		t.Fatalf("unexpected error: %v", err)
	}

	manager, err := NewCookieSessionManager(CookieSessionConfig{Secret: "test-session-secret", SameSite: http.SameSiteDefaultMode})
	if err != nil {
		t.Fatalf("expected manager, got %v", err)
	}
	if manager.cookieName != defaultSessionCookieName {
		t.Fatalf("expected default cookie name %q, got %q", defaultSessionCookieName, manager.cookieName)
	}
	if manager.sameSite != http.SameSiteLaxMode {
		t.Fatalf("expected lax same-site default, got %v", manager.sameSite)
	}
}

func TestParseSameSite(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		expected  http.SameSite
		expectErr bool
	}{
		{name: "default empty", input: "", expected: http.SameSiteLaxMode},
		{name: "lax", input: " lax ", expected: http.SameSiteLaxMode},
		{name: "strict", input: "strict", expected: http.SameSiteStrictMode},
		{name: "none", input: "none", expected: http.SameSiteNoneMode},
		{name: "invalid", input: "off", expected: http.SameSiteDefaultMode, expectErr: true},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			actual, err := ParseSameSite(tc.input)
			if tc.expectErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
			} else if err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
			if actual != tc.expected {
				t.Fatalf("expected same-site %v, got %v", tc.expected, actual)
			}
		})
	}
}

func TestCookieSessionManager_CreateAndReadSession(t *testing.T) {
	now := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	manager := newCookieSessionManagerForTest(t, now)
	manager.secure = true
	manager.sameSite = http.SameSiteStrictMode

	response := httptest.NewRecorder()
	if err := manager.CreateSession(response, " user-1 ", 7); err != nil {
		t.Fatalf("create session failed: %v", err)
	}

	cookies := response.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected one cookie, got %d", len(cookies))
	}
	cookie := cookies[0]
	if cookie.Name != defaultSessionCookieName {
		t.Fatalf("expected cookie name %q, got %q", defaultSessionCookieName, cookie.Name)
	}
	if cookie.Path != "/" {
		t.Fatalf("expected root path, got %q", cookie.Path)
	}
	if !cookie.HttpOnly || !cookie.Secure {
		t.Fatalf("expected secure http-only cookie, got %#v", cookie)
	}
	if cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected strict same-site, got %v", cookie.SameSite)
	}
	if cookie.MaxAge != int(defaultSessionTTL.Seconds()) {
		t.Fatalf("expected max age %d, got %d", int(defaultSessionTTL.Seconds()), cookie.MaxAge)
	}

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(cookie)
	session, err := manager.Session(request)
	if err != nil {
		t.Fatalf("user id failed: %v", err)
	}
	if session.UserID != "user-1" || session.Generation != 7 {
		t.Fatalf("unexpected session: %+v", session)
	}

	clearResponse := httptest.NewRecorder()
	manager.ClearSession(clearResponse)
	clearCookies := clearResponse.Result().Cookies()
	if len(clearCookies) != 1 || clearCookies[0].MaxAge != -1 {
		t.Fatalf("expected expired cookie, got %#v", clearCookies)
	}
	if clearCookies[0].Path != "/" {
		t.Fatalf("expected clear cookie path '/', got %q", clearCookies[0].Path)
	}
}

func TestCookieSessionManager_UserIDRejectsInvalidSessions(t *testing.T) {
	now := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	manager := newCookieSessionManagerForTest(t, now)

	_, err := manager.Session(httptest.NewRequest(http.MethodGet, "/", nil))
	if !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}

	response := httptest.NewRecorder()
	createErr := manager.CreateSession(response, "user-1", 1)
	if createErr != nil {
		t.Fatalf("create session failed: %v", createErr)
	}
	tamperedRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	tampered := *response.Result().Cookies()[0]
	tampered.Value += "tampered"
	tamperedRequest.AddCookie(&tampered)
	_, err = manager.Session(tamperedRequest)
	if !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("expected ErrSessionInvalid for tampered cookie, got %v", err)
	}

	expiredValue, err := manager.encode(Session{UserID: "user-1", Generation: 1, ExpiresAt: now.Add(-time.Minute).Unix()})
	if err != nil {
		t.Fatalf("encode expired session failed: %v", err)
	}
	expiredRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	expiredRequest.AddCookie(&http.Cookie{Name: manager.cookieName, Value: expiredValue})
	_, err = manager.Session(expiredRequest)
	if !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("expected ErrSessionInvalid for expired cookie, got %v", err)
	}

	emptyValue, err := manager.encode(Session{UserID: " ", Generation: 1, ExpiresAt: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("encode empty session failed: %v", err)
	}
	emptyRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	emptyRequest.AddCookie(&http.Cookie{Name: manager.cookieName, Value: emptyValue})
	_, err = manager.Session(emptyRequest)
	if !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("expected ErrSessionInvalid for empty user id, got %v", err)
	}

	if createErr := manager.CreateSession(httptest.NewRecorder(), " ", 1); !errors.Is(createErr, ErrSessionInvalid) {
		t.Fatalf("expected ErrSessionInvalid for blank create session id, got %v", createErr)
	}
	for _, generation := range []any{nil, 0, -1, 1.5, "1"} {
		payload := map[string]any{"user_id": "user-1", "expires_at": now.Add(time.Hour).Unix()}
		if generation != nil {
			payload["generation"] = generation
		}
		value, encodeErr := manager.encode(payload)
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.AddCookie(&http.Cookie{Name: manager.cookieName, Value: value})
		if _, readErr := manager.Session(request); !errors.Is(readErr, ErrSessionInvalid) {
			t.Fatalf("generation %v: %v", generation, readErr)
		}
	}
}

func newCookieSessionManagerForTest(t *testing.T, now time.Time) *CookieSessionManager {
	t.Helper()
	manager, err := NewCookieSessionManager(CookieSessionConfig{
		Secret: "test-session-secret",
		Now: func() time.Time {
			return now
		},
	})
	if err != nil {
		t.Fatalf("create session manager failed: %v", err)
	}
	return manager
}

package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

var ErrSessionNotFound = errors.New("session not found")
var ErrSessionInvalid = errors.New("session invalid")

const (
	defaultSessionCookieName = "coyote_session"
	defaultSessionTTL        = 24 * time.Hour
	localRecoverySessionTTL  = 15 * time.Minute
)

type SessionManager interface {
	CreateSession(w http.ResponseWriter, userID string, generation int64) error
	ClearSession(w http.ResponseWriter)
	Session(r *http.Request) (Session, error)
}

type CookieSessionConfig struct {
	Secret     string
	CookieName string
	Secure     bool
	SameSite   http.SameSite
	Now        func() time.Time
}

type CookieSessionManager struct {
	secret     []byte
	cookieName string
	secure     bool
	sameSite   http.SameSite
	now        func() time.Time
	sessionTTL time.Duration
}

type Session struct {
	UserID             string          `json:"user_id"`
	ExpiresAt          int64           `json:"expires_at"`
	Generation         int64           `json:"generation"`
	RecoveryGeneration int64           `json:"local_recovery_generation,omitempty"`
	Lifecycle          *managedSession `json:"installation_lifecycle,omitempty"`
}

type managedSession struct {
	Version int                       `json:"version"`
	Epoch   int64                     `json:"epoch"`
	Intent  domain.InstallationIntent `json:"intent"`
	Class   string                    `json:"class"`
}

func newManagedSession(ctx context.Context, intent domain.InstallationIntent, class string) (*managedSession, error) {
	lifecycle, managed := service.NativeAuthLifecycleFromContext(ctx)
	if !managed {
		return nil, nil
	}
	if !lifecycle.Allows(intent) {
		return nil, ErrSessionInvalid
	}
	return &managedSession{Version: 1, Epoch: lifecycle.Policy.Epoch, Intent: intent, Class: class}, nil
}

func NewCookieSessionManager(cfg CookieSessionConfig) (*CookieSessionManager, error) {
	secret := strings.TrimSpace(cfg.Secret)
	if secret == "" {
		return nil, errors.New("session secret is required")
	}
	cookieName := strings.TrimSpace(cfg.CookieName)
	if cookieName == "" {
		cookieName = defaultSessionCookieName
	}
	sameSite := cfg.SameSite
	if sameSite == http.SameSiteDefaultMode {
		sameSite = http.SameSiteLaxMode
	}
	if sameSite == http.SameSiteNoneMode && !cfg.Secure {
		return nil, errors.New("SameSite=None requires a Secure session cookie")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	return &CookieSessionManager{
		secret:     []byte(secret),
		cookieName: cookieName,
		secure:     cfg.Secure,
		sameSite:   sameSite,
		now:        now,
		sessionTTL: defaultSessionTTL,
	}, nil
}

func ParseSameSite(value string) (http.SameSite, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "lax":
		return http.SameSiteLaxMode, nil
	case "strict":
		return http.SameSiteStrictMode, nil
	case "none":
		return http.SameSiteNoneMode, nil
	default:
		return http.SameSiteDefaultMode, errors.New("SESSION_COOKIE_SAME_SITE must be one of lax, strict, none")
	}
}

func (m *CookieSessionManager) CreateSession(w http.ResponseWriter, userID string, generation int64) error {
	return m.CreateOIDCSession(context.Background(), w, userID, generation)
}

func (m *CookieSessionManager) CreateOIDCSession(ctx context.Context, w http.ResponseWriter, userID string, generation int64) error {
	trimmedID := strings.TrimSpace(userID)
	if trimmedID == "" || generation <= 0 {
		return ErrSessionInvalid
	}
	lifecycle, err := newManagedSession(ctx, domain.InstallationIntentNormal, "ordinary")
	if err != nil {
		return err
	}
	value, encodeErr := m.encode(Session{
		UserID:     trimmedID,
		ExpiresAt:  m.now().UTC().Add(m.sessionTTL).Unix(),
		Generation: generation,
		Lifecycle:  lifecycle,
	})
	if encodeErr != nil {
		return encodeErr
	}
	http.SetCookie(w, m.cookie(value, m.sessionTTL, "/"))
	return nil
}

func (m *CookieSessionManager) ClearSession(w http.ResponseWriter) {
	http.SetCookie(w, m.expiredCookie(m.cookieName, "/"))
}

func (m *CookieSessionManager) CreateLocalRecoverySession(w http.ResponseWriter, identity domain.LocalRecoverySessionIdentity) error {
	return m.CreateRecoverySession(context.Background(), w, identity)
}

func (m *CookieSessionManager) CreateRecoverySession(ctx context.Context, w http.ResponseWriter, identity domain.LocalRecoverySessionIdentity) error {
	if strings.TrimSpace(identity.UserID) == "" || identity.AuthGeneration <= 0 || identity.CredentialGeneration <= 0 {
		return ErrSessionInvalid
	}
	lifecycle, err := newManagedSession(ctx, domain.InstallationIntentRecovery, "recovery")
	if err != nil {
		return err
	}
	value, err := m.encode(Session{UserID: identity.UserID, ExpiresAt: m.now().Add(localRecoverySessionTTL).Unix(),
		Generation: identity.AuthGeneration, RecoveryGeneration: identity.CredentialGeneration, Lifecycle: lifecycle})
	if err != nil {
		return err
	}
	cookie := m.cookieWithNameAndSameSite(m.cookieName, value, localRecoverySessionTTL, "/", http.SameSiteStrictMode)
	cookie.Secure = true
	http.SetCookie(w, cookie)
	return nil
}

func (m *CookieSessionManager) Session(r *http.Request) (Session, error) {
	cookie, cookieErr := r.Cookie(m.cookieName)
	if cookieErr != nil {
		return Session{}, ErrSessionNotFound
	}
	var payload Session
	if decodeErr := m.decode(cookie.Value, &payload); decodeErr != nil {
		return Session{}, decodeErr
	}
	if strings.TrimSpace(payload.UserID) == "" || payload.Generation <= 0 || payload.RecoveryGeneration < 0 || payload.ExpiresAt <= m.now().UTC().Unix() {
		return Session{}, ErrSessionInvalid
	}
	if !payload.matchesLifecycle(r.Context()) {
		return Session{}, ErrSessionInvalid
	}
	return payload, nil
}

func (payload Session) matchesLifecycle(ctx context.Context) bool {
	intent, class := domain.InstallationIntentNormal, "ordinary"
	if payload.RecoveryGeneration > 0 {
		intent, class = domain.InstallationIntentRecovery, "recovery"
	}
	expected, err := newManagedSession(ctx, intent, class)
	return err == nil && ((expected == nil && payload.Lifecycle == nil) ||
		(expected != nil && payload.Lifecycle != nil && *expected == *payload.Lifecycle))
}

func (m *CookieSessionManager) cookie(value string, maxAge time.Duration, path string) *http.Cookie {
	return m.cookieWithName(m.cookieName, value, maxAge, path)
}

func (m *CookieSessionManager) cookieWithName(name string, value string, maxAge time.Duration, path string) *http.Cookie {
	return m.cookieWithNameAndSameSite(name, value, maxAge, path, m.sameSite)
}

func (m *CookieSessionManager) cookieWithNameAndSameSite(name string, value string, maxAge time.Duration, path string, sameSite http.SameSite) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		MaxAge:   int(maxAge.Seconds()),
		HttpOnly: true,
		Secure:   m.secure,
		SameSite: sameSite,
	}
}

func (m *CookieSessionManager) expiredCookie(name string, path string) *http.Cookie {
	return m.expiredCookieWithSameSite(name, path, m.sameSite)
}

func (m *CookieSessionManager) expiredCookieWithSameSite(name string, path string, sameSite http.SameSite) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   m.secure,
		SameSite: sameSite,
	}
}

func (m *CookieSessionManager) encode(payload any) (string, error) {
	raw, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		return "", marshalErr
	}
	payloadPart := base64.RawURLEncoding.EncodeToString(raw)
	signaturePart := m.sign(payloadPart)
	return payloadPart + "." + signaturePart, nil
}

func (m *CookieSessionManager) decode(value string, target any) error {
	parts := strings.Split(value, ".")
	if len(parts) != 2 {
		return ErrSessionInvalid
	}
	expectedSignature := m.sign(parts[0])
	if !constantTimeStringEqual(expectedSignature, parts[1]) {
		return ErrSessionInvalid
	}
	raw, decodeErr := base64.RawURLEncoding.DecodeString(parts[0])
	if decodeErr != nil {
		return ErrSessionInvalid
	}
	if unmarshalErr := json.Unmarshal(raw, target); unmarshalErr != nil {
		return ErrSessionInvalid
	}
	return nil
}

func (m *CookieSessionManager) sign(payloadPart string) string {
	mac := hmac.New(sha256.New, m.secret)
	_, _ = mac.Write([]byte(payloadPart))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func constantTimeStringEqual(left string, right string) bool {
	leftBytes := []byte(left)
	rightBytes := []byte(right)
	if len(leftBytes) != len(rightBytes) {
		return false
	}
	return hmac.Equal(leftBytes, rightBytes)
}

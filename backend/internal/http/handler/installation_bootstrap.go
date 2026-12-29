package handler

import (
	"context"
	"encoding/json"
	"errors"
	"hash/maphash"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

const (
	InstallationSetupPath = "/api/setup/session"
	setupCookieName       = "__Host-coyote-setup"
	setupRateWindow       = 10 * time.Second
)

type installationSetupSessions interface {
	Redeem(context.Context, string) (string, time.Time, error)
	Validate(context.Context, string) (time.Time, error)
}

type InstallationSetupHandler struct {
	sessions  installationSetupSessions
	publicURL string
	origin    string
	host      string
	limiter   setupThrottle
}

func NewInstallationSetupHandler(sessions installationSetupSessions, publicURL string) (*InstallationSetupHandler, error) {
	parsed, err := url.Parse(publicURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || publicURL != "https://"+parsed.Host {
		return nil, service.ErrInstallationSetupUnavailable
	}
	origin := browserPublicOrigin(publicURL)
	parsed, _ = url.Parse(origin)
	return &InstallationSetupHandler{sessions: sessions, publicURL: publicURL, origin: origin, host: parsed.Host, limiter: setupThrottle{seed: maphash.MakeSeed()}}, nil
}

func (handler *InstallationSetupHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	setOIDCBrowserHeaders(response)
	if request.URL.Path != InstallationSetupPath || request.URL.RawPath != "" || request.URL.RawQuery != "" || request.URL.ForceQuery {
		http.Error(response, "installation setup unavailable", http.StatusServiceUnavailable)
		return
	}
	if request.Host != handler.host {
		http.Error(response, "forbidden", http.StatusForbidden)
		return
	}
	switch request.Method {
	case http.MethodGet:
	case http.MethodPost:
		origins := request.Header.Values("Origin")
		if len(origins) != 1 || origins[0] != handler.origin {
			http.Error(response, "forbidden", http.StatusForbidden)
			return
		}
	default:
		response.Header().Set("Allow", "GET, POST")
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !handler.limiter.allow(request.RemoteAddr, time.Now()) {
		response.Header().Set("Retry-After", "10")
		http.Error(response, "too many requests", http.StatusTooManyRequests)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 5*time.Second)
	defer cancel()
	if request.Method == http.MethodPost {
		handler.redeem(ctx, response, request)
		return
	}
	handler.validate(ctx, response, request)
}

type installationSetupCodeRequest struct {
	Code *string `json:"code"`
}

type installationSetupSessionResponse struct {
	ExpiresAt time.Time `json:"expires_at"`
}

// redeem exchanges a one-time setup code for a setup-only cookie.
// @Summary Redeem an installation setup code
// @Description Available only on the armed, commissioned startup listener. Requires the canonical HTTPS Origin. Success sets an HttpOnly setup cookie, not a login session.
// @Tags installation
// @Accept json
// @Param request body installationSetupCodeRequest true "One-time setup code"
// @Success 204
// @Failure 400 {string} string
// @Failure 401 {string} string
// @Failure 403 {string} string
// @Failure 429 {string} string
// @Failure 503 {string} string
// @Router /setup/session [post]
func (handler *InstallationSetupHandler) redeem(ctx context.Context, response http.ResponseWriter, request *http.Request) {
	mediaType, _, mediaErr := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if mediaErr != nil || mediaType != "application/json" {
		http.Error(response, "invalid setup request", http.StatusBadRequest)
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(response, request.Body, 256))
	start, startErr := decoder.Token()
	key, keyErr := decoder.Token()
	var body installationSetupCodeRequest
	if startErr != nil || start != json.Delim('{') || keyErr != nil || key != "code" || decoder.Decode(&body.Code) != nil || body.Code == nil {
		http.Error(response, "invalid setup request", http.StatusBadRequest)
		return
	}
	end, endErr := decoder.Token()
	if endErr != nil || end != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		http.Error(response, "invalid setup request", http.StatusBadRequest)
		return
	}
	token, expires, err := handler.sessions.Redeem(ctx, *body.Code)
	if err != nil {
		if errors.Is(err, service.ErrInstallationSetupCredential) {
			log.Print("installation setup code redemption denied")
		}
		writeSetupError(response, err)
		return
	}
	http.SetCookie(response, &http.Cookie{Name: setupCookieName, Value: token, Path: "/", Expires: expires,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	response.WriteHeader(http.StatusNoContent)
}

// validate checks the startup listener's setup-only cookie.
// @Summary Check an installation setup session
// @Description Requires the dedicated setup cookie. The response grants no ordinary authentication authority.
// @Tags installation
// @Produce json
// @Success 200 {object} installationSetupSessionResponse
// @Failure 401 {string} string
// @Failure 403 {string} string
// @Failure 429 {string} string
// @Failure 503 {string} string
// @Router /setup/session [get]
func (handler *InstallationSetupHandler) validate(ctx context.Context, response http.ResponseWriter, request *http.Request) {
	cookies := request.CookiesNamed(setupCookieName)
	if len(cookies) != 1 {
		writeSetupError(response, service.ErrInstallationSetupCredential)
		return
	}
	expires, err := handler.sessions.Validate(ctx, cookies[0].Value)
	if err != nil {
		writeSetupError(response, err)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(response).Encode(installationSetupSessionResponse{ExpiresAt: expires.UTC()})
}

func writeSetupError(response http.ResponseWriter, err error) {
	if errors.Is(err, service.ErrInstallationSetupCredential) {
		http.Error(response, "invalid installation setup credential", http.StatusUnauthorized)
		return
	}
	http.Error(response, "installation setup unavailable", http.StatusServiceUnavailable)
}

type setupThrottle struct {
	seed    maphash.Seed
	mutex   sync.Mutex
	window  time.Time
	total   int
	buckets [256]uint8
}

func (throttle *setupThrottle) allow(remote string, now time.Time) bool {
	peer, _, err := net.SplitHostPort(remote)
	if err != nil {
		peer = remote
	}
	index := maphash.String(throttle.seed, peer) % uint64(len(throttle.buckets))
	throttle.mutex.Lock()
	defer throttle.mutex.Unlock()
	if !now.Before(throttle.window.Add(setupRateWindow)) {
		throttle.window = now
		throttle.total = 0
		clear(throttle.buckets[:])
	}
	if throttle.total >= 120 || throttle.buckets[index] >= 20 {
		return false
	}
	throttle.total++
	throttle.buckets[index]++
	return true
}

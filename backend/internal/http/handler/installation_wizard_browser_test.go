package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type setupRelayStore struct {
	finalized chan struct{}
}

func (store setupRelayStore) WizardProgress(context.Context, domain.InstallationLifecyclePolicy, [32]byte,
	func(*domain.InstallationWizardProgress, time.Time, time.Time) error) (domain.InstallationWizardProgress, error) {
	store.finalized <- struct{}{}
	return domain.InstallationWizardProgress{}, domain.ErrApplicationConfigurationConflict
}

func (setupRelayStore) CompleteWizard(context.Context, domain.InstallationLifecyclePolicy, [32]byte, domain.InstallationCompletionCandidate) error {
	return domain.ErrApplicationConfigurationConflict
}

func TestInstallationCallbackStrictCookieChrome(t *testing.T) {
	chrome := os.Getenv("COYOTE_TEST_CHROME")
	if chrome == "" {
		t.Skip("set COYOTE_TEST_CHROME to a Chrome or Chromium executable")
	}
	const callback = "/auth/callback/github"
	const query = "state=coyote-verify.4fd6f6a9-6b71-4e51-8512-824e2bd28deb.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&code=fixture-code"
	const sessionToken = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	store := setupRelayStore{finalized: make(chan struct{}, 1)}
	wizard := service.NewInstallationWizard(store, domain.InstallationLifecyclePolicy{}, nil, nil, service.AuthProviderVerificationOAuth{})
	type observation struct {
		crossSiteGET, missingCookie, queryMatched, cookieMatched, originMatched, strippedReferrer bool
	}
	get, post := make(chan observation, 1), make(chan observation, 1)
	var setup *InstallationWizardHandler
	var providerURL string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/":
			http.SetCookie(response, &http.Cookie{Name: setupCookieName, Value: sessionToken, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
			response.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(response, `<!doctype html><script>location.href=`+providerURL+`</script>`)
		case callback:
			get <- observation{crossSiteGET: request.Header.Get("Sec-Fetch-Site") == "cross-site", missingCookie: len(request.CookiesNamed(setupCookieName)) == 0}
			setup.ServeHTTP(response, request)
		case "/api/setup/provider/finalize":
			body, err := io.ReadAll(request.Body)
			if err != nil {
				response.WriteHeader(http.StatusBadRequest)
				return
			}
			request.Body = io.NopCloser(strings.NewReader(string(body)))
			var callbackBody setupCallbackRequest
			decodeErr := json.Unmarshal(body, &callbackBody)
			cookie, cookieErr := request.Cookie(setupCookieName)
			post <- observation{queryMatched: decodeErr == nil && callbackBody.Query == query && callbackBody.Registration == "github",
				cookieMatched: cookieErr == nil && cookie.Value == sessionToken, originMatched: request.Header.Get("Origin") == setup.session.origin,
				strippedReferrer: request.Referer() == ""}
			setup.ServeHTTP(response, request)
		default:
			http.NotFound(response, request)
		}
	}))
	server.StartTLS()
	defer server.Close()
	session, err := NewInstallationSetupHandler(nil, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	setup = NewInstallationWizardHandler(session, wizard, "", nil, nil)
	callbackURL, err := json.Marshal(server.URL + callback + "?" + query)
	if err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(response, `<!doctype html><script>location.href=`+string(callbackURL)+`</script>`)
	}))
	defer provider.Close()
	encodedProviderURL, err := json.Marshal(strings.Replace(provider.URL, "127.0.0.1", "localhost", 1))
	if err != nil {
		t.Fatal(err)
	}
	providerURL = string(encodedProviderURL)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, chrome, "--headless", "--ignore-certificate-errors", "--no-first-run",
		"--disable-background-networking", "--user-data-dir="+t.TempDir(), server.URL)
	if startErr := command.Start(); startErr != nil {
		t.Fatal(startErr)
	}
	t.Cleanup(func() {
		cancel()
		_ = command.Wait()
	})
	select {
	case observed := <-get:
		if !observed.crossSiteGET || !observed.missingCookie {
			t.Fatalf("callback did not arrive cross-site without the strict cookie: %+v", observed)
		}
	case <-ctx.Done():
		t.Fatal("Chrome did not navigate to the callback")
	}
	select {
	case observed := <-post:
		if !observed.queryMatched || !observed.cookieMatched || !observed.originMatched || !observed.strippedReferrer {
			t.Fatalf("same-origin relayed callback was invalid: %+v", observed)
		}
	case <-ctx.Done():
		t.Fatal("Chrome did not relay the callback")
	}
	select {
	case <-store.finalized:
	case <-ctx.Done():
		t.Fatal("finalize request did not reach the wizard")
	}
}

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	apphttp "github.com/coyote-ci/coyote-ci/backend/internal/http"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

func TestLocalAuthRecoveryStrictRelayChromePostgres(t *testing.T) {
	playwright, chrome := os.Getenv("COYOTE_RECOVERY_PLAYWRIGHT"), os.Getenv("COYOTE_RECOVERY_CHROME")
	if playwright == "" || chrome == "" {
		t.Skip("set COYOTE_RECOVERY_PLAYWRIGHT and COYOTE_RECOVERY_CHROME to run the real-browser regression")
	}
	db, replica, ctx := localRecoveryTestDB(t)
	const password = "synthetic browser recovery password"
	hash, err := auth.HashRecoveryPassword([]byte(password))
	if err != nil {
		t.Fatal(err)
	}
	mounted := config.LocalAuthRecovery{AdministratorID: uuid.New(), Generation: 1, Username: "recovery", PasswordHash: hash}
	recoveryRepo := NewLocalAuthRecoveryRepository(db)
	if initErr := recoveryRepo.Initialize(ctx, domain.LocalRecoveryDescriptorIdentity{AdministratorID: mounted.AdministratorID,
		Generation: mounted.Generation, Fingerprint: mounted.Fingerprint()}, false, localRecoveryAuditActor()); initErr != nil {
		t.Fatal(initErr)
	}
	target := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	const provider = "browser-oidc"
	const callbackPath = "/auth/callback/" + provider
	server := httptest.NewUnstartedServer(nil)
	appOrigin := "https://" + server.Listener.Addr().String()
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := url.Values{"state": {r.URL.Query().Get("state")}, "code": {"synthetic-code"}}
		callback := appOrigin + callbackPath + "?" + query.Encode()
		if r.URL.Path == "/submit" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<form action="%s" method="post"><button>Submit</button></form>`, html.EscapeString(callback))
			return
		}
		if r.URL.Path != "/authorize" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<a href="%s">Approve</a>`, html.EscapeString(callback))
	}))
	t.Cleanup(idp.Close)
	idpOrigin := strings.Replace(idp.URL, "127.0.0.1", "localhost", 1)
	policy, err := config.ParseApplicationConfigurationPolicy("recovery", "1")
	if err != nil {
		t.Fatal(err)
	}
	ring, err := secret.ParseKeyring(strings.NewReader(`{"version":1,"write_key_id":"new","keys":{"new":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`))
	if err != nil {
		t.Fatal(err)
	}
	users := NewUserRepository(db)
	userService := service.NewUserService(users)
	store := NewAuthProviderCatalogRepository(db, users)
	catalog := service.NewLocalAuthProviderCatalog(store, policy, func() (*secret.CredentialCipher, error) { return ring, nil },
		func(values service.ApplicationConfigurationValues[domain.AuthProviderCatalog]) error {
			_, _, buildErr := auth.CatalogOIDCProviders(values.Settings, values.Credentials, appOrigin, auth.OIDCOutboundPolicy{})
			return buildErr
		},
		func(settings domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
			return auth.CatalogOIDCPins(settings, appOrigin, auth.OIDCOutboundPolicy{})
		})
	admin := service.NewAuthProviderAdministration(catalog, store, service.AuthProviderVerificationOAuth{
		Begin: func(_ context.Context, _ service.ApplicationConfigurationValues[domain.AuthProviderCatalog], revision [32]byte, id uuid.UUID, registration string) (domain.AuthProviderVerificationStart, error) {
			state, browser := "coyote-verify."+id.String()+"."+oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
			return domain.AuthProviderVerificationStart{URL: idpOrigin + "/authorize?" + (url.Values{"state": {state}}).Encode(), State: state, BrowserBinding: browser,
				Attempt: domain.AuthProviderVerificationAttempt{Endpoints: [32]byte{7}, Secrets: domain.OIDCLoginSecrets{Nonce: "nonce", Verifier: "verifier"},
					Correlation: domain.OIDCLoginCorrelation{StateDigest: sha256.Sum256([]byte(state)), BrowserDigest: sha256.Sum256([]byte(browser)),
						RegistrationID: registration, CallbackURI: appOrigin + callbackPath, Revision: revision}}}, nil
		},
		Complete: func(_ context.Context, _ service.ApplicationConfigurationValues[domain.AuthProviderCatalog], _ domain.AuthProviderVerificationAttempt, response url.Values) (string, string, error) {
			if response.Get("code") != "synthetic-code" {
				return "", "", domain.ErrApplicationConfigurationInvalid
			}
			return "https://identity.example", "browser-subject", nil
		},
	}, "recovery", appOrigin)
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "synthetic browser signing key", CookieName: recoveryTestCookie, Secure: true})
	if err != nil {
		t.Fatal(err)
	}
	recovery := service.NewLocalAuthRecovery(recoveryRepo, mounted, auth.VerifyRecoveryPassword)
	login, err := handler.NewLocalAuthRecoveryHandler(recovery, sessions, appOrigin)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = apphttp.NewRouter(nil, nil, nil, nil, nil, nil, nil, "",
		apphttp.WithUserHandler(handler.NewUserHandler(userService, auth.ModeOIDC).WithAdministration(nil, appOrigin)),
		apphttp.WithAuthProviderHandler(handler.NewAuthProviderHandler(admin, nil, appOrigin)),
		apphttp.WithAuthHandler(handler.NewDurableAuthHandler(nil, sessions, userService, handler.AuthHandlerConfig{})),
		apphttp.WithLocalAuthRecoveryHandler(login), apphttp.WithoutOrdinaryOIDC(true),
		apphttp.WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{
			Mode: auth.ModeOIDC, Sessions: sessions, LocalRecovery: recovery, DisableOIDCSessions: true,
		}, userService)))
	server.StartTLS()
	t.Cleanup(server.Close)
	key := sha256.Sum256(server.Certificate().RawSubjectPublicKeyInfo)
	command := exec.CommandContext(ctx, "node", "testdata/local_auth_recovery_relay.cjs", playwright, chrome, appOrigin, target.ID, password, base64.StdEncoding.EncodeToString(key[:]))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("Chrome relay: %v\n%s", err, output)
	}
	t.Logf("Chrome relay: %s", output)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM users WHERE oidc_subject IS NOT NULL`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_first_binding_approvals`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM audit_events WHERE operation='local_auth_recovery.login'`, 1)
}

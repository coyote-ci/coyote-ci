package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	apihttp "github.com/coyote-ci/coyote-ci/backend/internal/http"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

const verificationOrigin = "https://coyote.example.test"

type verificationCatalogValues = service.ApplicationConfigurationValues[domain.AuthProviderCatalog]

func verificationAdminFixture(t *testing.T, fixture catalogDBFixture, repo *AuthProviderCatalogRepository, epoch string) *service.AuthProviderAdministration {
	t.Helper()
	return verificationAdminFixtureForMode(t, fixture, repo, "application", epoch)
}

func verificationAdminFixtureForMode(t *testing.T, fixture catalogDBFixture, repo *AuthProviderCatalogRepository, mode, epoch string) *service.AuthProviderAdministration {
	t.Helper()
	return verificationAdminFixtureWithDiscovery(t, fixture, repo, mode, epoch, nil)
}

func verificationAdminFixtureWithDiscovery(t *testing.T, fixture catalogDBFixture, repo *AuthProviderCatalogRepository, mode, epoch string,
	discover func(context.Context, verificationCatalogValues) (map[string][32]byte, error)) *service.AuthProviderAdministration {
	t.Helper()
	policy, err := config.ParseApplicationConfigurationPolicy(mode, epoch)
	if err != nil {
		t.Fatal(err)
	}
	ring, err := secret.ParseKeyring(strings.NewReader(`{"version":1,"write_key_id":"fixture","keys":{"fixture":"` + base64.StdEncoding.EncodeToString(make([]byte, 32)) + `"}}`))
	if err != nil {
		t.Fatal(err)
	}
	outbound := auth.OIDCOutboundPolicy{}
	if discover == nil {
		discover = func(_ context.Context, values verificationCatalogValues) (map[string][32]byte, error) {
			endpoints := make(map[string][32]byte, len(values.Settings.Providers))
			for _, provider := range values.Settings.Providers {
				endpoints[provider.ID] = sha256.Sum256([]byte(provider.ID))
			}
			return endpoints, nil
		}
	}
	catalog := service.NewLocalAuthProviderCatalog(repo, policy, func() (*secret.CredentialCipher, error) { return ring, nil },
		func(values verificationCatalogValues) error {
			_, _, validateErr := auth.CatalogOIDCProviders(values.Settings, values.Credentials, verificationOrigin, outbound)
			return validateErr
		}, func(settings domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
			return auth.CatalogOIDCPins(settings, verificationOrigin, outbound)
		})
	return service.NewAuthProviderAdministration(catalog, repo, verificationOAuthFixture(discover), mode, verificationOrigin)
}

func verificationOAuthFixture(discover func(context.Context, verificationCatalogValues) (map[string][32]byte, error)) service.AuthProviderVerificationOAuth {
	return service.AuthProviderVerificationOAuth{
		Discover: discover,
		Begin: func(_ context.Context, _ verificationCatalogValues, revision [32]byte, id uuid.UUID, providerID string) (domain.AuthProviderVerificationStart, error) {
			state, browser := "coyote-verify."+id.String()+"."+oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
			return domain.AuthProviderVerificationStart{URL: "https://id.example.test/authorize?" + url.Values{"state": {state}}.Encode(), State: state, BrowserBinding: browser,
				Attempt: domain.AuthProviderVerificationAttempt{Correlation: domain.OIDCLoginCorrelation{StateDigest: sha256.Sum256([]byte(state)),
					BrowserDigest: sha256.Sum256([]byte(browser)), RegistrationID: providerID, CallbackURI: verificationOrigin + "/auth/callback/" + providerID, Revision: revision},
					Secrets: domain.OIDCLoginSecrets{Nonce: "fixture-nonce", Verifier: "fixture-verifier"}, Endpoints: sha256.Sum256([]byte(providerID))}}, nil
		},
		Complete: func(_ context.Context, values verificationCatalogValues, attempt domain.AuthProviderVerificationAttempt, response url.Values) (string, string, error) {
			providerID := attempt.Correlation.RegistrationID
			expected, subject := response.Get("expected_credential"), response.Get("subject")
			if response.Get("code") == "fixture-code" {
				expected, subject = "http-candidate-secret", "recovery-subject"
			}
			if string(values.Credentials[domain.AuthProviderCredentialSlot(providerID)]) != expected {
				return "", "", errors.New("fixture token endpoint rejected credentials")
			}
			for _, provider := range values.Settings.Providers {
				if provider.ID == providerID {
					if issuer := response.Get("issuer"); issuer != "" {
						return issuer, subject, nil
					}
					if provider.Kind == auth.ProviderKindGitHub {
						return "urn:coyote:identity:github.com", subject, nil
					}
					return provider.Issuer, subject, nil
				}
			}
			return "", "", errors.New("provider missing")
		},
	}
}

func TestOIDCCandidateAdministrativeWorkflowPostgres(t *testing.T) {
	fixture := newCatalogDBFixture(t)
	admin := verificationAdminFixture(t, fixture, fixture.repo, "1")
	users := service.NewUserService(fixture.repo.users)
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "signed session fixture", Secure: true, SameSite: http.SameSiteStrictMode})
	if err != nil {
		t.Fatal(err)
	}
	const root = "/api/admin/auth/providers"
	const sensitive = "http-candidate-secret"
	base := httptest.NewRecorder()
	if sessionErr := sessions.CreateSession(base, fixture.recovery.ID, fixture.recovery.AuthGeneration); sessionErr != nil {
		t.Fatal(sessionErr)
	}
	actorCookie := base.Result().Cookies()[0]
	if actorCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected a Strict session cookie, got %v", actorCookie.SameSite)
	}
	routerFor := func(administration *service.AuthProviderAdministration) http.Handler {
		return apihttp.NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
			&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "fixture",
			apihttp.WithAuthHandler(&handler.AuthHandler{}),
			apihttp.WithAuthProviderHandler(handler.NewAuthProviderHandler(administration, verificationOrigin)),
			apihttp.WithUserHandler(handler.NewUserHandler(users, auth.ModeOIDC).WithAdministration(nil, verificationOrigin)),
			apihttp.WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions}, users)))
	}
	router := routerFor(admin)
	request := func(method, path, body string, status int, additionalCookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, verificationOrigin+path, strings.NewReader(body))
		req.AddCookie(actorCookie)
		for _, cookie := range additionalCookies {
			req.AddCookie(cookie)
		}
		if method != http.MethodGet {
			req.Header.Set("Origin", verificationOrigin)
		}
		result := httptest.NewRecorder()
		router.ServeHTTP(result, req)
		if result.Code != status || result.Header().Get("Cache-Control") != "no-store" ||
			strings.Contains(result.Body.String(), sensitive) || strings.Contains(result.Body.String(), "recovery-subject") ||
			strings.Contains(result.Body.String(), "unreadable-test-key") {
			t.Fatalf("%s %s: got %d %s, expected %d and a nonsecret response", method, req.URL.Path, result.Code, result.Body, status)
		}
		return result
	}
	decode := func(response *httptest.ResponseRecorder, value any) {
		t.Helper()
		if decodeErr := json.Unmarshal(response.Body.Bytes(), value); decodeErr != nil {
			t.Fatal(decodeErr)
		}
	}
	var catalog api.ManagedAuthProviderCatalogEnvelope
	catalogResult := request(http.MethodGet, root, "", http.StatusOK)
	decode(catalogResult, &catalog)
	provider := verificationProvider(fixture.recoveryPin)
	if !catalog.Data.CanWrite || !catalog.Data.ActivationOnly || catalog.Data.Revision != nil || catalog.Data.DefaultID != "" ||
		strings.Contains(catalogResult.Body.String(), `"recovery":`) {
		t.Fatalf("unexpected empty application catalog: %+v", catalog.Data)
	}
	request(http.MethodGet, root+"/verifications/invalid-id", "", http.StatusBadRequest)
	request(http.MethodPost, root+"/verifications/invalid-id/providers/"+provider.ID+"/authorize", "", http.StatusBadRequest)
	request(http.MethodPatch, root, `{"kind":"publish_verified","expected_revision":0,"verification_id":"invalid-id"}`, http.StatusBadRequest)
	request(http.MethodPatch, root, `{"kind":"unknown","expected_revision":0}`, http.StatusBadRequest)
	request(http.MethodPost, root+"/verifications", `{"kind":"activate_catalog"}`, http.StatusBadRequest)
	request(http.MethodGet, "/auth/callback/"+provider.ID+"?state=coyote-verify.invalid", "", http.StatusBadRequest)
	stage := func(input api.AuthProviderVerificationInput) api.AuthProviderVerificationView {
		t.Helper()
		body, marshalErr := json.Marshal(input)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		var result api.AuthProviderVerificationEnvelope
		decode(request(http.MethodPost, root+"/verifications", string(body), http.StatusCreated), &result)
		return result.Data
	}
	var expected int64
	candidateSecret := sensitive
	operation := stage(api.AuthProviderVerificationInput{Kind: "activate_catalog", ExpectedRevision: &expected,
		Providers: []domain.AuthProviderSettings{provider}, Credentials: map[string]api.AuthProviderCredentialInput{
			provider.ID: {Action: "replace", ClientSecret: &candidateSecret},
		}})
	if operation.State != "pending" {
		t.Fatalf("unverified activation state: %+v", operation)
	}
	path := root + "/verifications/" + operation.ID
	request(http.MethodPatch, root, `{"kind":"publish_verified","expected_revision":0,"verification_id":"`+operation.ID+`"}`, http.StatusConflict)
	request(http.MethodPost, path+"/providers/unknown/authorize", "", http.StatusNotFound)
	authorize := func(code string) (string, *http.Cookie) {
		t.Helper()
		authorizationResponse := request(http.MethodPost, path+"/providers/"+provider.ID+"/authorize", "", http.StatusOK)
		var authorization api.AuthProviderAuthorizationEnvelope
		decode(authorizationResponse, &authorization)
		target, parseErr := url.Parse(authorization.Data.URL)
		if parseErr != nil || target.Query().Get("state") == "" {
			t.Fatalf("invalid authorization URL: %v", parseErr)
		}
		bindings := authorizationResponse.Result().Cookies()
		if len(bindings) != 1 || !strings.HasPrefix(bindings[0].Name, "__Host-coyote_provider_test_") || !bindings[0].Secure ||
			!bindings[0].HttpOnly || bindings[0].Path != "/" || bindings[0].Domain != "" || bindings[0].SameSite != http.SameSiteLaxMode {
			t.Fatalf("incorrect candidate browser cookie: %+v", bindings)
		}
		callback := "/auth/callback/" + provider.ID + "?" + url.Values{"state": {target.Query().Get("state")}, "code": {code}}.Encode()
		return callback, bindings[0]
	}
	failedCallback, failedCookie := authorize("rejected-code")
	request(http.MethodPost, failedCallback, "", http.StatusSeeOther, failedCookie)
	var verified api.AuthProviderVerificationEnvelope
	decode(request(http.MethodGet, path, "", http.StatusOK), &verified)
	if verified.Data.State != "failed" {
		t.Fatalf("failed exchange was not reported by status: %+v", verified.Data)
	}
	callback, binding := authorize("fixture-code")
	callbackRequest := func(method, site string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, verificationOrigin+callback, nil)
		req.Header.Set("Sec-Fetch-Site", site)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		referrerPolicy := "no-referrer"
		if method == http.MethodGet && response.Code == http.StatusOK {
			referrerPolicy = "strict-origin"
		}
		if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Referrer-Policy") != referrerPolicy {
			t.Fatalf("missing callback security headers: %+v", response.Header())
		}
		return response
	}
	relay := callbackRequest(http.MethodGet, "cross-site", binding)
	if body := relay.Body.String(); relay.Code != http.StatusOK || relay.Header().Get("Location") != "" || len(relay.Result().Cookies()) != 0 ||
		!strings.Contains(body, `method="post"`) || strings.Contains(body, "fixture-code") || strings.Contains(body, operation.ID) ||
		!strings.Contains(relay.Header().Get("Content-Security-Policy"), "form-action 'self'") {
		t.Fatalf("cross-site callback did not return a nonsecret relay: status=%d headers=%+v", relay.Code, relay.Header())
	}
	if denied := callbackRequest(http.MethodPost, "same-origin", binding); denied.Code != http.StatusUnauthorized || len(denied.Result().Cookies()) != 0 {
		t.Fatalf("anonymous completion was not rejected: %d", denied.Code)
	}
	if denied := callbackRequest(http.MethodPost, "same-origin", actorCookie); denied.Code != http.StatusConflict || len(denied.Result().Cookies()) != 0 {
		t.Fatalf("completion without a candidate binding was not rejected: %d", denied.Code)
	}
	if denied := callbackRequest(http.MethodPost, "same-site", binding, actorCookie); denied.Code != http.StatusForbidden || len(denied.Result().Cookies()) != 0 {
		t.Fatalf("cross-origin completion was not rejected: %d", denied.Code)
	}
	decode(request(http.MethodGet, path, "", http.StatusOK), &verified)
	if verified.Data.State != "failed" || verified.Data.PublicationEligible {
		t.Fatalf("relay or rejected POST changed proof: %+v", verified.Data)
	}
	response := callbackRequest(http.MethodPost, "same-origin", binding, actorCookie)
	replies := response.Result().Cookies()
	if response.Code != http.StatusSeeOther || len(replies) != 1 || replies[0].Name != binding.Name || replies[0].MaxAge != -1 ||
		response.Header().Get("Location") != "/settings/authentication-providers#verification="+operation.ID {
		t.Fatalf("callback did not only clear the browser binding and redirect: %+v", response.Header())
	}
	request(http.MethodPost, callback, "", http.StatusConflict, binding)
	decode(request(http.MethodGet, path, "", http.StatusOK), &verified)
	if verified.Data.State != "verified" || !verified.Data.AdminMatchRequired || !verified.Data.AdminMatchSatisfied ||
		!verified.Data.PublicationEligible || verified.Data.Providers[provider.ID] != "verified" {
		t.Fatalf("candidate did not acquire proof: %+v", verified.Data)
	}
	decode(request(http.MethodPatch, root, `{"kind":"publish_verified","expected_revision":0,"verification_id":"`+operation.ID+`"}`, http.StatusOK), &catalog)
	if catalog.Data.Revision == nil || *catalog.Data.Revision != 1 || catalog.Data.ActivationOnly || catalog.Data.DefaultID != provider.ID ||
		catalog.Data.Providers[0].CallbackURL != verificationOrigin+"/auth/callback/"+provider.ID {
		t.Fatalf("unexpected published catalog: %+v", catalog.Data)
	}
	request(http.MethodGet, path, "", http.StatusNotFound)
	request(http.MethodGet, root+"/revisions?before=bad", "", http.StatusBadRequest)
	request(http.MethodPatch, root, `{"kind":"retire","expected_revision":1,"provider_id":"`+provider.ID+`"}`, http.StatusBadRequest)
	expected = 1
	provider.Label = "New label"
	labelOperation := stage(api.AuthProviderVerificationInput{Kind: "upsert_provider", ExpectedRevision: &expected, Provider: &provider,
		Credentials: map[string]api.AuthProviderCredentialInput{provider.ID: {Action: "keep"}}})
	if labelOperation.State != "verified" {
		t.Fatalf("label change unexpectedly requires OAuth: %+v", labelOperation)
	}
	request(http.MethodPatch, root, `{"kind":"publish_verified","expected_revision":1,"verification_id":"`+labelOperation.ID+`"}`, http.StatusOK)
	var history api.ManagedAuthProviderHistoryEnvelope
	decode(request(http.MethodGet, root+"/revisions?before=2", "", http.StatusOK), &history)
	if len(history.Data) != 1 || history.Data[0].Revision != 1 || history.Data[0].Providers[0].Label == provider.Label {
		t.Fatalf("unexpected history response: %+v", history.Data)
	}
	request(http.MethodPatch, root, `{"kind":"reorder","expected_revision":2,"provider_ids":["not-a-provider"]}`, http.StatusBadRequest)
	request(http.MethodGet, root+"/revisions?before=0", "", http.StatusBadRequest)
	expected = 2
	unreadable := stage(api.AuthProviderVerificationInput{Kind: "upsert_provider", ExpectedRevision: &expected, Provider: &provider,
		Credentials: map[string]api.AuthProviderCredentialInput{provider.ID: {Action: "replace", ClientSecret: &candidateSecret}}})
	if _, writeErr := fixture.db.ExecContext(fixture.ctx, `UPDATE auth_provider_verifications SET replacements=jsonb_set(
		replacements,ARRAY[$2,'KeyID'],to_jsonb('unreadable-test-key'::text)) WHERE id=$1`,
		unreadable.ID, domain.AuthProviderCredentialSlot(provider.ID)); writeErr != nil {
		t.Fatal(writeErr)
	}
	request(http.MethodPost, root+"/verifications/"+unreadable.ID+"/providers/"+provider.ID+"/authorize", "", http.StatusServiceUnavailable)
	if _, writeErr := fixture.db.ExecContext(fixture.ctx, `UPDATE application_config_credentials SET ciphertext=set_byte(ciphertext,0,get_byte(ciphertext,0) # 1)
		WHERE slot=$1 AND group_id IN (SELECT id FROM application_config_groups WHERE group_key=$2)`,
		domain.AuthProviderCredentialSlot(provider.ID), domain.AuthProviderCatalogKey); writeErr != nil {
		t.Fatal(writeErr)
	}
	request(http.MethodGet, root, "", http.StatusServiceUnavailable)
	request(http.MethodGet, root+"/revisions", "", http.StatusServiceUnavailable)
	request(http.MethodPatch, root, `{"kind":"reorder","expected_revision":2,"provider_ids":["`+provider.ID+`"]}`, http.StatusServiceUnavailable)

}

func verificationProvider(pin domain.OIDCRegistrationPin) domain.AuthProviderSettings {
	return domain.AuthProviderSettings{ID: pin.RegistrationID, Kind: "oidc", Issuer: pin.Issuer, Label: "Provider", ClientID: "test-client"}
}

func TestInstallationVerificationAuthorityPostgres(t *testing.T) {
	fixture := newCatalogDBFixtureAt(t, "00081")
	legacy := fixture.ctx
	managed := managedInstallationAuthContext(legacy, 1, domain.InstallationIntentNormal)
	installationExec(t, fixture.db, legacy, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent, completed_at) VALUES (1, 'normal', now())`)
	admin := verificationAdminFixture(t, fixture, fixture.repo, "1")
	actor := domain.AuthProviderAdministrator{ID: fixture.recovery.ID, Generation: fixture.recovery.AuthGeneration}
	provider := verificationProvider(fixture.recoveryPin)
	operation := func(ctx context.Context) domain.AuthProviderVerification {
		t.Helper()
		status, err := admin.Create(ctx, actor, service.AuthProviderVerificationRequest{Kind: "activate_catalog", Providers: []domain.AuthProviderSettings{provider},
			Replacements: map[string][]byte{provider.ID: []byte("fixture-secret")}})
		if err != nil {
			t.Fatal(err)
		}
		stored, err := fixture.replica.GetVerification(ctx, status.ID, actor)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	old, current := operation(legacy), operation(managed)
	if old.EffectiveRevision != current.EffectiveRevision || len(old.Spec.Lifecycle) != 0 || len(current.Spec.Lifecycle) == 0 {
		t.Fatal("evidence binding changed the catalog revision or legacy format")
	}
	for _, test := range []struct {
		ctx context.Context
		id  uuid.UUID
	}{
		{legacy, current.ID}, {managed, old.ID},
		{managedInstallationAuthContext(legacy, 2, domain.InstallationIntentNormal), current.ID},
		{managedInstallationAuthContext(legacy, 1, domain.InstallationIntentRecovery), current.ID},
	} {
		if _, statusErr := fixture.replica.GetVerification(test.ctx, test.id, actor); statusErr == nil {
			t.Fatal("verification operation crossed incompatible authority")
		}
	}
	if _, loginErr := fixture.replica.users.ResolveOIDC(managed, provider.Issuer, "recovery-subject", "", nil, time.Now(), domain.OIDCAdmission{}); !errors.Is(loginErr, repository.ErrInvalidHumanIdentity) {
		t.Fatalf("managed revisionless admission: %v", loginErr)
	}
	start, err := admin.Authorize(managed, actor, current.ID, provider.ID)
	if err != nil {
		t.Fatal(err)
	}
	key := start.Attempt.Correlation
	if checkErr := fixture.replica.CheckVerificationAttempt(managed, current.ID, key); checkErr != nil {
		t.Fatal(checkErr)
	}
	for _, stamp := range []string{`null`, `false`, `"invalid"`, `{}`, `{"Version":1,"Mode":"managed","Epoch":1,"Intent":"normal"}`,
		`{"Version":2,"Mode":"managed","Epoch":1,"Intent":"normal","Class":"oidc"}`,
		`{"Version":1,"Mode":"managed","Epoch":1,"Intent":"normal","Class":"local_recovery"}`} {
		installationExec(t, fixture.db, legacy, `UPDATE auth_provider_verifications SET operation=jsonb_set(operation,'{Lifecycle}',$2::jsonb) WHERE id=$1`, current.ID, stamp)
		for _, ctx := range []context.Context{legacy, managed} {
			if _, readErr := fixture.replica.GetVerification(ctx, current.ID, actor); !errors.Is(readErr, domain.ErrApplicationConfigurationNotFound) {
				t.Fatalf("stamp %s returned a status: %v", stamp, readErr)
			}
			if checkErr := fixture.replica.CheckVerificationAttempt(ctx, current.ID, key); !errors.Is(checkErr, domain.ErrApplicationConfigurationConflict) {
				t.Fatalf("stamp %s allowed callback relay: %v", stamp, checkErr)
			}
			if _, claimErr := fixture.replica.ClaimVerificationAttempt(ctx, current.ID, actor, key); !errors.Is(claimErr, domain.ErrApplicationConfigurationConflict) {
				t.Fatalf("stamp %s allowed callback claim: %v", stamp, claimErr)
			}
		}
	}
	installationExec(t, fixture.db, legacy, `UPDATE auth_provider_verifications SET operation=jsonb_set(operation,'{Lifecycle}',$2::jsonb) WHERE id=$1`, current.ID, current.Spec.Lifecycle)
	claimed, err := fixture.replica.ClaimVerificationAttempt(managed, current.ID, actor, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, claimErr := fixture.replica.ClaimVerificationAttempt(managed, current.ID, actor, key); !errors.Is(claimErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("candidate proof was reusable: %v", claimErr)
	}
	if recordErr := fixture.replica.RecordVerificationResult(legacy, current.ID, actor, claimed, true, true); !errors.Is(recordErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("managed claim acquired legacy authority: %v", recordErr)
	}
	if recordErr := fixture.replica.RecordVerificationResult(managed, current.ID, actor, claimed, true, true); recordErr != nil {
		t.Fatal(recordErr)
	}
	if _, publishErr := admin.Publish(legacy, actor, current.ID, 0); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("legacy published managed proof: %v", publishErr)
	}
	pending := operation(managed)
	pendingStart, err := admin.Authorize(managed, actor, pending.ID, provider.ID)
	if err != nil {
		t.Fatal(err)
	}
	pendingClaim, err := fixture.replica.ClaimVerificationAttempt(managed, pending.ID, actor, pendingStart.Attempt.Correlation)
	if err != nil {
		t.Fatal(err)
	}

	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	discover := func(ctx context.Context, _ verificationCatalogValues) (map[string][32]byte, error) {
		ready <- struct{}{}
		select {
		case <-release:
			return map[string][32]byte{provider.ID: claimed.Endpoints}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	results := make(chan error, 2)
	for _, repo := range []*AuthProviderCatalogRepository{fixture.repo, fixture.replica} {
		publisher := verificationAdminFixtureWithDiscovery(t, fixture, repo, "application", "1", discover)
		go func() {
			_, publishErr := publisher.Publish(managed, actor, current.ID, 0)
			results <- publishErr
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case earlyErr := <-results:
			t.Fatalf("publication ended before transaction race: %v", earlyErr)
		case <-managed.Done():
			t.Fatal(managed.Err())
		}
	}
	close(release)
	wins := 0
	for range 2 {
		if publishErr := <-results; publishErr == nil {
			wins++
		} else if !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
			t.Fatal(publishErr)
		}
	}
	if wins != 1 {
		t.Fatalf("expected one committed publication, got %d", wins)
	}
	assertLocalRecoveryCount(t, fixture.db, legacy, `SELECT count(*) FROM application_config_revisions`, 1)
	if _, readErr := fixture.replica.GetVerification(managed, current.ID, actor); !errors.Is(readErr, domain.ErrApplicationConfigurationNotFound) {
		t.Fatalf("published proof was not consumed: %v", readErr)
	}
	installationExec(t, fixture.db, legacy, `UPDATE installation_lifecycle SET accepted_epoch=2`)
	for _, ctx := range []context.Context{managed, managedInstallationAuthContext(legacy, 2, domain.InstallationIntentNormal)} {
		if recordErr := fixture.replica.RecordVerificationResult(ctx, pending.ID, actor, pendingClaim, true, true); !errors.Is(recordErr, domain.ErrApplicationConfigurationConflict) {
			t.Fatalf("an asynchronous result survived the transition: %v", recordErr)
		}
	}
	assertLocalRecoveryCount(t, fixture.db, legacy, `SELECT count(*) FROM auth_provider_verifications WHERE operation ? 'Lifecycle' AND results='{}'::jsonb`, 1)
}

func TestInstallationCatalogPublicationTransitionPostgres(t *testing.T) {
	fixture := newCatalogDBFixtureAt(t, "00081")
	ctx := managedInstallationAuthContext(fixture.ctx, 1, domain.InstallationIntentNormal)
	installationExec(t, fixture.db, ctx, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent, completed_at) VALUES (1,'normal',now())`)
	admin := verificationAdminFixture(t, fixture, fixture.replica, "1")
	actor := domain.AuthProviderAdministrator{ID: fixture.recovery.ID, Generation: fixture.recovery.AuthGeneration}
	provider := verificationProvider(fixture.recoveryPin)
	const credential = "transition-test-secret"
	status, err := admin.Create(ctx, actor, service.AuthProviderVerificationRequest{Kind: "activate_catalog", Providers: []domain.AuthProviderSettings{provider},
		Replacements: map[string][]byte{provider.ID: []byte(credential)}})
	if err != nil {
		t.Fatal(err)
	}
	start, err := admin.Authorize(ctx, actor, status.ID, provider.ID)
	if err != nil {
		t.Fatal(err)
	}
	if completeErr := admin.Complete(ctx, actor, status.ID, provider.ID, "/auth/callback/"+provider.ID, start.State, start.BrowserBinding,
		url.Values{"expected_credential": {credential}, "subject": {"recovery-subject"}}); completeErr != nil {
		t.Fatal(completeErr)
	}
	stored, err := fixture.repo.GetVerification(ctx, status.ID, actor)
	if err != nil || !stored.VerifiedAt(stored.ObservedAt) {
		t.Fatalf("fixture was not publishable: %v", err)
	}
	var audits int
	if readErr := fixture.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events`).Scan(&audits); readErr != nil {
		t.Fatal(readErr)
	}
	publishErr := catalogOperationAfterRecoveryTransition(t, fixture, func(ctx context.Context) error {
		_, err := admin.Publish(ctx, actor, status.ID, 0)
		return err
	})
	if !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("waiting catalog publication survived the lifecycle transition: %v", publishErr)
	}
	assertLocalRecoveryCount(t, fixture.db, ctx, `SELECT count(*) FROM application_config_revisions`, 0)
	assertLocalRecoveryCount(t, fixture.db, ctx, `SELECT count(*) FROM auth_provider_verifications`, 1)
	assertLocalRecoveryCount(t, fixture.db, ctx, `SELECT count(*) FROM audit_events`, audits)
}

func TestOIDCCandidateVerificationPublicationPostgres(t *testing.T) {
	fixture := newCatalogDBFixture(t)
	ctx := fixture.ctx
	actor := domain.AuthProviderAdministrator{ID: fixture.recovery.ID, Generation: fixture.recovery.AuthGeneration}
	recoveryProvider, newProvider := verificationProvider(fixture.recoveryPin), verificationProvider(fixture.pin)
	var recoveryOffline bool
	discover := func(_ context.Context, values verificationCatalogValues) (map[string][32]byte, error) {
		endpoints := make(map[string][32]byte, len(values.Settings.Providers))
		for _, provider := range values.Settings.Providers {
			if recoveryOffline && provider.ID == recoveryProvider.ID {
				return nil, errors.New("unrelated provider is offline")
			}
			endpoints[provider.ID] = sha256.Sum256([]byte(provider.ID))
		}
		return endpoints, nil
	}
	main := verificationAdminFixtureWithDiscovery(t, fixture, fixture.repo, "application", "1", discover)
	replica := verificationAdminFixtureWithDiscovery(t, fixture, fixture.replica, "application", "1", discover)
	operation := func(admin *service.AuthProviderAdministration, request service.AuthProviderVerificationRequest) uuid.UUID {
		t.Helper()
		status, err := admin.Create(ctx, actor, request)
		if err != nil {
			t.Fatal(err)
		}
		return status.ID
	}
	authorize := func(admin *service.AuthProviderAdministration, id uuid.UUID, providerID string) domain.AuthProviderVerificationStart {
		t.Helper()
		start, err := admin.Authorize(ctx, actor, id, providerID)
		if err != nil {
			t.Fatal(err)
		}
		return start
	}
	complete := func(admin *service.AuthProviderAdministration, id uuid.UUID, start domain.AuthProviderVerificationStart, credential, subject string) error {
		t.Helper()
		providerID := start.Attempt.Correlation.RegistrationID
		return admin.Complete(ctx, actor, id, providerID, "/auth/callback/"+providerID, start.State, start.BrowserBinding,
			url.Values{"expected_credential": {credential}, "subject": {subject}})
	}
	publish := func(admin *service.AuthProviderAdministration, id uuid.UUID, revision int64) int64 {
		t.Helper()
		next, err := admin.Publish(ctx, actor, id, revision)
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	verify := func(admin *service.AuthProviderAdministration, id uuid.UUID, providerID, credential, subject string) {
		t.Helper()
		if err := complete(admin, id, authorize(main, id, providerID), credential, subject); err != nil {
			t.Fatal(err)
		}
	}
	initial := operation(main, service.AuthProviderVerificationRequest{Kind: "activate_catalog", Providers: []domain.AuthProviderSettings{recoveryProvider},
		Replacements: map[string][]byte{recoveryProvider.ID: []byte("initial-secret")}})
	var ciphertext string
	if err := fixture.db.QueryRowContext(ctx, `SELECT replacements::text FROM auth_provider_verifications WHERE id=$1`, initial).Scan(&ciphertext); err != nil ||
		strings.Contains(ciphertext, "initial-secret") || !strings.Contains(ciphertext, "Ciphertext") {
		t.Fatalf("expected encrypted staging: %v", err)
	}
	start := authorize(main, initial, recoveryProvider.ID)
	key := start.Attempt.Correlation
	for _, wrong := range []domain.OIDCLoginCorrelation{
		{StateDigest: sha256.Sum256([]byte("wrong")), BrowserDigest: key.BrowserDigest, RegistrationID: key.RegistrationID, CallbackURI: key.CallbackURI, Revision: key.Revision},
		{StateDigest: key.StateDigest, BrowserDigest: sha256.Sum256([]byte("wrong")), RegistrationID: key.RegistrationID, CallbackURI: key.CallbackURI, Revision: key.Revision},
		{StateDigest: key.StateDigest, BrowserDigest: key.BrowserDigest, RegistrationID: newProvider.ID, CallbackURI: key.CallbackURI, Revision: key.Revision},
		{StateDigest: key.StateDigest, BrowserDigest: key.BrowserDigest, RegistrationID: key.RegistrationID, CallbackURI: key.CallbackURI + "-wrong", Revision: key.Revision},
		{StateDigest: key.StateDigest, BrowserDigest: key.BrowserDigest, RegistrationID: key.RegistrationID, CallbackURI: key.CallbackURI},
	} {
		if _, err := fixture.replica.ClaimVerificationAttempt(ctx, initial, actor, wrong); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
			t.Fatalf("mismatched attempt was not rejected: %v", err)
		}
	}
	wrongActor := domain.AuthProviderAdministrator{ID: fixture.invited.ID, Generation: fixture.invited.AuthGeneration}
	if _, err := fixture.replica.ClaimVerificationAttempt(ctx, initial, wrongActor, key); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("wrong actor was not rejected: %v", err)
	}
	if _, consumed, err := NewOIDCLoginRepository(fixture.db).Consume(ctx, key); err != nil || consumed {
		t.Fatalf("normal login claimed candidate: consumed=%v err=%v", consumed, err)
	}
	if err := complete(replica, initial, start, "wrong-secret", "recovery-subject"); !errors.Is(err, domain.ErrApplicationConfigurationInvalid) {
		t.Fatalf("failed exchange produced proof: %v", err)
	}
	if err := complete(replica, initial, start, "initial-secret", "recovery-subject"); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("failed callback replayed: %v", err)
	}
	verify(replica, initial, recoveryProvider.ID, "initial-secret", "other-subject")
	if _, err := main.Publish(ctx, actor, initial, 0); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("initial activation accepted a different external identity: %v", err)
	}
	verify(replica, initial, recoveryProvider.ID, "initial-secret", "recovery-subject")
	if _, err := fixture.db.ExecContext(ctx, `ALTER TABLE audit_events ADD CONSTRAINT test_verification_audit_failure CHECK
		(operation <> 'application_configuration.activate') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = fixture.db.Exec(`ALTER TABLE audit_events DROP CONSTRAINT IF EXISTS test_verification_audit_failure`)
	})
	if _, err := replica.Publish(ctx, actor, initial, 0); err == nil {
		t.Fatal("publication succeeded despite audit failure")
	}
	if _, err := fixture.repo.GetMutationSnapshot(ctx); !errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
		t.Fatalf("failed publication left an active catalog: %v", err)
	}
	if status, err := main.Status(ctx, actor, initial); err != nil || status.State != "verified" {
		t.Fatalf("failed publication consumed proof: state=%s err=%v", status.State, err)
	}
	if _, err := fixture.db.ExecContext(ctx, `ALTER TABLE audit_events DROP CONSTRAINT test_verification_audit_failure`); err != nil {
		t.Fatal(err)
	}
	tx, err := fixture.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if lockErr := lockAuthProviderCatalog(ctx, tx, false); lockErr != nil {
		t.Fatal(lockErr)
	}
	results := make(chan error, 2)
	for _, admin := range []*service.AuthProviderAdministration{main, replica} {
		go func() { _, publishErr := admin.Publish(ctx, actor, initial, 0); results <- publishErr }()
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		var waiting int
		if waitErr := fixture.db.QueryRowContext(waitCtx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND classid=$1 AND objid=$2
			AND mode='ExclusiveLock' AND NOT granted`, authProviderCatalogLockClass, authProviderCatalogLockObject).Scan(&waiting); waitErr != nil {
			t.Fatal(waitErr)
		}
		if waiting == 2 {
			break
		}
		runtime.Gosched()
	}
	if unblockErr := tx.Rollback(); unblockErr != nil {
		t.Fatal(unblockErr)
	}
	first, second := <-results, <-results
	firstWon := first == nil && errors.Is(second, domain.ErrApplicationConfigurationConflict)
	secondWon := second == nil && errors.Is(first, domain.ErrApplicationConfigurationConflict)
	if !firstWon && !secondWon {
		t.Fatalf("exactly one publication must succeed: first=%v second=%v", first, second)
	}
	if _, readErr := fixture.repo.GetVerification(ctx, initial, actor); !errors.Is(readErr, domain.ErrApplicationConfigurationNotFound) {
		t.Fatalf("publication did not purge ciphertext: %v", readErr)
	}
	var attributed bool
	if auditErr := fixture.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM audit_events WHERE operation='application_configuration.activate'
		AND actor_principal_id=$1 AND actor_origin='oidc')`, actor.ID).Scan(&attributed); auditErr != nil || !attributed {
		t.Fatalf("publication audit not attributed: exists=%v err=%v", attributed, auditErr)
	}
	recoveryOffline = true
	added := operation(main, service.AuthProviderVerificationRequest{Kind: "upsert_provider", ExpectedRevision: 1, Provider: &newProvider,
		Replacements: map[string][]byte{newProvider.ID: []byte("new-secret")}})
	verify(replica, added, newProvider.ID, "new-secret", "other-subject")
	addedRevision := publish(replica, added, 1)
	snapshot, err := fixture.repo.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Settings.Providers[0].ClientID = "unverified-client"
	effective, err := fixture.policy.Token(snapshot.GroupID, snapshot.Revision, snapshot.Ownership)
	if err != nil {
		t.Fatal(err)
	}
	prepared := domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog]{Snapshot: snapshot, Ownership: snapshot.Ownership, PreparedAt: time.Now()}
	if _, publishErr := fixture.repo.PublishAsAdministrator(ctx, prepared, []domain.OIDCRegistrationPin{fixture.recoveryPin, fixture.pin},
		domain.AuthProviderPublicationGuard{Policy: fixture.policy, Administrator: actor, Revision: effective}); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("proofless client change published: %v", publishErr)
	}
	orderedRevision, err := main.Arrange(ctx, actor, addedRevision, []string{newProvider.ID, recoveryProvider.ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	rotated := operation(main, service.AuthProviderVerificationRequest{Kind: "upsert_provider", ExpectedRevision: orderedRevision, Provider: &newProvider,
		Replacements: map[string][]byte{newProvider.ID: []byte("rotated-secret")}})
	verify(replica, rotated, newProvider.ID, "rotated-secret", "other-subject")
	rotatedRevision := publish(main, rotated, orderedRevision)
	retiredRevision, err := replica.Arrange(ctx, actor, rotatedRevision, nil, newProvider.ID)
	if err != nil {
		t.Fatal(err)
	}
	recoveryOffline = false
	if _, err = main.Create(ctx, actor, service.AuthProviderVerificationRequest{Kind: "restore_revision", ExpectedRevision: retiredRevision, HistoricalRevision: addedRevision}); !errors.Is(err, domain.ErrApplicationConfigurationInvalid) {
		t.Fatalf("restore reused a retired secret: %v", err)
	}
	restored := operation(main, service.AuthProviderVerificationRequest{Kind: "restore_revision", ExpectedRevision: retiredRevision, HistoricalRevision: addedRevision,
		Replacements: map[string][]byte{newProvider.ID: []byte("replacement-after-retirement")}})
	verify(replica, restored, newProvider.ID, "replacement-after-retirement", "other-subject")
	restoredRevision := publish(main, restored, retiredRevision)
	advanced := verificationAdminFixture(t, fixture, fixture.replica, "2")
	reactivate := operation(advanced, service.AuthProviderVerificationRequest{Kind: "activate_catalog", ExpectedRevision: restoredRevision,
		Providers: []domain.AuthProviderSettings{recoveryProvider}, Replacements: map[string][]byte{recoveryProvider.ID: []byte("new-epoch-secret")}})
	newEpoch := authorize(advanced, reactivate, recoveryProvider.ID)
	if err = complete(advanced, reactivate, newEpoch, "new-epoch-secret", "other-subject"); err != nil {
		t.Fatal(err)
	}
	if _, err = advanced.Publish(ctx, actor, reactivate, restoredRevision); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("post-recovery activation did not require a matching admin: %v", err)
	}
	newEpoch = authorize(advanced, reactivate, recoveryProvider.ID)
	if err = complete(advanced, reactivate, newEpoch, "new-epoch-secret", "recovery-subject"); err != nil {
		t.Fatal(err)
	}
	_ = publish(advanced, reactivate, restoredRevision)
}

func TestOIDCCandidateEndpointDriftPostgres(t *testing.T) {
	fixture := newCatalogDBFixture(t)
	ctx := fixture.ctx
	actor := domain.AuthProviderAdministrator{ID: fixture.recovery.ID, Generation: fixture.recovery.AuthGeneration}
	provider := verificationProvider(fixture.recoveryPin)
	verifiedEndpoints := sha256.Sum256([]byte(provider.ID))
	changedEndpoints := sha256.Sum256([]byte("changed token endpoint"))
	var id uuid.UUID
	var proofAttempt domain.AuthProviderVerificationAttempt
	var drift, substitute, unavailable, expire bool
	admin := verificationAdminFixtureWithDiscovery(t, fixture, fixture.repo, "application", "1",
		func(ctx context.Context, values verificationCatalogValues) (map[string][32]byte, error) {
			var available bool
			if lockErr := fixture.replica.db.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1,$2)`,
				authProviderCatalogLockClass, authProviderCatalogLockObject).Scan(&available); lockErr != nil || !available {
				t.Fatalf("discovery ran under the catalog lock: available=%v err=%v", available, lockErr)
			}
			if len(values.Settings.Providers) != 1 || string(values.Credentials[domain.AuthProviderCredentialSlot(provider.ID)]) != "candidate-secret" {
				t.Fatal("discovery did not prepare the exact candidate")
			}
			if unavailable {
				return nil, errors.New("upstream discovery unavailable")
			}
			endpoints := verifiedEndpoints
			if drift {
				endpoints = changedEndpoints
			}
			if substitute {
				replacement := proofAttempt
				replacement.Endpoints = changedEndpoints
				if recordErr := fixture.replica.RecordVerificationResult(ctx, id, actor, replacement, true, true); recordErr != nil {
					t.Fatal(recordErr)
				}
			}
			if expire {
				if _, expireErr := fixture.replica.db.ExecContext(ctx, `UPDATE auth_provider_verifications SET results=jsonb_set(
					results, ARRAY[$2,'expires_at'], to_jsonb(clock_timestamp())) WHERE id=$1`, id, provider.ID); expireErr != nil {
					t.Fatal(expireErr)
				}
			}
			return map[string][32]byte{provider.ID: endpoints}, nil
		})
	status, err := admin.Create(ctx, actor, service.AuthProviderVerificationRequest{Kind: "activate_catalog", Providers: []domain.AuthProviderSettings{provider},
		Replacements: map[string][]byte{provider.ID: []byte("candidate-secret")}})
	if err != nil {
		t.Fatal(err)
	}
	id = status.ID
	verify := func() {
		t.Helper()
		start, authorizeErr := admin.Authorize(ctx, actor, id, provider.ID)
		if authorizeErr != nil {
			t.Fatal(authorizeErr)
		}
		proofAttempt = start.Attempt
		proofAttempt.ExpiresAt = time.Now().Add(time.Minute)
		if completeErr := admin.Complete(ctx, actor, id, provider.ID, "/auth/callback/"+provider.ID, start.State, start.BrowserBinding,
			url.Values{"expected_credential": {"candidate-secret"}, "subject": {"recovery-subject"}}); completeErr != nil {
			t.Fatal(completeErr)
		}
	}
	verify()
	assertRejected := func(wantErr error, wantState string) {
		t.Helper()
		if _, publishErr := admin.Publish(ctx, actor, id, 0); !errors.Is(publishErr, wantErr) {
			t.Fatalf("expected %v, got %v", wantErr, publishErr)
		}
		if _, snapshotErr := fixture.repo.GetMutationSnapshot(ctx); !errors.Is(snapshotErr, domain.ErrApplicationConfigurationNotFound) {
			t.Fatalf("rejected proof changed the catalog: %v", snapshotErr)
		}
		if current, statusErr := admin.Status(ctx, actor, id); statusErr != nil || current.State != wantState {
			t.Fatalf("rejected publication consumed proof: %+v, %v", current, statusErr)
		}
	}
	unavailable = true
	assertRejected(domain.ErrApplicationConfigurationInvalid, "verified")
	unavailable, drift = false, true
	assertRejected(domain.ErrApplicationConfigurationConflict, "verified")
	drift, substitute = false, true
	assertRejected(domain.ErrApplicationConfigurationConflict, "verified")
	substitute, expire = false, true
	verify()
	assertRejected(domain.ErrApplicationConfigurationConflict, "pending")
	expire = false
	verify()
	if revision, publishErr := admin.Publish(ctx, actor, id, 0); publishErr != nil || revision != 1 {
		t.Fatalf("matching discovery could not publish: revision=%d err=%v", revision, publishErr)
	}
	if _, proofErr := fixture.repo.GetVerification(ctx, id, actor); !errors.Is(proofErr, domain.ErrApplicationConfigurationNotFound) {
		t.Fatalf("successful publication retained proof: %v", proofErr)
	}
}

func TestOIDCCandidateGoogleGitHubActivationPostgres(t *testing.T) {
	fixture := newCatalogDBFixture(t)
	ctx := fixture.ctx
	admin := verificationAdminFixture(t, fixture, fixture.repo, "1")
	adminRole := domain.GlobalRoleAdmin
	actorUser, err := fixture.repo.users.Update(ctx, fixture.invited.ID, repository.UserPatch{GlobalRole: &adminRole, UpdatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	actor := domain.AuthProviderAdministrator{ID: actorUser.ID, Generation: actorUser.AuthGeneration}
	bindGoogleIssuer := func(issuer string) {
		t.Helper()
		if _, bindErr := fixture.db.ExecContext(ctx, `UPDATE users SET oidc_issuer=$2,oidc_subject='google-admin' WHERE id=$1`, actor.ID, issuer); bindErr != nil {
			t.Fatal(bindErr)
		}
	}
	bindGoogleIssuer("accounts.google.com")
	google := domain.AuthProviderSettings{ID: fixture.pin.RegistrationID, Kind: auth.ProviderKindOIDC, Label: "Google", Issuer: "https://accounts.google.com", ClientID: "google-client"}
	github := domain.AuthProviderSettings{ID: uuid.NewString(), Kind: auth.ProviderKindGitHub, Label: "GitHub", ClientID: "github-client"}
	t.Cleanup(func() {
		_, _ = fixture.db.Exec(`DELETE FROM oidc_registrations WHERE id=$1`, github.ID)
	})
	status, err := admin.Create(ctx, actor, service.AuthProviderVerificationRequest{Kind: "activate_catalog", Providers: []domain.AuthProviderSettings{google, github},
		Replacements: map[string][]byte{google.ID: []byte("google-secret"), github.ID: []byte("github-secret")}})
	if err != nil {
		t.Fatal(err)
	}
	verify := func(provider domain.AuthProviderSettings, credential, subject string) {
		t.Helper()
		start, authorizeErr := admin.Authorize(ctx, actor, status.ID, provider.ID)
		if authorizeErr != nil {
			t.Fatal(authorizeErr)
		}
		if completeErr := admin.Complete(ctx, actor, status.ID, provider.ID, "/auth/callback/"+provider.ID, start.State, start.BrowserBinding,
			url.Values{"expected_credential": {credential}, "subject": {subject}}); completeErr != nil {
			t.Fatal(completeErr)
		}
	}
	verify(github, "github-secret", "123456")
	for _, subject := range []string{"different-google-user", "google-admin"} {
		verify(google, "google-secret", subject)
		current, statusErr := admin.Status(ctx, actor, status.ID)
		if statusErr != nil || current.State != "pending" || !current.AdminMatchRequired || current.AdminMatchSatisfied || current.PublicationEligible ||
			current.Providers[google.ID] != "verified" || current.Providers[github.ID] != "verified" {
			t.Fatalf("expected successful provider tests without an exact binding for %s: %+v, %v", subject, current, statusErr)
		}
		if _, publishErr := admin.Publish(ctx, actor, status.ID, 0); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
			t.Fatalf("publication accepted a mismatched identity for %s: %v", subject, publishErr)
		}
	}
	bindGoogleIssuer(google.Issuer)
	verify(google, "google-secret", "google-admin")
	current, err := admin.Status(ctx, actor, status.ID)
	if err != nil || current.State != "verified" || !current.AdminMatchSatisfied || !current.PublicationEligible ||
		current.Providers[google.ID] != "verified" || current.Providers[github.ID] != "verified" {
		t.Fatalf("one match should make both verified providers publishable: %+v, %v", current, err)
	}
	if revision, publishErr := admin.Publish(ctx, actor, status.ID, 0); publishErr != nil || revision != 1 {
		t.Fatalf("mixed activation failed: revision=%d err=%v", revision, publishErr)
	}
}

func TestOIDCCandidateAdministratorRepromotionPostgres(t *testing.T) {
	fixture := newCatalogDBFixture(t)
	ctx := fixture.ctx
	admin := verificationAdminFixture(t, fixture, fixture.repo, "1")
	setRole := func(role domain.GlobalRole) domain.AuthProviderAdministrator {
		t.Helper()
		var generation int64
		updateErr := fixture.db.QueryRowContext(ctx, `WITH role_change AS (
			UPDATE principals SET global_role=$2 WHERE id=$1 RETURNING id
		) UPDATE users SET auth_generation=auth_generation+1 FROM role_change WHERE users.id=role_change.id
		RETURNING auth_generation`, fixture.invited.ID, role).Scan(&generation)
		if updateErr != nil {
			t.Fatal(updateErr)
		}
		return domain.AuthProviderAdministrator{ID: fixture.invited.ID, Generation: generation}
	}
	actor := setRole(domain.GlobalRoleAdmin)
	provider := verificationProvider(fixture.pin)
	if _, bindErr := fixture.db.ExecContext(ctx, `UPDATE users SET oidc_issuer=$2,oidc_subject='admin-subject' WHERE id=$1`, actor.ID, provider.Issuer); bindErr != nil {
		t.Fatal(bindErr)
	}
	operation, err := admin.Create(ctx, actor, service.AuthProviderVerificationRequest{Kind: "activate_catalog", Providers: []domain.AuthProviderSettings{provider},
		Replacements: map[string][]byte{provider.ID: []byte("candidate-secret")}})
	if err != nil {
		t.Fatal(err)
	}
	authorize := func() domain.AuthProviderVerificationStart {
		t.Helper()
		start, authorizeErr := admin.Authorize(ctx, actor, operation.ID, provider.ID)
		if authorizeErr != nil {
			t.Fatal(authorizeErr)
		}
		return start
	}
	complete := func(administrator domain.AuthProviderAdministrator, start domain.AuthProviderVerificationStart) error {
		return admin.Complete(ctx, administrator, operation.ID, provider.ID, "/auth/callback/"+provider.ID, start.State, start.BrowserBinding,
			url.Values{"expected_credential": {"candidate-secret"}, "subject": {"admin-subject"}})
	}
	if completeErr := complete(actor, authorize()); completeErr != nil {
		t.Fatal(completeErr)
	}
	inFlight := authorize()
	setRole(domain.GlobalRoleUser)
	if _, createErr := admin.Create(ctx, actor, service.AuthProviderVerificationRequest{Kind: "activate_catalog", Providers: []domain.AuthProviderSettings{provider},
		Replacements: map[string][]byte{provider.ID: []byte("candidate-secret")}}); !errors.Is(createErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("demoted administrator staged another candidate: %v", createErr)
	}
	current := setRole(domain.GlobalRoleAdmin)
	for _, administrator := range []domain.AuthProviderAdministrator{actor, current} {
		if revision, publishErr := admin.Publish(ctx, administrator, operation.ID, 0); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
			t.Fatalf("re-promotion revived the old proof: revision=%d err=%v", revision, publishErr)
		}
		if completeErr := complete(administrator, inFlight); !errors.Is(completeErr, domain.ErrApplicationConfigurationConflict) &&
			!errors.Is(completeErr, domain.ErrApplicationConfigurationNotFound) {
			t.Fatalf("re-promotion revived an in-flight callback: %v", completeErr)
		}
	}
	if _, snapshotErr := fixture.repo.GetMutationSnapshot(ctx); !errors.Is(snapshotErr, domain.ErrApplicationConfigurationNotFound) {
		t.Fatalf("invalidated proof changed the catalog: %v", snapshotErr)
	}
}

func TestOIDCCandidateExpiryAndAdministratorFencePostgres(t *testing.T) {
	fixture := newCatalogDBFixture(t)
	ctx := fixture.ctx
	admin := verificationAdminFixture(t, fixture, fixture.repo, "1")
	recovery := domain.AuthProviderAdministrator{ID: fixture.recovery.ID, Generation: fixture.recovery.AuthGeneration}
	invited := domain.AuthProviderAdministrator{ID: fixture.invited.ID, Generation: fixture.invited.AuthGeneration}
	provider := verificationProvider(fixture.recoveryPin)
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, err := fixture.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	create := func(actor domain.AuthProviderAdministrator, kind string, revision int64) uuid.UUID {
		t.Helper()
		request := service.AuthProviderVerificationRequest{Kind: kind, ExpectedRevision: revision, Replacements: map[string][]byte{provider.ID: []byte("candidate-secret")}}
		if kind == "activate_catalog" {
			request.Providers = []domain.AuthProviderSettings{provider}
		} else {
			request.Provider = &provider
		}
		status, err := admin.Create(ctx, actor, request)
		if err != nil {
			t.Fatal(err)
		}
		return status.ID
	}
	authorize := func(actor domain.AuthProviderAdministrator, id uuid.UUID) domain.AuthProviderVerificationStart {
		t.Helper()
		start, err := admin.Authorize(ctx, actor, id, provider.ID)
		if err != nil {
			t.Fatal(err)
		}
		return start
	}
	complete := func(actor domain.AuthProviderAdministrator, id uuid.UUID, start domain.AuthProviderVerificationStart) error {
		return admin.Complete(ctx, actor, id, provider.ID, "/auth/callback/"+provider.ID, start.State, start.BrowserBinding,
			url.Values{"expected_credential": {"candidate-secret"}, "subject": {"recovery-subject"}})
	}
	id := create(recovery, "activate_catalog", 0)
	execSQL(`UPDATE auth_provider_verifications SET expires_at=clock_timestamp() + INTERVAL '1 minute' WHERE id=$1`, id)
	start := authorize(recovery, id)
	var capped bool
	if readErr := fixture.db.QueryRowContext(ctx, `SELECT attempt.expires_at=op.expires_at FROM oidc_login_requests attempt
		JOIN auth_provider_verifications op ON attempt.verification_id=op.id WHERE op.id=$1`, id).Scan(&capped); readErr != nil || !capped {
		t.Fatalf("attempt outlived its operation: capped=%v err=%v", capped, readErr)
	}
	execSQL(`UPDATE oidc_login_requests SET expires_at=clock_timestamp() WHERE verification_id=$1`, id)
	if err := complete(recovery, id, start); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("expired attempt accepted: %v", err)
	}
	if err := complete(recovery, id, authorize(recovery, id)); err != nil {
		t.Fatal(err)
	}
	proofAttempt := start.Attempt
	proofAttempt.ExpiresAt = time.Now().Add(-time.Hour)
	if recordErr := fixture.repo.RecordVerificationResult(ctx, id, recovery, proofAttempt, true, true); !errors.Is(recordErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("late result recorded after attempt deadline: %v", recordErr)
	}
	proofAttempt.ExpiresAt = time.Now().Add(time.Hour)
	if recordErr := fixture.repo.RecordVerificationResult(ctx, id, recovery, proofAttempt, true, false); recordErr != nil {
		t.Fatal(recordErr)
	}
	if status, statusErr := admin.Status(ctx, recovery, id); statusErr != nil || status.State != "verified" || status.Providers[provider.ID] != "verified" {
		t.Fatalf("less useful proof replaced current administrator proof: %+v, %v", status, statusErr)
	}
	if readErr := fixture.db.QueryRowContext(ctx, `SELECT (results->$2->>'expires_at')::timestamptz=expires_at
		FROM auth_provider_verifications WHERE id=$1`, id, provider.ID).Scan(&capped); readErr != nil || !capped {
		t.Fatalf("proof outlived its operation: capped=%v err=%v", capped, readErr)
	}
	execSQL(`UPDATE auth_provider_verifications SET results=jsonb_set(results, ARRAY[$2,'expires_at'], to_jsonb(clock_timestamp())) WHERE id=$1`, id, provider.ID)
	if _, err := admin.Publish(ctx, recovery, id, 0); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("expired proof published: %v", err)
	}
	if err := complete(recovery, id, authorize(recovery, id)); err != nil {
		t.Fatal(err)
	}
	stale := create(recovery, "activate_catalog", 0)
	if _, err := admin.Publish(ctx, recovery, id, 0); err != nil {
		t.Fatal(err)
	}
	if status, statusErr := admin.Status(ctx, recovery, stale); statusErr != nil || status.State != "stale" {
		t.Fatalf("stale candidate not reported: %+v, %v", status, statusErr)
	}
	if _, authorizeErr := admin.Authorize(ctx, recovery, stale, provider.ID); !errors.Is(authorizeErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("stale candidate authorized: %v", authorizeErr)
	}

	execSQL(`UPDATE principals SET global_role='admin' WHERE id=$1`, invited.ID)
	toDemote := create(invited, "upsert_provider", 1)
	if err := complete(invited, toDemote, authorize(invited, toDemote)); err != nil {
		t.Fatal(err)
	}
	inFlight := authorize(invited, toDemote)
	execSQL(`UPDATE principals SET global_role='user' WHERE id=$1`, invited.ID)
	if callbackErr := complete(invited, toDemote, inFlight); !errors.Is(callbackErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("demoted administrator recorded a new proof: %v", callbackErr)
	}
	if _, err := admin.Publish(ctx, invited, toDemote, 1); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("demoted administrator published: %v", err)
	}
	newGeneration := create(recovery, "upsert_provider", 1)
	if err := complete(recovery, newGeneration, authorize(recovery, newGeneration)); err != nil {
		t.Fatal(err)
	}
	execSQL(`UPDATE users SET auth_generation=auth_generation+1 WHERE id=$1`, recovery.ID)
	if _, err := admin.Publish(ctx, recovery, newGeneration, 1); !errors.Is(err, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("old administrator generation published: %v", err)
	}
	if _, err := fixture.repo.GetVerification(ctx, newGeneration, recovery); err != nil {
		t.Fatalf("failed administrator fence consumed proof: %v", err)
	}
	if err := NewOIDCLoginRepository(fixture.db).DeleteExpired(ctx); err != nil {
		t.Fatal(err)
	}
	for operation, actor := range map[uuid.UUID]domain.AuthProviderAdministrator{stale: recovery, toDemote: invited, newGeneration: recovery} {
		if _, readErr := fixture.repo.GetVerification(ctx, operation, actor); !errors.Is(readErr, domain.ErrApplicationConfigurationNotFound) {
			t.Fatalf("terminal candidate ciphertext was retained: %v", readErr)
		}
	}
	recovery.Generation++
	operations := make([]uuid.UUID, 0, 8)
	for range 8 {
		operations = append(operations, create(recovery, "upsert_provider", 1))
	}
	if _, createErr := admin.Create(ctx, recovery, service.AuthProviderVerificationRequest{Kind: "upsert_provider", ExpectedRevision: 1,
		Provider: &provider, Replacements: map[string][]byte{provider.ID: []byte("candidate-secret")}}); !errors.Is(createErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("staging limit was not enforced: %v", createErr)
	}
	expired := operations[0]
	_ = authorize(recovery, expired)
	execSQL(`UPDATE auth_provider_verifications SET expires_at=clock_timestamp() WHERE id=$1`, expired)
	if status, statusErr := admin.Status(ctx, recovery, expired); statusErr != nil || status.State != "expired" {
		t.Fatalf("expired operation not reported: %+v, %v", status, statusErr)
	}
	if _, authorizeErr := admin.Authorize(ctx, recovery, expired, provider.ID); !errors.Is(authorizeErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("expired operation authorized: %v", authorizeErr)
	}
	_ = create(recovery, "upsert_provider", 1)
	if cleanupErr := NewOIDCLoginRepository(fixture.db).DeleteExpired(ctx); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	var remaining int
	if readErr := fixture.db.QueryRowContext(ctx, `SELECT count(*) FROM oidc_login_requests WHERE verification_id=$1`, expired).Scan(&remaining); readErr != nil || remaining != 0 {
		t.Fatalf("expired operation retained its attempt: %d, %v", remaining, readErr)
	}
}

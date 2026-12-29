package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

func TestInstallationWizardPostgres(t *testing.T) {
	db, replica, ctx := authCatalogTestDB(t, "00084")
	installationExec(t, db, ctx, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent, armed_epoch) VALUES (7, 'normal', 7)`)
	policy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 7, Intent: domain.InstallationIntentNormal}
	repo, other := NewInstallationBootstrapRepository(db), NewInstallationBootstrapRepository(replica)
	setup := service.NewInstallationBootstrap(repo, policy)
	redeem := func(replace bool) string {
		t.Helper()
		code, issueErr := setup.Issue(ctx, replace)
		if issueErr != nil {
			t.Fatal(issueErr)
		}
		token, _, redeemErr := setup.Redeem(ctx, code)
		if redeemErr != nil {
			t.Fatal(redeemErr)
		}
		return token
	}
	ring, ringErr := secret.ParseKeyring(strings.NewReader(`{"version":1,"write_key_id":"test","keys":{"test":"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="}}`))
	if ringErr != nil {
		t.Fatal(ringErr)
	}
	const origin = "https://coyote.example.com"
	const publicURL = origin + ":443"
	const callback = publicURL + "/auth/callback/github"
	const issuer = "urn:coyote:identity:github.com"
	provider := domain.AuthProviderSettings{ID: "github", Label: "GitHub", Kind: "github", ClientID: "client"}
	var draftID uuid.UUID
	var state string
	var beforeExchange func()
	var endpoints [32]byte
	externalSubject := "123"
	oauth := service.AuthProviderVerificationOAuth{
		Discover: func(context.Context, service.ApplicationConfigurationValues[domain.AuthProviderCatalog]) (map[string][32]byte, error) {
			return map[string][32]byte{"github": endpoints}, nil
		},
		Begin: func(_ context.Context, values service.ApplicationConfigurationValues[domain.AuthProviderCatalog], revision [32]byte, id uuid.UUID, registration string) (domain.AuthProviderVerificationStart, error) {
			if string(values.Credentials[domain.AuthProviderCredentialSlot(registration)]) != "secret-value" {
				t.Fatal("draft credential did not decrypt")
			}
			draftID, state = id, "coyote-verify."+id.String()+"."+oauth2.GenerateVerifier()
			return domain.AuthProviderVerificationStart{URL: "https://github.com/login/oauth/authorize", Attempt: domain.AuthProviderVerificationAttempt{
				Correlation: domain.OIDCLoginCorrelation{StateDigest: sha256.Sum256([]byte(state)), RegistrationID: registration, CallbackURI: callback, Revision: revision},
			}}, nil
		},
		Complete: func(context.Context, service.ApplicationConfigurationValues[domain.AuthProviderCatalog], domain.AuthProviderVerificationAttempt, url.Values) (string, string, error) {
			if beforeExchange != nil {
				beforeExchange()
			}
			return issuer, externalSubject, nil
		},
	}
	newWizard := func(store *InstallationBootstrapRepository) *service.InstallationWizard {
		return service.NewInstallationWizard(store, policy, func() (*secret.CredentialCipher, error) { return ring, nil },
			func(catalog domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
				return auth.CatalogOIDCPins(catalog, publicURL, auth.OIDCOutboundPolicy{})
			}, oauth)
	}
	wizard, restarted := newWizard(repo), newWizard(other)
	token := redeem(false)
	assertErr := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("got error %v, want %v", err, want)
		}
	}
	_, invalid := wizard.Status(ctx, "invalid", "storage")
	assertErr(invalid, domain.ErrInstallationWizardSession)
	_, missing := wizard.AuthorizeProvider(ctx, token, 0)
	assertErr(missing, domain.ErrApplicationConfigurationConflict)
	_, empty := wizard.SaveProvider(ctx, token, 0, provider, nil)
	assertErr(empty, domain.ErrApplicationConfigurationInvalid)
	invalidProvider := provider
	invalidProvider.Label = ""
	_, invalidDraft := wizard.SaveProvider(ctx, token, 0, invalidProvider, []byte("secret-value"))
	assertErr(invalidDraft, domain.ErrApplicationConfigurationInvalid)
	_, saveErr := wizard.SaveProvider(ctx, token, 0, provider, []byte("secret-value"))
	assertErr(saveErr, nil)
	_, stale := restarted.SaveProvider(ctx, token, 0, provider, []byte("secret-value"))
	assertErr(stale, domain.ErrApplicationConfigurationConflict)
	assertErr(wizard.ValidateStorage(ctx, token, "", nil), domain.ErrApplicationConfigurationInvalid)
	assertErr(wizard.ValidateStorage(ctx, token, "storage", func(context.Context) error { return nil }), nil)
	status, statusErr := restarted.Status(ctx, token, "storage")
	assertErr(statusErr, nil)
	if status.Revision != 1 || status.Provider == nil || !status.StorageValidated || status.ProofExpiresAt != nil {
		t.Fatalf("unexpected resumed status: %+v", status)
	}
	olderErr := wizard.ValidateStorage(ctx, token, "storage", func(probeCtx context.Context) error {
		newerErr := restarted.ValidateStorage(probeCtx, token, "storage", func(context.Context) error { return errors.New("unavailable") })
		assertErr(newerErr, domain.ErrApplicationConfigurationInvalid)
		return nil
	})
	assertErr(olderErr, domain.ErrApplicationConfigurationConflict)
	status, statusErr = wizard.Status(ctx, token, "storage")
	assertErr(statusErr, nil)
	if status.StorageValidated {
		t.Fatal("older probe restored success after newer validation failed")
	}
	olderErr = wizard.ValidateStorage(ctx, token, "storage", func(probeCtx context.Context) error {
		assertErr(restarted.ValidateStorage(probeCtx, token, "new-storage", func(context.Context) error { return nil }), nil)
		return nil
	})
	assertErr(olderErr, domain.ErrApplicationConfigurationConflict)
	status, statusErr = wizard.Status(ctx, token, "new-storage")
	assertErr(statusErr, nil)
	if !status.StorageValidated {
		t.Fatal("older probe replaced the newer storage fingerprint")
	}
	status, statusErr = wizard.Status(ctx, token, "storage")
	assertErr(statusErr, nil)
	if status.StorageValidated {
		t.Fatal("newer validation authorized an outdated storage fingerprint")
	}
	authorize := func(session string) {
		t.Helper()
		authorizationURL, authErr := wizard.AuthorizeProvider(ctx, session, 1)
		assertErr(authErr, nil)
		if authorizationURL == "" {
			t.Fatal("missing authorization URL")
		}
	}
	authorize(token)
	assertErr(restarted.FinalizeProvider(ctx, token, draftID, callback, nil), domain.ErrApplicationConfigurationInvalid)
	response := func() url.Values { return url.Values{"state": {state}, "code": {"sample"}} }
	assertErr(restarted.FinalizeProvider(ctx, token, draftID, origin, response()), domain.ErrApplicationConfigurationConflict)
	externalSubject = "not-a-github-id"
	assertErr(restarted.FinalizeProvider(ctx, token, draftID, callback, response()), domain.ErrApplicationConfigurationInvalid)
	externalSubject = "123"
	authorize(token)
	assertErr(restarted.FinalizeProvider(ctx, token, draftID, callback, response()), nil)
	assertErr(restarted.FinalizeProvider(ctx, token, draftID, callback, response()), domain.ErrApplicationConfigurationConflict)
	status, statusErr = wizard.Status(ctx, token, "storage")
	assertErr(statusErr, nil)
	if status.ProofExpiresAt == nil || !status.ProofExpiresAt.After(time.Now()) {
		t.Fatal("proof was not persisted")
	}
	var persisted string
	assertErr(db.QueryRowContext(ctx, `SELECT progress::text FROM installation_wizard WHERE epoch=7`).Scan(&persisted), nil)
	if strings.Contains(persisted, "secret-value") || strings.Contains(persisted, token) {
		t.Fatal("wizard persisted plaintext credentials")
	}
	authorize(token)
	var replacement string
	beforeExchange = func() { replacement = redeem(true) }
	assertErr(restarted.FinalizeProvider(ctx, token, draftID, callback, response()), domain.ErrInstallationWizardSession)
	status, statusErr = restarted.Status(ctx, replacement, "storage")
	assertErr(statusErr, nil)
	if status.Revision != 1 || status.Provider == nil || status.ProofExpiresAt != nil {
		t.Fatalf("unexpected replaced-session status: %+v", status)
	}
	assertErr(restarted.FinalizeProvider(ctx, replacement, draftID, callback, response()), domain.ErrApplicationConfigurationConflict)
	authorize(replacement)
	beforeExchange = func() {
		installationExec(t, db, ctx, `UPDATE installation_bootstrap SET session_expires_at=clock_timestamp() WHERE singleton`)
	}
	assertErr(restarted.FinalizeProvider(ctx, replacement, draftID, callback, response()), domain.ErrInstallationWizardSession)
	completionToken := redeem(false)
	beforeExchange = nil
	sessionHandler, setupErr := handler.NewInstallationSetupHandler(setup, publicURL)
	assertErr(setupErr, nil)
	newHTTP := func(finisher *service.InstallationWizard, preflight func(context.Context, domain.OIDCRegistrationPin) error) http.Handler {
		return handler.NewInstallationWizardHandler(sessionHandler, finisher, "new-storage", func(context.Context) error { return nil }, preflight)
	}
	send := func(routes http.Handler, method, path, body, requestOrigin string, sendCookie bool) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, origin+path, strings.NewReader(body)).WithContext(ctx)
		request.Header.Set("Origin", requestOrigin)
		request.Header.Set("Content-Type", "application/json")
		if sendCookie {
			request.AddCookie(&http.Cookie{Name: "__Host-coyote-setup", Value: completionToken})
		}
		recorder := httptest.NewRecorder()
		routes.ServeHTTP(recorder, request)
		return recorder
	}
	assertCode := func(response *httptest.ResponseRecorder, want int) {
		t.Helper()
		if response.Code != want {
			t.Fatalf("got HTTP %d (%s), want %d", response.Code, response.Body, want)
		}
	}
	routes := newHTTP(wizard, nil)
	wrongHost := httptest.NewRecorder()
	routes.ServeHTTP(wrongHost, httptest.NewRequest(http.MethodGet, "https://elsewhere.example/api/setup/progress", nil))
	assertCode(wrongHost, http.StatusForbidden)
	assertCode(send(routes, http.MethodGet, "/api/setup/progress", "", "", false), http.StatusUnauthorized)
	assertCode(send(routes, http.MethodGet, "/api/setup/progress?unexpected=1", "", "", true), http.StatusBadRequest)
	assertCode(send(routes, http.MethodGet, "/api/setup/unknown", "", "", true), http.StatusServiceUnavailable)
	assertCode(send(routes, http.MethodGet, "/auth/callback/github?state=invalid", "", "", false), http.StatusUnauthorized)
	progress := send(routes, http.MethodGet, "/api/setup/progress", "", "", true)
	assertCode(progress, http.StatusOK)
	if strings.Contains(progress.Body.String(), "secret-value") {
		t.Fatal("progress disclosed the draft credential")
	}
	assertCode(send(routes, http.MethodPost, "/api/setup/storage/validate", "", "https://elsewhere.example", true), http.StatusForbidden)
	assertCode(send(routes, http.MethodPost, "/api/setup/storage/validate", "", origin, true), http.StatusNoContent)
	assertCode(send(routes, http.MethodPost, "/api/setup/provider", "{}", origin, true), http.StatusMethodNotAllowed)
	assertCode(send(routes, http.MethodPut, "/api/setup/provider", "not json", origin, true), http.StatusBadRequest)
	draftBody := `{"revision":1,"provider":{"id":"github","label":"GitHub","kind":"github","client_id":"client"},"credential":"secret-value"}`
	assertCode(send(routes, http.MethodPut, "/api/setup/provider", draftBody, origin, true), http.StatusOK)
	assertCode(send(routes, http.MethodPut, "/api/setup/provider", draftBody, origin, true), http.StatusConflict)
	const completeRevision = 2
	assertCode(send(routes, http.MethodPost, "/api/setup/provider/authorize", `{"revision":1}`, origin, true), http.StatusConflict)
	assertCode(send(routes, http.MethodPost, "/api/setup/provider/authorize", `{"revision":2}`, origin, true), http.StatusOK)
	callbackBody := func(query string) string {
		encoded, err := json.Marshal(map[string]string{"registration_id": "github", "query": query})
		assertErr(err, nil)
		return string(encoded)
	}
	finalizePath := "/api/setup/provider/finalize"
	assertCode(send(routes, http.MethodPost, finalizePath, callbackBody("state=invalid"), origin, true), http.StatusBadRequest)
	assertCode(send(routes, http.MethodPost, finalizePath, callbackBody("state=duplicate&"+response().Encode()), origin, true), http.StatusBadRequest)
	assertCode(send(routes, http.MethodPost, finalizePath, callbackBody(response().Encode()), origin, true), http.StatusNoContent)
	assertCode(send(routes, http.MethodPost, finalizePath, callbackBody(response().Encode()), origin, true), http.StatusConflict)
	preflight := func(context.Context, domain.OIDCRegistrationPin) error { return nil }
	assertErr(wizard.Complete(ctx, completionToken, 0, "new-storage", "unverified@example.com", nil, preflight), domain.ErrApplicationConfigurationConflict)
	assertErr(wizard.Complete(ctx, completionToken, completeRevision, "wrong-storage", "unverified@example.com", nil, preflight), domain.ErrApplicationConfigurationInvalid)
	assertErr(wizard.Complete(ctx, completionToken, completeRevision, "new-storage", "unverified@example.com", nil, nil), domain.ErrApplicationConfigurationPersistence)
	preflightFailure := newHTTP(wizard, func(context.Context, domain.OIDCRegistrationPin) error {
		return errors.New("fixture runtime configuration is unavailable")
	})
	assertCode(send(preflightFailure, http.MethodPost, "/api/setup/complete", `{"revision":2,"email":"unverified@example.com"}`, origin, true), http.StatusServiceUnavailable)
	assertCode(send(preflightFailure, http.MethodPost, "/api/setup/complete", `{`, origin, true), http.StatusBadRequest)
	assertErr(wizard.Complete(ctx, "invalid", completeRevision, "new-storage", "unverified@example.com", nil, preflight), domain.ErrInstallationWizardSession)
	assertErr(wizard.Complete(ctx, completionToken, completeRevision, "new-storage", "unverified@example.com", nil,
		func(ctx context.Context, _ domain.OIDCRegistrationPin) error {
			return restarted.ValidateStorage(ctx, completionToken, "new-storage", func(context.Context) error { return nil })
		}), domain.ErrApplicationConfigurationConflict)
	endpoints[0] = 1
	assertErr(wizard.Complete(ctx, completionToken, completeRevision, "new-storage", "unverified@example.com", nil, preflight), domain.ErrApplicationConfigurationConflict)
	endpoints[0] = 0
	installationExec(t, db, ctx, `ALTER TABLE audit_events ADD CONSTRAINT test_reject_completion CHECK (operation <> 'installation.complete')`)
	if completeErr := wizard.Complete(ctx, completionToken, completeRevision, "new-storage", "unverified@example.com", nil, preflight); completeErr == nil {
		t.Fatal("completion committed despite late audit failure")
	}
	installationExec(t, db, ctx, `ALTER TABLE audit_events DROP CONSTRAINT test_reject_completion`)
	for _, query := range []string{
		`SELECT count(*) FROM installation_lifecycle WHERE completed_at IS NOT NULL`,
		`SELECT count(*) FROM application_config_groups`, `SELECT count(*) FROM application_config_credentials`,
		`SELECT count(*) FROM oidc_registrations`, `SELECT count(*) FROM principals`,
		`SELECT count(*) FROM audit_events WHERE operation IN ('installation.complete', 'human_user.provision')`,
	} {
		assertLocalRecoveryCount(t, db, ctx, query, 0)
	}
	status, statusErr = restarted.Status(ctx, completionToken, "new-storage")
	assertErr(statusErr, nil)
	if status.ProofExpiresAt == nil || !status.StorageValidated {
		t.Fatal("rollback lost durable prerequisites")
	}
	installationExec(t, db, ctx, `WITH automation AS (
		INSERT INTO principals (id, kind, global_role, status, created_at, updated_at)
		VALUES ('6b1c6088-d49a-4939-a2e4-e6efc58a60e2', 'service_account', 'user', 'active', now(), now()) RETURNING id
	) INSERT INTO service_accounts (id, slug, display_name, created_by_principal_id, created_at, updated_at)
		SELECT id, 'fixture-automation', 'Fixture automation', id, now(), now() FROM automation`)
	prepared, release, results := make(chan struct{}, 2), make(chan struct{}), make(chan *httptest.ResponseRecorder, 2)
	for _, finisher := range []*service.InstallationWizard{wizard, restarted} {
		go func() {
			routes := newHTTP(finisher, func(ctx context.Context, _ domain.OIDCRegistrationPin) error {
				prepared <- struct{}{}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			results <- send(routes, http.MethodPost, "/api/setup/complete", `{"revision":2,"email":"unverified@example.com"}`, origin, true)
		}()
	}
	for range 2 {
		select {
		case <-prepared:
		case early := <-results:
			t.Fatalf("completion returned before preflight barrier: HTTP %d (%s)", early.Code, early.Body)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(release)
	first, second := <-results, <-results
	if first.Code != http.StatusNoContent {
		first, second = second, first
	}
	assertCode(first, http.StatusNoContent)
	assertCode(second, http.StatusUnauthorized)
	if cookies := first.Result().Cookies(); len(cookies) != 1 || cookies[0].Name != "__Host-coyote-setup" || cookies[0].MaxAge != -1 {
		t.Fatal("successful completion did not clear the setup cookie")
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM service_accounts WHERE slug='fixture-automation'`, 1)
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM users u JOIN principals p USING (id)
		WHERE u.email='unverified@example.com' AND u.oidc_issuer='urn:coyote:identity:github.com' AND u.oidc_subject='123'
		AND p.global_role='admin' AND p.status='active'`, 1)
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation='installation.complete'`, 1)
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM installation_wizard`, 0)
	_, statusErr = restarted.Status(ctx, completionToken, "new-storage")
	assertErr(statusErr, domain.ErrInstallationWizardSession)
}

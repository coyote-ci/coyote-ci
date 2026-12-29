package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
)

func TestInstallationWizardPostgres(t *testing.T) {
	db, replica, ctx := authCatalogTestDB(t, "00083")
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
	const callback = origin + "/api/auth/oidc/callback/github"
	const issuer = "urn:coyote:identity:github.com"
	provider := domain.AuthProviderSettings{ID: "github", Label: "GitHub", Kind: "github", ClientID: "client"}
	var draftID uuid.UUID
	var state string
	var beforeExchange func()
	externalSubject := "123"
	oauth := service.AuthProviderVerificationOAuth{
		Begin: func(_ context.Context, values service.ApplicationConfigurationValues[domain.AuthProviderCatalog], revision [32]byte, id uuid.UUID, registration string) (domain.AuthProviderVerificationStart, error) {
			if string(values.Credentials[domain.AuthProviderCredentialSlot(registration)]) != "secret-value" {
				t.Fatal("draft credential did not decrypt")
			}
			draftID, state = id, uuid.NewString()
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
				return auth.CatalogOIDCPins(catalog, origin, auth.OIDCOutboundPolicy{})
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
	token = redeem(false)
	authorize(token)
	beforeExchange = func() {
		installationExec(t, db, ctx, `UPDATE installation_lifecycle SET completed_at=clock_timestamp()`)
	}
	assertErr(restarted.FinalizeProvider(ctx, token, draftID, callback, response()), domain.ErrInstallationWizardSession)
	_, statusErr = wizard.Status(ctx, token, "storage")
	assertErr(statusErr, domain.ErrInstallationWizardSession)
}

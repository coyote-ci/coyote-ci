package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	apphttp "github.com/coyote-ci/coyote-ci/backend/internal/http"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func localRecoveryTestDB(t *testing.T) (*sql.DB, *sql.DB, context.Context) {
	t.Helper()
	return authCatalogTestDB(t, "00076")
}

func authCatalogTestDB(t *testing.T, migration string) (*sql.DB, *sql.DB, context.Context) {
	t.Helper()
	baseDB, ctx := principalTestDB(t)
	schema := createNotificationIntegrationSchema(t, baseDB, ctx)
	dsn, err := url.Parse(os.Getenv("COYOTE_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", schema)
	dsn.RawQuery = query.Encode()
	open := func() *sql.DB {
		t.Helper()
		db, openErr := sql.Open("pgx", dsn.String())
		if openErr != nil {
			t.Fatal(openErr)
		}
		t.Cleanup(func() { closeNotificationIntegrationDB(t, db) })
		return db
	}
	db, replica := open(), open()
	replica.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	applyNotificationMigrationSeries(t, ctx, conn, migration)
	return db, replica, ctx
}

func localRecoveryAuditActor() domain.AuditActor {
	return domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: uuid.NewString()}
}

func assertLocalRecoveryCount(t *testing.T, db *sql.DB, ctx context.Context, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: count=%d, want=%d, err=%v", query, got, want, err)
	}
}

func TestLocalAuthRecoveryInitializePostgres(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		name := "fresh"
		if upgrade {
			name = "upgrade"
		}
		t.Run(name, func(t *testing.T) {
			db, replica, ctx := localRecoveryTestDB(t)
			repo, other := NewLocalAuthRecoveryRepository(db), NewLocalAuthRecoveryRepository(replica)
			identity := domain.LocalRecoveryDescriptorIdentity{AdministratorID: uuid.New(), Generation: 1, Fingerprint: [32]byte{1}}
			actor := localRecoveryAuditActor()
			wantPrincipals := 1
			if upgrade {
				existing := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
				if _, bindErr := db.ExecContext(ctx, `UPDATE users SET oidc_issuer='https://external.example', oidc_subject='external' WHERE id=$1`, existing.ID); bindErr != nil {
					t.Fatal(bindErr)
				}
				collision := identity
				collision.AdministratorID = uuid.MustParse(existing.ID)
				if initErr := repo.Initialize(ctx, collision, true, actor); !errors.Is(initErr, domain.ErrLocalRecoveryState) {
					t.Fatalf("upgrade reused an existing identity: %v", initErr)
				}
				wantPrincipals++
			}
			if initErr := repo.Initialize(ctx, identity, !upgrade, actor); !errors.Is(initErr, domain.ErrLocalRecoveryState) {
				t.Fatalf("wrong initialization intent: %v", initErr)
			}
			if initErr := repo.Initialize(ctx, identity, upgrade, domain.AuditActor{}); !errors.Is(initErr, domain.ErrInvalidAuditEvent) {
				t.Fatalf("invalid audit did not fail initialization: %v", initErr)
			}
			assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM local_auth_recovery`, 0)
			assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM principals WHERE kind='human'`, wantPrincipals-1)

			holder, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback() }()
			var blockerPID, waiterPID int
			if lockErr := lockHumanAdministratorSet(ctx, holder); lockErr != nil {
				t.Fatal(lockErr)
			}
			if readErr := holder.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); readErr != nil {
				t.Fatal(readErr)
			}
			if readErr := replica.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&waiterPID); readErr != nil {
				t.Fatal(readErr)
			}
			first, second := make(chan error, 1), make(chan error, 1)
			go func() { first <- other.Initialize(ctx, identity, upgrade, actor) }()
			waitForAdministratorLock(t, ctx, db, waiterPID, blockerPID, false)
			go func() { second <- repo.Initialize(ctx, identity, upgrade, localRecoveryAuditActor()) }()
			awaitCatalogDBLock(t, ctx, db, "ExclusiveLock", false)
			if releaseErr := holder.Rollback(); releaseErr != nil {
				t.Fatal(releaseErr)
			}
			if firstErr, secondErr := <-first, <-second; firstErr != nil || secondErr != nil {
				t.Fatalf("concurrent repeats: first=%v second=%v", firstErr, secondErr)
			}
			if validateErr := other.ValidateDescriptor(ctx, identity); validateErr != nil {
				t.Fatal(validateErr)
			}
			assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM principals WHERE kind='human'`, wantPrincipals)
			assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation='local_auth_recovery.initialize'`, 1)
			assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM users WHERE oidc_subject='external'`, wantPrincipals-1)
			conflict := identity
			conflict.Fingerprint[0]++
			if initErr := repo.Initialize(ctx, conflict, upgrade, actor); !errors.Is(initErr, domain.ErrLocalRecoveryState) {
				t.Fatalf("conflicting initialization: %v", initErr)
			}
		})
	}
}

func TestLocalAuthRecoveryGenerationPostgres(t *testing.T) {
	db, replica, ctx := localRecoveryTestDB(t)
	repo, other := NewLocalAuthRecoveryRepository(db), NewLocalAuthRecoveryRepository(replica)
	actor := localRecoveryAuditActor()
	initial := domain.LocalRecoveryDescriptorIdentity{AdministratorID: uuid.New(), Generation: 2, Fingerprint: [32]byte{2}}
	if applyErr := repo.ApplyGeneration(ctx, initial, actor); !errors.Is(applyErr, domain.ErrLocalRecoveryNotInitialized) {
		t.Fatalf("reset before initialization: %v", applyErr)
	}
	if initErr := repo.Initialize(ctx, initial, false, actor); initErr != nil {
		t.Fatal(initErr)
	}
	next := initial
	next.Generation++
	next.Fingerprint[0]++
	if applyErr := repo.ApplyGeneration(ctx, next, domain.AuditActor{}); !errors.Is(applyErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("reset with invalid audit: %v", applyErr)
	}
	if validateErr := other.ValidateDescriptor(ctx, initial); validateErr != nil {
		t.Fatalf("reset audit failure did not roll back: %v", validateErr)
	}
	if applyErr := repo.ApplyGeneration(ctx, next, actor); applyErr != nil {
		t.Fatal(applyErr)
	}
	if repeatErr := other.ApplyGeneration(ctx, next, domain.AuditActor{}); repeatErr != nil {
		t.Fatalf("exact repeat should not need an audit event: %v", repeatErr)
	}
	if validateErr := other.ValidateDescriptor(ctx, initial); !errors.Is(validateErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("stale replica descriptor: %v", validateErr)
	}
	for _, conflict := range []domain.LocalRecoveryDescriptorIdentity{
		initial,
		{AdministratorID: next.AdministratorID, Generation: next.Generation, Fingerprint: [32]byte{99}},
		{AdministratorID: uuid.New(), Generation: next.Generation + 1, Fingerprint: next.Fingerprint},
	} {
		if applyErr := other.ApplyGeneration(ctx, conflict, actor); !errors.Is(applyErr, domain.ErrLocalRecoveryState) {
			t.Fatalf("conflicting reset: %v", applyErr)
		}
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation='local_auth_recovery.apply_generation'`, 1)
}

const recoveryTestOrigin = "https://coyote.example"
const recoveryTestLogin = "/auth/recovery/login"
const recoveryTestCookie = "__Host-coyote_recovery_test"

type recoveryResultBarrier struct {
	*AuthProviderCatalogRepository
	pause func()
}

func (store recoveryResultBarrier) RecordVerificationResult(ctx context.Context, id uuid.UUID, actor domain.AuthProviderAdministrator, attempt domain.AuthProviderVerificationAttempt, success, matched bool) error {
	store.pause()
	return store.AuthProviderCatalogRepository.RecordVerificationResult(ctx, id, actor, attempt, success, matched)
}

func TestLocalAuthRecoveryCatalogPublicationPostgres(t *testing.T) {
	db, replica, ctx := localRecoveryTestDB(t)
	ctx = domain.WithAuditRequestID(ctx, uuid.NewString())
	mounted := config.LocalAuthRecovery{AdministratorID: uuid.New(), Generation: 1, Username: "recovery", PasswordHash: "test descriptor"}
	descriptor := domain.LocalRecoveryDescriptorIdentity{AdministratorID: mounted.AdministratorID, Generation: mounted.Generation, Fingerprint: mounted.Fingerprint()}
	recovery := NewLocalAuthRecoveryRepository(db)
	if initErr := recovery.Initialize(ctx, descriptor, false, localRecoveryAuditActor()); initErr != nil {
		t.Fatal(initErr)
	}
	identity, err := recovery.CompleteLogin(ctx, descriptor, domain.AuditRequestID(ctx))
	if err != nil {
		t.Fatal(err)
	}
	recoveryCtx := domain.WithLocalRecoveryIdentity(ctx, identity)
	actor := domain.AuthProviderAdministrator{ID: identity.UserID, Generation: identity.AuthGeneration, RecoveryGeneration: identity.CredentialGeneration}
	target := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	provider := domain.AuthProviderSettings{ID: "test-oidc", Label: "Test", Kind: "oidc", Issuer: "https://identity.example", ClientID: "coyote"}
	const subject = "target-subject"
	path := "/auth/callback/" + provider.ID
	pin := domain.OIDCRegistrationPin{OIDCAuthority: domain.OIDCAuthority{RegistrationID: provider.ID, Tenant: provider.Issuer}, Issuer: provider.Issuer}
	policy, err := config.ParseApplicationConfigurationPolicy("recovery", "1")
	if err != nil {
		t.Fatal(err)
	}
	ring, err := secret.ParseKeyring(strings.NewReader(`{"version":1,"write_key_id":"new","keys":{"new":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`))
	if err != nil {
		t.Fatal(err)
	}
	store := NewAuthProviderCatalogRepository(db, NewUserRepository(db))
	loadRing := func() (*secret.CredentialCipher, error) { return ring, nil }
	validate := func(values service.ApplicationConfigurationValues[domain.AuthProviderCatalog]) error {
		_, _, buildErr := auth.CatalogOIDCProviders(values.Settings, values.Credentials, recoveryTestOrigin, auth.OIDCOutboundPolicy{})
		return buildErr
	}
	pins := func(settings domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
		return auth.CatalogOIDCPins(settings, recoveryTestOrigin, auth.OIDCOutboundPolicy{})
	}
	catalog := service.NewLocalAuthProviderCatalog(store, policy, loadRing, validate, pins)
	digest := [32]byte{7}
	returnedIssuer := provider.Issuer
	oauth := service.AuthProviderVerificationOAuth{
		Begin: func(_ context.Context, _ service.ApplicationConfigurationValues[domain.AuthProviderCatalog], revision [32]byte, id uuid.UUID, registration string) (domain.AuthProviderVerificationStart, error) {
			state, browser := "coyote-verify."+id.String()+"."+oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
			return domain.AuthProviderVerificationStart{State: state, BrowserBinding: browser,
				Attempt: domain.AuthProviderVerificationAttempt{Endpoints: digest, Secrets: domain.OIDCLoginSecrets{Nonce: "nonce", Verifier: "verifier"},
					Correlation: domain.OIDCLoginCorrelation{StateDigest: sha256.Sum256([]byte(state)), BrowserDigest: sha256.Sum256([]byte(browser)),
						RegistrationID: registration, CallbackURI: recoveryTestOrigin + path, Revision: revision}}}, nil
		},
		Complete: func(_ context.Context, _ service.ApplicationConfigurationValues[domain.AuthProviderCatalog], _ domain.AuthProviderVerificationAttempt, response url.Values) (string, string, error) {
			return returnedIssuer, response.Get("subject"), nil
		},
		Discover: func(context.Context, service.ApplicationConfigurationValues[domain.AuthProviderCatalog]) (map[string][32]byte, error) {
			return map[string][32]byte{provider.ID: digest}, nil
		},
	}
	admin := service.NewAuthProviderAdministration(catalog, store, oauth, "recovery", recoveryTestOrigin)
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test signing key", CookieName: recoveryTestCookie, Secure: true})
	if err != nil {
		t.Fatal(err)
	}
	cookieResponse := httptest.NewRecorder()
	if sessionErr := sessions.CreateLocalRecoverySession(cookieResponse, identity); sessionErr != nil {
		t.Fatal(sessionErr)
	}
	localSession := recoveryTestResponseCookie(cookieResponse, recoveryTestCookie)
	if localSession == nil || localSession.SameSite != http.SameSiteStrictMode {
		t.Fatal("missing Strict recovery session")
	}
	users := NewUserRepository(db)
	userService := service.NewUserService(users)
	userService.WithCatalogOIDCAdmission(users, nil, nil)
	userService.WithRecoveryOIDCRegistrationPins(users.ListOIDCRegistrationPins)
	browserRecovery := service.NewLocalAuthRecovery(recovery, mounted, auth.VerifyRecoveryPassword)
	router := apphttp.NewRouter(nil, nil, nil, nil, nil, nil, nil, "",
		apphttp.WithUserHandler(handler.NewUserHandler(userService, auth.ModeOIDC).WithAdministration(nil, recoveryTestOrigin)),
		apphttp.WithAuthProviderHandler(handler.NewAuthProviderHandler(admin, recoveryTestOrigin)),
		apphttp.WithAuthHandler(handler.NewDurableAuthHandler(nil, sessions, userService, handler.AuthHandlerConfig{})),
		apphttp.WithoutOrdinaryOIDC(true),
		apphttp.WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{
			Mode: auth.ModeOIDC, Sessions: sessions, LocalRecovery: browserRecovery, DisableOIDCSessions: true,
		}, userService)))
	verify := func(subjectClaim string, expected int64) uuid.UUID {
		t.Helper()
		candidate, createErr := admin.Create(recoveryCtx, actor, service.AuthProviderVerificationRequest{Kind: "repair_catalog", ExpectedRevision: expected,
			Providers: []domain.AuthProviderSettings{provider}, Replacements: map[string][]byte{provider.ID: []byte("replacement")},
			RecoveryTarget: &domain.AuthProviderRecoveryTarget{ID: target.ID, RegistrationID: provider.ID, Issuer: provider.Issuer, Subject: subject}})
		if createErr != nil {
			t.Fatal(createErr)
		}
		start, startErr := admin.Authorize(recoveryCtx, actor, candidate.ID, provider.ID)
		if startErr != nil {
			t.Fatal(startErr)
		}
		if checkErr := admin.CheckCallback(ctx, candidate.ID, provider.ID, "coyote.example", path, start.State, "wrong"); !errors.Is(checkErr, domain.ErrApplicationConfigurationConflict) {
			t.Fatalf("wrong browser binding: %v", checkErr)
		}
		if checkErr := admin.CheckCallback(ctx, candidate.ID, provider.ID, "coyote.example", path, start.State, start.BrowserBinding); checkErr != nil {
			t.Fatal(checkErr)
		}
		browserCookieKey := sha256.Sum256([]byte(start.State))
		binding := &http.Cookie{Name: "__Host-coyote_provider_test_" + hex.EncodeToString(browserCookieKey[:]), Value: start.BrowserBinding}
		callback := path + "?" + (url.Values{"subject": {subjectClaim}, "state": {start.State}}).Encode()
		get := recoveryTestRequest(router, http.MethodGet, callback, "", nil, binding)
		if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `<form id="complete" method="post">`) || len(get.Result().Cookies()) != 0 {
			t.Fatalf("unexpected read-only relay: %d", get.Code)
		}
		post := recoveryTestRequest(router, http.MethodPost, callback, recoveryTestOrigin, nil, binding)
		if post.Code != http.StatusUnauthorized {
			t.Fatalf("candidate POST without recovery session: %d", post.Code)
		}
		post = recoveryTestRequest(router, http.MethodPost, callback, "https://foreign.example", nil, binding, localSession)
		if post.Code != http.StatusForbidden {
			t.Fatalf("cross-origin candidate POST: %d", post.Code)
		}
		post = recoveryTestRequest(router, http.MethodPost, callback, recoveryTestOrigin, nil, binding, localSession)
		if post.Code != http.StatusSeeOther || recoveryTestResponseCookie(post, recoveryTestCookie) != nil {
			t.Fatalf("candidate completion should redirect without creating a session: %d %s", post.Code, post.Body)
		}
		if checkErr := admin.CheckCallback(ctx, candidate.ID, provider.ID, "coyote.example", path, start.State, start.BrowserBinding); !errors.Is(checkErr, domain.ErrApplicationConfigurationConflict) {
			t.Fatalf("consumed attempt qualified for relay: %v", checkErr)
		}
		return candidate.ID
	}
	invalid := verify("wrong-subject", 0)
	if _, publishErr := admin.Publish(recoveryCtx, actor, invalid, 0); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("wrong subject published: %v", publishErr)
	}
	returnedIssuer = "https://different-identity.example"
	invalid = verify(subject, 0)
	returnedIssuer = provider.Issuer
	if _, publishErr := admin.Publish(recoveryCtx, actor, invalid, 0); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("wrong issuer published: %v", publishErr)
	}
	staleTarget := verify(subject, 0)
	if _, updateErr := db.ExecContext(ctx, `UPDATE users SET auth_generation=auth_generation+1 WHERE id=$1`, target.ID); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, publishErr := admin.Publish(recoveryCtx, actor, staleTarget, 0); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("stale target published: %v", publishErr)
	}
	verified := verify(subject, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM users WHERE oidc_subject='target-subject'`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_first_binding_approvals`, 0)
	if _, alterErr := db.ExecContext(ctx, `ALTER TABLE audit_events ADD CONSTRAINT test_catalog_audit CHECK (operation <> 'application_configuration.activate')`); alterErr != nil {
		t.Fatal(alterErr)
	}
	if _, publishErr := admin.Publish(recoveryCtx, actor, verified, 0); publishErr == nil {
		t.Fatal("publication committed without its audit")
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_registrations`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_first_binding_approvals`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM application_config_revisions`, 0)
	if _, alterErr := db.ExecContext(ctx, `ALTER TABLE audit_events DROP CONSTRAINT test_catalog_audit`); alterErr != nil {
		t.Fatal(alterErr)
	}
	revision, err := admin.Publish(recoveryCtx, actor, verified, 0)
	if err != nil || revision != 1 {
		t.Fatalf("publish after rollback: revision=%d err=%v", revision, err)
	}
	if _, replayErr := admin.Publish(recoveryCtx, actor, verified, 0); !errors.Is(replayErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("proof replay: %v", replayErr)
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM auth_provider_verifications WHERE id='`+verified.String()+`'`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM audit_events WHERE actor_origin='local_recovery' AND operation='application_configuration.activate'`, 1)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_first_binding_approvals`, 1)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM users WHERE oidc_subject='target-subject'`, 0)
	applicationPolicy, err := config.ParseApplicationConfigurationPolicy("application", "1")
	if err != nil {
		t.Fatal(err)
	}
	active := service.NewLocalAuthProviderCatalog(store, applicationPolicy, loadRing, validate, pins)
	_, token, err := active.ResolveLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.Admit(ctx, active.RevisionPolicy(), domain.AuthProviderAdmission{Issuer: provider.Issuer, Subject: subject, Revision: token,
		OIDC: domain.OIDCAdmission{OIDCAuthority: pin.OIDCAuthority, TenantVerified: true}}, time.Now())
	if err != nil || user.ID != target.ID {
		t.Fatalf("first ordinary admission: id=%q err=%v", user.ID, err)
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_first_binding_approvals`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM users WHERE oidc_subject='target-subject'`, 1)

	staleStorage := verify(subject, 1)
	if _, updateErr := replica.ExecContext(ctx, `UPDATE application_config_credentials SET key_id='missing',storage_generation=$1`, uuid.New()); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, publishErr := admin.Publish(recoveryCtx, actor, staleStorage, 1); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("old storage proof published: %v", publishErr)
	}
	if _, _, loginErr := active.ResolveLogin(ctx); loginErr == nil {
		t.Fatal("ordinary login opened unreadable storage")
	}
	registered := recoveryTestRequest(router, http.MethodGet, "/api/admin/oidc/registrations", "", nil, localSession)
	if registered.Code != http.StatusOK || !strings.Contains(registered.Body.String(), provider.ID) || !strings.Contains(registered.Body.String(), string(domain.OIDCExactSubject)) {
		t.Fatalf("unreadable credentials blocked pin discovery: %d", registered.Code)
	}
	manualTarget := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	manualActor := domain.HumanAuditActor(identity.UserID, domain.AuditOriginLocalRecovery, domain.AuditRequestID(ctx))
	approval := domain.OIDCApproval{OIDCAuthority: pin.OIDCAuthority, Method: domain.OIDCExactSubject, Issuer: pin.Issuer, Subject: "manual-subject"}
	unpinned := approval
	unpinned.RegistrationID = "unpinned"
	if approveErr := userService.SetOIDCApproval(recoveryCtx, manualTarget.ID, &unpinned, manualActor); !errors.Is(approveErr, repository.ErrOIDCApprovalConflict) {
		t.Fatalf("accepted an unpinned manual approval: %v", approveErr)
	}
	if approveErr := userService.SetOIDCApproval(recoveryCtx, manualTarget.ID, &approval, manualActor); approveErr != nil {
		t.Fatalf("pinned manual approval required a keyring: %v", approveErr)
	}
	if revokeErr := userService.SetOIDCApproval(recoveryCtx, manualTarget.ID, nil, manualActor); revokeErr != nil {
		t.Fatalf("pinned manual approval could not be revoked: %v", revokeErr)
	}
	view, err := admin.Effective(recoveryCtx)
	if err != nil || view.Revision != 1 || !view.CanWrite || len(view.Settings.Providers) != 1 {
		t.Fatalf("secret-independent repair view: revision=%d canWrite=%v err=%v", view.Revision, view.CanWrite, err)
	}
	repair := verify(subject, 1)
	if revision, publishErr := admin.Publish(recoveryCtx, actor, repair, 1); publishErr != nil || revision != 2 {
		t.Fatalf("replace unreadable credential: revision=%d err=%v", revision, publishErr)
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_first_binding_approvals WHERE NOT revoked`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM application_config_credentials WHERE key_id='new'`, 1)
	staleEpoch := verify(subject, 2)
	nextPolicy, err := config.ParseApplicationConfigurationPolicy("recovery", "2")
	if err != nil {
		t.Fatal(err)
	}
	nextCatalog := service.NewLocalAuthProviderCatalog(store, nextPolicy, loadRing, validate, pins)
	nextAdmin := service.NewAuthProviderAdministration(nextCatalog, store, oauth, "recovery", recoveryTestOrigin)
	if _, publishErr := nextAdmin.Publish(recoveryCtx, actor, staleEpoch, 2); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("old epoch proof published: %v", publishErr)
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE auth_provider_verifications SET expires_at=clock_timestamp()-interval '1 minute' WHERE id=$1`, staleEpoch); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, publishErr := admin.Publish(recoveryCtx, actor, staleEpoch, 2); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("expired proof published: %v", publishErr)
	}
	staleLocal := verify(subject, 2)
	descriptor.Generation++
	descriptor.Fingerprint[0]++
	if rotateErr := NewLocalAuthRecoveryRepository(replica).ApplyGeneration(ctx, descriptor, localRecoveryAuditActor()); rotateErr != nil {
		t.Fatal(rotateErr)
	}
	if _, publishErr := admin.Publish(recoveryCtx, actor, staleLocal, 2); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("old local session published: %v", publishErr)
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM auth_provider_verifications`, 0)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_login_requests WHERE verification_id IS NOT NULL`, 0)
	const approvalsSQL = `SELECT COALESCE(jsonb_agg(to_jsonb(approvals) ORDER BY user_id), '[]'::jsonb)::text FROM oidc_first_binding_approvals approvals`
	var approvalsBefore string
	if scanErr := replica.QueryRowContext(ctx, approvalsSQL).Scan(&approvalsBefore); scanErr != nil {
		t.Fatal(scanErr)
	}
	for _, phase := range []string{"authorization", "exchange", "result-recording", "publication-preparation"} {
		t.Run("rotate-during-"+phase, func(t *testing.T) {
			login, loginErr := recovery.CompleteLogin(ctx, descriptor, uuid.NewString())
			if loginErr != nil {
				t.Fatal(loginErr)
			}
			tracingActor := domain.AuthProviderAdministrator{ID: login.UserID, Generation: login.AuthGeneration, RecoveryGeneration: login.CredentialGeneration}
			raceCtx, cancel := context.WithTimeout(domain.WithLocalRecoveryIdentity(ctx, login), 10*time.Second)
			defer cancel()
			candidate, createErr := admin.Create(raceCtx, tracingActor, service.AuthProviderVerificationRequest{Kind: "repair_catalog", ExpectedRevision: 2,
				Providers: []domain.AuthProviderSettings{provider}, Replacements: map[string][]byte{provider.ID: []byte("race replacement")},
				RecoveryTarget: &domain.AuthProviderRecoveryTarget{ID: target.ID, RegistrationID: provider.ID, Issuer: provider.Issuer, Subject: subject}})
			if createErr != nil {
				t.Fatal(createErr)
			}
			var start domain.AuthProviderVerificationStart
			if phase != "authorization" {
				var startErr error
				start, startErr = admin.Authorize(raceCtx, tracingActor, candidate.ID, provider.ID)
				if startErr != nil {
					t.Fatal(startErr)
				}
			}
			values := url.Values{"subject": {subject}}
			if phase == "publication-preparation" {
				if completeErr := admin.Complete(raceCtx, tracingActor, candidate.ID, provider.ID, path, start.State, start.BrowserBinding, values); completeErr != nil {
					t.Fatal(completeErr)
				}
			}
			entered, release := make(chan struct{}), make(chan struct{})
			pause := func() {
				close(entered)
				select {
				case <-release:
				case <-raceCtx.Done():
				}
			}
			pausedOAuth := oauth
			switch phase {
			case "authorization":
				pausedOAuth.Begin = func(ctx context.Context, settings service.ApplicationConfigurationValues[domain.AuthProviderCatalog], revision [32]byte, id uuid.UUID, registration string) (domain.AuthProviderVerificationStart, error) {
					pause()
					return oauth.Begin(ctx, settings, revision, id, registration)
				}
			case "exchange":
				pausedOAuth.Complete = func(ctx context.Context, settings service.ApplicationConfigurationValues[domain.AuthProviderCatalog], attempt domain.AuthProviderVerificationAttempt, response url.Values) (string, string, error) {
					pause()
					return oauth.Complete(ctx, settings, attempt, response)
				}
			case "publication-preparation":
				pausedOAuth.Discover = func(ctx context.Context, settings service.ApplicationConfigurationValues[domain.AuthProviderCatalog]) (map[string][32]byte, error) {
					pause()
					return oauth.Discover(ctx, settings)
				}
			}
			pausedAdmin := service.NewAuthProviderAdministration(catalog, store, pausedOAuth, "recovery", recoveryTestOrigin)
			if phase == "result-recording" {
				pausedAdmin = service.NewAuthProviderAdministration(catalog, recoveryResultBarrier{store, pause}, pausedOAuth, "recovery", recoveryTestOrigin)
			}
			finished := make(chan error, 1)
			go func() {
				switch phase {
				case "authorization":
					_, startErr := pausedAdmin.Authorize(raceCtx, tracingActor, candidate.ID, provider.ID)
					finished <- startErr
				case "publication-preparation":
					_, publishErr := pausedAdmin.Publish(raceCtx, tracingActor, candidate.ID, 2)
					finished <- publishErr
				default:
					finished <- pausedAdmin.Complete(raceCtx, tracingActor, candidate.ID, provider.ID, path, start.State, start.BrowserBinding, values)
				}
			}()
			select {
			case <-entered:
			case operationErr := <-finished:
				t.Fatalf("operation did not reach %s: %v", phase, operationErr)
			case <-raceCtx.Done():
				t.Fatal(raceCtx.Err())
			}
			descriptor.Generation++
			descriptor.Fingerprint[0]++
			rotateErr := NewLocalAuthRecoveryRepository(replica).ApplyGeneration(raceCtx, descriptor, localRecoveryAuditActor())
			close(release)
			if operationErr := <-finished; !errors.Is(operationErr, domain.ErrApplicationConfigurationConflict) {
				t.Errorf("stale operation did not conflict: %v", operationErr)
			}
			if rotateErr != nil {
				t.Fatal(rotateErr)
			}
			fresh, freshErr := recovery.CompleteLogin(ctx, descriptor, uuid.NewString())
			if freshErr != nil {
				t.Fatal(freshErr)
			}
			freshActor := domain.AuthProviderAdministrator{ID: fresh.UserID, Generation: fresh.AuthGeneration, RecoveryGeneration: fresh.CredentialGeneration}
			if _, publishErr := admin.Publish(domain.WithLocalRecoveryIdentity(ctx, fresh), freshActor, candidate.ID, 2); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
				t.Fatalf("fresh generation could adopt old proof: %v", publishErr)
			}
			assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM auth_provider_verifications`, 0)
			assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_login_requests WHERE verification_id IS NOT NULL`, 0)
			var approvalsAfter string
			if scanErr := replica.QueryRowContext(ctx, approvalsSQL).Scan(&approvalsAfter); scanErr != nil || approvalsAfter != approvalsBefore {
				t.Fatalf("approval rows changed during rotation race: %v", scanErr)
			}
			assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM users WHERE oidc_issuer='https://identity.example' AND oidc_subject='target-subject'`, 1)
			assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM application_config_revisions WHERE revision > 2`, 0)
		})
	}
	fresh, freshErr := recovery.CompleteLogin(ctx, descriptor, uuid.NewString())
	if freshErr != nil {
		t.Fatal(freshErr)
	}
	recoveryCtx = domain.WithLocalRecoveryIdentity(ctx, fresh)
	actor = domain.AuthProviderAdministrator{ID: fresh.UserID, Generation: fresh.AuthGeneration, RecoveryGeneration: fresh.CredentialGeneration}
	request := service.AuthProviderVerificationRequest{Kind: "repair_catalog", ExpectedRevision: 2,
		Providers: []domain.AuthProviderSettings{provider}, Replacements: map[string][]byte{provider.ID: []byte("replacement")},
		RecoveryTarget: &domain.AuthProviderRecoveryTarget{ID: target.ID, RegistrationID: provider.ID, Issuer: provider.Issuer, Subject: subject}}
	begin := func() (uuid.UUID, domain.AuthProviderVerificationStart) {
		t.Helper()
		candidate, createErr := admin.Create(recoveryCtx, actor, request)
		if createErr != nil {
			t.Fatal(createErr)
		}
		start, startErr := admin.Authorize(recoveryCtx, actor, candidate.ID, provider.ID)
		if startErr != nil {
			t.Fatal(startErr)
		}
		return candidate.ID, start
	}
	begin()
	if _, updateErr := db.ExecContext(ctx, `UPDATE users SET auth_generation=auth_generation+1 WHERE id=$1`, target.ID); updateErr != nil {
		t.Fatal(updateErr)
	}
	expired, _ := begin()
	if _, expireErr := db.ExecContext(ctx, `UPDATE auth_provider_verifications SET expires_at=clock_timestamp()-interval '1 minute' WHERE id=$1`, expired); expireErr != nil {
		t.Fatal(expireErr)
	}
	valid, start := begin()
	if cleanupErr := NewOIDCLoginRepository(replica).DeleteExpired(ctx); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM auth_provider_verifications`, 1)
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM oidc_login_requests WHERE verification_id IS NOT NULL`, 1)
	if completeErr := admin.Complete(recoveryCtx, actor, valid, provider.ID, path, start.State, start.BrowserBinding, url.Values{"subject": {subject}}); completeErr != nil {
		t.Fatal(completeErr)
	}
	status, statusErr := admin.Status(recoveryCtx, actor, valid)
	if statusErr != nil || !status.PublicationEligible {
		t.Fatalf("cleanup removed a valid proof: %+v %v", status, statusErr)
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE application_config_revisions SET settings=jsonb_set(settings, '{providers,0,issuer}', '"not a URL"') WHERE revision=2`); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, corruptErr := admin.Effective(recoveryCtx); !errors.Is(corruptErr, domain.ErrApplicationConfigurationInvalid) {
		t.Fatalf("corrupt settings were not rejected: %v", corruptErr)
	}
	request.ExpectedRevision = 0
	if _, createErr := admin.Create(recoveryCtx, actor, request); !errors.Is(createErr, domain.ErrApplicationConfigurationPersistence) {
		t.Fatalf("corrupt settings were treated as an empty install: %v", createErr)
	}
	if _, renameErr := db.ExecContext(ctx, `ALTER TABLE application_config_revisions RENAME TO inaccessible_catalog_revisions`); renameErr != nil {
		t.Fatal(renameErr)
	}
	if _, readErr := admin.Effective(recoveryCtx); readErr == nil || errors.Is(readErr, domain.ErrApplicationConfigurationNotFound) {
		t.Fatalf("failed catalog read was treated as an empty install: %v", readErr)
	}
	if _, createErr := admin.Create(recoveryCtx, actor, request); !errors.Is(createErr, domain.ErrApplicationConfigurationPersistence) {
		t.Fatalf("failed catalog read did not block candidate creation: %v", createErr)
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM auth_provider_verifications`, 1)
}

func TestLocalAuthRecoveryExactProviderBindingsPostgres(t *testing.T) {
	db, replica, ctx := localRecoveryTestDB(t)
	ctx = domain.WithAuditRequestID(ctx, uuid.NewString())
	descriptor := domain.LocalRecoveryDescriptorIdentity{AdministratorID: uuid.New(), Generation: 1, Fingerprint: [32]byte{1}}
	recovery := NewLocalAuthRecoveryRepository(db)
	if initErr := recovery.Initialize(ctx, descriptor, false, localRecoveryAuditActor()); initErr != nil {
		t.Fatal(initErr)
	}
	identity, err := recovery.CompleteLogin(ctx, descriptor, domain.AuditRequestID(ctx))
	if err != nil {
		t.Fatal(err)
	}
	recoveryCtx := domain.WithLocalRecoveryIdentity(ctx, identity)
	actor := domain.AuthProviderAdministrator{ID: identity.UserID, Generation: identity.AuthGeneration, RecoveryGeneration: identity.CredentialGeneration}
	localAudit := domain.HumanAuditActor(identity.UserID, domain.AuditOriginLocalRecovery, domain.AuditRequestID(ctx))
	const googleIssuer = "https://accounts.google.com"
	const githubIssuer = "urn:coyote:identity:github.com"
	const genericIssuer = "https://identity.example.test"
	providers := []domain.AuthProviderSettings{
		{ID: "workspace", Label: "Google Workspace", Kind: "oidc", Issuer: googleIssuer, GoogleHostedDomain: "example.test", ClientID: "workspace"},
		{ID: "github", Label: "GitHub.com", Kind: "github", ClientID: "github"},
		{ID: "generic", Label: "OIDC", Kind: "oidc", Issuer: genericIssuer, ClientID: "generic"},
	}
	users := NewUserRepository(db)
	store := NewAuthProviderCatalogRepository(db, users)
	ring, err := secret.ParseKeyring(strings.NewReader(`{"version":1,"write_key_id":"new","keys":{"new":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`))
	if err != nil {
		t.Fatal(err)
	}
	newCatalog := func(mode string) *service.AuthProviderCatalog {
		t.Helper()
		policy, policyErr := config.ParseApplicationConfigurationPolicy(mode, "1")
		if policyErr != nil {
			t.Fatal(policyErr)
		}
		return service.NewLocalAuthProviderCatalog(store, policy, func() (*secret.CredentialCipher, error) { return ring, nil },
			func(values verificationCatalogValues) error {
				_, _, buildErr := auth.CatalogOIDCProviders(values.Settings, values.Credentials, verificationOrigin, auth.OIDCOutboundPolicy{})
				return buildErr
			}, func(settings domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
				return auth.CatalogOIDCPins(settings, verificationOrigin, auth.OIDCOutboundPolicy{})
			})
	}
	oauth := verificationOAuthFixture(func(_ context.Context, values verificationCatalogValues) (map[string][32]byte, error) {
		endpoints := make(map[string][32]byte, len(values.Settings.Providers))
		for _, provider := range values.Settings.Providers {
			endpoints[provider.ID] = sha256.Sum256([]byte(provider.ID))
		}
		return endpoints, nil
	})
	admin := service.NewAuthProviderAdministration(newCatalog("recovery"), store, oauth, "recovery", verificationOrigin)
	active := newCatalog("application")
	for index, variant := range []struct {
		name, registration, tenant, issuer, subject, otherIssuer, wrongSubject string
	}{
		{"google-canonical", "workspace", "example.test", googleIssuer, "first", "accounts.google.com", "different"},
		{"google-alias", "workspace", "example.test", "accounts.google.com", "first", googleIssuer, "different"},
		{"github-account-id", "github", githubIssuer, githubIssuer, "12345", "https://github.com", "012345"},
		{"generic-exact", "generic", genericIssuer, genericIssuer, "Generic-Subject", "https://other.example.test", "generic-subject"},
	} {
		t.Run(variant.name, func(t *testing.T) {
			target := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
			intent := domain.AuthProviderRecoveryTarget{ID: target.ID, RegistrationID: variant.registration, Issuer: variant.issuer, Subject: variant.subject}
			request := service.AuthProviderVerificationRequest{Kind: "repair_catalog", ExpectedRevision: int64(index), Providers: providers,
				Replacements: map[string][]byte{"workspace": []byte("new-secret"), "github": []byte("new-secret")}, RecoveryTarget: &intent}
			if _, createErr := admin.Create(recoveryCtx, actor, request); !errors.Is(createErr, domain.ErrApplicationConfigurationInvalid) {
				t.Fatalf("repair accepted a missing replacement: %v", createErr)
			}
			create := func() (service.AuthProviderVerificationStatus, error) {
				request.Replacements = map[string][]byte{"workspace": []byte("new-secret"), "github": []byte("new-secret"), "generic": []byte("new-secret")}
				return admin.Create(recoveryCtx, actor, request)
			}
			badIntent := intent
			request.RecoveryTarget = &badIntent
			badIntent.RegistrationID = "unpinned"
			if _, createErr := create(); !errors.Is(createErr, domain.ErrApplicationConfigurationInvalid) {
				t.Fatalf("repair accepted an unpinned registration: %v", createErr)
			}
			badIntent = intent
			badIntent.ID = actor.ID
			if _, createErr := create(); !errors.Is(createErr, domain.ErrApplicationConfigurationInvalid) {
				t.Fatalf("repair accepted the designated local principal as target: %v", createErr)
			}
			badIntent.ID = createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser).ID
			if _, createErr := create(); !errors.Is(createErr, domain.ErrApplicationConfigurationConflict) {
				t.Fatalf("repair accepted a non-administrator target: %v", createErr)
			}
			badIntent = intent
			badIntent.Subject = "\n"
			if variant.registration == "github" {
				badIntent.Subject = variant.wrongSubject
			}
			if _, createErr := create(); !errors.Is(createErr, domain.ErrApplicationConfigurationInvalid) {
				t.Fatalf("repair accepted malformed exact target evidence: %v", createErr)
			}
			request.RecoveryTarget = &intent
			candidate, createErr := create()
			if createErr != nil {
				t.Fatal(createErr)
			}
			prove := func(registration, issuer, subject string) {
				t.Helper()
				start, startErr := admin.Authorize(recoveryCtx, actor, candidate.ID, registration)
				if startErr != nil {
					t.Fatalf("authorize %s: %v", registration, startErr)
				}
				if completeErr := admin.Complete(recoveryCtx, actor, candidate.ID, registration, "/auth/callback/"+registration, start.State, start.BrowserBinding,
					url.Values{"expected_credential": {"new-secret"}, "issuer": {issuer}, "subject": {subject}}); completeErr != nil {
					t.Fatalf("complete %s: %v", registration, completeErr)
				}
			}
			for _, provider := range providers {
				if provider.ID != variant.registration {
					prove(provider.ID, "", "999")
				}
			}
			for _, wrong := range [][2]string{{variant.otherIssuer, variant.subject}, {variant.issuer, variant.wrongSubject}} {
				prove(variant.registration, wrong[0], wrong[1])
				if _, publishErr := admin.Publish(recoveryCtx, actor, candidate.ID, int64(index)); !errors.Is(publishErr, domain.ErrApplicationConfigurationConflict) {
					t.Fatalf("nonexact evidence published: %v", publishErr)
				}
			}
			prove(variant.registration, variant.issuer, variant.subject)
			if revision, publishErr := admin.Publish(recoveryCtx, actor, candidate.ID, int64(index)); publishErr != nil || revision != int64(index+1) {
				t.Fatalf("exact proof failed publication: revision=%d err=%v", revision, publishErr)
			}
			authority := domain.OIDCAuthority{RegistrationID: variant.registration, Tenant: variant.tenant}
			approval, approvalErr := readOIDCApproval(ctx, replica, target.ID)
			if approvalErr != nil || approval == nil || *approval != (domain.OIDCApproval{OIDCAuthority: authority, Method: domain.OIDCExactSubject, Issuer: variant.issuer, Subject: variant.subject}) {
				t.Fatalf("publication did not persist exact approval: %+v %v", approval, approvalErr)
			}
			badApproval := *approval
			badApproval.Subject = badIntent.Subject
			if approveErr := users.SetOIDCApproval(recoveryCtx, target.ID, &badApproval, localAudit, time.Now()); !errors.Is(approveErr, repository.ErrOIDCApprovalConflict) {
				t.Fatalf("durable pin accepted a malformed exact approval: %v", approveErr)
			}
			_, revision, loginErr := active.ResolveLogin(ctx)
			if loginErr != nil {
				t.Fatal(loginErr)
			}
			valid := domain.AuthProviderAdmission{Issuer: variant.issuer, Subject: variant.subject, Revision: revision,
				OIDC: domain.OIDCAdmission{OIDCAuthority: authority, TenantVerified: true}}
			for _, mutate := range []func(*domain.AuthProviderAdmission){
				func(evidence *domain.AuthProviderAdmission) { evidence.Issuer = variant.otherIssuer },
				func(evidence *domain.AuthProviderAdmission) { evidence.Subject = variant.wrongSubject },
				func(evidence *domain.AuthProviderAdmission) { evidence.OIDC.RegistrationID = "other" },
				func(evidence *domain.AuthProviderAdmission) { evidence.OIDC.Tenant = "other" },
				func(evidence *domain.AuthProviderAdmission) { evidence.OIDC.TenantVerified = false },
			} {
				invalid := valid
				mutate(&invalid)
				if user, admitErr := store.Admit(ctx, active.RevisionPolicy(), invalid, time.Now()); admitErr == nil && user.ID == target.ID {
					t.Fatal("nonexact evidence bound the approved profile")
				}
			}
			if user, admitErr := store.Admit(ctx, active.RevisionPolicy(), valid, time.Now()); admitErr != nil || user.ID != target.ID {
				t.Fatalf("exact ordinary admission failed: %q %v", user.ID, admitErr)
			}
			request.ExpectedRevision++
			if variant.registration == "workspace" {
				intent.Issuer = variant.otherIssuer
			} else {
				intent.Subject = "54321"
			}
			if _, createErr := create(); !errors.Is(createErr, domain.ErrApplicationConfigurationConflict) {
				t.Fatalf("repair accepted a different identity for a bound administrator: %v", createErr)
			}
			if _, corruptErr := db.ExecContext(ctx, `UPDATE application_config_credentials SET key_id='missing',storage_generation=gen_random_uuid()`); corruptErr != nil {
				t.Fatal(corruptErr)
			}
			if _, _, resolveErr := active.ResolveLogin(ctx); resolveErr == nil {
				t.Fatal("ordinary login loaded a catalog whose credential key was lost")
			}
		})
	}
}

func recoveryTestRequest(router http.Handler, method, path, origin string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, recoveryTestOrigin+path, strings.NewReader(form.Encode()))
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func recoveryTestResponseCookie(recorder *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

type recoveryAuditResponse struct {
	*httptest.ResponseRecorder
	beforeHeaders func()
}

func (response recoveryAuditResponse) WriteHeader(status int) {
	response.beforeHeaders()
	response.ResponseRecorder.WriteHeader(status)
}

func TestLocalAuthRecoveryBrowserPostgres(t *testing.T) {
	db, replica, ctx := localRecoveryTestDB(t)
	now := time.Now().UTC()
	password := "a test-only local recovery password"
	hash, err := auth.HashRecoveryPassword([]byte(password))
	if err != nil {
		t.Fatal(err)
	}
	descriptor := config.LocalAuthRecovery{AdministratorID: uuid.New(), Generation: 1, Username: "recovery", PasswordHash: hash}
	identity := domain.LocalRecoveryDescriptorIdentity{AdministratorID: descriptor.AdministratorID, Generation: descriptor.Generation, Fingerprint: descriptor.Fingerprint()}
	if initErr := NewLocalAuthRecoveryRepository(db).Initialize(ctx, identity, false, localRecoveryAuditActor()); initErr != nil {
		t.Fatal(initErr)
	}
	newReplicaRouter := func(conn *sql.DB, mounted config.LocalAuthRecovery) (http.Handler, *auth.CookieSessionManager) {
		t.Helper()
		users := service.NewUserService(NewUserRepository(conn))
		sessions, sessionErr := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test signing key shared by replicas", CookieName: recoveryTestCookie, Secure: true, Now: func() time.Time { return now }})
		if sessionErr != nil {
			t.Fatal(sessionErr)
		}
		recovery := service.NewLocalAuthRecovery(NewLocalAuthRecoveryRepository(conn), mounted, auth.VerifyRecoveryPassword)
		recoveryHandler, handlerErr := handler.NewLocalAuthRecoveryHandler(recovery, sessions, recoveryTestOrigin)
		if handlerErr != nil {
			t.Fatal(handlerErr)
		}
		userHandler := handler.NewUserHandler(users, auth.ModeOIDC).WithAdministration(nil, recoveryTestOrigin)
		userHandler.WithLocalRecoveryLogin()
		return apphttp.NewRouter(nil, nil, nil, nil, nil, nil, nil, "",
			apphttp.WithUserHandler(userHandler),
			apphttp.WithAPITokenHandler(&handler.APITokenHandler{}),
			apphttp.WithAuthHandler(handler.NewDurableAuthHandler(nil, sessions, users, handler.AuthHandlerConfig{})),
			apphttp.WithoutOrdinaryOIDC(true),
			apphttp.WithLocalAuthRecoveryHandler(recoveryHandler),
			apphttp.WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{
				Mode: auth.ModeOIDC, Sessions: sessions, LocalRecovery: recovery, DisableOIDCSessions: true,
			}, users))), sessions
	}
	first, sessions := newReplicaRouter(db, descriptor)
	second, _ := newReplicaRouter(replica, descriptor)
	getForm := func(router http.Handler, suppliedPassword string) (*http.Cookie, url.Values) {
		t.Helper()
		get := recoveryTestRequest(router, http.MethodGet, recoveryTestLogin, "", nil)
		csrf := recoveryTestResponseCookie(get, "__Host-coyote_recovery_csrf")
		if get.Code != http.StatusOK || csrf == nil || csrf.SameSite != http.SameSiteStrictMode || !strings.Contains(get.Body.String(), csrf.Value) {
			t.Fatalf("unexpected recovery form: status=%d, csrf=%v", get.Code, csrf != nil)
		}
		return csrf, url.Values{"csrf": {csrf.Value}, "username": {descriptor.Username}, "password": {suppliedPassword}}
	}
	csrf, form := getForm(first, password)
	if response := recoveryTestRequest(first, http.MethodGet, "/api/auth/config", "", nil); response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"login_url":"/auth/recovery/login"`) || strings.Contains(response.Body.String(), `"providers"`) {
		t.Fatalf("unexpected public recovery auth config: %d %s", response.Code, response.Body)
	}
	for _, invalid := range []struct {
		name, path string
		status     int
		values     url.Values
	}{
		{"query present", recoveryTestLogin + "?unexpected=1", http.StatusBadRequest, form},
		{"wrong media type", recoveryTestLogin, http.StatusForbidden, nil},
		{"duplicate password", recoveryTestLogin, http.StatusBadRequest, url.Values{"csrf": {csrf.Value}, "username": {descriptor.Username}, "password": {password, password}}},
		{"mismatched CSRF", recoveryTestLogin, http.StatusForbidden, url.Values{"csrf": {oauth2.GenerateVerifier()}, "username": {descriptor.Username}, "password": {password}}},
		{"short password", recoveryTestLogin, http.StatusUnauthorized, url.Values{"csrf": {csrf.Value}, "username": {descriptor.Username}, "password": {"short"}}},
	} {
		response := recoveryTestRequest(first, http.MethodPost, invalid.path, recoveryTestOrigin, invalid.values, csrf)
		if response.Code != invalid.status || recoveryTestResponseCookie(response, recoveryTestCookie) != nil {
			t.Fatalf("%s: status=%d, want=%d", invalid.name, response.Code, invalid.status)
		}
	}
	for _, origin := range []string{"", "https://peer.coyote.example", recoveryTestOrigin + ":443"} {
		denied := recoveryTestRequest(first, http.MethodPost, recoveryTestLogin, origin, form, csrf)
		if denied.Code != http.StatusForbidden || recoveryTestResponseCookie(denied, recoveryTestCookie) != nil {
			t.Fatalf("unexpected response for Origin %q: %d", origin, denied.Code)
		}
	}
	if denied := recoveryTestRequest(first, http.MethodPost, recoveryTestLogin, recoveryTestOrigin, form); denied.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF cookie: %d", denied.Code)
	}
	if _, rejectErr := db.ExecContext(ctx, `ALTER TABLE audit_events ADD CONSTRAINT test_reject_recovery_login CHECK (operation <> 'local_auth_recovery.login') NOT VALID`); rejectErr != nil {
		t.Fatal(rejectErr)
	}
	denied := recoveryTestRequest(first, http.MethodPost, recoveryTestLogin, recoveryTestOrigin, form, csrf)
	if denied.Code != http.StatusUnauthorized || recoveryTestResponseCookie(denied, recoveryTestCookie) != nil {
		t.Fatalf("failed audit authorized login: %d", denied.Code)
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM audit_events WHERE operation='local_auth_recovery.login'`, 0)
	if _, restoreErr := db.ExecContext(ctx, `ALTER TABLE audit_events DROP CONSTRAINT test_reject_recovery_login`); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	request := httptest.NewRequest(http.MethodPost, recoveryTestOrigin+recoveryTestLogin, strings.NewReader(form.Encode()))
	request.Header.Set("Origin", recoveryTestOrigin)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(csrf)
	login := httptest.NewRecorder()
	first.ServeHTTP(recoveryAuditResponse{ResponseRecorder: login, beforeHeaders: func() {
		assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM audit_events WHERE operation='local_auth_recovery.login'`, 1)
	}}, request)
	cookie := recoveryTestResponseCookie(login, recoveryTestCookie)
	if login.Code != http.StatusSeeOther || cookie == nil || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != 900 {
		t.Fatalf("unexpected login result: %d, session cookie present=%v", login.Code, cookie != nil)
	}
	assertLocalRecoveryCount(t, replica, ctx, `SELECT count(*) FROM audit_events WHERE operation='local_auth_recovery.login'`, 1)
	for _, origin := range []string{"", "https://peer.coyote.example", recoveryTestOrigin} {
		request := httptest.NewRequest(http.MethodPatch, recoveryTestOrigin+"/api/users/"+identity.AdministratorID.String(), strings.NewReader(`{"global_role":"user"}`))
		request.Header.Set("Content-Type", "application/json")
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		first.ServeHTTP(response, request)
		if response.Code != http.StatusForbidden {
			t.Fatalf("local administrator self-mutation with origin %q: %d %s", origin, response.Code, response.Body)
		}
	}
	if response := recoveryTestRequest(first, http.MethodPost, "/auth/logout", "https://peer.coyote.example", nil, cookie); response.Code != http.StatusForbidden ||
		recoveryTestResponseCookie(response, recoveryTestCookie) != nil {
		t.Fatalf("cross-origin recovery logout changed the session: %d", response.Code)
	}
	logout := recoveryTestRequest(first, http.MethodPost, "/auth/logout", recoveryTestOrigin, nil, cookie)
	if cleared := recoveryTestResponseCookie(logout, recoveryTestCookie); logout.Code != http.StatusSeeOther || cleared == nil || cleared.MaxAge != -1 {
		t.Fatalf("same-origin recovery logout did not expire the cookie: %d", logout.Code)
	}
	for _, router := range []http.Handler{first, second} {
		for _, endpoint := range []struct {
			method, path string
			status       int
		}{
			{http.MethodGet, "/api/me", http.StatusOK},
			{http.MethodGet, "/api/users", http.StatusOK},
			{http.MethodPatch, "/api/me", http.StatusMethodNotAllowed},
			{http.MethodGet, "/api/me/tokens", http.StatusForbidden},
			{http.MethodPost, "/api/me/tokens", http.StatusForbidden},
			{http.MethodGet, "/api/%75sers", http.StatusNotFound},
			{http.MethodGet, "/auth/login", http.StatusNotFound},
			{http.MethodGet, "/auth/login/external", http.StatusNotFound},
			{http.MethodGet, "/auth/callback/external", http.StatusNotFound},
		} {
			response := recoveryTestRequest(router, endpoint.method, endpoint.path, recoveryTestOrigin, nil, cookie)
			if response.Code != endpoint.status || recoveryTestResponseCookie(response, recoveryTestCookie) != nil {
				t.Fatalf("%s %s: status=%d, want=%d, body=%s", endpoint.method, endpoint.path, response.Code, endpoint.status, response.Body)
			}
		}
	}
	ordinary := httptest.NewRecorder()
	if sessionErr := sessions.CreateSession(ordinary, identity.AdministratorID.String(), 1); sessionErr != nil {
		t.Fatal(sessionErr)
	}
	if response := recoveryTestRequest(first, http.MethodGet, "/api/me", "", nil, recoveryTestResponseCookie(ordinary, recoveryTestCookie)); response.Code != http.StatusUnauthorized {
		t.Fatalf("ordinary cookie accepted: %d", response.Code)
	}
	now = now.Add(15 * time.Minute)
	if response := recoveryTestRequest(second, http.MethodGet, "/api/me", "", nil, cookie); response.Code != http.StatusUnauthorized {
		t.Fatalf("expired session accepted: %d", response.Code)
	}
	now = now.Add(-15 * time.Minute)
	nextPassword := "a different test-only recovery password"
	nextHash, hashErr := auth.HashRecoveryPassword([]byte(nextPassword))
	if hashErr != nil {
		t.Fatal(hashErr)
	}
	next := descriptor
	next.Generation++
	next.PasswordHash = nextHash
	if rotateErr := NewLocalAuthRecoveryRepository(replica).ApplyGeneration(ctx, domain.LocalRecoveryDescriptorIdentity{
		AdministratorID: next.AdministratorID, Generation: next.Generation, Fingerprint: next.Fingerprint(),
	}, localRecoveryAuditActor()); rotateErr != nil {
		t.Fatal(rotateErr)
	}
	second, _ = newReplicaRouter(replica, next)
	for _, router := range []http.Handler{first, second} {
		if response := recoveryTestRequest(router, http.MethodGet, "/api/me", "", nil, cookie); response.Code != http.StatusUnauthorized {
			t.Fatalf("stale cookie accepted: %d", response.Code)
		}
		staleCSRF, staleForm := getForm(router, password)
		if response := recoveryTestRequest(router, http.MethodPost, recoveryTestLogin, recoveryTestOrigin, staleForm, staleCSRF); response.Code != http.StatusUnauthorized || recoveryTestResponseCookie(response, recoveryTestCookie) != nil {
			t.Fatalf("stale password accepted: %d", response.Code)
		}
	}
	csrf, form = getForm(second, nextPassword)
	if response := recoveryTestRequest(second, http.MethodPost, recoveryTestLogin, recoveryTestOrigin, form, csrf); response.Code != http.StatusSeeOther || recoveryTestResponseCookie(response, recoveryTestCookie) == nil {
		t.Fatalf("new descriptor did not authorize login: %d", response.Code)
	}
}

func TestLocalAuthRecoveryThrottlePostgres(t *testing.T) {
	db, replica, ctx := localRecoveryTestDB(t)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	descriptor := config.LocalAuthRecovery{AdministratorID: uuid.New(), Generation: 1, Username: "recovery", PasswordHash: "test-hash"}
	identity := domain.LocalRecoveryDescriptorIdentity{AdministratorID: descriptor.AdministratorID, Generation: descriptor.Generation, Fingerprint: descriptor.Fingerprint()}
	if initErr := NewLocalAuthRecoveryRepository(db).Initialize(ctx, identity, false, localRecoveryAuditActor()); initErr != nil {
		t.Fatal(initErr)
	}
	started, release := make(chan struct{}, 2), make(chan struct{})
	defer close(release)
	first := service.NewLocalAuthRecovery(NewLocalAuthRecoveryRepository(db), descriptor, func([]byte, string) (bool, error) {
		select {
		case started <- struct{}{}:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		select {
		case <-release:
			return false, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	})
	finished := make(chan error, 2)
	for range 2 {
		go func() {
			_, loginErr := first.Login(ctx, descriptor.Username, nil, uuid.NewString())
			finished <- loginErr
		}()
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("expected two concurrent verifications")
		}
	}
	if _, loginErr := first.Login(ctx, descriptor.Username, nil, uuid.NewString()); !errors.Is(loginErr, service.ErrLocalRecoveryAuthentication) || ctx.Err() != nil {
		t.Fatalf("third concurrent hash was not immediately rejected: %v", loginErr)
	}
	verified := 0
	second := service.NewLocalAuthRecovery(NewLocalAuthRecoveryRepository(replica), descriptor, func([]byte, string) (bool, error) {
		verified++
		return false, nil
	})
	for range 5 {
		if _, loginErr := second.Login(ctx, descriptor.Username, nil, uuid.NewString()); !errors.Is(loginErr, service.ErrLocalRecoveryAuthentication) {
			t.Fatalf("invalid credentials: %v", loginErr)
		}
	}
	if verified != 4 {
		t.Fatalf("shared throttle after first replica reserved two attempts: second hashed %d, want 4", verified)
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT throttle_attempts FROM local_auth_recovery`, 6)
	for range 2 {
		release <- struct{}{}
		if loginErr := <-finished; !errors.Is(loginErr, service.ErrLocalRecoveryAuthentication) {
			t.Fatal(loginErr)
		}
	}
}

func TestLocalAuthRecoveryRestrictedWritesPostgres(t *testing.T) {
	db, replica, ctx := localRecoveryTestDB(t)
	descriptor := domain.LocalRecoveryDescriptorIdentity{AdministratorID: uuid.New(), Generation: 1, Fingerprint: [32]byte{1}}
	recovery := NewLocalAuthRecoveryRepository(db)
	if initErr := recovery.Initialize(ctx, descriptor, false, localRecoveryAuditActor()); initErr != nil {
		t.Fatal(initErr)
	}
	identity, err := recovery.CompleteLogin(ctx, descriptor, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	actor := domain.HumanAuditActor(identity.UserID, domain.AuditOriginLocalRecovery, uuid.NewString())
	recoveryCtx := domain.WithLocalRecoveryIdentity(ctx, identity)
	users := NewUserRepository(db)
	ordinary := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	patch := repository.UserPatch{SetDisplayName: true, UpdatedAt: time.Now(), AuditActor: &actor}
	if _, updateErr := users.Update(recoveryCtx, ordinary.ID, patch); !errors.Is(updateErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("unrelated profile mutation: %v", updateErr)
	}
	if _, disableErr := users.SetHumanStatus(recoveryCtx, ordinary.ID, domain.PrincipalStatusInactive, actor, patch.UpdatedAt); !errors.Is(disableErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("unrelated status mutation: %v", disableErr)
	}
	if approvalErr := users.SetOIDCApproval(recoveryCtx, admin.ID, &domain.OIDCApproval{Method: "verified_email"}, actor, patch.UpdatedAt); !errors.Is(approvalErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("email-only recovery approval: %v", approvalErr)
	}
	if _, issueErr := NewAPITokenRepository(db).Create(ctx, domain.APIToken{UserID: identity.UserID}); !errors.Is(issueErr, repository.ErrRecoveryAdministratorProtected) {
		t.Fatalf("direct issue for local principal: %v", issueErr)
	}
	if _, issueErr := NewAPITokenRepository(db).Create(recoveryCtx, domain.APIToken{UserID: admin.ID}); !errors.Is(issueErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("local session issuing for another principal: %v", issueErr)
	}
	if _, issueErr := NewServiceAccountRepository(db).IssueCredential(ctx, domain.ServiceAccountCredential{}, "", actor); !errors.Is(issueErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("local actor issuing for a service account: %v", issueErr)
	}
	if _, issueErr := NewSourceCredentialRepository(db).Create(recoveryCtx, domain.SourceCredential{}); !errors.Is(issueErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("local session persisting a source credential: %v", issueErr)
	}
	if _, bindingErr := users.ResolveOIDC(recoveryCtx, "issuer", "subject", "", nil, patch.UpdatedAt, domain.OIDCAdmission{}); !errors.Is(bindingErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("local session entered external binding: %v", bindingErr)
	}
	next := descriptor
	next.Generation++
	next.Fingerprint[0]++
	if rotateErr := NewLocalAuthRecoveryRepository(replica).ApplyGeneration(ctx, next, localRecoveryAuditActor()); rotateErr != nil {
		t.Fatal(rotateErr)
	}
	if _, updateErr := users.Update(recoveryCtx, admin.ID, patch); !errors.Is(updateErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("stale generation wrote administrator profile: %v", updateErr)
	}
	if approvalErr := users.SetOIDCApproval(recoveryCtx, admin.ID, nil, actor, patch.UpdatedAt); !errors.Is(approvalErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("stale generation entered approval transaction: %v", approvalErr)
	}
}

func TestLocalAuthRecoveryRotationDuringLoginPostgres(t *testing.T) {
	db, replica, ctx := localRecoveryTestDB(t)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	repo := NewLocalAuthRecoveryRepository(db)
	other := NewLocalAuthRecoveryRepository(replica)
	descriptor := config.LocalAuthRecovery{AdministratorID: uuid.New(), Generation: 1, Username: "recovery", PasswordHash: "old-test-hash"}
	initial := domain.LocalRecoveryDescriptorIdentity{AdministratorID: descriptor.AdministratorID, Generation: descriptor.Generation, Fingerprint: descriptor.Fingerprint()}
	if initErr := repo.Initialize(ctx, initial, false, localRecoveryAuditActor()); initErr != nil {
		t.Fatal(initErr)
	}
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	recovery := service.NewLocalAuthRecovery(repo, descriptor, func(_ []byte, hash string) (bool, error) {
		close(started)
		select {
		case <-release:
			return hash == descriptor.PasswordHash, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	})
	type loginResult struct {
		identity domain.LocalRecoverySessionIdentity
		err      error
	}
	result := make(chan loginResult, 1)
	go func() {
		identity, loginErr := recovery.Login(ctx, descriptor.Username, []byte("old password"), uuid.NewString())
		result <- loginResult{identity: identity, err: loginErr}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("verification did not start")
	}
	nextDescriptor := descriptor
	nextDescriptor.Generation++
	nextDescriptor.PasswordHash = "new-test-hash"
	next := domain.LocalRecoveryDescriptorIdentity{AdministratorID: nextDescriptor.AdministratorID, Generation: nextDescriptor.Generation, Fingerprint: nextDescriptor.Fingerprint()}
	if rotateErr := other.ApplyGeneration(ctx, next, localRecoveryAuditActor()); rotateErr != nil {
		t.Fatal(rotateErr)
	}
	release <- struct{}{}
	select {
	case outcome := <-result:
		if !errors.Is(outcome.err, service.ErrLocalRecoveryAuthentication) || outcome.identity != (domain.LocalRecoverySessionIdentity{}) {
			t.Fatalf("rotated credential completed login: %+v", outcome)
		}
	case <-ctx.Done():
		t.Fatal("login did not complete")
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation='local_auth_recovery.login'`, 0)
}

func TestLocalAuthRecoveryAdministratorProtectionPostgres(t *testing.T) {
	db, _, ctx := localRecoveryTestDB(t)
	actor := localRecoveryAuditActor()
	identity := domain.LocalRecoveryDescriptorIdentity{AdministratorID: uuid.New(), Generation: 1, Fingerprint: [32]byte{1}}
	if initErr := NewLocalAuthRecoveryRepository(db).Initialize(ctx, identity, false, actor); initErr != nil {
		t.Fatal(initErr)
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM principals WHERE kind='human' AND global_role='admin' AND id NOT IN (SELECT user_id FROM local_auth_recovery)`, 0)
	users := NewUserRepository(db)
	now := time.Now().UTC()
	userRole := domain.GlobalRoleUser
	patch := repository.UserPatch{GlobalRole: &userRole, UpdatedAt: now}
	localID := identity.AdministratorID.String()
	if _, updateErr := users.Update(ctx, localID, patch); !errors.Is(updateErr, repository.ErrRecoveryAdministratorProtected) {
		t.Fatalf("demoted designated recovery user: %v", updateErr)
	}
	if _, disableErr := users.SetHumanStatus(ctx, localID, domain.PrincipalStatusInactive, actor, now); !errors.Is(disableErr, repository.ErrRecoveryAdministratorProtected) {
		t.Fatalf("disabled designated recovery user: %v", disableErr)
	}
	_, bindErr := db.ExecContext(ctx, `UPDATE users SET oidc_issuer='https://external.example', oidc_subject='external' WHERE id=$1`, localID)
	requirePrincipalSQLState(t, bindErr, "23503")
	ordinary := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	if _, updateErr := users.Update(ctx, ordinary.ID, patch); !errors.Is(updateErr, repository.ErrLastActiveHumanAdministrator) {
		t.Fatalf("local user satisfied last ordinary admin guard: %v", updateErr)
	}
	if _, disableErr := users.SetHumanStatus(ctx, ordinary.ID, domain.PrincipalStatusInactive, actor, now); !errors.Is(disableErr, repository.ErrLastActiveHumanAdministrator) {
		t.Fatalf("local user satisfied last ordinary admin status guard: %v", disableErr)
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM principals WHERE kind='human' AND status='active' AND global_role='admin'`, 2)
}

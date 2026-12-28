package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

type catalogDBFixture struct {
	db                *sql.DB
	repo, replica     *AuthProviderCatalogRepository
	ctx               context.Context
	recovery, invited domain.User
	recoveryPin, pin  domain.OIDCRegistrationPin
	policy            domain.AuthProviderRevisionPolicy
}

func (repo *AuthProviderCatalogRepository) publishForTest(ctx context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog], pins []domain.OIDCRegistrationPin) (int64, error) {
	return repo.publish(ctx, prepared, pins, nil)
}

func newCatalogDBFixture(t *testing.T) catalogDBFixture {
	t.Helper()
	return newCatalogDBFixtureAt(t, "00076")
}

func newCatalogDBFixtureAt(t *testing.T, version string) catalogDBFixture {
	t.Helper()
	db, otherDB, ctx := authCatalogTestDB(t, version)
	fixture := catalogDBFixture{db: db, repo: NewAuthProviderCatalogRepository(db, NewUserRepository(db)),
		replica: NewAuthProviderCatalogRepository(otherDB, NewUserRepository(otherDB)),
		ctx:     domain.WithAuditActor(ctx, domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: uuid.NewString()}),
		policy:  domain.AuthProviderRevisionPolicy{Application: true, Epoch: 1}}
	create := func(role domain.GlobalRole) domain.User {
		t.Helper()
		id := uuid.NewString()
		user, err := fixture.repo.users.Create(ctx, domain.User{ID: id, Email: id + "@example.test", GlobalRole: role, CreatedAt: time.Now(), UpdatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	makePin := func() domain.OIDCRegistrationPin {
		id := uuid.NewString()
		issuer := "https://" + id + ".example.test"
		return domain.OIDCRegistrationPin{OIDCAuthority: domain.OIDCAuthority{RegistrationID: id, Tenant: issuer}, Issuer: issuer}
	}
	fixture.recovery, fixture.invited = create(domain.GlobalRoleAdmin), create(domain.GlobalRoleUser)
	fixture.recoveryPin, fixture.pin = makePin(), makePin()
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM application_config_credentials WHERE group_id IN (SELECT id FROM application_config_groups WHERE group_key='auth_providers')`)
		_, _ = db.Exec(`UPDATE application_config_groups SET active_revision=NULL WHERE group_key='auth_providers'`)
		_, _ = db.Exec(`DELETE FROM application_config_revisions WHERE group_id IN (SELECT id FROM application_config_groups WHERE group_key='auth_providers')`)
		_, _ = db.Exec(`DELETE FROM application_config_groups WHERE group_key='auth_providers'`)
		_, _ = db.Exec(`DELETE FROM principals WHERE id IN ($1,$2)`, fixture.recovery.ID, fixture.invited.ID)
		_, _ = db.Exec(`DELETE FROM oidc_registrations WHERE id IN ($1,$2)`, fixture.recoveryPin.RegistrationID, fixture.pin.RegistrationID)
	})
	if _, err := db.ExecContext(ctx, `UPDATE users SET oidc_issuer=$2, oidc_subject='recovery-subject' WHERE id=$1`, fixture.recovery.ID, fixture.recoveryPin.Issuer); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func (fixture catalogDBFixture) prepare(t *testing.T, label string) domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog] {
	t.Helper()
	snapshot, err := fixture.repo.GetMutationSnapshot(fixture.ctx)
	var initial uuid.UUID
	if errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
		initial = uuid.New()
		snapshot.GroupID = initial
	} else if err != nil {
		t.Fatal(err)
	}
	snapshot.Settings = domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{{ID: fixture.pin.RegistrationID, Label: label, Kind: "oidc", Issuer: fixture.pin.Issuer, ClientID: "coyote"}}}
	return domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog]{Snapshot: snapshot, InitialGroupID: initial, PreparedAt: time.Now(),
		Ownership: domain.ApplicationConfigurationOwnership{Owner: domain.ApplicationConfigurationApplication, ActivationEpoch: fixture.policy.Epoch},
		Credentials: map[string]*domain.EncryptedApplicationCredential{domain.AuthProviderCredentialSlot(fixture.pin.RegistrationID): {
			FormatVersion: 1, KeyID: "test", Nonce: make([]byte, 12), Ciphertext: make([]byte, 17),
		}}}
}

func TestOIDCCatalogPublicationAndAdmissionPostgres(t *testing.T) {
	fixture := newCatalogDBFixture(t)
	ctx := fixture.ctx
	prepared := fixture.prepare(t, "initial")
	pins := []domain.OIDCRegistrationPin{fixture.pin}
	for _, variant := range []string{"ownership", "missing credential", "extra credential", "wrong pin"} {
		t.Run(variant, func(t *testing.T) {
			candidate := prepared
			candidatePins := pins
			switch variant {
			case "ownership":
				candidate.Ownership.ActivationEpoch = 0
			case "missing credential":
				candidate.Credentials = nil
			case "extra credential":
				candidate.Credentials = map[string]*domain.EncryptedApplicationCredential{"unrelated": nil}
			case "wrong pin":
				candidatePins = []domain.OIDCRegistrationPin{fixture.recoveryPin}
			}
			if _, err := fixture.repo.publishForTest(ctx, candidate, candidatePins); !errors.Is(err, domain.ErrApplicationConfigurationInvalid) {
				t.Fatalf("expected invalid publication, got %v", err)
			}
		})
	}
	if _, err := fixture.repo.publishForTest(t.Context(), prepared, pins); !errors.Is(err, domain.ErrInvalidAuditEvent) {
		t.Fatalf("expected audit rejection, got %v", err)
	}
	var exists bool
	if err := fixture.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM oidc_registrations WHERE id=$1)`, fixture.pin.RegistrationID).Scan(&exists); err != nil || exists {
		t.Fatalf("pin survived rollback: %v / %v", exists, err)
	}
	if _, err := fixture.repo.GetMutationSnapshot(ctx); !errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
		t.Fatalf("configuration survived rollback: %v", err)
	}
	if _, err := fixture.repo.Update(ctx, 0, prepared.InitialGroupID, prepared.Ownership, prepared.Snapshot.Settings, prepared.Credentials, time.Now()); !errors.Is(err, domain.ErrApplicationConfigurationInvalid) {
		t.Fatalf("unguarded write: %v", err)
	}
	if _, err := fixture.repo.publishForTest(ctx, prepared, pins); err != nil {
		t.Fatal(err)
	}
	more := fixture.prepare(t, "rotated")
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, replica := range []*AuthProviderCatalogRepository{fixture.repo, fixture.replica} {
		workers.Go(func() {
			<-start
			_, err := replica.publishForTest(ctx, more, pins)
			results <- err
		})
	}
	close(start)
	workers.Wait()
	close(results)
	var committed, conflicts int
	for err := range results {
		switch {
		case err == nil:
			committed++
		case errors.Is(err, domain.ErrApplicationConfigurationConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if committed != 1 || conflicts != 1 {
		t.Fatalf("expected one commit and one conflict, got %d and %d", committed, conflicts)
	}
	restore := fixture.prepare(t, "forged historical contents")
	restore.HistoricalRevision = 1
	if _, err := fixture.repo.publishForTest(ctx, restore, pins); !errors.Is(err, domain.ErrApplicationConfigurationInvalid) {
		t.Fatalf("restore accepted unrelated settings: %v", err)
	}
	restore.Snapshot.Settings = prepared.Snapshot.Settings
	if _, err := fixture.repo.publishForTest(ctx, restore, pins); err != nil {
		t.Fatalf("matching restore failed: %v", err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE principals SET global_role='admin' WHERE id=$1`, fixture.invited.ID); err != nil {
		t.Fatal(err)
	}
	actor := domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: uuid.NewString()}
	staleRevision, tokenErr := fixture.policy.Token(prepared.Snapshot.GroupID, 1, prepared.Ownership)
	if tokenErr != nil {
		t.Fatal(tokenErr)
	}
	if approveErr := fixture.replica.SetCatalogApproval(ctx, fixture.policy, staleRevision, fixture.invited.ID, domain.OIDCApproval{}, actor, time.Now()); !errors.Is(approveErr, repository.ErrOIDCApprovalConflict) {
		t.Fatalf("obsolete approval did not return an approval conflict: %v", approveErr)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE users SET oidc_issuer=$2, oidc_subject='retired-subject' WHERE id=$1`, fixture.invited.ID, fixture.pin.Issuer); err != nil {
		t.Fatal(err)
	}
	retire := fixture.prepare(t, "recovery registration")
	retire.Snapshot.Settings.Providers[0].ID = fixture.recoveryPin.RegistrationID
	retire.Snapshot.Settings.Providers[0].Issuer = fixture.recoveryPin.Issuer
	oldSlot := domain.AuthProviderCredentialSlot(fixture.pin.RegistrationID)
	retire.Credentials[domain.AuthProviderCredentialSlot(fixture.recoveryPin.RegistrationID)] = retire.Credentials[oldSlot]
	retire.Credentials[oldSlot] = nil
	if _, err := fixture.repo.publishForTest(ctx, retire, []domain.OIDCRegistrationPin{fixture.recoveryPin}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM oidc_registrations WHERE id=$1)
		AND EXISTS (SELECT 1 FROM users WHERE id=$2 AND oidc_issuer=$3 AND oidc_subject='retired-subject')
		AND NOT EXISTS (SELECT 1 FROM application_config_credentials WHERE group_id=$4 AND slot=$5)`,
		fixture.pin.RegistrationID, fixture.invited.ID, fixture.pin.Issuer, retire.Snapshot.GroupID, oldSlot).Scan(&exists); err != nil || !exists {
		t.Fatalf("retirement did not preserve the old pin and binding while clearing its credential: %v / %v", exists, err)
	}
	policy := domain.AuthProviderRevisionPolicy{Epoch: 2}
	revision, err := policy.Token(uuid.Nil, 0, domain.ApplicationConfigurationOwnership{})
	if err != nil {
		t.Fatal(err)
	}
	evidence := domain.AuthProviderAdmission{Revision: revision, Issuer: fixture.recoveryPin.Issuer, Subject: "recovery-subject",
		OIDC: domain.OIDCAdmission{OIDCAuthority: fixture.recoveryPin.OIDCAuthority, TenantVerified: true}}
	if _, admitErr := fixture.repo.Admit(ctx, policy, evidence, time.Now()); !errors.Is(admitErr, repository.ErrInvalidHumanIdentity) {
		t.Fatalf("nonapplication mode admitted ordinary external identity: %v", admitErr)
	}
	if approveErr := fixture.repo.SetCatalogApproval(ctx, policy, revision, fixture.invited.ID, domain.OIDCApproval{}, actor, time.Now()); !errors.Is(approveErr, repository.ErrOIDCApprovalConflict) {
		t.Fatalf("recovery allowed approval creation: %v", approveErr)
	}
}

func catalogOperationAfterRecoveryTransition(t *testing.T, fixture catalogDBFixture, contender func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(fixture.ctx, 10*time.Second)
	defer cancel()
	var replicaPID int
	if readErr := fixture.replica.db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&replicaPID); readErr != nil {
		t.Fatal(readErr)
	}
	transition, transitionPID := beginInstallationTestTransaction(t, ctx, fixture.db, sql.LevelReadCommitted)
	defer func() { _ = transition.Rollback() }()
	if lockErr := lockAuthProviderCatalog(ctx, transition, false); lockErr != nil {
		t.Fatal(lockErr)
	}
	result := make(chan error, 1)
	go func() { result <- contender(managedInstallationAuthContext(ctx, 1, domain.InstallationIntentNormal)) }()
	waitForHumanAuthBlock(t, ctx, fixture.db, replicaPID, transitionPID)
	if _, writeErr := transition.ExecContext(ctx, `UPDATE installation_lifecycle SET accepted_epoch=2, accepted_intent='recovery'`); writeErr != nil {
		t.Fatal(writeErr)
	}
	if commitErr := transition.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	return <-result
}

func TestInstallationCatalogAdmissionTransitionPostgres(t *testing.T) {
	fixture := newCatalogDBFixtureAt(t, "00080")
	ctx := managedInstallationAuthContext(fixture.ctx, 1, domain.InstallationIntentNormal)
	installationExec(t, fixture.db, ctx, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent, completed_at) VALUES (1,'normal',now())`)
	prepared := fixture.prepare(t, "initial")
	current, err := fixture.repo.publishForTest(fixture.ctx, prepared, []domain.OIDCRegistrationPin{fixture.pin})
	if err != nil {
		t.Fatal(err)
	}
	revision, err := fixture.policy.Token(prepared.Snapshot.GroupID, current, prepared.Ownership)
	if err != nil {
		t.Fatal(err)
	}
	installationExec(t, fixture.db, ctx, `UPDATE users SET oidc_issuer=$2 WHERE id=$1`, fixture.recovery.ID, fixture.pin.Issuer)
	evidence := domain.AuthProviderAdmission{Revision: revision, Issuer: fixture.pin.Issuer, Subject: "recovery-subject",
		OIDC: domain.OIDCAdmission{OIDCAuthority: fixture.pin.OIDCAuthority, TenantVerified: true}}
	if user, admitErr := fixture.repo.Admit(ctx, fixture.policy, evidence, time.Now()); admitErr != nil || user.ID != fixture.recovery.ID {
		t.Fatalf("current managed admission did not succeed: %v", admitErr)
	}
	evidence.Subject = "invited-subject"
	actor := domain.HumanAuditActor(fixture.recovery.ID, domain.AuditOriginOIDC, uuid.NewString())
	approval := domain.OIDCApproval{OIDCAuthority: fixture.pin.OIDCAuthority, Method: domain.OIDCExactSubject, Issuer: evidence.Issuer, Subject: evidence.Subject}
	if approveErr := fixture.repo.SetCatalogApproval(ctx, fixture.policy, revision, fixture.invited.ID, approval, actor, time.Now()); approveErr != nil {
		t.Fatal(approveErr)
	}
	admitErr := catalogOperationAfterRecoveryTransition(t, fixture, func(ctx context.Context) error {
		_, err := fixture.replica.Admit(ctx, fixture.policy, evidence, time.Now())
		return err
	})
	if !errors.Is(admitErr, domain.ErrApplicationConfigurationConflict) {
		t.Fatalf("waiting catalog admission survived the lifecycle transition: %v", admitErr)
	}
	var bound int
	if readErr := fixture.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id=$1 AND oidc_subject=$2`, fixture.invited.ID, evidence.Subject).Scan(&bound); readErr != nil || bound != 0 {
		t.Fatalf("denied admission bound the invited identity: %d, %v", bound, readErr)
	}
}

type fencedLoginFixture struct {
	attempts *OIDCLoginRepository
	pin      domain.OIDCRegistrationPin
	revision [32]byte
	exchange func(context.Context) error
}

func (flow fencedLoginFixture) Begin(ctx context.Context, _ string) (auth.OIDCLoginStart, error) {
	state, browser := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	err := flow.attempts.Create(ctx, flow.key(state, browser), domain.OIDCLoginSecrets{Nonce: "fixture-nonce", Verifier: "fixture-verifier"})
	return auth.OIDCLoginStart{State: state, BrowserBinding: browser, URL: "https://identity.example/authorize?state=" + state}, err
}

func (flow fencedLoginFixture) SecureCookies() bool { return true }

func (flow fencedLoginFixture) key(state, browser string) domain.OIDCLoginCorrelation {
	return domain.OIDCLoginCorrelation{StateDigest: sha256.Sum256([]byte(state)), BrowserDigest: sha256.Sum256([]byte(browser)),
		RegistrationID: flow.pin.RegistrationID, Revision: flow.revision, CallbackURI: "https://ci.example/auth/callback/" + flow.pin.RegistrationID}
}

func (flow fencedLoginFixture) CompleteWithRevision(ctx context.Context, _ string, browser string, values url.Values) (auth.ExternalIdentityEvidence, [32]byte, error) {
	if _, consumed, err := flow.attempts.Consume(ctx, flow.key(values.Get("state"), browser)); err != nil || !consumed {
		return auth.ExternalIdentityEvidence{}, [32]byte{}, auth.ErrOIDCInvalidCallback
	}
	if err := flow.exchange(ctx); err != nil {
		return auth.ExternalIdentityEvidence{}, [32]byte{}, err
	}
	return auth.ExternalIdentityEvidence{Issuer: flow.pin.Issuer, Subject: "invited-subject",
		Admission: domain.OIDCAdmission{OIDCAuthority: flow.pin.OIDCAuthority, TenantVerified: true}}, flow.revision, nil
}

func TestOIDCStaleCallbackAcrossReplicasPostgres(t *testing.T) {
	for _, admissionFirst := range []bool{false, true} {
		name := "publication wins during exchange"
		if admissionFirst {
			name = "publication waits for admission"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newCatalogDBFixture(t)
			ctx, cancel := context.WithTimeout(fixture.ctx, 10*time.Second)
			defer cancel()
			prepared := fixture.prepare(t, "initial")
			pins := []domain.OIDCRegistrationPin{fixture.pin}
			current, err := fixture.repo.publishForTest(ctx, prepared, pins)
			if err != nil {
				t.Fatal(err)
			}
			revision, err := fixture.policy.Token(prepared.Snapshot.GroupID, current, prepared.Ownership)
			if err != nil {
				t.Fatal(err)
			}
			approval := domain.OIDCApproval{OIDCAuthority: fixture.pin.OIDCAuthority, Method: domain.OIDCExactSubject, Issuer: fixture.pin.Issuer, Subject: "invited-subject"}
			actor := domain.HumanAuditActor(fixture.recovery.ID, domain.AuditOriginOIDC, uuid.NewString())
			if approveErr := fixture.repo.SetCatalogApproval(ctx, fixture.policy, revision, fixture.invited.ID, approval, actor, time.Now()); approveErr != nil {
				t.Fatal(approveErr)
			}
			started, release, completed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var authorized bool
			users := service.NewUserService(fixture.repo.users)
			users.WithCatalogOIDCAdmission(fixture.repo.users, nil, func(ctx context.Context, evidence domain.AuthProviderAdmission, now time.Time) (domain.User, error) {
				user, admitErr := fixture.repo.Admit(ctx, fixture.policy, evidence, now)
				authorized = admitErr == nil
				return user, admitErr
			})
			sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "local-test-session-secret-0123456789", CookieName: "catalog-session", Secure: true})
			if err != nil {
				t.Fatal(err)
			}
			flow := fencedLoginFixture{attempts: NewOIDCLoginRepository(fixture.db), pin: fixture.pin, revision: revision,
				exchange: func(ctx context.Context) error {
					close(started)
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}}
			routes := handler.NewDurableAuthHandler(flow, sessions, users, handler.AuthHandlerConfig{})
			login := httptest.NewRecorder()
			routes.Login(login, httptest.NewRequest(http.MethodGet, "https://ci.example/auth/login", nil).WithContext(ctx))
			providerURL, err := url.Parse(login.Header().Get("Location"))
			if err != nil || login.Code != http.StatusFound || len(login.Result().Cookies()) != 1 {
				t.Fatalf("begin failed: status %d", login.Code)
			}
			state := providerURL.Query().Get("state")
			callback := httptest.NewRequest(http.MethodGet, flow.key(state, "").CallbackURI+"?state="+state+"&code=fixture", nil).WithContext(ctx)
			callback.AddCookie(login.Result().Cookies()[0])
			response := httptest.NewRecorder()
			go func() {
				defer close(completed)
				routes.Callback(response, callback)
			}()
			t.Cleanup(func() { cancel(); <-completed })
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("callback did not consume the attempt and start exchange")
			}
			if _, consumed, consumeErr := NewOIDCLoginRepository(fixture.replica.db).Consume(ctx, flow.key(state, login.Result().Cookies()[0].Value)); consumeErr != nil || consumed {
				t.Fatalf("attempt not single-use: %v / %v", consumed, consumeErr)
			}
			update := fixture.prepare(t, "rotated")
			if admissionFirst {
				blocker, txErr := fixture.db.BeginTx(ctx, nil)
				if txErr != nil {
					t.Fatal(txErr)
				}
				defer func() { _ = blocker.Rollback() }()
				if _, lockErr := blocker.ExecContext(ctx, `SELECT id FROM principals WHERE id=$1 FOR UPDATE`, fixture.invited.ID); lockErr != nil {
					t.Fatal(lockErr)
				}
				close(release)
				awaitCatalogDBLock(t, ctx, fixture.db, "ShareLock", true)
				published := make(chan error, 1)
				go func() {
					_, publishErr := fixture.replica.publishForTest(ctx, update, pins)
					published <- publishErr
				}()
				awaitCatalogDBLock(t, ctx, fixture.db, "ExclusiveLock", false)
				if commitErr := blocker.Commit(); commitErr != nil {
					t.Fatal(commitErr)
				}
				if publishErr := <-published; publishErr != nil {
					t.Fatal(publishErr)
				}
			} else {
				if _, publishErr := fixture.replica.publishForTest(ctx, update, pins); publishErr != nil {
					t.Fatal(publishErr)
				}
				close(release)
			}
			<-completed
			var bound, pending, bindAudited bool
			if queryErr := fixture.db.QueryRowContext(ctx, `SELECT oidc_subject IS NOT NULL,
				EXISTS(SELECT 1 FROM oidc_first_binding_approvals WHERE user_id=$1),
				EXISTS(SELECT 1 FROM audit_events WHERE target_principal_id=$1 AND operation='human_user.oidc_bind')
				FROM users WHERE id=$1`, fixture.invited.ID).Scan(&bound, &pending, &bindAudited); queryErr != nil {
				t.Fatal(queryErr)
			}
			var sessionCookie bool
			for _, cookie := range response.Result().Cookies() {
				sessionCookie = sessionCookie || cookie.Name == "catalog-session"
			}
			if authorized != admissionFirst || bound != admissionFirst || bindAudited != admissionFirst || pending == admissionFirst || sessionCookie != admissionFirst {
				t.Fatalf("unexpected callback: status=%d authorized=%v bound=%v audited=%v pending=%v cookie=%v", response.Code, authorized, bound, bindAudited, pending, sessionCookie)
			}
		})
	}
}

func TestAuthProviderCatalogLockIndependentOfAuditDenialsPostgres(t *testing.T) {
	fixture := newCatalogDBFixture(t)
	ctx, cancel := context.WithTimeout(fixture.ctx, 10*time.Second)
	defer cancel()
	catalogTx, err := fixture.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = catalogTx.Rollback() }()
	if lockErr := lockAuthProviderCatalog(ctx, catalogTx, false); lockErr != nil {
		t.Fatal(lockErr)
	}
	var denialLockAcquired bool
	if lockErr := fixture.db.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(1129273684, 2)`).Scan(&denialLockAcquired); lockErr != nil || !denialLockAcquired {
		t.Fatalf("denial audit lock must be available during a catalog transaction: acquired=%v err=%v", denialLockAcquired, lockErr)
	}
}

func awaitCatalogDBLock(t *testing.T, ctx context.Context, db *sql.DB, mode string, granted bool) {
	t.Helper()
	for ctx.Err() == nil {
		var found bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype='advisory' AND classid=$1 AND objid=$2 AND mode=$3 AND granted=$4)`,
			authProviderCatalogLockClass, authProviderCatalogLockObject, mode, granted).Scan(&found); err != nil {
			t.Fatal(err)
		}
		if found {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("catalog lock %s (granted=%v) not observed", mode, granted)
}

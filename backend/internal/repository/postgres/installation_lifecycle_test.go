package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

func installationTestDB(t *testing.T) (*sql.DB, *sql.DB, context.Context, domain.LocalRecoveryDescriptorIdentity) {
	t.Helper()
	db, replica, ctx := authCatalogTestDB(t, "00081")
	descriptor := domain.LocalRecoveryDescriptorIdentity{AdministratorID: uuid.New(), Generation: 1, Fingerprint: [32]byte{1}}
	if err := NewLocalAuthRecoveryRepository(db).Initialize(ctx, descriptor, localRecoveryAuditActor()); err != nil {
		t.Fatal(err)
	}
	return db, replica, ctx, descriptor
}

func installationExec(t *testing.T, db *sql.DB, ctx context.Context, statement string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, statement, args...); err != nil {
		t.Fatal(err)
	}
}

func newTestInstallationRepository(db *sql.DB) *InstallationLifecycleRepository {
	return NewInstallationLifecycleRepository(db, func(catalog domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error) {
		return auth.CatalogOIDCPins(catalog, "https://ci.example", auth.OIDCOutboundPolicy{})
	})
}

func TestInstallationFenceOrderingPostgres(t *testing.T) {
	db, replica, ctx, descriptor := installationTestDB(t)
	repo := newTestInstallationRepository(db)
	other := newTestInstallationRepository(replica)
	normal := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 7, Intent: domain.InstallationIntentNormal}
	seedInstallationCatalog(t, db, ctx)
	admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	installationExec(t, db, ctx, `UPDATE users SET oidc_issuer='https://current.example', oidc_subject='admin' WHERE id=$1`, admin.ID)
	if _, adoptErr := repo.Record(ctx, domain.AuditInstallationAdopt, 7, descriptor, localRecoveryAuditActor()); adoptErr != nil {
		t.Fatal(adoptErr)
	}
	var replicaPID int
	if readErr := replica.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&replicaPID); readErr != nil {
		t.Fatal(readErr)
	}
	transition := func(epoch int64) <-chan error {
		result := make(chan error, 1)
		go func() {
			_, recordErr := other.Record(ctx, domain.AuditInstallationAcceptRecovery, epoch, descriptor, localRecoveryAuditActor())
			result <- recordErr
		}()
		return result
	}
	fenceTx, fencePID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	if fenceErr := FenceInstallationLifecycle(ctx, fenceTx, normal, domain.InstallationInitialized); fenceErr != nil {
		t.Fatal(fenceErr)
	}
	firstTransition := transition(8)
	waitForHumanAuthBlock(t, ctx, db, replicaPID, fencePID)
	if commitErr := fenceTx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if recordErr := <-firstTransition; recordErr != nil {
		t.Fatal(recordErr)
	}

	recovery := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 8, Intent: domain.InstallationIntentRecovery}
	rowTx, rowPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	if _, lockErr := rowTx.ExecContext(ctx, selectInstallationLifecycle+` FOR UPDATE`); lockErr != nil {
		t.Fatal(lockErr)
	}
	secondTransition := transition(9)
	waitForHumanAuthBlock(t, ctx, db, replicaPID, rowPID)
	waiter, waiterPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	staleFence := make(chan error, 1)
	go func() {
		staleFence <- FenceInstallationLifecycle(ctx, waiter, recovery, domain.InstallationRecovering)
	}()
	waitForHumanAuthBlock(t, ctx, db, waiterPID, replicaPID)
	if commitErr := rowTx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if recordErr := <-secondTransition; recordErr != nil {
		t.Fatal(recordErr)
	}
	if fenceErr := <-staleFence; !errors.Is(fenceErr, ErrInstallationConflict) {
		t.Fatalf("waiting fence accepted stale policy: %v", fenceErr)
	}
	recovery.Epoch = 9
	if fenceErr := FenceInstallationLifecycle(ctx, waiter, recovery, domain.InstallationRecovering); fenceErr != nil {
		t.Fatalf("current recovery policy rejected: %v", fenceErr)
	}
}

func managedInstallationAuthContext(ctx context.Context, epoch int64, intent domain.InstallationIntent) context.Context {
	state := domain.InstallationInitialized
	if intent == domain.InstallationIntentRecovery {
		state = domain.InstallationRecovering
	}
	return domain.WithNativeAuthLifecycle(ctx, domain.NativeAuthLifecycle{State: state, Policy: domain.InstallationLifecyclePolicy{
		Mode: domain.InstallationLifecycleManaged, Epoch: epoch, Intent: intent,
	}})
}

func TestInstallationAuthWriteOrderingPostgres(t *testing.T) {
	db, replica, ctx, descriptor := installationTestDB(t)
	seedInstallationCatalog(t, db, ctx)
	installationExec(t, db, ctx, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent, completed_at) VALUES (7, 'normal', now())`)
	normal := managedInstallationAuthContext(ctx, 7, domain.InstallationIntentNormal)
	attempts := NewOIDCLoginRepository(replica)
	key := domain.OIDCLoginCorrelation{StateDigest: [32]byte{1}, BrowserDigest: [32]byte{2}, RegistrationID: "current",
		CallbackURI: "https://ci.example/auth/callback/current", Revision: [32]byte{3}}
	secrets := domain.OIDCLoginSecrets{Nonce: "fixture-nonce", Verifier: "fixture-verifier"}
	if err := attempts.Create(normal, key, secrets); err != nil {
		t.Fatal(err)
	}
	var replicaPID int
	if err := replica.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&replicaPID); err != nil {
		t.Fatal(err)
	}
	rowTx, rowPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	if _, err := rowTx.ExecContext(ctx, `SELECT 1 FROM oidc_login_requests WHERE state_digest=$1 FOR UPDATE`, key.StateDigest[:]); err != nil {
		t.Fatal(err)
	}
	type consumeOutcome struct {
		secrets domain.OIDCLoginSecrets
		found   bool
		err     error
	}
	consumed := make(chan consumeOutcome, 1)
	go func() {
		value, found, err := attempts.Consume(normal, key)
		consumed <- consumeOutcome{value, found, err}
	}()
	waitForHumanAuthBlock(t, ctx, db, replicaPID, rowPID)
	transitionTx, transitionPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	transition := make(chan error, 1)
	go func() {
		defer func() { _ = transitionTx.Rollback() }()
		if lockErr := lockAuthProviderCatalog(ctx, transitionTx, false); lockErr != nil {
			transition <- lockErr
			return
		}
		if _, writeErr := transitionTx.ExecContext(ctx, `UPDATE installation_lifecycle SET accepted_epoch=8, accepted_intent='recovery'`); writeErr != nil {
			transition <- writeErr
			return
		}
		transition <- transitionTx.Commit()
	}()
	waitForHumanAuthBlock(t, ctx, db, transitionPID, replicaPID)
	if err := rowTx.Commit(); err != nil {
		t.Fatal(err)
	}
	if result := <-consumed; !result.found || result.secrets != secrets || result.err != nil {
		t.Fatalf("authorized consume failed: %+v", result)
	}
	if err := <-transition; err != nil {
		t.Fatal(err)
	}
	if err := attempts.Create(normal, key, secrets); !errors.Is(err, ErrInstallationConflict) {
		t.Fatalf("stale attempt write: %v", err)
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM oidc_login_requests`, 0)

	recovery := managedInstallationAuthContext(ctx, 8, domain.InstallationIntentRecovery)
	recoveryRepo := NewLocalAuthRecoveryRepository(replica)
	identity, err := recoveryRepo.CompleteLogin(recovery, descriptor, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	resumeTx, resumePID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	if lockErr := lockAuthProviderCatalog(ctx, resumeTx, false); lockErr != nil {
		t.Fatal(lockErr)
	}
	if _, writeErr := resumeTx.ExecContext(ctx, `UPDATE installation_lifecycle SET accepted_intent='normal'`); writeErr != nil {
		t.Fatal(writeErr)
	}
	reserved := make(chan error, 1)
	go func() {
		_, reserveErr := recoveryRepo.ReserveLogin(recovery, descriptor)
		reserved <- reserveErr
	}()
	waitForHumanAuthBlock(t, ctx, db, replicaPID, resumePID)
	if commitErr := resumeTx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if reserveErr := <-reserved; !errors.Is(reserveErr, ErrInstallationConflict) {
		t.Fatalf("waiting throttle write accepted stale intent: %v", reserveErr)
	}
	if _, loginErr := recoveryRepo.CompleteLogin(recovery, descriptor, uuid.NewString()); !errors.Is(loginErr, ErrInstallationConflict) {
		t.Fatalf("stale recovery completion: %v", loginErr)
	}
	actor := domain.HumanAuditActor(identity.UserID, domain.AuditOriginLocalRecovery, uuid.NewString())
	staleHuman := domain.WithLocalRecoveryIdentity(recovery, identity)
	users := NewUserRepository(replica)
	if approvalErr := users.SetOIDCApproval(staleHuman, uuid.NewString(), nil, actor, time.Now()); !errors.Is(approvalErr, ErrInstallationConflict) {
		t.Fatalf("stale recovery approval: %v", approvalErr)
	}
	if _, statusErr := users.SetHumanStatus(staleHuman, uuid.NewString(), domain.PrincipalStatusInactive, actor, time.Now()); !errors.Is(statusErr, ErrInstallationConflict) {
		t.Fatalf("stale recovery user mutation: %v", statusErr)
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT throttle_attempts FROM local_auth_recovery`, 0)
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation='local_auth_recovery.login'`, 1)
}

func TestInstallationFenceDenialsPostgres(t *testing.T) {
	db, _, ctx, descriptor := installationTestDB(t)
	policy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 7, Intent: domain.InstallationIntentNormal}
	assertFence := func(isolation sql.IsolationLevel, policy domain.InstallationLifecyclePolicy, required domain.InstallationLifecycleState, want error) {
		t.Helper()
		tx, _ := beginInstallationTestTransaction(t, ctx, db, isolation)
		defer func() { _ = tx.Rollback() }()
		if err := FenceInstallationLifecycle(ctx, tx, policy, required); !errors.Is(err, want) {
			t.Fatalf("fence with %+v requiring %q: got %v, want %v", policy, required, err, want)
		}
	}
	assertFence(sql.LevelReadCommitted, policy, domain.InstallationCommissioned, ErrInstallationConflict)
	repo := newTestInstallationRepository(db)
	if _, commissionErr := repo.Record(ctx, domain.AuditInstallationCommission, 7, descriptor, localRecoveryAuditActor()); commissionErr != nil {
		t.Fatal(commissionErr)
	}
	assertFence(sql.LevelReadCommitted, policy, domain.InstallationCommissioned, nil)
	assertFence(sql.LevelReadCommitted, policy, domain.InstallationInitialized, ErrInstallationConflict)
	assertFence(sql.LevelReadCommitted, policy, domain.InstallationBlocked, ErrInstallationConflict)
	assertFence(sql.LevelReadCommitted, domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleLegacy}, domain.InstallationCommissioned, ErrInstallationConflict)
	assertFence(sql.LevelRepeatableRead, policy, domain.InstallationCommissioned, ErrInstallationConflict)

	tx, _ := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	if _, setErr := tx.ExecContext(ctx, `SET LOCAL search_path = pg_catalog`); setErr != nil {
		t.Fatal(setErr)
	}
	if fenceErr := FenceInstallationLifecycle(ctx, tx, policy, domain.InstallationCommissioned); fenceErr == nil || errors.Is(fenceErr, ErrInstallationConflict) {
		t.Fatalf("expected a lifecycle read error, got %v", fenceErr)
	}
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if fenceErr := FenceInstallationLifecycle(ctx, tx, policy, domain.InstallationCommissioned); !errors.Is(fenceErr, sql.ErrTxDone) {
		t.Fatalf("closed transaction: %v", fenceErr)
	}
}

func beginInstallationTestTransaction(t *testing.T, ctx context.Context, db *sql.DB, isolation sql.IsolationLevel) (*sql.Tx, int) {
	t.Helper()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: isolation})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var pid int
	if readErr := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); readErr != nil {
		t.Fatal(readErr)
	}
	return tx, pid
}

func TestInstallationCommissionPostgres(t *testing.T) {
	db, replica, ctx, descriptor := installationTestDB(t)
	repo := newTestInstallationRepository(db)
	if state, err := repo.Status(ctx); err != nil || state.Epoch != 0 {
		t.Fatalf("unclassified: %+v, %v", state, err)
	}
	stale := descriptor
	stale.Generation++
	if _, err := repo.Record(ctx, domain.AuditInstallationCommission, 1, stale, localRecoveryAuditActor()); !errors.Is(err, domain.ErrLocalRecoveryState) {
		t.Fatalf("stale descriptor: %v", err)
	}
	if _, err := repo.Record(ctx, domain.AuditInstallationCommission, 1, descriptor, domain.AuditActor{}); !errors.Is(err, domain.ErrInvalidAuditEvent) {
		t.Fatalf("invalid audit actor: %v", err)
	}
	if state, err := repo.Status(ctx); err != nil || state.Epoch != 0 {
		t.Fatalf("audit rollback: %+v, %v", state, err)
	}
	if _, err := NewLocalAuthRecoveryRepository(db).CompleteLogin(ctx, descriptor, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	start := make(chan struct{})
	for index, connection := range []*sql.DB{db, replica} {
		go func(epoch int64, store *sql.DB) {
			<-start
			_, err := newTestInstallationRepository(store).Record(ctx, domain.AuditInstallationCommission, epoch, descriptor, localRecoveryAuditActor())
			results <- err
		}(int64(index+1), connection)
	}
	close(start)
	first, second := <-results, <-results
	if first == nil {
		first, second = second, first
	}
	if second != nil || !errors.Is(first, ErrInstallationConflict) {
		t.Fatalf("competing commissions: %v, %v", first, second)
	}
	state, err := repo.Status(ctx)
	if err != nil || state.Epoch <= 0 || state.CompletedAt != nil || state.Intent != "normal" {
		t.Fatalf("commissioned: %+v, %v", state, err)
	}
	if _, retryErr := repo.Record(ctx, domain.AuditInstallationCommission, state.Epoch, descriptor, localRecoveryAuditActor()); retryErr != nil {
		t.Fatal(retryErr)
	}
	for _, operation := range []domain.AuditOperation{domain.AuditInstallationAdopt, domain.AuditInstallationAcceptRecovery} {
		if _, conflictErr := repo.Record(ctx, operation, state.Epoch, descriptor, localRecoveryAuditActor()); !errors.Is(conflictErr, ErrInstallationConflict) {
			t.Fatalf("commissioned %s: %v", operation, conflictErr)
		}
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation = 'installation.commission'`, 1)
}

func TestInstallationRejectsPriorOperationPostgres(t *testing.T) {
	for _, scenario := range []string{"ordinary principal", "anonymous project edit", "provider publication"} {
		t.Run(scenario, func(t *testing.T) {
			db, _, ctx, descriptor := installationTestDB(t)
			switch scenario {
			case "ordinary principal":
				createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
			case "anonymous project edit":
				installationExec(t, db, ctx, `UPDATE projects SET name = 'Prior operation' WHERE slug = 'default'`)
			case "provider publication":
				seedInstallationCatalog(t, db, ctx)
			}
			repo := newTestInstallationRepository(db)
			if _, err := repo.Record(ctx, domain.AuditInstallationCommission, 1, descriptor, localRecoveryAuditActor()); !errors.Is(err, ErrInstallationNotFresh) {
				t.Fatalf("prior operation: %v", err)
			}
			assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM installation_lifecycle`, 0)
		})
	}
}

func TestInstallationArmCommissionPostgres(t *testing.T) {
	db, replica, ctx, descriptor := installationTestDB(t)
	repo := newTestInstallationRepository(db)
	actor := localRecoveryAuditActor()
	if _, armErr := repo.Arm(ctx, 7, domain.InstallationCommissioned, descriptor, actor); !errors.Is(armErr, ErrInstallationConflict) {
		t.Fatalf("unclassified arm: %v", armErr)
	}
	if _, recordErr := repo.Record(ctx, domain.AuditInstallationCommission, 7, descriptor, actor); recordErr != nil {
		t.Fatal(recordErr)
	}
	if _, armErr := repo.Arm(ctx, 7, domain.InstallationCommissioned, descriptor, domain.AuditActor{}); !errors.Is(armErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("arm with invalid audit actor: %v", armErr)
	}
	if current, readErr := repo.Status(ctx); readErr != nil || current.ArmedEpoch != nil {
		t.Fatalf("invalid audit must roll back arming: %+v %v", current, readErr)
	}
	stale := descriptor
	stale.Fingerprint[0]++
	if _, armErr := repo.Arm(ctx, 7, domain.InstallationCommissioned, stale, actor); !errors.Is(armErr, domain.ErrLocalRecoveryState) {
		t.Fatalf("stale descriptor: %v", armErr)
	}
	installationExec(t, db, ctx, `UPDATE projects SET name='Used after classification' WHERE slug='default'`)
	if _, armErr := repo.Arm(ctx, 7, domain.InstallationCommissioned, descriptor, actor); !errors.Is(armErr, ErrInstallationNotFresh) {
		t.Fatalf("prior operation after classification: %v", armErr)
	}
	installationExec(t, db, ctx, `UPDATE projects SET name='Default Project' WHERE slug='default'`)
	blocker, blockerPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	if lockErr := lockAuthProviderCatalog(ctx, blocker, false); lockErr != nil {
		t.Fatal(lockErr)
	}
	var armPID int
	if readErr := replica.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&armPID); readErr != nil {
		t.Fatal(readErr)
	}
	arm := func(store *sql.DB) <-chan error {
		result := make(chan error, 1)
		go func() {
			state, armErr := newTestInstallationRepository(store).Arm(ctx, 7, domain.InstallationCommissioned, descriptor, actor)
			if armErr == nil && (state.ArmedEpoch == nil || *state.ArmedEpoch != 7 || state.CompletedAt != nil) {
				armErr = fmt.Errorf("invalid armed state: %+v", state)
			}
			result <- armErr
		}()
		return result
	}
	firstArm := arm(replica)
	waitForHumanAuthBlock(t, ctx, db, armPID, blockerPID)
	writer, writerPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	legacy := make(chan error, 1)
	go func() { legacy <- fenceNativeHumanAuth(ctx, writer) }()
	waitForHumanAuthBlock(t, ctx, db, writerPID, armPID)
	secondArm := arm(db)
	if commitErr := blocker.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if armErr := <-firstArm; armErr != nil {
		t.Fatal(armErr)
	}
	if legacyErr := <-legacy; !errors.Is(legacyErr, ErrInstallationConflict) {
		t.Fatalf("waiting identity writer used stale legacy authority: %v", legacyErr)
	}
	if rollbackErr := writer.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if retryErr := <-secondArm; retryErr != nil {
		t.Fatal(retryErr)
	}
	users := NewUserRepository(db)
	if _, createErr := users.Create(ctx, domain.User{Email: "legacy@example.test", GlobalRole: domain.GlobalRoleAdmin}); !errors.Is(createErr, ErrInstallationConflict) {
		t.Fatalf("missing context created a human after arming: %v", createErr)
	}
	if _, admitErr := users.ResolveOIDC(ctx, "https://current.example", "stale", "", nil, time.Now(), domain.OIDCAdmission{}); !errors.Is(admitErr, repository.ErrInvalidHumanIdentity) {
		t.Fatalf("missing context used the legacy OIDC path: %v", admitErr)
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation = 'installation.arm'`, 1)
}

const installationCatalogSettings = `{"providers":[{"id":"current","label":"Current OIDC","kind":"oidc","issuer":"https://current.example","client_id":"coyote-ci"}]}`

func seedInstallationCatalog(t *testing.T, db *sql.DB, ctx context.Context) uuid.UUID {
	t.Helper()
	group := uuid.New()
	installationExec(t, db, ctx, `INSERT INTO application_config_groups (id,group_key) VALUES($1,'auth_providers')`, group)
	installationExec(t, db, ctx, `INSERT INTO application_config_revisions (group_id,revision,owner,activation_epoch,settings,created_at)
		VALUES($1,1,'application',7,$2::jsonb,now())`, group, installationCatalogSettings)
	installationExec(t, db, ctx, `UPDATE application_config_groups SET active_revision=1 WHERE id=$1`, group)
	installationExec(t, db, ctx, `INSERT INTO oidc_registrations (id,audit_id,issuer,tenant,hosted_domain,directory_tenant) VALUES
		('current',$1,'https://current.example','https://current.example','',''),
		('retired',$2,'https://retired.example','https://retired.example','','')`, uuid.New(), uuid.New())
	seedInstallationCredential(t, db, ctx, group, domain.AuthProviderCredentialSlot("current"))
	return group
}

func seedInstallationCredential(t *testing.T, db *sql.DB, ctx context.Context, group uuid.UUID, slot string) {
	t.Helper()
	installationExec(t, db, ctx, `INSERT INTO application_config_credentials
		(group_id,slot,logical_version,storage_generation,format_version,key_id,nonce,ciphertext)
		VALUES($1,$2,1,$3,1,'key-1',$4,$5)`, group, slot, uuid.New(), make([]byte, 12), make([]byte, 32))
}

func TestInstallationAdoptAndRecoverPostgres(t *testing.T) {
	db, replica, ctx, descriptor := installationTestDB(t)
	repo := newTestInstallationRepository(db)
	other := newTestInstallationRepository(replica)
	actor := localRecoveryAuditActor()
	adopt := func(epoch int64) (InstallationLifecycle, error) {
		return repo.Record(ctx, domain.AuditInstallationAdopt, epoch, descriptor, actor)
	}
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("missing catalog: %v", err)
	}
	group := seedInstallationCatalog(t, db, ctx)
	admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("unbound administrator: %v", err)
	}
	installationExec(t, db, ctx, `UPDATE users SET oidc_issuer='https://retired.example', oidc_subject='subject' WHERE id=$1`, admin.ID)
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("retired registration: %v", err)
	}
	installationExec(t, db, ctx, `UPDATE users SET oidc_issuer='https://current.example' WHERE id=$1`, admin.ID)
	installationExec(t, db, ctx, `UPDATE principals SET status='inactive' WHERE id=$1`, admin.ID)
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("disabled administrator: %v", err)
	}
	installationExec(t, db, ctx, `UPDATE principals SET status='active' WHERE id=$1`, admin.ID)
	installationExec(t, db, ctx, `UPDATE oidc_registrations SET issuer='https://current.example' WHERE id='retired'`)
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("ambiguous registration: %v", err)
	}
	installationExec(t, db, ctx, `UPDATE oidc_registrations SET issuer='https://retired.example' WHERE id='retired'`)
	installationExec(t, db, ctx, `UPDATE application_config_revisions SET settings = settings #- '{providers,0,client_id}' WHERE group_id=$1`, group)
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("malformed settings: %v", err)
	}
	installationExec(t, db, ctx, `UPDATE application_config_revisions SET settings=$2::jsonb WHERE group_id=$1`, group, installationCatalogSettings)
	installationExec(t, db, ctx, `DELETE FROM application_config_credentials WHERE group_id=$1`, group)
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("missing credentials: %v", err)
	}
	seedInstallationCredential(t, db, ctx, group, domain.AuthProviderCredentialSlot("current"))
	seedInstallationCredential(t, db, ctx, group, domain.AuthProviderCredentialSlot("retired"))
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("unexpected credential slot: %v", err)
	}
	installationExec(t, db, ctx, `DELETE FROM application_config_credentials WHERE group_id=$1 AND slot=$2`, group, domain.AuthProviderCredentialSlot("retired"))
	if _, err := adopt(8); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("catalog epoch mismatch: %v", err)
	}
	installationExec(t, db, ctx, `UPDATE users SET oidc_subject=repeat('a', 256) WHERE id=$1`, admin.ID)
	if _, err := adopt(7); !errors.Is(err, ErrInstallationNotAdoptable) {
		t.Fatalf("only administrator has an oversized subject: %v", err)
	}
	secondAdmin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	firstID, secondID := admin.ID, secondAdmin.ID
	if firstID > secondID {
		firstID, secondID = secondID, firstID
	}
	installationExec(t, db, ctx, `UPDATE users SET oidc_issuer='https://current.example',
		oidc_subject=CASE WHEN id=$1 THEN repeat('a', 256) ELSE 'valid-subject' END WHERE id IN ($1, $2)`, firstID, secondID)
	completed, err := adopt(7)
	if err != nil || completed.CompletedAt == nil || completed.Intent != "normal" || completed.Epoch != 7 {
		t.Fatalf("adopted: %+v, %v", completed, err)
	}
	if _, retryErr := adopt(7); retryErr != nil {
		t.Fatal(retryErr)
	}
	for _, epoch := range []int64{0, 6, 7, 8, 8, 7, 9} {
		state, recordErr := other.Record(ctx, domain.AuditInstallationAcceptRecovery, epoch, descriptor, actor)
		if epoch <= 7 {
			if !errors.Is(recordErr, ErrInstallationConflict) {
				t.Fatalf("conflicting recovery epoch %d: %v", epoch, recordErr)
			}
			continue
		}
		if recordErr != nil || state.CompletedAt == nil || !state.CompletedAt.Equal(*completed.CompletedAt) || state.Epoch != epoch || state.Intent != "recovery" {
			t.Fatalf("recovery epoch %d: %+v, %v", epoch, state, recordErr)
		}
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation = 'installation.adopt'`, 1)
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation = 'installation.accept_recovery'
		AND metadata IN ('{"previous_epoch":7,"previous_intent":"normal","epoch":8,"intent":"recovery"}',
		'{"previous_epoch":8,"previous_intent":"recovery","epoch":9,"intent":"recovery"}')`, 2)
	if state, armErr := repo.Arm(ctx, 9, domain.InstallationRecovering, descriptor, actor); armErr != nil || state.ArmedEpoch == nil || *state.ArmedEpoch != 9 || !state.CompletedAt.Equal(*completed.CompletedAt) {
		t.Fatalf("arm previously classified recovery: %+v, %v", state, armErr)
	}
}

func TestInstallationArmAndRecoveryOrderingPostgres(t *testing.T) {
	db, replica, ctx, descriptor := installationTestDB(t)
	repo := newTestInstallationRepository(db)
	actor := localRecoveryAuditActor()
	group := seedInstallationCatalog(t, db, ctx)
	admin := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleAdmin)
	installationExec(t, db, ctx, `UPDATE users SET oidc_issuer='https://current.example', oidc_subject='admin' WHERE id=$1`, admin.ID)
	adopted, err := repo.Record(ctx, domain.AuditInstallationAdopt, 7, descriptor, actor)
	if err != nil {
		t.Fatal(err)
	}
	installationExec(t, db, ctx, `UPDATE principals SET status='inactive' WHERE id=$1`, admin.ID)
	if _, armErr := repo.Arm(ctx, 7, domain.InstallationInitialized, descriptor, actor); !errors.Is(armErr, ErrInstallationNotAdoptable) {
		t.Fatalf("invalidated administrator evidence: %v", armErr)
	}
	installationExec(t, db, ctx, `UPDATE principals SET status='active' WHERE id=$1`, admin.ID)
	installationExec(t, db, ctx, `DELETE FROM application_config_credentials WHERE group_id=$1`, group)
	if _, armErr := repo.Arm(ctx, 7, domain.InstallationInitialized, descriptor, actor); !errors.Is(armErr, ErrInstallationNotAdoptable) {
		t.Fatalf("invalidated catalog evidence: %v", armErr)
	}
	seedInstallationCredential(t, db, ctx, group, domain.AuthProviderCredentialSlot("current"))
	blocker, blockerPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
	if lockErr := lockHumanAdministratorSet(ctx, blocker); lockErr != nil {
		t.Fatal(lockErr)
	}
	var armPID int
	if readErr := replica.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&armPID); readErr != nil {
		t.Fatal(readErr)
	}
	arm := make(chan error, 1)
	go func() {
		_, armErr := newTestInstallationRepository(replica).Arm(ctx, 7, domain.InstallationInitialized, descriptor, actor)
		arm <- armErr
	}()
	waitForHumanAuthBlock(t, ctx, db, armPID, blockerPID)
	recovery := make(chan error, 1)
	go func() {
		_, recoveryErr := repo.Record(ctx, domain.AuditInstallationAcceptRecovery, 8, descriptor, actor)
		recovery <- recoveryErr
	}()
	if commitErr := blocker.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}
	if armErr := <-arm; armErr != nil {
		t.Fatal(armErr)
	}
	if recoveryErr := <-recovery; recoveryErr != nil {
		t.Fatal(recoveryErr)
	}
	state, readErr := repo.Status(ctx)
	if readErr != nil || state.ArmedEpoch == nil || *state.ArmedEpoch != 7 || state.Epoch != 8 || state.Intent != "recovery" || !state.CompletedAt.Equal(*adopted.CompletedAt) {
		t.Fatalf("recovery altered arming or completion: %+v, %v", state, readErr)
	}
	for _, epoch := range []int64{7, 8} {
		if _, armErr := repo.Arm(ctx, epoch, domain.InstallationRecovering, descriptor, actor); !errors.Is(armErr, ErrInstallationConflict) {
			t.Fatalf("recovery must not rearm the database: %v", armErr)
		}
	}
	assertLocalRecoveryCount(t, db, ctx, `SELECT count(*) FROM audit_events WHERE operation = 'installation.arm'`, 1)
}

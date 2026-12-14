package postgres

import (
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

func TestOIDCLoginRequestsPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	otherDB, _ := humanAuthTestConnection(t, ctx)
	store, replica := NewOIDCLoginRepository(db), NewOIDCLoginRepository(otherDB)
	issuer := "https://" + uuid.NewString() + ".example.test"
	pin := domain.OIDCRegistrationPin{OIDCAuthority: domain.OIDCAuthority{RegistrationID: uuid.NewString(), Tenant: issuer}, Issuer: issuer}
	if err := NewUserRepository(db).PinOIDCRegistration(ctx, pin); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM oidc_login_requests WHERE registration_id=$1`, pin.RegistrationID)
		_, _ = db.Exec(`DELETE FROM oidc_registrations WHERE id=$1`, pin.RegistrationID)
	})
	create := func() domain.OIDCLoginCorrelation {
		t.Helper()
		key := domain.OIDCLoginCorrelation{StateDigest: sha256.Sum256([]byte(uuid.NewString())), BrowserDigest: sha256.Sum256([]byte("browser")),
			RegistrationID: pin.RegistrationID, CallbackURI: "https://ci.example/auth/callback/test", Revision: sha256.Sum256([]byte("revision"))}
		if err := store.Create(ctx, key, domain.OIDCLoginSecrets{Nonce: "nonce", Verifier: "verifier"}); err != nil {
			t.Fatal(err)
		}
		return key
	}
	key, parallel := create(), create()
	assertRejected := func(candidate domain.OIDCLoginCorrelation) {
		t.Helper()
		if _, found, err := store.Consume(ctx, candidate); found || err != nil {
			t.Fatalf("unexpected consume result: %t, %v", found, err)
		}
	}
	for _, change := range []func(*domain.OIDCLoginCorrelation){
		func(candidate *domain.OIDCLoginCorrelation) { candidate.BrowserDigest = [32]byte{} },
		func(candidate *domain.OIDCLoginCorrelation) { candidate.RegistrationID = "other" },
		func(candidate *domain.OIDCLoginCorrelation) { candidate.CallbackURI += "/other" },
		func(candidate *domain.OIDCLoginCorrelation) { candidate.Revision = [32]byte{} },
	} {
		candidate := key
		change(&candidate)
		assertRejected(candidate)
	}
	start := make(chan struct{})
	results := make(chan bool, 2)
	errorsOut := make(chan error, 2)
	for _, consumer := range []*OIDCLoginRepository{store, replica} {
		go func() {
			<-start
			secrets, found, consumeErr := consumer.Consume(ctx, key)
			if found && (secrets.Nonce != "nonce" || secrets.Verifier != "verifier") {
				consumeErr = errors.New("consumed incorrect nonce or verifier")
			}
			results <- found
			errorsOut <- consumeErr
		}()
	}
	close(start)
	winners := 0
	for range 2 {
		if <-results {
			winners++
		}
		if consumeErr := <-errorsOut; consumeErr != nil {
			t.Fatal(consumeErr)
		}
	}
	if winners != 1 {
		t.Fatalf("expected one callback winner, got %d", winners)
	}
	assertRejected(key)
	expired := create()
	if _, updateErr := db.ExecContext(ctx, `UPDATE oidc_login_requests SET expires_at = now() - interval '1 second' WHERE state_digest=$1`, expired.StateDigest[:]); updateErr != nil {
		t.Fatal(updateErr)
	}
	assertRejected(expired)
	if cleanupErr := replica.DeleteExpired(ctx); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	var remaining int
	if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM oidc_login_requests WHERE registration_id=$1`, pin.RegistrationID).Scan(&remaining); readErr != nil || remaining != 1 {
		t.Fatalf("cleanup left %d requests, want 1: %v", remaining, readErr)
	}
	if _, found, consumeErr := replica.Consume(ctx, parallel); !found || consumeErr != nil {
		t.Fatalf("parallel request was lost: %t, %v", found, consumeErr)
	}
}

func TestOIDCPinIssuerConflictAcrossReplicasPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	otherDB, _ := humanAuthTestConnection(t, ctx)
	issuer := "https://" + uuid.NewString() + ".example.test"
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM oidc_registrations WHERE issuer=$1`, issuer) })
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, repo := range []*UserRepository{NewUserRepository(db), NewUserRepository(otherDB)} {
		go func() {
			<-start
			results <- repo.PinOIDCRegistration(ctx, domain.OIDCRegistrationPin{
				OIDCAuthority: domain.OIDCAuthority{RegistrationID: uuid.NewString(), Tenant: issuer}, Issuer: issuer})
		}()
	}
	close(start)
	ok, conflicts := 0, 0
	for range 2 {
		switch pinErr := <-results; {
		case pinErr == nil:
			ok++
		case errors.Is(pinErr, repository.ErrOIDCRegistrationConflict):
			conflicts++
		default:
			t.Fatal(pinErr)
		}
	}
	if ok != 1 || conflicts != 1 {
		t.Fatalf("expected one pin and one conflict, got %d and %d", ok, conflicts)
	}
}

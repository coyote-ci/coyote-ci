package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type bootstrapStoreStub struct {
	expires       time.Time
	eligible      bool
	err           error
	policy        domain.InstallationLifecyclePolicy
	actor         domain.AuditActor
	code, session [32]byte
	ttl           time.Duration
	replace       bool
}

func (stub *bootstrapStoreStub) Issue(_ context.Context, policy domain.InstallationLifecyclePolicy, code [32]byte,
	ttl time.Duration, replace bool, actor domain.AuditActor) (time.Time, bool, error) {
	stub.policy, stub.actor, stub.code, stub.ttl, stub.replace = policy, actor, code, ttl, replace
	return stub.expires, stub.eligible, stub.err
}

func (stub *bootstrapStoreStub) Redeem(_ context.Context, policy domain.InstallationLifecyclePolicy, code, session [32]byte,
	ttl time.Duration, actor domain.AuditActor) (time.Time, bool, error) {
	stub.policy, stub.actor, stub.code, stub.session, stub.ttl = policy, actor, code, session, ttl
	return stub.expires, stub.eligible, stub.err
}

func (stub *bootstrapStoreStub) Validate(_ context.Context, policy domain.InstallationLifecyclePolicy, session [32]byte) (time.Time, bool, error) {
	stub.policy, stub.session = policy, session
	return stub.expires, stub.eligible, stub.err
}

func TestInstallationBootstrapService(t *testing.T) {
	policy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 17, Intent: domain.InstallationIntentNormal}
	stub := &bootstrapStoreStub{expires: time.Now(), eligible: true}
	setup := NewInstallationBootstrap(stub, policy)
	code, err := setup.Issue(t.Context(), true)
	if err != nil || !validSetupCredential(code, 16) || stub.code != setupDigest("code", code) || stub.ttl != 30*time.Minute ||
		!stub.replace || stub.policy != policy || stub.actor.Origin != domain.AuditOriginSystem || stub.actor.RequestID == "" {
		t.Fatal("issue violated the setup credential contract")
	}
	if _, _, redeemErr := setup.Redeem(t.Context(), "short"); !errors.Is(redeemErr, ErrInstallationSetupCredential) {
		t.Fatal("accepted malformed code")
	}
	token, expires, err := setup.Redeem(t.Context(), code)
	if err != nil || !validSetupCredential(token, 32) || !expires.Equal(stub.expires) || stub.code != setupDigest("code", code) ||
		stub.session != setupDigest("session", token) || stub.session == setupDigest("code", token) || stub.ttl != time.Hour {
		t.Fatal("redeem violated the setup session contract")
	}
	if _, validateErr := setup.Validate(t.Context(), token); validateErr != nil {
		t.Fatal(validateErr)
	}
	if _, validateErr := setup.Validate(t.Context(), code); !errors.Is(validateErr, ErrInstallationSetupCredential) {
		t.Fatal("accepted code as a session")
	}
	stub.expires = time.Time{}
	if value, issueErr := setup.Issue(t.Context(), false); value != "" || !errors.Is(issueErr, ErrInstallationSetupActive) {
		t.Fatal("active credential was not protected")
	}
	if value, _, redeemErr := setup.Redeem(t.Context(), code); value != "" || !errors.Is(redeemErr, ErrInstallationSetupCredential) {
		t.Fatal("rejected redemption returned a credential")
	}
	stub.err = errors.New("private database details")
	if value, issueErr := setup.Issue(t.Context(), false); value != "" || !errors.Is(issueErr, ErrInstallationSetupUnavailable) {
		t.Fatal("issue did not fail closed")
	}
	if _, validateErr := setup.Validate(t.Context(), token); !errors.Is(validateErr, ErrInstallationSetupUnavailable) {
		t.Fatal("validate did not fail closed")
	}
}

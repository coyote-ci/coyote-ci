package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/google/uuid"
)

const (
	installationCodeTTL    = 30 * time.Minute
	InstallationSessionTTL = time.Hour
)

var (
	ErrInstallationSetupUnavailable = errors.New("installation setup unavailable")
	ErrInstallationSetupCredential  = errors.New("invalid installation setup credential")
	ErrInstallationSetupActive      = errors.New("a setup code or session is active; use --replace to revoke it")
)

type installationBootstrapStore interface {
	Issue(context.Context, domain.InstallationLifecyclePolicy, [32]byte, time.Duration, bool, domain.AuditActor) (time.Time, bool, error)
	Redeem(context.Context, domain.InstallationLifecyclePolicy, [32]byte, [32]byte, time.Duration, domain.AuditActor) (time.Time, bool, error)
	Validate(context.Context, domain.InstallationLifecyclePolicy, [32]byte) (time.Time, bool, error)
}

type InstallationBootstrap struct {
	store  installationBootstrapStore
	policy domain.InstallationLifecyclePolicy
}

func NewInstallationBootstrap(store installationBootstrapStore, policy domain.InstallationLifecyclePolicy) *InstallationBootstrap {
	return &InstallationBootstrap{store: store, policy: policy}
}

func (setup *InstallationBootstrap) Issue(ctx context.Context, replace bool) (string, error) {
	code, actor, err := newSetupCredential(16)
	if err != nil {
		return "", err
	}
	expires, eligible, issueErr := setup.store.Issue(ctx, setup.policy, setupDigest("code", code), installationCodeTTL, replace, actor)
	if issueErr != nil || !eligible {
		return "", ErrInstallationSetupUnavailable
	}
	if expires.IsZero() {
		return "", ErrInstallationSetupActive
	}
	return code, nil
}

func (setup *InstallationBootstrap) Redeem(ctx context.Context, code string) (string, time.Time, error) {
	if !validSetupCredential(code, 16) {
		return "", time.Time{}, ErrInstallationSetupCredential
	}
	token, actor, err := newSetupCredential(32)
	if err != nil {
		return "", time.Time{}, err
	}
	expires, eligible, redeemErr := setup.store.Redeem(ctx, setup.policy, setupDigest("code", code), setupDigest("session", token), InstallationSessionTTL, actor)
	if err = setupResult(expires, eligible, redeemErr); err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

func (setup *InstallationBootstrap) Validate(ctx context.Context, token string) (time.Time, error) {
	if !validSetupCredential(token, 32) {
		return time.Time{}, ErrInstallationSetupCredential
	}
	expires, eligible, err := setup.store.Validate(ctx, setup.policy, setupDigest("session", token))
	if resultErr := setupResult(expires, eligible, err); resultErr != nil {
		return time.Time{}, resultErr
	}
	return expires, nil
}

func newSetupCredential(size int) (string, domain.AuditActor, error) {
	secret := make([]byte, size)
	if _, err := rand.Read(secret); err != nil {
		return "", domain.AuditActor{}, ErrInstallationSetupUnavailable
	}
	requestID, err := uuid.NewRandom()
	if err != nil {
		return "", domain.AuditActor{}, ErrInstallationSetupUnavailable
	}
	return base64.RawURLEncoding.EncodeToString(secret), domain.AuditActor{Origin: domain.AuditOriginSystem, RequestID: requestID.String()}, nil
}

func validSetupCredential(value string, size int) bool {
	if len(value) != base64.RawURLEncoding.EncodedLen(size) {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(decoded) == size
}

func setupDigest(purpose, value string) [32]byte {
	return sha256.Sum256([]byte("coyote-installation-bootstrap:" + purpose + ":" + value))
}

func setupResult(expires time.Time, eligible bool, err error) error {
	if err != nil || !eligible {
		return ErrInstallationSetupUnavailable
	}
	if expires.IsZero() {
		return ErrInstallationSetupCredential
	}
	return nil
}

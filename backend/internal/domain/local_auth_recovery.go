package domain

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

var (
	ErrLocalRecoveryNotInitialized = errors.New("local authentication recovery is not initialized")
	ErrLocalRecoveryState          = errors.New("local authentication recovery state does not match the requested operation")
)

type LocalRecoveryDescriptorIdentity struct {
	AdministratorID uuid.UUID
	Generation      int64
	Fingerprint     [32]byte
}

type LocalRecoverySessionIdentity struct {
	UserID               string
	AuthGeneration       int64
	CredentialGeneration int64
}

type localRecoveryIdentityKey struct{}

func WithLocalRecoveryIdentity(ctx context.Context, identity LocalRecoverySessionIdentity) context.Context {
	return context.WithValue(ctx, localRecoveryIdentityKey{}, identity)
}

func LocalRecoveryIdentityFromContext(ctx context.Context) (LocalRecoverySessionIdentity, bool) {
	identity, ok := ctx.Value(localRecoveryIdentityKey{}).(LocalRecoverySessionIdentity)
	return identity, ok
}

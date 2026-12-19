package service

import (
	"context"
	"crypto/subtle"
	"errors"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
)

var ErrLocalRecoveryAuthentication = errors.New("local authentication failed")

type localAuthRecoveryStore interface {
	ReserveLogin(context.Context, domain.LocalRecoveryDescriptorIdentity) (bool, error)
	CompleteLogin(context.Context, domain.LocalRecoveryDescriptorIdentity, string) (domain.LocalRecoverySessionIdentity, error)
	AuthenticateSession(context.Context, domain.LocalRecoveryDescriptorIdentity, domain.LocalRecoverySessionIdentity) (domain.User, error)
}

type LocalAuthRecovery struct {
	store      localAuthRecoveryStore
	descriptor domain.LocalRecoveryDescriptorIdentity
	username   [64]byte
	hash       string
	verify     func([]byte, string) (bool, error)
	workers    chan struct{}
}

func NewLocalAuthRecovery(store localAuthRecoveryStore, descriptor config.LocalAuthRecovery, verify func([]byte, string) (bool, error)) *LocalAuthRecovery {
	recovery := &LocalAuthRecovery{
		store:      store,
		descriptor: domain.LocalRecoveryDescriptorIdentity{AdministratorID: descriptor.AdministratorID, Generation: descriptor.Generation, Fingerprint: descriptor.Fingerprint()},
		hash:       descriptor.PasswordHash,
		verify:     verify,
		workers:    make(chan struct{}, 2),
	}
	copy(recovery.username[:], descriptor.Username)
	return recovery
}

func (recovery *LocalAuthRecovery) Login(ctx context.Context, username string, password []byte, requestID string) (domain.LocalRecoverySessionIdentity, error) {
	select {
	case recovery.workers <- struct{}{}:
		defer func() { <-recovery.workers }()
	default:
		return domain.LocalRecoverySessionIdentity{}, ErrLocalRecoveryAuthentication
	}
	reserved, err := recovery.store.ReserveLogin(ctx, recovery.descriptor)
	if err != nil || !reserved {
		return domain.LocalRecoverySessionIdentity{}, ErrLocalRecoveryAuthentication
	}
	var supplied [64]byte
	copy(supplied[:], username)
	validUser := subtle.ConstantTimeCompare(supplied[:], recovery.username[:]) == 1 && len(username) <= len(supplied) && !containsRecoveryUsernameNUL(username)
	validPassword, err := recovery.verify(password, recovery.hash)
	if err != nil || !validPassword || !validUser || ctx.Err() != nil {
		return domain.LocalRecoverySessionIdentity{}, ErrLocalRecoveryAuthentication
	}
	identity, err := recovery.store.CompleteLogin(ctx, recovery.descriptor, requestID)
	if err != nil {
		return domain.LocalRecoverySessionIdentity{}, ErrLocalRecoveryAuthentication
	}
	return identity, nil
}

func (recovery *LocalAuthRecovery) AuthenticateSession(ctx context.Context, identity domain.LocalRecoverySessionIdentity) (domain.User, error) {
	return recovery.store.AuthenticateSession(ctx, recovery.descriptor, identity)
}

func containsRecoveryUsernameNUL(username string) bool {
	for index := range len(username) {
		if username[index] == 0 {
			return true
		}
	}
	return false
}

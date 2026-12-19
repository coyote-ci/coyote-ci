package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"fmt"

	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"golang.org/x/crypto/argon2"
)

const (
	MinRecoveryPasswordBytes = 15
	MaxRecoveryPasswordBytes = 1024
)

var errRecoveryPasswordLength = fmt.Errorf("recovery password must be %d to %d bytes", MinRecoveryPasswordBytes, MaxRecoveryPasswordBytes)

func HashRecoveryPassword(password []byte) (string, error) {
	if !validRecoveryPasswordLength(password) {
		return "", errRecoveryPasswordLength
	}
	var salt [config.RecoveryPasswordSaltBytes]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", err
	}
	digest := deriveRecoveryDigest(password, salt[:])
	return config.FormatRecoveryPasswordHash(salt, [config.RecoveryPasswordDigestBytes]byte(digest)), nil
}

func VerifyRecoveryPassword(password []byte, hash string) (bool, error) {
	if !validRecoveryPasswordLength(password) {
		return false, errRecoveryPasswordLength
	}
	salt, digest, err := config.ParseRecoveryPasswordHash(hash)
	if err != nil {
		return false, err
	}
	derived := deriveRecoveryDigest(password, salt)
	return subtle.ConstantTimeCompare(derived, digest) == 1, nil
}

func validRecoveryPasswordLength(password []byte) bool {
	return len(password) >= MinRecoveryPasswordBytes && len(password) <= MaxRecoveryPasswordBytes
}

func deriveRecoveryDigest(password, salt []byte) []byte {
	return argon2.IDKey(password, salt, config.RecoveryPasswordIterations, config.RecoveryPasswordMemoryKiB, config.RecoveryPasswordParallelism, config.RecoveryPasswordDigestBytes)
}

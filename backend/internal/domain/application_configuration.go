package domain

import (
	"errors"
	"regexp"

	"github.com/google/uuid"
)

var (
	ErrApplicationConfigurationInvalid     = errors.New("invalid application configuration")
	ErrApplicationConfigurationNotFound    = errors.New("application configuration not found")
	ErrApplicationConfigurationConflict    = errors.New("application configuration changed")
	ErrApplicationConfigurationPersistence = errors.New("application configuration storage unavailable")
	applicationConfigurationName           = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	applicationCredentialKeyID             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

type ApplicationConfigurationOwner string

const (
	ApplicationConfigurationDeployment  ApplicationConfigurationOwner = "deployment"
	ApplicationConfigurationApplication ApplicationConfigurationOwner = "application"
)

type ApplicationConfigurationOwnership struct {
	Owner           ApplicationConfigurationOwner
	ActivationEpoch int64
}

func (ownership ApplicationConfigurationOwnership) Valid() bool {
	return (ownership.Owner == ApplicationConfigurationDeployment && ownership.ActivationEpoch == 0) ||
		(ownership.Owner == ApplicationConfigurationApplication && ownership.ActivationEpoch > 0)
}

// NonsecretApplicationSettings marks types whose JSON representation is safe to persist.
// It is a compile-time convention, not a check for secrets. Callers must map
// credential-bearing inputs to a separate nonsecret settings type before persistence.
type NonsecretApplicationSettings interface {
	NonsecretApplicationSettings()
}

type EncryptedApplicationCredential struct {
	FormatVersion int16
	KeyID         string
	Nonce         []byte
	Ciphertext    []byte
}

func (envelope EncryptedApplicationCredential) Valid() bool {
	return envelope.FormatVersion == 1 && applicationCredentialKeyID.MatchString(envelope.KeyID) &&
		len(envelope.Nonce) == 12 && len(envelope.Ciphertext) >= 17 && len(envelope.Ciphertext) <= 65552
}

func ValidApplicationConfigurationName(value string) bool {
	return applicationConfigurationName.MatchString(value)
}

type StoredApplicationCredential struct {
	Envelope          EncryptedApplicationCredential
	LogicalVersion    int64
	StorageGeneration uuid.UUID
}

type ApplicationConfigurationSnapshot[Settings NonsecretApplicationSettings] struct {
	GroupID     uuid.UUID
	Revision    int64
	Ownership   ApplicationConfigurationOwnership
	Settings    Settings
	Credentials map[string]StoredApplicationCredential
}

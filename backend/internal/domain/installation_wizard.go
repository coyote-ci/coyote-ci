package domain

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

var ErrInstallationWizardSession = errors.New("installation wizard session is no longer authorized")

type InstallationWizardProgress struct {
	Revision                 int64
	StorageFingerprint       string
	StorageValidationAttempt uuid.UUID
	Draft                    *InstallationProviderDraft
	Verification             *InstallationProviderVerification
}

type InstallationProviderDraft struct {
	ID         uuid.UUID
	Settings   AuthProviderCatalog
	Credential EncryptedApplicationCredential
}

type InstallationProviderVerification struct {
	Session [32]byte
	Attempt *AuthProviderVerificationAttempt
	Claimed bool
	Proof   *InstallationProviderProof
}

type InstallationProviderProof struct {
	Pin       OIDCRegistrationPin
	Issuer    string
	Subject   string
	Endpoints [32]byte
	ExpiresAt time.Time
}

type InstallationCompletionCandidate struct {
	Revision           int64
	DraftID            uuid.UUID
	StorageFingerprint string
	StorageAttempt     uuid.UUID
	Proof              InstallationProviderProof
	Credential         EncryptedApplicationCredential
	Administrator      User
}

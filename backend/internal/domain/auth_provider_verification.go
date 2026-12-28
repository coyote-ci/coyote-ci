package domain

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type AuthProviderAdministrator struct {
	ID                 string
	Generation         int64
	RecoveryGeneration int64
}

type AuthProviderRecoveryTarget struct {
	ID             string
	Generation     int64
	RegistrationID string
	Issuer         string
	Subject        string
}

type AuthProviderVerificationSpec struct {
	Settings           AuthProviderCatalog
	HistoricalRevision int64
	Activate           bool
	RequireAdminMatch  bool
	Callbacks          map[string]string
	RecoveryGeneration int64                       `json:",omitempty"`
	RecoveryTarget     *AuthProviderRecoveryTarget `json:",omitempty"`
	Lifecycle          json.RawMessage             `json:",omitempty"`
}

type AuthProviderVerificationResult struct {
	ExpiresAt  time.Time `json:"expires_at"`
	AdminMatch bool      `json:"admin_match,omitempty"`
	Failed     bool      `json:"failed,omitempty"`
	Endpoints  string    `json:"endpoints,omitempty"`
}

func (result AuthProviderVerificationResult) VerifiedAt(now time.Time) bool {
	return !result.Failed && result.Endpoints != "" && result.ExpiresAt.After(now)
}

type AuthProviderVerification struct {
	ID                uuid.UUID
	Administrator     AuthProviderAdministrator
	ExpectedRevision  int64
	EffectiveRevision [32]byte
	Spec              AuthProviderVerificationSpec
	Replacements      map[string]EncryptedApplicationCredential
	Results           map[string]AuthProviderVerificationResult
	ExpiresAt         time.Time
	ObservedAt        time.Time
}

func (verification AuthProviderVerification) VerifiedAt(now time.Time) bool {
	if !verification.ExpiresAt.After(now) {
		return false
	}
	adminMatched := !verification.Spec.RequireAdminMatch
	for providerID := range verification.Spec.Callbacks {
		result := verification.Results[providerID]
		if !result.VerifiedAt(now) {
			return false
		}
		adminMatched = adminMatched || result.AdminMatch
	}
	if target := verification.Spec.RecoveryTarget; target != nil {
		_, required := verification.Spec.Callbacks[target.RegistrationID]
		return required && verification.Spec.RequireAdminMatch && verification.Results[target.RegistrationID].AdminMatch
	}
	return adminMatched
}

type AuthProviderVerificationAttempt struct {
	Correlation OIDCLoginCorrelation
	Secrets     OIDCLoginSecrets
	Endpoints   [32]byte
	ExpiresAt   time.Time
	Lifecycle   json.RawMessage
}

type AuthProviderVerificationStart struct {
	URL            string
	State          string
	BrowserBinding string
	Attempt        AuthProviderVerificationAttempt
}

type AuthProviderPublicationGuard struct {
	Administrator AuthProviderAdministrator
	Policy        AuthProviderRevisionPolicy
	Revision      [32]byte
	Verification  *AuthProviderVerification
}

type AuthProviderHistoricalRevision struct {
	Revision  int64
	CreatedAt time.Time
	Settings  AuthProviderCatalog
}

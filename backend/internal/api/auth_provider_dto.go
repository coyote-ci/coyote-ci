package api

import (
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type ManagedAuthProvider struct {
	domain.AuthProviderSettings
	CallbackURL string `json:"callback_url,omitempty"`
}

type AuthProviderRecoveryStatus struct {
	Configured bool   `json:"configured"`
	ProviderID string `json:"provider_id,omitempty"`
}

type ManagedAuthProviderCatalog struct {
	Providers      []ManagedAuthProvider      `json:"providers"`
	DefaultID      string                     `json:"default_provider_id,omitempty"`
	Owner          string                     `json:"owner"`
	Mode           string                     `json:"mode"`
	Revision       *int64                     `json:"revision"`
	CanWrite       bool                       `json:"can_write"`
	ActivationOnly bool                       `json:"activation_only"`
	Recovery       AuthProviderRecoveryStatus `json:"recovery"`
}

type ManagedAuthProviderCatalogEnvelope struct {
	Data ManagedAuthProviderCatalog `json:"data"`
}

type ManagedAuthProviderRevision struct {
	Revision  int64                 `json:"revision"`
	CreatedAt time.Time             `json:"created_at"`
	Providers []ManagedAuthProvider `json:"providers"`
}

type ManagedAuthProviderHistoryEnvelope struct {
	Data []ManagedAuthProviderRevision `json:"data"`
}

type AuthProviderCredentialInput struct {
	Action       string  `json:"action" enums:"keep,replace"`
	ClientSecret *string `json:"client_secret,omitempty"`
}

type AuthProviderVerificationInput struct {
	Kind               string                                 `json:"kind" enums:"activate_catalog,upsert_provider,restore_revision,repair_catalog"`
	ExpectedRevision   *int64                                 `json:"expected_revision"`
	Providers          []domain.AuthProviderSettings          `json:"providers,omitempty"`
	Provider           *domain.AuthProviderSettings           `json:"provider,omitempty"`
	HistoricalRevision int64                                  `json:"historical_revision,omitempty"`
	Credentials        map[string]AuthProviderCredentialInput `json:"credentials,omitempty"`
	Target             *AuthProviderRecoveryTargetInput       `json:"target,omitempty"`
}

type AuthProviderRecoveryTargetInput struct {
	UserID         string `json:"user_id"`
	RegistrationID string `json:"registration_id"`
	Issuer         string `json:"issuer"`
	Subject        string `json:"subject"`
}

type AuthProviderVerificationView struct {
	ID                  string            `json:"id"`
	State               string            `json:"state" enums:"pending,failed,verified,expired,stale"`
	ExpectedRevision    int64             `json:"expected_revision"`
	ExpiresAt           time.Time         `json:"expires_at"`
	Providers           map[string]string `json:"providers"`
	AdminMatchRequired  bool              `json:"admin_match_required"`
	AdminMatchSatisfied bool              `json:"admin_match_satisfied"`
	PublicationEligible bool              `json:"publication_eligible"`
}

type AuthProviderVerificationEnvelope struct {
	Data AuthProviderVerificationView `json:"data"`
}

type AuthProviderAuthorization struct {
	URL string `json:"authorization_url"`
}

type AuthProviderAuthorizationEnvelope struct {
	Data AuthProviderAuthorization `json:"data"`
}

type AuthProviderCommand struct {
	Kind             string   `json:"kind" enums:"publish_verified,reorder,retire"`
	ExpectedRevision *int64   `json:"expected_revision"`
	VerificationID   string   `json:"verification_id,omitempty"`
	ProviderIDs      []string `json:"provider_ids,omitempty"`
	ProviderID       string   `json:"provider_id,omitempty"`
}

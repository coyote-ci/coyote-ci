package domain

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

const AuthProviderCatalogKey = "auth_providers"

type AuthProviderAdmission struct {
	Revision               [32]byte
	Issuer, Subject, Email string
	DisplayName            *string
	OIDC                   OIDCAdmission
}

type PreparedApplicationConfiguration[Settings NonsecretApplicationSettings] struct {
	Snapshot           ApplicationConfigurationSnapshot[Settings]
	InitialGroupID     uuid.UUID
	Ownership          ApplicationConfigurationOwnership
	HistoricalRevision int64
	Credentials        map[string]*EncryptedApplicationCredential
	PreparedAt         time.Time
}

type AuthProviderCatalog struct {
	Providers []AuthProviderSettings `json:"providers"`
}

func (AuthProviderCatalog) NonsecretApplicationSettings() {}

type AuthProviderSettings struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	Kind               string   `json:"kind"`
	Issuer             string   `json:"issuer,omitempty"`
	ClientID           string   `json:"client_id"`
	Scopes             []string `json:"scopes,omitempty"`
	GoogleHostedDomain string   `json:"google_hosted_domain,omitempty"`
	DirectoryTenantID  string   `json:"directory_tenant_id,omitempty"`
}

func AuthProviderCredentialSlot(id string) string {
	digest := sha256.Sum256([]byte(id))
	return "oidc_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:]))
}

func (catalog AuthProviderCatalog) CredentialSlots() (map[string]bool, error) {
	if len(catalog.Providers) == 0 {
		return nil, ErrApplicationConfigurationInvalid
	}
	slots := make(map[string]bool, len(catalog.Providers))
	for _, provider := range catalog.Providers {
		slot := AuthProviderCredentialSlot(provider.ID)
		if !ValidOIDCRegistrationID(provider.ID) || slots[slot] {
			return nil, ErrApplicationConfigurationInvalid
		}
		slots[slot] = true
	}
	return slots, nil
}

type AuthProviderRevisionPolicy struct {
	Application bool
	Epoch       int64
	Generation  string
	Cutover     bool
}

func (policy AuthProviderRevisionPolicy) Token(group uuid.UUID, revision int64, ownership ApplicationConfigurationOwnership) ([32]byte, error) {
	source, generation := "recovery", policy.Generation
	if policy.Cutover && !policy.Application {
		if ownership.ActivationEpoch > policy.Epoch {
			return [32]byte{}, ErrApplicationConfigurationInvalid
		}
		source = "local-recovery"
	} else if policy.Application {
		source = "deployment"
		if ownership.ActivationEpoch > policy.Epoch {
			return [32]byte{}, ErrApplicationConfigurationInvalid
		}
		if ownership.Owner == ApplicationConfigurationApplication && ownership.ActivationEpoch == policy.Epoch {
			source, generation = "application", ""
		}
		if policy.Cutover {
			source = "cutover-" + source
		}
	} else {
		group, revision, ownership = uuid.Nil, 0, ApplicationConfigurationOwnership{}
	}
	encoded, _ := json.Marshal(struct {
		Source, Generation string
		Group              uuid.UUID
		Revision, Epoch    int64
		Ownership          ApplicationConfigurationOwnership
	}{source, generation, group, revision, policy.Epoch, ownership})
	return sha256.Sum256(encoded), nil
}

func (policy AuthProviderRevisionPolicy) RecoveryToken(group uuid.UUID, revision int64, ownership ApplicationConfigurationOwnership, credentials map[string]StoredApplicationCredential) ([32]byte, error) {
	base, err := policy.Token(group, revision, ownership)
	if err != nil {
		return [32]byte{}, err
	}
	type slotRevision struct {
		Version    int64
		Generation uuid.UUID
	}
	slots := make(map[string]slotRevision, len(credentials))
	for slot, credential := range credentials {
		slots[slot] = slotRevision{credential.LogicalVersion, credential.StorageGeneration}
	}
	encoded, _ := json.Marshal(slots)
	return sha256.Sum256(append(base[:], encoded...)), nil
}

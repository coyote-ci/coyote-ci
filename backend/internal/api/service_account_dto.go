package api

import "time"

type IssueServiceAccountCredentialRequest struct {
	Name      string     `json:"name" validate:"required" maxLength:"120"`
	Scopes    []string   `json:"scopes" validate:"required" minItems:"1" maxItems:"2" enums:"build:read,artifact:read"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type ServiceAccountCredentialResponse struct {
	ID                  string     `json:"id"`
	ServiceAccountID    string     `json:"service_account_id"`
	Name                string     `json:"name"`
	DisplayPrefix       string     `json:"display_prefix"`
	Scopes              []string   `json:"scopes"`
	IssuedByPrincipalID string     `json:"issued_by_principal_id"`
	CreatedAt           time.Time  `json:"created_at"`
	ExpiresAt           time.Time  `json:"expires_at"`
	LastUsedAt          *time.Time `json:"last_used_at" extensions:"x-nullable"`
	RevokedAt           *time.Time `json:"revoked_at" extensions:"x-nullable"`
}

type IssuedServiceAccountCredentialResponse struct {
	Credential ServiceAccountCredentialResponse `json:"credential"`
	Secret     string                           `json:"secret"`
}

type IssuedServiceAccountCredentialEnvelope struct {
	Data IssuedServiceAccountCredentialResponse `json:"data"`
}

type ServiceAccountCredentialListResponse struct {
	Credentials []ServiceAccountCredentialResponse `json:"credentials"`
}

type ServiceAccountCredentialListEnvelope struct {
	Data ServiceAccountCredentialListResponse `json:"data"`
}

type CreateServiceAccountRequest struct {
	Slug        string  `json:"slug" validate:"required" maxLength:"63"`
	DisplayName string  `json:"display_name" validate:"required" maxLength:"120"`
	Description *string `json:"description,omitempty" maxLength:"1000"`
}

type UpdateServiceAccountRequest struct {
	DisplayName StringPatch `json:"display_name,omitempty" swaggertype:"string" maxLength:"120"`
	Description StringPatch `json:"description,omitempty" swaggertype:"string" maxLength:"1000" extensions:"x-nullable"`
}

type GrantServiceAccountProjectRequest struct {
	Role string `json:"role" validate:"required" enums:"viewer"`
}

type ServiceAccountResponse struct {
	ID                   string  `json:"id"`
	Slug                 string  `json:"slug"`
	DisplayName          string  `json:"display_name"`
	Description          *string `json:"description" extensions:"x-nullable"`
	Status               string  `json:"status" enums:"active,inactive"`
	CreatedByPrincipalID string  `json:"created_by_principal_id"`
	CreatedAt            string  `json:"created_at"`
	UpdatedAt            string  `json:"updated_at"`
}

type ServiceAccountGrantResponse struct {
	ProjectID string `json:"project_id"`
	Role      string `json:"role" enums:"viewer"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type ServiceAccountDetailResponse struct {
	ServiceAccountResponse
	ProjectGrants []ServiceAccountGrantResponse `json:"project_grants"`
}

type ServiceAccountEnvelope struct {
	Data ServiceAccountResponse `json:"data"`
}

type ServiceAccountDetailEnvelope struct {
	Data ServiceAccountDetailResponse `json:"data"`
}

type ServiceAccountListEnvelope struct {
	Data ServiceAccountListResponse `json:"data"`
}

type ServiceAccountListResponse struct {
	ServiceAccounts []ServiceAccountResponse `json:"service_accounts"`
}

type ServiceAccountGrantEnvelope struct {
	Data ServiceAccountGrantResponse `json:"data"`
}

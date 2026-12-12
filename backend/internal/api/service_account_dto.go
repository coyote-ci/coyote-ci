package api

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

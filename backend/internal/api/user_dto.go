package api

type CreateUserRequest struct {
	Email       string  `json:"email"`
	DisplayName *string `json:"display_name,omitempty"`
	GlobalRole  string  `json:"global_role,omitempty"`
}

type OIDCFirstBindingApproval struct {
	RegistrationID string `json:"registration_id" binding:"required"`
	Tenant         string `json:"tenant" binding:"required"`
	Method         string `json:"method" binding:"required" enums:"verified_email,exact_subject"`
	Issuer         string `json:"issuer,omitempty"`
	Subject        string `json:"subject,omitempty"`
}

type OIDCFirstBindingApprovalResponse struct {
	Approval *OIDCFirstBindingApproval `json:"approval" extensions:"x-nullable"`
}

type OIDCFirstBindingApprovalEnvelope struct {
	Data OIDCFirstBindingApprovalResponse `json:"data"`
}

type UpdateUserRequest struct {
	DisplayName StringPatch `json:"display_name,omitempty" swaggertype:"primitive,string" extensions:"x-nullable"`
	GlobalRole  *string     `json:"global_role,omitempty"`
}

type UserResponse struct {
	ID          string  `json:"id"`
	Email       string  `json:"email"`
	DisplayName *string `json:"display_name,omitempty"`
	GlobalRole  string  `json:"global_role"`
	Status      string  `json:"status,omitempty" enums:"active,inactive"`
	CreatedAt   string  `json:"created_at,omitempty"`
	UpdatedAt   string  `json:"updated_at,omitempty"`
}

type UserListResponse struct {
	Users []UserResponse `json:"users"`
}

type MeResponse struct {
	AuthMode      string       `json:"auth_mode"`
	AuthMethod    string       `json:"auth_method,omitempty" enums:"header,oidc,api_token,local_recovery"`
	EmailVerified *bool        `json:"email_verified" extensions:"x-nullable"`
	User          UserResponse `json:"user"`
}

type CreateAPITokenRequest struct {
	Name      string   `json:"name"`
	ExpiresAt *string  `json:"expires_at,omitempty"`
	Scopes    []string `json:"scopes" binding:"required,min=1" enums:"project:read,build:read,build:logs,build:run,build:cancel,artifact:read,version:assign,channel:promote"`
}

type APITokenResponse struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Scopes      []string `json:"scopes"`
	TokenPrefix string   `json:"token_prefix"`
	ExpiresAt   string   `json:"expires_at,omitempty"`
	LastUsedAt  string   `json:"last_used_at,omitempty"`
	CreatedAt   string   `json:"created_at"`
	RevokedAt   string   `json:"revoked_at,omitempty"`
}

type APITokenListResponse struct {
	Tokens []APITokenResponse `json:"tokens"`
}

type CreatedAPITokenResponse struct {
	APITokenResponse
	Token string `json:"token"`
}

type AuthConfigResponse struct {
	AuthMode  string         `json:"auth_mode"`
	LoginURL  *string        `json:"login_url"`
	Providers []AuthProvider `json:"providers,omitempty"`
}

type AuthProvider struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	LoginURL string `json:"login_url"`
}

type OIDCOnboardingRegistration struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind" enums:"oidc,github"`
	Label           string   `json:"label"`
	Issuer          string   `json:"issuer"`
	Tenant          string   `json:"tenant"`
	ApprovalMethods []string `json:"approval_methods"`
}

type OIDCOnboardingRegistrationsEnvelope struct {
	Data []OIDCOnboardingRegistration `json:"data"`
}

type UserEnvelope struct {
	Data UserResponse `json:"data"`
}

type UserListEnvelope struct {
	Data UserListResponse `json:"data"`
}

type MeEnvelope struct {
	Data MeResponse `json:"data"`
}

type APITokenEnvelope struct {
	Data CreatedAPITokenResponse `json:"data"`
}

type APITokenListEnvelope struct {
	Data APITokenListResponse `json:"data"`
}

type AuthConfigEnvelope struct {
	Data AuthConfigResponse `json:"data"`
}

type UpsertProjectMembershipRequest struct {
	Role string `json:"role"`
}

type ProjectMembershipResponse struct {
	ProjectID   string  `json:"project_id"`
	UserID      string  `json:"user_id"`
	Email       string  `json:"email,omitempty"`
	DisplayName *string `json:"display_name,omitempty"`
	Status      string  `json:"status,omitempty" enums:"active,inactive"`
	Role        string  `json:"role"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
}

type ProjectMembershipListResponse struct {
	Members []ProjectMembershipResponse `json:"members"`
}

type ProjectMembershipEnvelope struct {
	Data ProjectMembershipResponse `json:"data"`
}

type ProjectMembershipListEnvelope struct {
	Data ProjectMembershipListResponse `json:"data"`
}

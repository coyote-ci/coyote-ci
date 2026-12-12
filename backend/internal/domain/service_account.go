package domain

import "time"

const PrincipalKindServiceAccount PrincipalKind = "service_account"

type ServiceAccount struct {
	ID                   string
	Slug                 string
	DisplayName          string
	Description          *string
	Status               PrincipalStatus
	CreatedByPrincipalID string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type ServiceAccountPatch struct {
	DisplayName    *string
	DescriptionSet bool
	Description    *string
}

package domain

import (
	"fmt"
	"time"
)

type AuditActor struct {
	PrincipalID string
	RequestID   string
}

type AuditOperation string

const (
	AuditServiceAccountCreate     AuditOperation = "service_account.create"
	AuditServiceAccountUpdate     AuditOperation = "service_account.update"
	AuditServiceAccountGrant      AuditOperation = "service_account.grant"
	AuditServiceAccountRemove     AuditOperation = "service_account.remove_grant"
	AuditServiceAccountDisable    AuditOperation = "service_account.disable"
	AuditServiceAccountReactivate AuditOperation = "service_account.reactivate"
)

type AuditEvent struct {
	Actor             AuditActor
	TargetPrincipalID string
	Operation         AuditOperation
	Outcome           string
	OccurredAt        time.Time
	ProjectID         *string
	CredentialID      *string
	Metadata          AuditMetadata
}

type AuditMetadata interface {
	isAuditMetadata()
}

type ServiceAccountUpdateAuditMetadata struct {
	DisplayNameChanged bool `json:"display_name_changed,omitempty"`
	DescriptionChanged bool `json:"description_changed,omitempty"`
}

func (ServiceAccountUpdateAuditMetadata) isAuditMetadata() {}

func (event AuditEvent) ValidateMetadata() error {
	switch event.Metadata.(type) {
	case nil:
		return nil
	case ServiceAccountUpdateAuditMetadata:
		if event.Operation == AuditServiceAccountUpdate {
			return nil
		}
	}
	return fmt.Errorf("audit metadata does not match operation %q", event.Operation)
}

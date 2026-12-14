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
	AuditServiceAccountCreate           AuditOperation = "service_account.create"
	AuditServiceAccountUpdate           AuditOperation = "service_account.update"
	AuditServiceAccountGrant            AuditOperation = "service_account.grant"
	AuditServiceAccountRemove           AuditOperation = "service_account.remove_grant"
	AuditServiceAccountDisable          AuditOperation = "service_account.disable"
	AuditServiceAccountReactivate       AuditOperation = "service_account.reactivate"
	AuditServiceAccountCredentialIssue  AuditOperation = "service_account.credential.issue"
	AuditServiceAccountCredentialRevoke AuditOperation = "service_account.credential.revoke"
	AuditHumanUserPromote               AuditOperation = "human_user.promote"
	AuditHumanUserDemote                AuditOperation = "human_user.demote"
	AuditHumanUserDeleteAdmin           AuditOperation = "human_user.delete_admin"
	AuditHumanUserDisable               AuditOperation = "human_user.disable"
	AuditHumanUserReactivate            AuditOperation = "human_user.reactivate"
	AuditHumanUserProvision             AuditOperation = "human_user.provision"
	AuditHumanUserProfileUpdate         AuditOperation = "human_user.profile_update"
	AuditHumanPATIssue                  AuditOperation = "human_pat.issue"
	AuditHumanPATRevoke                 AuditOperation = "human_pat.revoke"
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

type ServiceAccountCredentialIssueAuditMetadata struct {
	Scopes    []APITokenScope `json:"scopes"`
	ExpiresAt time.Time       `json:"expires_at"`
}

type ServiceAccountCredentialRevokeAuditMetadata struct{}

type HumanPATIssueAuditMetadata struct {
	Scopes    []APITokenScope `json:"scopes"`
	ExpiresAt *time.Time      `json:"expires_at,omitempty"`
}

func (HumanPATIssueAuditMetadata) isAuditMetadata() {}

type ServiceAccountDisableAuditMetadata struct {
	RevokedCredentialCount int64 `json:"revoked_credential_count"`
}

type HumanUserDisableAuditMetadata struct {
	RevokedCredentialCount int64 `json:"revoked_credential_count"`
}

func (HumanUserDisableAuditMetadata) isAuditMetadata() {}

func (ServiceAccountCredentialIssueAuditMetadata) isAuditMetadata()  {}
func (ServiceAccountCredentialRevokeAuditMetadata) isAuditMetadata() {}
func (ServiceAccountDisableAuditMetadata) isAuditMetadata()          {}

func (event AuditEvent) ValidateMetadata() error {
	switch metadata := event.Metadata.(type) {
	case nil:
		if event.Operation == AuditHumanPATRevoke && event.CredentialID != nil && event.Actor.PrincipalID == event.TargetPrincipalID {
			return nil
		}
		if event.Operation == AuditHumanPATRevoke || event.Operation == AuditHumanPATIssue || event.Operation == AuditHumanUserDisable {
			break
		}
		if event.Operation != AuditServiceAccountCredentialIssue && event.Operation != AuditServiceAccountCredentialRevoke {
			return nil
		}
	case HumanPATIssueAuditMetadata:
		if event.Operation == AuditHumanPATIssue && event.CredentialID != nil && event.Actor.PrincipalID == event.TargetPrincipalID &&
			len(metadata.Scopes) > 0 && len(metadata.Scopes) <= len(apiTokenScopeOrder) && (metadata.ExpiresAt == nil || metadata.ExpiresAt.After(event.OccurredAt)) {
			for index, scope := range metadata.Scopes {
				if !IsAPITokenScope(scope) || (index > 0 && metadata.Scopes[index-1] >= scope) {
					return fmt.Errorf("invalid audit PAT scopes")
				}
			}
			return nil
		}
	case ServiceAccountCredentialIssueAuditMetadata:
		if event.Operation == AuditServiceAccountCredentialIssue && event.CredentialID != nil &&
			ValidServiceAccountCredentialScopes(metadata.Scopes) && metadata.ExpiresAt.After(event.OccurredAt) {
			return nil
		}
	case ServiceAccountCredentialRevokeAuditMetadata:
		if event.Operation == AuditServiceAccountCredentialRevoke && event.CredentialID != nil {
			return nil
		}
	case ServiceAccountDisableAuditMetadata:
		if event.Operation == AuditServiceAccountDisable && metadata.RevokedCredentialCount >= 0 {
			return nil
		}
	case HumanUserDisableAuditMetadata:
		if event.Operation == AuditHumanUserDisable && metadata.RevokedCredentialCount >= 0 {
			return nil
		}
	case ServiceAccountUpdateAuditMetadata:
		if event.Operation == AuditServiceAccountUpdate {
			return nil
		}
	}
	return fmt.Errorf("audit metadata does not match operation %q", event.Operation)
}

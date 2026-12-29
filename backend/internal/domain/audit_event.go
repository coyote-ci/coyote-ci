package domain

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type AuditActorKind string
type AuditOrigin string
type AuditAudience string
type AuditTargetKind string

var ErrInvalidAuditEvent = errors.New("invalid audit event")

const (
	AuditActorHuman   AuditActorKind = "human"
	AuditActorMachine AuditActorKind = "service_account"

	AuditOriginLegacy        AuditOrigin = "legacy"
	AuditOriginOIDC          AuditOrigin = "oidc"
	AuditOriginLocalRecovery AuditOrigin = "local_recovery"
	AuditOriginTrustedHeader AuditOrigin = "trusted_header"
	AuditOriginHumanPAT      AuditOrigin = "human_pat"
	AuditOriginMachine       AuditOrigin = "machine_credential"
	AuditOriginBootstrap     AuditOrigin = "bootstrap"
	AuditOriginAuthDisabled  AuditOrigin = "auth_disabled"
	AuditOriginSystem        AuditOrigin = "system"

	AuditAudienceSystem  AuditAudience = "system"
	AuditAudienceProject AuditAudience = "project"

	AuditTargetPrincipal                 AuditTargetKind = "principal"
	AuditTargetOIDCRegistration          AuditTargetKind = "oidc_registration"
	AuditTargetCredential                AuditTargetKind = "credential"
	AuditTargetMembership                AuditTargetKind = "project_membership"
	AuditTargetProject                   AuditTargetKind = "project"
	AuditTargetSourceCredential          AuditTargetKind = "source_credential"
	AuditTargetSCMApp                    AuditTargetKind = "scm_app_registration"
	AuditTargetSCMConnection             AuditTargetKind = "scm_connection"
	AuditTargetSCMProjectConnectionGrant AuditTargetKind = "scm_project_connection_grant"
	AuditTargetSCMRepository             AuditTargetKind = "scm_repository"
	AuditTargetNotificationSubscription  AuditTargetKind = "notification_subscription"
	AuditTargetNotificationTarget        AuditTargetKind = "notification_target"
	AuditTargetNotificationDefaults      AuditTargetKind = "notification_defaults"
	AuditTargetSlackWorkspace            AuditTargetKind = "slack_workspace_integration"
	AuditTargetBuild                     AuditTargetKind = "build"
	AuditTargetExecutionJob              AuditTargetKind = "execution_job"
	AuditTargetArtifact                  AuditTargetKind = "artifact"
	AuditTargetManagedImageVersion       AuditTargetKind = "managed_image_version"
	AuditTargetApplicationRelease        AuditTargetKind = "application_release"
	AuditTargetJob                       AuditTargetKind = "job"
	AuditTargetDirectoryMapping          AuditTargetKind = "directory_mapping"
	AuditTargetDirectoryEvidence         AuditTargetKind = "directory_evidence"
)

type AuditActor struct {
	PrincipalID  string
	Kind         AuditActorKind
	Origin       AuditOrigin
	CredentialID string
	RequestID    string
}

type auditRequestIDKey struct{}
type auditActorKey struct{}

func WithAuditActor(ctx context.Context, actor AuditActor) context.Context {
	return context.WithValue(ctx, auditActorKey{}, actor)
}

func AuditActorFromContext(ctx context.Context) (AuditActor, bool) {
	actor, found := ctx.Value(auditActorKey{}).(AuditActor)
	return actor, found
}

func WithAuditRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, auditRequestIDKey{}, requestID)
}

func AuditRequestID(ctx context.Context) string {
	if requestID, ok := ctx.Value(auditRequestIDKey{}).(string); ok && validAuditID(requestID) {
		return requestID
	}
	return uuid.NewString()
}

func HumanAuditActor(principalID string, origin AuditOrigin, requestID string) AuditActor {
	return AuditActor{PrincipalID: principalID, Kind: AuditActorHuman, Origin: origin, RequestID: requestID}
}

type AuditTarget struct {
	Kind        AuditTargetKind
	ID          string
	PrincipalID string
}

func PrincipalAuditTarget(id string) AuditTarget {
	return AuditTarget{Kind: AuditTargetPrincipal, ID: id, PrincipalID: id}
}

func CredentialAuditTarget(principalID, credentialID string) AuditTarget {
	return AuditTarget{Kind: AuditTargetCredential, ID: credentialID, PrincipalID: principalID}
}

func MembershipAuditTarget(principalID string) AuditTarget {
	return AuditTarget{Kind: AuditTargetMembership, ID: principalID, PrincipalID: principalID}
}

type AuditOperation string

const AuditInstallationComplete AuditOperation = "installation.complete"

const AuditTargetApplicationConfiguration = "application_configuration"

const (
	AuditTargetInstallation         AuditTargetKind = "installation"
	InstallationAuditID                             = "00000000-0000-0000-0000-000000000001"
	AuditInstallationCommission     AuditOperation  = "installation.commission"
	AuditInstallationAdopt          AuditOperation  = "installation.adopt"
	AuditInstallationAcceptRecovery AuditOperation  = "installation.accept_recovery"
	AuditInstallationArm            AuditOperation  = "installation.arm"
	AuditInstallationSetupIssue     AuditOperation  = "installation.setup_code_issue"
	AuditInstallationSetupReplace   AuditOperation  = "installation.setup_code_replace"
	AuditInstallationSetupRedeem    AuditOperation  = "installation.setup_code_redeem"
)

const (
	AuditApplicationConfigurationActivate            = "application_configuration.activate"
	AuditApplicationConfigurationUpdate              = "application_configuration.update"
	AuditApplicationConfigurationRestore             = "application_configuration.restore"
	AuditApplicationConfigurationCredentialReplace   = "application_configuration.credential_replace"
	AuditApplicationConfigurationCredentialClear     = "application_configuration.credential_clear"
	AuditApplicationConfigurationCredentialReencrypt = "application_configuration.credential_reencrypt"
)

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
	AuditHumanOIDCBind                  AuditOperation = "human_user.oidc_bind"
	AuditOIDCRegistrationPin            AuditOperation = "oidc_registration.pin"
	AuditHumanRecoveryDesignate         AuditOperation = "human_user.recovery_designate"
	AuditLocalRecoveryInitialize        AuditOperation = "local_auth_recovery.initialize"
	AuditLocalRecoveryApplyGeneration   AuditOperation = "local_auth_recovery.apply_generation"
	AuditLocalRecoveryLogin             AuditOperation = "local_auth_recovery.login"
	AuditHumanOIDCApprove               AuditOperation = "human_user.oidc_approve"
	AuditHumanOIDCRevoke                AuditOperation = "human_user.oidc_revoke"
	AuditProjectMembershipGrant         AuditOperation = "project_membership.grant"
	AuditProjectMembershipChangeRole    AuditOperation = "project_membership.change_role"
	AuditProjectMembershipRemove        AuditOperation = "project_membership.remove"
	AuditProjectCreate                  AuditOperation = "project.create"
	AuditProjectUpdate                  AuditOperation = "project.update"
	AuditProjectDelete                  AuditOperation = "project.delete"
	AuditSourceCredentialCreate         AuditOperation = "source_credential.create"
	AuditSourceCredentialUpdate         AuditOperation = "source_credential.update"
	AuditSourceCredentialDelete         AuditOperation = "source_credential.delete"
	AuditSCMAppCreate                   AuditOperation = "scm_app_registration.create"
	AuditSCMConnectionCreate            AuditOperation = "scm_connection.create"
	AuditSCMConnectionChange            AuditOperation = "scm_connection.update"
	AuditSCMProjectConnectionGrant      AuditOperation = "scm_project_connection_grant.grant"
	AuditSCMProjectConnectionRevoke     AuditOperation = "scm_project_connection_grant.revoke"
	AuditSCMRepositoryCreate            AuditOperation = "scm_repository.create"
	AuditSCMRepositoryRefresh           AuditOperation = "scm_repository.refresh"
	AuditNotificationSubscriptionCreate AuditOperation = "notification_subscription.create"
	AuditNotificationSubscriptionUpdate AuditOperation = "notification_subscription.update"
	AuditNotificationSubscriptionDelete AuditOperation = "notification_subscription.delete"
	AuditNotificationTargetCreate       AuditOperation = "notification_target.create"
	AuditNotificationTargetUpdate       AuditOperation = "notification_target.update"
	AuditNotificationTargetDelete       AuditOperation = "notification_target.delete"
	AuditNotificationDefaultsUpdate     AuditOperation = "notification_defaults.update"
	AuditSlackWorkspaceConnect          AuditOperation = "slack_workspace_integration.connect"
	AuditSlackWorkspaceUpdate           AuditOperation = "slack_workspace_integration.update"
	AuditSlackWorkspaceDisconnect       AuditOperation = "slack_workspace_integration.disconnect"
	AuditBuildCancel                    AuditOperation = "build.cancel"
	AuditBuildReplay                    AuditOperation = "build.replay"
	AuditExecutionJobRetry              AuditOperation = "execution_job.retry"
	AuditArtifactAssignVersion          AuditOperation = "artifact.assign_version"
	AuditArtifactPromoteChannel         AuditOperation = "artifact.promote_channel"
	AuditManagedImageAssignVersion      AuditOperation = "managed_image_version.assign_version"
	AuditApplicationReleasePromote      AuditOperation = "application_release.promote_stable"
	AuditJobCreate                      AuditOperation = "job.create"
	AuditJobUpdate                      AuditOperation = "job.update"
	AuditJobDelete                      AuditOperation = "job.delete"
	AuditDirectoryMappingCreate         AuditOperation = "directory_mapping.create"
	AuditDirectoryMappingUpdate         AuditOperation = "directory_mapping.update"
	AuditDirectoryMappingDelete         AuditOperation = "directory_mapping.delete"
	AuditDirectoryEvidenceConfirm       AuditOperation = "directory_evidence.confirm"
	AuditDirectoryEvidenceRemove        AuditOperation = "directory_evidence.remove"
	AuditDirectoryEvidenceExpire        AuditOperation = "directory_evidence.expire"
)

type AuditEvent struct {
	Actor      AuditActor
	Target     AuditTarget
	Operation  AuditOperation
	Outcome    string
	Audience   AuditAudience
	OccurredAt time.Time
	ProjectID  string
	Metadata   AuditMetadata
}

func NewAuditEvent(actor AuditActor, target AuditTarget, operation AuditOperation, now time.Time) AuditEvent {
	return AuditEvent{Actor: actor, Target: target, Operation: operation, Outcome: "success", Audience: AuditAudienceSystem, OccurredAt: now.UTC()}
}

func (actor AuditActor) valid() bool {
	if !validAuditID(actor.RequestID) {
		return false
	}
	switch actor.Origin {
	case AuditOriginOIDC, AuditOriginTrustedHeader, AuditOriginLocalRecovery:
		return actor.Kind == AuditActorHuman && validAuditID(actor.PrincipalID) && actor.CredentialID == ""
	case AuditOriginHumanPAT:
		return actor.Kind == AuditActorHuman && validAuditID(actor.PrincipalID) && validAuditID(actor.CredentialID)
	case AuditOriginMachine:
		return actor.Kind == AuditActorMachine && validAuditID(actor.PrincipalID) && validAuditID(actor.CredentialID)
	case AuditOriginBootstrap, AuditOriginAuthDisabled, AuditOriginSystem:
		return actor.Kind == "" && actor.PrincipalID == "" && actor.CredentialID == ""
	}
	return false
}

func validAuditID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed != uuid.Nil && parsed.String() == id
}

func (event AuditEvent) Validate() error {
	if !event.Actor.valid() || !validAuditID(event.Target.ID) || event.OccurredAt.IsZero() {
		return fmt.Errorf("%w: invalid attribution", ErrInvalidAuditEvent)
	}
	var target AuditTargetKind
	var project, projectAudience bool
	switch event.Operation {
	case AuditServiceAccountCreate, AuditServiceAccountUpdate, AuditServiceAccountDisable, AuditServiceAccountReactivate,
		AuditHumanUserPromote, AuditHumanUserDemote, AuditHumanUserDeleteAdmin, AuditHumanUserDisable, AuditHumanUserReactivate,
		AuditHumanUserProvision, AuditHumanUserProfileUpdate, AuditHumanOIDCBind:
		target = AuditTargetPrincipal
	case AuditHumanOIDCApprove, AuditHumanOIDCRevoke:
		target = AuditTargetPrincipal
		if event.Actor.Origin != AuditOriginOIDC && event.Actor.Origin != AuditOriginLocalRecovery &&
			(event.Operation != AuditHumanOIDCApprove || event.Actor.Origin != AuditOriginBootstrap) {
			return ErrInvalidAuditEvent
		}
	case AuditOIDCRegistrationPin:
		target = AuditTargetOIDCRegistration
		if event.Actor.Origin != AuditOriginSystem {
			return ErrInvalidAuditEvent
		}
	case AuditHumanRecoveryDesignate, AuditLocalRecoveryInitialize, AuditLocalRecoveryApplyGeneration:
		target = AuditTargetPrincipal
		if event.Actor.Origin != AuditOriginSystem || event.Metadata != nil {
			return ErrInvalidAuditEvent
		}
	case AuditLocalRecoveryLogin:
		target = AuditTargetPrincipal
		if event.Actor.Origin != AuditOriginLocalRecovery || event.Target.ID != event.Actor.PrincipalID || event.Metadata != nil {
			return ErrInvalidAuditEvent
		}
	case AuditServiceAccountCredentialIssue, AuditServiceAccountCredentialRevoke, AuditHumanPATIssue, AuditHumanPATRevoke:
		target = AuditTargetCredential
	case AuditServiceAccountGrant, AuditServiceAccountRemove, AuditProjectMembershipGrant, AuditProjectMembershipChangeRole, AuditProjectMembershipRemove:
		target, project, projectAudience = AuditTargetMembership, true, true
	case AuditProjectCreate, AuditProjectUpdate, AuditProjectDelete:
		target, project, projectAudience = AuditTargetProject, true, event.Operation != AuditProjectDelete
	case AuditSourceCredentialCreate, AuditSourceCredentialUpdate, AuditSourceCredentialDelete:
		target = AuditTargetSourceCredential
	case AuditSCMAppCreate:
		target = AuditTargetSCMApp
	case AuditSCMConnectionCreate, AuditSCMConnectionChange:
		target = AuditTargetSCMConnection
	case AuditSCMProjectConnectionGrant, AuditSCMProjectConnectionRevoke:
		target, project = AuditTargetSCMProjectConnectionGrant, true
		if event.Actor.Origin == AuditOriginLegacy || event.Metadata != nil {
			return ErrInvalidAuditEvent
		}
	case AuditSCMRepositoryCreate, AuditSCMRepositoryRefresh:
		target = AuditTargetSCMRepository
	case AuditNotificationSubscriptionCreate, AuditNotificationSubscriptionUpdate, AuditNotificationSubscriptionDelete:
		target, project, projectAudience = AuditTargetNotificationSubscription, true, true
	case AuditNotificationTargetCreate, AuditNotificationTargetUpdate, AuditNotificationTargetDelete:
		target = AuditTargetNotificationTarget
	case AuditNotificationDefaultsUpdate:
		target = AuditTargetNotificationDefaults
	case AuditSlackWorkspaceConnect, AuditSlackWorkspaceUpdate, AuditSlackWorkspaceDisconnect:
		target = AuditTargetSlackWorkspace
	case AuditBuildCancel, AuditBuildReplay:
		target, project, projectAudience = AuditTargetBuild, true, true
	case AuditExecutionJobRetry:
		target, project, projectAudience = AuditTargetExecutionJob, true, true
	case AuditArtifactAssignVersion, AuditArtifactPromoteChannel:
		target, project, projectAudience = AuditTargetArtifact, true, true
	case AuditManagedImageAssignVersion:
		target, project, projectAudience = AuditTargetManagedImageVersion, true, true
	case AuditApplicationReleasePromote:
		target, project, projectAudience = AuditTargetApplicationRelease, true, true
	case AuditApplicationConfigurationActivate, AuditApplicationConfigurationUpdate, AuditApplicationConfigurationRestore,
		AuditApplicationConfigurationCredentialReplace, AuditApplicationConfigurationCredentialClear, AuditApplicationConfigurationCredentialReencrypt:
		target = AuditTargetApplicationConfiguration
		if event.Outcome != "success" {
			return ErrInvalidAuditEvent
		}
	case AuditInstallationCommission, AuditInstallationAdopt, AuditInstallationAcceptRecovery, AuditInstallationArm,
		AuditInstallationSetupIssue, AuditInstallationSetupReplace, AuditInstallationSetupRedeem, AuditInstallationComplete:
		target = AuditTargetInstallation
		if event.Outcome != "success" || event.Actor.Origin != AuditOriginSystem {
			return ErrInvalidAuditEvent
		}
	case AuditJobCreate, AuditJobUpdate, AuditJobDelete:
		target, project, projectAudience = AuditTargetJob, true, true
	case AuditDirectoryMappingCreate, AuditDirectoryMappingUpdate, AuditDirectoryMappingDelete:
		target, project = AuditTargetDirectoryMapping, true
	case AuditDirectoryEvidenceConfirm, AuditDirectoryEvidenceRemove, AuditDirectoryEvidenceExpire:
		target, project = AuditTargetDirectoryEvidence, true
		if event.Actor.Origin != AuditOriginSystem {
			return ErrInvalidAuditEvent
		}
	default:
		return fmt.Errorf("%w: unknown operation", ErrInvalidAuditEvent)
	}
	if event.Target.Kind != target || !event.validTarget() ||
		(project && !validAuditID(event.ProjectID)) || (!project && event.ProjectID != "") ||
		(projectAudience && event.Audience != AuditAudienceProject) || (!projectAudience && event.Audience != AuditAudienceSystem) {
		return fmt.Errorf("%w: invalid target or audience", ErrInvalidAuditEvent)
	}
	if event.Outcome == "denied" {
		if _, ok := event.Metadata.(AuditDenialMetadata); !ok {
			return fmt.Errorf("%w: missing denial reason", ErrInvalidAuditEvent)
		}
	} else if event.Outcome != "success" {
		return fmt.Errorf("%w: invalid outcome", ErrInvalidAuditEvent)
	}
	if err := event.ValidateMetadata(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAuditEvent, err)
	}
	return nil
}

func (event AuditEvent) validTarget() bool {
	switch event.Target.Kind {
	case AuditTargetInstallation:
		return event.Target.ID == InstallationAuditID && event.Target.PrincipalID == ""
	case AuditTargetPrincipal, AuditTargetMembership:
		return event.Target.ID == event.Target.PrincipalID
	case AuditTargetCredential, AuditTargetDirectoryEvidence:
		return validAuditID(event.Target.PrincipalID)
	case AuditTargetProject:
		return event.Target.PrincipalID == "" && event.Target.ID == event.ProjectID
	case AuditTargetOIDCRegistration, AuditTargetDirectoryMapping, AuditTargetSourceCredential, AuditTargetSCMApp, AuditTargetSCMConnection, AuditTargetSCMRepository, AuditTargetSCMProjectConnectionGrant,
		AuditTargetNotificationSubscription, AuditTargetNotificationTarget, AuditTargetNotificationDefaults, AuditTargetSlackWorkspace,
		AuditTargetBuild, AuditTargetExecutionJob, AuditTargetArtifact, AuditTargetManagedImageVersion, AuditTargetApplicationRelease, AuditTargetJob,
		AuditTargetApplicationConfiguration:
		return event.Target.PrincipalID == ""
	}
	return false
}

type AuditMetadata interface {
	isAuditMetadata()
}

type ApplicationConfigurationAuditMetadata struct {
	Revision int64 `json:"revision"`
}

func (ApplicationConfigurationAuditMetadata) isAuditMetadata() {}

type InstallationAuditMetadata struct {
	Epoch          int64  `json:"epoch"`
	Intent         string `json:"intent"`
	PreviousEpoch  int64  `json:"previous_epoch,omitempty"`
	PreviousIntent string `json:"previous_intent,omitempty"`
}

func (InstallationAuditMetadata) isAuditMetadata() {}

type OIDCAdmissionAuditMetadata struct {
	RegistrationID string             `json:"registration_id"`
	Method         OIDCApprovalMethod `json:"method,omitempty"`
}

func (OIDCAdmissionAuditMetadata) isAuditMetadata() {}

type AuditDenialReason string

const (
	AuditDenialLastAdministrator AuditDenialReason = "last_active_administrator"
	AuditDenialOIDCConflict      AuditDenialReason = "oidc_binding_conflict"
)

type AuditDenialMetadata struct {
	Reason AuditDenialReason `json:"reason"`
}

func (AuditDenialMetadata) isAuditMetadata() {}

type MembershipAuditMetadata struct {
	Before ProjectMemberRole `json:"before_role,omitempty"`
	After  ProjectMemberRole `json:"after_role,omitempty"`
}

func (MembershipAuditMetadata) isAuditMetadata() {}

type DirectoryMappingAuditMetadata struct {
	Before ProjectMemberRole `json:"before_role,omitempty"`
	After  ProjectMemberRole `json:"after_role,omitempty"`
}

func (DirectoryMappingAuditMetadata) isAuditMetadata() {}

type ProjectUpdateAuditMetadata struct {
	NameChanged        bool `json:"name_changed,omitempty"`
	SlugChanged        bool `json:"slug_changed,omitempty"`
	DescriptionChanged bool `json:"description_changed,omitempty"`
	VisibilityChanged  bool `json:"visibility_changed,omitempty"`
}

func (ProjectUpdateAuditMetadata) isAuditMetadata() {}

func validAuditProjectRole(role ProjectMemberRole) bool {
	return role == ProjectMemberRoleOwner || role == ProjectMemberRoleMaintainer || role == ProjectMemberRoleViewer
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
	if event.Target.Kind == AuditTargetInstallation {
		metadata, ok := event.Metadata.(InstallationAuditMetadata)
		if !ok || metadata.Epoch <= 0 {
			return ErrInvalidAuditEvent
		}
		if event.Operation == AuditInstallationAcceptRecovery {
			if metadata.Intent == "recovery" && metadata.PreviousEpoch > 0 && metadata.PreviousEpoch < metadata.Epoch &&
				(metadata.PreviousIntent == "normal" || metadata.PreviousIntent == "recovery") {
				return nil
			}
		} else if (metadata.Intent == "normal" || (event.Operation == AuditInstallationArm && metadata.Intent == "recovery")) && metadata.PreviousEpoch == 0 && metadata.PreviousIntent == "" {
			return nil
		}
		return ErrInvalidAuditEvent
	}
	if event.Target.Kind == AuditTargetApplicationConfiguration {
		metadata, ok := event.Metadata.(ApplicationConfigurationAuditMetadata)
		if !ok || metadata.Revision <= 0 {
			return ErrInvalidAuditEvent
		}
		return nil
	}
	switch metadata := event.Metadata.(type) {
	case OIDCAdmissionAuditMetadata:
		if ValidOIDCRegistrationID(metadata.RegistrationID) &&
			((event.Operation == AuditOIDCRegistrationPin && metadata.Method == "") ||
				((event.Operation == AuditHumanOIDCApprove || event.Operation == AuditHumanOIDCRevoke) &&
					(metadata.Method == OIDCVerifiedEmail || metadata.Method == OIDCExactSubject))) {
			return nil
		}
	case AuditDenialMetadata:
		if event.Outcome == "denied" && ((metadata.Reason == AuditDenialLastAdministrator &&
			(event.Operation == AuditHumanUserDisable || event.Operation == AuditHumanUserDemote)) ||
			(metadata.Reason == AuditDenialOIDCConflict && event.Operation == AuditHumanOIDCBind && event.Actor.Origin == AuditOriginSystem)) {
			return nil
		}
	case MembershipAuditMetadata:
		if (event.Operation == AuditProjectMembershipGrant && metadata.Before == "" && validAuditProjectRole(metadata.After)) ||
			(event.Operation == AuditProjectMembershipChangeRole && validAuditProjectRole(metadata.Before) && validAuditProjectRole(metadata.After) && metadata.Before != metadata.After) ||
			(event.Operation == AuditProjectMembershipRemove && validAuditProjectRole(metadata.Before) && metadata.After == "") {
			return nil
		}
	case DirectoryMappingAuditMetadata:
		if (event.Operation == AuditDirectoryMappingCreate && metadata.Before == "" && IsDirectoryProjectRole(metadata.After)) ||
			(event.Operation == AuditDirectoryMappingUpdate && IsDirectoryProjectRole(metadata.Before) && IsDirectoryProjectRole(metadata.After) && metadata.Before != metadata.After) ||
			(event.Operation == AuditDirectoryMappingDelete && IsDirectoryProjectRole(metadata.Before) && metadata.After == "") {
			return nil
		}
	case nil:
		if event.Operation == AuditOIDCRegistrationPin || event.Operation == AuditHumanOIDCApprove || event.Operation == AuditHumanOIDCRevoke {
			return ErrInvalidAuditEvent
		}
		if event.Operation == AuditHumanPATRevoke && event.Actor.PrincipalID == event.Target.PrincipalID {
			return nil
		}
		if event.Operation == AuditHumanPATRevoke || event.Operation == AuditHumanPATIssue || event.Operation == AuditHumanUserDisable ||
			event.Operation == AuditProjectMembershipGrant || event.Operation == AuditProjectMembershipChangeRole || event.Operation == AuditProjectMembershipRemove ||
			event.Operation == AuditProjectUpdate || event.Operation == AuditDirectoryMappingCreate ||
			event.Operation == AuditDirectoryMappingUpdate || event.Operation == AuditDirectoryMappingDelete {
			break
		}
		if event.Operation != AuditServiceAccountCredentialIssue && event.Operation != AuditServiceAccountCredentialRevoke {
			return nil
		}
	case HumanPATIssueAuditMetadata:
		if event.Operation == AuditHumanPATIssue && event.Actor.PrincipalID == event.Target.PrincipalID &&
			len(metadata.Scopes) > 0 && len(metadata.Scopes) <= len(apiTokenScopeOrder) && (metadata.ExpiresAt == nil || metadata.ExpiresAt.After(event.OccurredAt)) {
			for index, scope := range metadata.Scopes {
				if !IsAPITokenScope(scope) || (index > 0 && metadata.Scopes[index-1] >= scope) {
					return fmt.Errorf("invalid audit PAT scopes")
				}
			}
			return nil
		}
	case ServiceAccountCredentialIssueAuditMetadata:
		if event.Operation == AuditServiceAccountCredentialIssue &&
			ValidServiceAccountCredentialScopes(metadata.Scopes) && metadata.ExpiresAt.After(event.OccurredAt) {
			return nil
		}
	case ServiceAccountCredentialRevokeAuditMetadata:
		if event.Operation == AuditServiceAccountCredentialRevoke {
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
	case ProjectUpdateAuditMetadata:
		if event.Operation == AuditProjectUpdate && metadata != (ProjectUpdateAuditMetadata{}) {
			return nil
		}
	}
	return fmt.Errorf("audit metadata does not match operation %q", event.Operation)
}

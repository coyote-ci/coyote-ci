package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestInstallationAuditEvent(t *testing.T) {
	actor := AuditActor{Origin: AuditOriginSystem, RequestID: uuid.NewString()}
	target := AuditTarget{Kind: AuditTargetInstallation, ID: InstallationAuditID}
	for _, scenario := range []struct {
		name      string
		operation AuditOperation
		metadata  AuditMetadata
		invalid   bool
	}{
		{"commission", AuditInstallationCommission, InstallationAuditMetadata{Epoch: 1, Intent: "normal"}, false},
		{"adopt", AuditInstallationAdopt, InstallationAuditMetadata{Epoch: 1, Intent: "normal"}, false},
		{"recover", AuditInstallationAcceptRecovery, InstallationAuditMetadata{Epoch: 2, Intent: "recovery", PreviousEpoch: 1, PreviousIntent: "normal"}, false},
		{"stale", AuditInstallationAcceptRecovery, InstallationAuditMetadata{Epoch: 2, Intent: "recovery", PreviousEpoch: 2, PreviousIntent: "normal"}, true},
		{"fake recovery", AuditInstallationCommission, InstallationAuditMetadata{Epoch: 1, Intent: "recovery"}, true},
		{"missing metadata", AuditInstallationAdopt, nil, true},
		{"setup issue", AuditInstallationSetupIssue, InstallationAuditMetadata{Epoch: 1, Intent: "normal"}, false},
		{"setup replacement", AuditInstallationSetupReplace, InstallationAuditMetadata{Epoch: 1, Intent: "normal"}, false},
		{"setup redemption", AuditInstallationSetupRedeem, InstallationAuditMetadata{Epoch: 1, Intent: "normal"}, false},
		{"setup recovery rejected", AuditInstallationSetupRedeem, InstallationAuditMetadata{Epoch: 1, Intent: "recovery"}, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			event := NewAuditEvent(actor, target, scenario.operation, time.Now())
			event.Metadata = scenario.metadata
			if err := event.Validate(); (err != nil) != scenario.invalid {
				t.Fatalf("unexpected validation result: %v", err)
			}
			if !scenario.invalid {
				event.Target.ID = uuid.NewString()
				if err := event.Validate(); !errors.Is(err, ErrInvalidAuditEvent) {
					t.Fatalf("non-singleton target accepted: %v", err)
				}
			}
		})
	}
}

func TestSCMProjectGrantAuditEvent(t *testing.T) {
	actor := HumanAuditActor(uuid.NewString(), AuditOriginOIDC, uuid.NewString())
	target := AuditTarget{Kind: AuditTargetSCMProjectConnectionGrant, ID: uuid.NewString()}
	for _, operation := range []AuditOperation{AuditSCMProjectConnectionGrant, AuditSCMProjectConnectionRevoke} {
		event := NewAuditEvent(actor, target, operation, time.Now())
		event.ProjectID = uuid.NewString()
		if err := event.Validate(); err != nil {
			t.Fatal(err)
		}
		for _, invalidate := range []func(*AuditEvent){
			func(event *AuditEvent) { event.ProjectID = "" },
			func(event *AuditEvent) { event.Audience = AuditAudienceProject },
			func(event *AuditEvent) { event.Target.Kind = AuditTargetSCMConnection },
			func(event *AuditEvent) { event.Metadata = ApplicationConfigurationAuditMetadata{Revision: 1} },
		} {
			invalid := event
			invalidate(&invalid)
			if validationErr := invalid.Validate(); !errors.Is(validationErr, ErrInvalidAuditEvent) {
				t.Fatalf("expected invalid grant event, got %v", validationErr)
			}
		}
	}
}

func TestApplicationConfigurationAuditEvent(t *testing.T) {
	target := AuditTarget{Kind: AuditTargetApplicationConfiguration, ID: uuid.NewString()}
	actor := AuditActor{Origin: AuditOriginSystem, RequestID: uuid.NewString()}
	for _, operation := range []AuditOperation{AuditApplicationConfigurationActivate, AuditApplicationConfigurationUpdate,
		AuditApplicationConfigurationRestore, AuditApplicationConfigurationCredentialReplace, AuditApplicationConfigurationCredentialClear,
		AuditApplicationConfigurationCredentialReencrypt} {
		event := NewAuditEvent(actor, target, operation, time.Now())
		event.Metadata = ApplicationConfigurationAuditMetadata{Revision: 1}
		if err := event.Validate(); err != nil {
			t.Fatalf("%s: %v", operation, err)
		}
		for _, invalidate := range []func(*AuditEvent){
			func(candidate *AuditEvent) { candidate.Metadata = nil },
			func(candidate *AuditEvent) { candidate.Metadata = ApplicationConfigurationAuditMetadata{} },
			func(candidate *AuditEvent) { candidate.Metadata = ProjectUpdateAuditMetadata{NameChanged: true} },
			func(candidate *AuditEvent) { candidate.Audience = AuditAudienceProject },
			func(candidate *AuditEvent) { candidate.Outcome = "denied" },
			func(candidate *AuditEvent) { candidate.Target.PrincipalID = uuid.NewString() },
		} {
			candidate := event
			invalidate(&candidate)
			if err := candidate.Validate(); !errors.Is(err, ErrInvalidAuditEvent) {
				t.Fatalf("%s accepted an invalid event", operation)
			}
		}
	}
}

func TestAuditEventAttributionAndMetadata(t *testing.T) {
	principal, target, credential, project, requestID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	actor := HumanAuditActor(principal, AuditOriginTrustedHeader, requestID)
	member := NewAuditEvent(actor, MembershipAuditTarget(target), AuditProjectMembershipChangeRole, now)
	member.ProjectID, member.Audience = project, AuditAudienceProject
	member.Metadata = MembershipAuditMetadata{Before: ProjectMemberRoleViewer, After: ProjectMemberRoleOwner}
	pat := NewAuditEvent(actor, CredentialAuditTarget(principal, credential), AuditHumanPATIssue, now)
	pat.Metadata = HumanPATIssueAuditMetadata{Scopes: []APITokenScope{APITokenScopeArtifactRead, APITokenScopeBuildLogs}}
	bootstrap := NewAuditEvent(AuditActor{Origin: AuditOriginBootstrap, RequestID: requestID}, PrincipalAuditTarget(target), AuditHumanUserProvision, now)
	for _, event := range []AuditEvent{member, pat, bootstrap} {
		if err := event.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name   string
		base   AuditEvent
		change func(*AuditEvent)
	}{
		{"caller credential on interactive actor", pat, func(e *AuditEvent) { e.Actor.CredentialID = credential }},
		{"fabricated bootstrap principal", bootstrap, func(e *AuditEvent) { e.Actor.PrincipalID = principal }},
		{"forged request correlation", pat, func(e *AuditEvent) { e.Actor.RequestID = "Bearer sensitive" }},
		{"legacy producer", pat, func(e *AuditEvent) { e.Actor.Origin = AuditOriginLegacy }},
		{"wrong resource kind", pat, func(e *AuditEvent) { e.Target = PrincipalAuditTarget(credential) }},
		{"wrong PAT owner", pat, func(e *AuditEvent) { e.Target.PrincipalID = target }},
		{"scope secret", pat, func(e *AuditEvent) { e.Metadata = HumanPATIssueAuditMetadata{Scopes: []APITokenScope{"secret"}} }},
		{"role secret", member, func(e *AuditEvent) {
			e.Metadata = MembershipAuditMetadata{Before: "https://private.example", After: ProjectMemberRoleOwner}
		}},
		{"missing project", member, func(e *AuditEvent) { e.ProjectID = "" }},
		{"denied project event", member, func(e *AuditEvent) { e.Outcome = "denied" }},
		{"privileged project event", bootstrap, func(e *AuditEvent) { e.ProjectID, e.Audience = project, AuditAudienceProject }},
		{"untrusted denial reason", bootstrap, func(e *AuditEvent) { e.Outcome, e.Metadata = "denied", AuditDenialMetadata{Reason: "provider error"} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := test.base
			test.change(&event)
			if err := event.Validate(); !errors.Is(err, ErrInvalidAuditEvent) {
				t.Fatalf("expected typed rejection: %v", err)
			}
		})
	}
}

func TestAuditProjectResourceContract(t *testing.T) {
	projectID := uuid.NewString()
	actor := AuditActor{Origin: AuditOriginAuthDisabled, RequestID: uuid.NewString()}
	event := NewAuditEvent(actor, AuditTarget{Kind: AuditTargetProject, ID: projectID}, AuditProjectUpdate, time.Now())
	event.ProjectID, event.Audience = projectID, AuditAudienceProject
	event.Metadata = ProjectUpdateAuditMetadata{VisibilityChanged: true}
	if err := event.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*AuditEvent){
		func(event *AuditEvent) { event.Target.PrincipalID = uuid.NewString() },
		func(event *AuditEvent) { event.ProjectID = uuid.NewString() },
		func(event *AuditEvent) { event.Metadata = ProjectUpdateAuditMetadata{} },
		func(event *AuditEvent) { event.Operation, event.Metadata = AuditProjectDelete, nil },
	} {
		invalid := event
		change(&invalid)
		if err := invalid.Validate(); !errors.Is(err, ErrInvalidAuditEvent) {
			t.Fatalf("expected typed rejection: %v", err)
		}
	}
}

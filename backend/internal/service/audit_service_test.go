package service

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

type auditReadFixture struct {
	positions []repository.AuditPosition
	last      repository.AuditQuery
	project   string
	calls     int
}

func (r *auditReadFixture) ListProject(_ context.Context, project string, query repository.AuditQuery) ([]repository.ProjectAuditRecord, error) {
	r.last, r.project, r.calls = query, project, r.calls+1
	var records []repository.ProjectAuditRecord
	for _, position := range r.positions {
		records = append(records, repository.ProjectAuditRecord{AuditPosition: position})
	}
	return records, nil
}

func (r *auditReadFixture) ListSystem(_ context.Context, query repository.AuditQuery) ([]repository.SystemAuditRecord, error) {
	r.last, r.calls = query, r.calls+1
	return nil, nil
}

type auditRoleFixture domain.ProjectMemberRole

func (role auditRoleFixture) GetProjectMembership(_ context.Context, project, principal string) (domain.ProjectMembership, error) {
	return domain.ProjectMembership{ProjectID: project, PrincipalID: principal, Role: domain.ProjectMemberRole(role)}, nil
}

func TestAuditServiceAuthorizationAndCursorScope(t *testing.T) {
	ctx := t.Context()
	project, otherProject := uuid.NewString(), uuid.NewString()
	admin := authorization.NewHumanPrincipal(uuid.NewString(), domain.GlobalRoleAdmin)
	owner := authorization.NewHumanPrincipal(uuid.NewString(), domain.GlobalRoleUser)
	when := time.Now().UTC().Truncate(time.Microsecond)
	reader := &auditReadFixture{positions: []repository.AuditPosition{{OccurredAt: when, ID: uuid.NewString()}, {OccurredAt: when, ID: uuid.NewString()}}}
	key := bytes.Repeat([]byte{7}, 32)
	service, err := NewAuditService(reader, authorization.NewAuthorizer(false, auditRoleFixture(domain.ProjectMemberRoleOwner)), key)
	if err != nil {
		t.Fatal(err)
	}
	options := AuditListOptions{Limit: 1, Filters: repository.AuditFilters{Operation: domain.AuditProjectMembershipGrant}}
	page, err := service.ListProject(ctx, owner, domain.AuditOriginTrustedHeader, project, options)
	if err != nil || len(page.Records) != 1 || page.NextCursor == "" || reader.last.Limit != 2 || reader.project != project {
		t.Fatalf("first page: %+v %v", page, err)
	}
	options.Cursor = page.NextCursor
	first := reader.positions[0]
	reader.positions = reader.positions[1:]
	otherReplica, err := NewAuditService(reader, authorization.NewAuthorizer(false, auditRoleFixture(domain.ProjectMemberRoleOwner)), key)
	if err != nil {
		t.Fatal(err)
	}
	page, err = otherReplica.ListProject(ctx, owner, domain.AuditOriginTrustedHeader, project, options)
	if err != nil || len(page.Records) != 1 || page.NextCursor != "" || reader.last.After != first {
		t.Fatalf("next page: %+v %v", page, err)
	}
	formerOwner, err := NewAuditService(reader, authorization.NewAuthorizer(false, auditRoleFixture(domain.ProjectMemberRoleViewer)), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, denied := formerOwner.ListProject(ctx, owner, domain.AuditOriginTrustedHeader, project, options); !errors.Is(denied, authorization.ErrForbidden) {
		t.Fatalf("cursor continued after ownership loss: %v", denied)
	}
	calls := reader.calls
	if _, crossErr := service.ListProject(ctx, owner, domain.AuditOriginOIDC, otherProject, options); !errors.Is(crossErr, ErrInvalidAuditQuery) {
		t.Fatalf("cross-project cursor: %v", crossErr)
	}
	if _, crossErr := service.ListProject(ctx, admin, domain.AuditOriginOIDC, project, options); !errors.Is(crossErr, ErrInvalidAuditQuery) {
		t.Fatalf("cross-reader cursor: %v", crossErr)
	}
	adminPage, err := service.ListProject(ctx, admin, domain.AuditOriginOIDC, project, AuditListOptions{Limit: 1})
	if err != nil || adminPage.NextCursor != "" {
		t.Fatalf("unexpected admin project page: %+v %v", adminPage, err)
	}
	reader.positions = append([]repository.AuditPosition{first}, reader.positions...)
	adminPage, err = service.ListProject(ctx, admin, domain.AuditOriginOIDC, project, AuditListOptions{Limit: 1})
	if err != nil || adminPage.NextCursor == "" {
		t.Fatalf("missing admin project cursor: %+v %v", adminPage, err)
	}
	if _, crossErr := service.ListSystem(ctx, admin, domain.AuditOriginOIDC, AuditListOptions{Cursor: adminPage.NextCursor}); !errors.Is(crossErr, ErrInvalidAuditQuery) {
		t.Fatalf("cross-audience cursor: %v", crossErr)
	}
	options.Filters.Operation = domain.AuditProjectMembershipRemove
	if _, crossErr := service.ListProject(ctx, owner, domain.AuditOriginOIDC, project, options); !errors.Is(crossErr, ErrInvalidAuditQuery) {
		t.Fatalf("cross-filter cursor: %v", crossErr)
	}
	if reader.calls != calls+2 {
		t.Fatalf("invalid cursor reached reader: %d", reader.calls)
	}

	for _, origin := range []domain.AuditOrigin{"", domain.AuditOriginAuthDisabled, domain.AuditOriginHumanPAT, domain.AuditOriginMachine, domain.AuditOriginSystem} {
		if _, denyErr := service.ListSystem(ctx, admin, origin, AuditListOptions{}); !errors.Is(denyErr, authorization.ErrForbidden) {
			t.Fatalf("origin %s not rejected: %v", origin, denyErr)
		}
	}
	if _, denyErr := service.ListSystem(ctx, owner, domain.AuditOriginOIDC, AuditListOptions{}); !errors.Is(denyErr, authorization.ErrForbidden) {
		t.Fatalf("nonadmin system read: %v", denyErr)
	}
	pat := admin
	pat.APIToken = &authorization.APITokenIdentity{ID: uuid.NewString()}
	if _, denyErr := service.ListProject(ctx, pat, domain.AuditOriginOIDC, project, AuditListOptions{}); !errors.Is(denyErr, authorization.ErrForbidden) {
		t.Fatalf("PAT read: %v", denyErr)
	}
	for _, mode := range []authorization.Authorizer{authorization.NewAuthorizer(true, nil), authorization.NewAuthorizer(false, auditRoleFixture(domain.ProjectMemberRoleMaintainer))} {
		restricted, createErr := NewAuditService(reader, mode, key)
		if createErr != nil {
			t.Fatal(createErr)
		}
		if _, denyErr := restricted.ListProject(ctx, owner, domain.AuditOriginOIDC, project, AuditListOptions{}); !errors.Is(denyErr, authorization.ErrForbidden) {
			t.Fatalf("restricted project read: %v", denyErr)
		}
	}
	if _, listErr := service.ListSystem(ctx, admin, domain.AuditOriginTrustedHeader, AuditListOptions{}); listErr != nil {
		t.Fatal(listErr)
	}
}

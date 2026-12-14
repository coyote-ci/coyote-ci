package authorization

import (
	"context"
	"errors"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestAuthorizerRequireProjectRole(t *testing.T) {
	lookup := &stubMembershipLookup{memberships: map[string]domain.ProjectMembership{
		"project-1": {ProjectID: "project-1", PrincipalID: "viewer-1", Role: domain.ProjectMemberRoleViewer},
	}}
	viewer := NewHumanPrincipal("viewer-1", domain.GlobalRoleUser)
	admin := NewHumanPrincipal("admin-1", domain.GlobalRoleAdmin)
	outsider := NewHumanPrincipal("outsider-1", domain.GlobalRoleUser)
	authorizer := NewAuthorizer(false, lookup)

	if err := authorizer.RequireProjectRole(context.Background(), viewer, "project-1", domain.ProjectMemberRoleViewer); err != nil {
		t.Fatalf("expected viewer read access, got %v", err)
	}
	if err := authorizer.RequireProjectRole(context.Background(), viewer, "project-1", domain.ProjectMemberRoleMaintainer); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected viewer maintainer denial, got %v", err)
	}
	if err := authorizer.RequireProjectRole(context.Background(), outsider, "project-1", domain.ProjectMemberRoleViewer); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected outsider denial, got %v", err)
	}
	if err := authorizer.RequireProjectRole(context.Background(), admin, "project-1", domain.ProjectMemberRoleOwner); err != nil {
		t.Fatalf("expected global admin access, got %v", err)
	}
}

func TestAuthorizerRequireAPITokenScope(t *testing.T) {
	authorizer := NewAuthorizer(false, nil)
	principal := NewHumanPrincipal("admin-1", domain.GlobalRoleAdmin)
	principal.APIToken = &APITokenIdentity{
		ID:     "token-1",
		Scopes: []domain.APITokenScope{domain.APITokenScopeBuildRead},
	}

	if roleErr := authorizer.RequireProjectRole(context.Background(), principal, "project-1", domain.ProjectMemberRoleOwner); roleErr != nil {
		t.Fatalf("expected admin to bypass membership, got %v", roleErr)
	}
	if err := authorizer.RequireAPITokenScope(principal, domain.APITokenScopeBuildRead); err != nil {
		t.Fatalf("expected scoped token to be allowed, got %v", err)
	}
	err := authorizer.RequireAPITokenScope(principal, domain.APITokenScopeBuildLogs)
	var scopeErr *MissingAPITokenScopeError
	if !errors.As(err, &scopeErr) || scopeErr.Scope != domain.APITokenScopeBuildLogs {
		t.Fatalf("expected missing build:logs error, got %v", err)
	}
	if got := scopeErr.Error(); got != "api token does not have the required scope: build:logs" {
		t.Fatalf("unexpected scope error text %q", got)
	}
}

func TestAuthorizerRejectsInvalidPrincipals(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name      string
		principal Principal
	}{
		{name: "missing kind", principal: Principal{ID: "admin-1", GlobalRole: domain.GlobalRoleAdmin}},
		{name: "unsupported machine kind", principal: Principal{ID: "admin-1", Kind: "service_account", GlobalRole: domain.GlobalRoleAdmin}},
		{name: "invalid kind spelling", principal: Principal{ID: "admin-1", Kind: " Human ", GlobalRole: domain.GlobalRoleAdmin}},
		{name: "missing ID", principal: NewHumanPrincipal(" ", domain.GlobalRoleAdmin)},
	} {
		t.Run(test.name, func(t *testing.T) {
			lookup := &stubMembershipLookup{batched: true}
			authorizer := NewAuthorizer(false, lookup)
			allowed, accessErr := authorizer.CanAccessProject(ctx, test.principal, "project-1", domain.ProjectMemberRoleOwner)
			if allowed || !errors.Is(accessErr, ErrUnauthenticated) {
				t.Fatalf("expected unauthenticated project access, allowed=%t err=%v", allowed, accessErr)
			}
			if roleErr := authorizer.RequireProjectRole(ctx, test.principal, "project-1", domain.ProjectMemberRoleViewer); !errors.Is(roleErr, ErrUnauthenticated) {
				t.Fatalf("expected unauthenticated project role, got %v", roleErr)
			}
			if scopeErr := authorizer.RequireAPITokenScope(test.principal, domain.APITokenScopeBuildRead); !errors.Is(scopeErr, ErrUnauthenticated) {
				t.Fatalf("expected unauthenticated scope check, got %v", scopeErr)
			}
			if _, filterErr := authorizer.FilterProjectIDs(ctx, test.principal, nil, domain.ProjectMemberRoleViewer); !errors.Is(filterErr, ErrUnauthenticated) {
				t.Fatalf("expected unauthenticated project filter, got %v", filterErr)
			}
			if lookup.getCalls != 0 || lookup.listCalls != 0 {
				t.Fatal("invalid identity reached membership lookup")
			}
		})
	}
}

func TestAuthorizerErrorAndDisabledCases(t *testing.T) {
	principal := NewHumanPrincipal("user-1", domain.GlobalRoleUser)
	authorizer := NewAuthorizer(false, nil)

	if err := authorizer.RequireProjectRole(context.Background(), principal, "", domain.ProjectMemberRoleViewer); !errors.Is(err, ErrProjectIDRequired) {
		t.Fatalf("expected missing project ID error, got %v", err)
	}
	if err := authorizer.RequireProjectRole(context.Background(), Principal{}, "project-1", domain.ProjectMemberRoleViewer); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expected unauthenticated error, got %v", err)
	}
	if err := authorizer.RequireProjectRole(context.Background(), principal, "project-1", domain.ProjectMemberRoleViewer); !errors.Is(err, ErrProjectAuthorizationNotConfigured) {
		t.Fatalf("expected unconfigured authorization error, got %v", err)
	}
	if scopeErr := authorizer.RequireAPITokenScope(principal, domain.APITokenScopeBuildRead); scopeErr != nil {
		t.Fatalf("expected no scope requirement for non-token authentication, got %v", scopeErr)
	}
	principal.APIToken = &APITokenIdentity{Scopes: []domain.APITokenScope{domain.APITokenScopeBuildRead}}
	if err := authorizer.RequireAPITokenScope(principal, domain.APITokenScopeBuildRead); !errors.Is(err, ErrAPITokenIdentityUnavailable) {
		t.Fatalf("expected unavailable token identity error, got %v", err)
	}
	if allowed, accessErr := authorizer.CanAccessProject(context.Background(), principal, "project-1", domain.ProjectMemberRoleViewer); allowed || !errors.Is(accessErr, ErrProjectAuthorizationNotConfigured) {
		t.Fatalf("expected unconfigured access result, allowed=%t err=%v", allowed, accessErr)
	}

	disabled := NewAuthorizer(true, nil)
	if scopeErr := disabled.RequireAPITokenScope(Principal{}, domain.APITokenScopeBuildRead); scopeErr != nil {
		t.Fatalf("expected disabled authentication to work without a principal, got %v", scopeErr)
	}
	if err := disabled.RequireProjectRole(context.Background(), Principal{}, "", domain.ProjectMemberRoleOwner); err != nil {
		t.Fatalf("expected disabled authorization bypass, got %v", err)
	}
	allowed, filterErr := disabled.FilterProjectIDs(context.Background(), Principal{}, []string{"project-1", "project-1", " "}, domain.ProjectMemberRoleOwner)
	if filterErr != nil {
		t.Fatalf("filter disabled authorization failed: %v", filterErr)
	}
	if len(allowed) != 1 {
		t.Fatalf("expected disabled authorization to keep project IDs, got %v", allowed)
	}
}

func TestAuthorizerFilterProjectIDsUsesBatchedLookup(t *testing.T) {
	lookup := &stubMembershipLookup{
		batched: true,
		memberships: map[string]domain.ProjectMembership{
			"project-viewer": {ProjectID: "project-viewer", PrincipalID: "user-1", Role: domain.ProjectMemberRoleViewer},
			"project-owner":  {ProjectID: "project-owner", PrincipalID: "user-1", Role: domain.ProjectMemberRoleOwner},
		},
	}
	authorizer := NewAuthorizer(false, lookup)
	allowed, err := authorizer.FilterProjectIDs(
		context.Background(),
		NewHumanPrincipal("user-1", domain.GlobalRoleUser),
		[]string{"project-viewer", "project-owner", "project-other", "project-owner"},
		domain.ProjectMemberRoleMaintainer,
	)
	if err != nil {
		t.Fatalf("filter project IDs failed: %v", err)
	}
	if _, ok := allowed["project-owner"]; !ok {
		t.Fatalf("expected owner project to be allowed: %v", allowed)
	}
	if _, ok := allowed["project-viewer"]; ok {
		t.Fatalf("expected viewer project to be denied: %v", allowed)
	}
	if _, ok := allowed["project-other"]; ok {
		t.Fatalf("expected missing membership project to be denied: %v", allowed)
	}
	if lookup.listCalls != 1 {
		t.Fatalf("expected one batched lookup, got %d", lookup.listCalls)
	}
	if lookup.getCalls != 0 {
		t.Fatalf("expected no individual lookups, got %d", lookup.getCalls)
	}
}

func TestAuthorizerFilterProjectIDsServiceAccount(t *testing.T) {
	viewer := domain.ProjectMemberRoleViewer
	principal := Principal{ID: "machine-1", Kind: PrincipalKindServiceAccount, GlobalRole: domain.GlobalRoleUser}
	lookup := &stubMembershipLookup{batched: true, memberships: map[string]domain.ProjectMembership{
		"project-viewer": {ProjectID: "project-viewer", PrincipalID: principal.ID, Role: viewer},
	}}
	authorizer := NewAuthorizer(false, lookup)
	projects := []string{"project-viewer", "project-other"}
	for _, ids := range [][]string{nil, projects} {
		if _, filterErr := authorizer.FilterProjectIDs(t.Context(), principal, ids, viewer); !errors.Is(filterErr, ErrUnauthenticated) {
			t.Fatalf("expected operation policy to be required, got %v", filterErr)
		}
	}
	if lookup.listCalls != 0 || lookup.getCalls != 0 {
		t.Fatal("service account without an operation policy reached membership lookup")
	}
	ctx := WithOperationProjectRole(t.Context(), viewer)
	allowed, err := authorizer.FilterProjectIDs(ctx, principal, projects, viewer)
	if err != nil {
		t.Fatalf("filter project IDs failed: %v", err)
	}
	if _, ok := allowed["project-viewer"]; !ok || len(allowed) != 1 {
		t.Fatalf("expected only the manually granted project, got %v", allowed)
	}
}

type stubMembershipLookup struct {
	memberships map[string]domain.ProjectMembership
	batched     bool
	getCalls    int
	listCalls   int
}

type directoryMembershipLookup struct {
	*stubMembershipLookup
	roles map[string]domain.ProjectMemberRole
	calls int
}

func (lookup *directoryMembershipLookup) DirectoryProjectRoles(_ context.Context, principalID string, generation int64, projectIDs []string) (map[string]domain.ProjectMemberRole, error) {
	lookup.calls++
	if generation != 7 || principalID != "human" {
		panic("unexpected directory identity")
	}
	roles := make(map[string]domain.ProjectMemberRole)
	for _, id := range projectIDs {
		roles[id] = lookup.roles[id]
	}
	return roles, nil
}

func TestDirectoryEffectiveProjectRoles(t *testing.T) {
	viewer, maintainer, owner := domain.ProjectMemberRoleViewer, domain.ProjectMemberRoleMaintainer, domain.ProjectMemberRoleOwner
	manual := &stubMembershipLookup{batched: true, memberships: map[string]domain.ProjectMembership{
		"manual":  {ProjectID: "manual", PrincipalID: "human", Role: owner},
		"overlap": {ProjectID: "overlap", PrincipalID: "human", Role: viewer},
	}}
	lookup := &directoryMembershipLookup{stubMembershipLookup: manual, roles: map[string]domain.ProjectMemberRole{
		"directory": viewer, "overlap": maintainer, "invalid": owner,
	}}
	ctx := t.Context()
	oidc := NewOIDCSessionPrincipal("human", domain.GlobalRoleUser, 7)
	pat := oidc
	pat.APIToken = &APITokenIdentity{ID: "fixture"}
	for _, test := range []struct {
		name      string
		lookup    ProjectRoleLookup
		principal Principal
		minimum   domain.ProjectMemberRole
		want      []string
	}{
		{"native viewer", lookup, oidc, viewer, []string{"manual", "overlap", "directory"}},
		{"native maintainer", lookup, oidc, maintainer, []string{"manual", "overlap"}},
		{"owner stays manual", lookup, oidc, owner, []string{"manual"}},
		{"trusted header or unverified human", lookup, NewHumanPrincipal("human", domain.GlobalRoleUser), viewer, []string{"manual", "overlap"}},
		{"PAT", lookup, pat, viewer, []string{"manual", "overlap"}},
		{"directory disabled", manual, oidc, viewer, []string{"manual", "overlap"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			authorizer := NewAuthorizer(false, test.lookup)
			ids := []string{"directory", "manual", "overlap", "invalid"}
			before := lookup.calls
			visible, err := authorizer.FilterProjectIDs(ctx, test.principal, ids, test.minimum)
			if err != nil || len(visible) != len(test.want) {
				t.Fatalf("batch roles: %v, want %v: %v", visible, test.want, err)
			}
			wantCalls := 0
			if test.lookup == lookup && test.principal.IsNativeOIDCSession() && test.minimum != owner {
				wantCalls = 1
			}
			if lookup.calls-before != wantCalls {
				t.Fatalf("batch directory calls = %d, want %d", lookup.calls-before, wantCalls)
			}
			for _, id := range test.want {
				if _, ok := visible[id]; !ok {
					t.Fatalf("batch missing %s", id)
				}
			}
			for _, id := range ids {
				_, want := visible[id]
				allowed, accessErr := authorizer.CanAccessProject(ctx, test.principal, id, test.minimum)
				if accessErr != nil || allowed != want {
					t.Fatalf("point %s = %t, want %t: %v", id, allowed, want, accessErr)
				}
			}
		})
	}
	delete(lookup.roles, "overlap")
	authorizer := NewAuthorizer(false, lookup)
	if allowed, err := authorizer.CanAccessProject(ctx, oidc, "overlap", viewer); err != nil || !allowed {
		t.Fatalf("removing directory access removed the manual viewer grant: %v", err)
	}
	before := lookup.calls
	machine := Principal{ID: "human", Kind: PrincipalKindServiceAccount, GlobalRole: domain.GlobalRoleUser, oidcGeneration: 7}
	if allowed, err := authorizer.CanAccessProject(WithOperationProjectRole(ctx, viewer), machine, "directory", viewer); err != nil || allowed || lookup.calls != before {
		t.Fatalf("machine inherited directory access: %t, %v", allowed, err)
	}
}

func (s *stubMembershipLookup) GetProjectMembership(_ context.Context, projectID string, principalID string) (domain.ProjectMembership, error) {
	s.getCalls++
	membership, ok := s.memberships[projectID]
	if !ok || membership.PrincipalID != principalID {
		return domain.ProjectMembership{}, repository.ErrProjectMembershipNotFound
	}
	return membership, nil
}

func (s *stubMembershipLookup) ListProjectMembershipsByPrincipal(_ context.Context, principalID string) ([]domain.ProjectMembership, error) {
	s.listCalls++
	if !s.batched {
		return nil, errors.New("unexpected batched lookup")
	}
	memberships := make([]domain.ProjectMembership, 0, len(s.memberships))
	for _, membership := range s.memberships {
		if membership.PrincipalID == principalID {
			memberships = append(memberships, membership)
		}
	}
	return memberships, nil
}

package authorization

import (
	"context"
	"errors"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var ErrUnauthenticated = errors.New("authentication required")
var ErrForbidden = errors.New("forbidden")
var ErrProjectIDRequired = errors.New("project id is required")
var ErrProjectAuthorizationNotConfigured = errors.New("project authorization is not configured")
var ErrAPITokenIdentityUnavailable = errors.New("api token identity is not available")

type ProjectRoleLookup interface {
	GetProjectMembership(context.Context, string, string) (domain.ProjectMembership, error)
}

type ProjectMembershipBatchLookup interface {
	ListProjectMembershipsByPrincipal(context.Context, string) ([]domain.ProjectMembership, error)
}

type DirectoryProjectRoleLookup interface {
	DirectoryProjectRoles(context.Context, string, int64, []string) (map[string]domain.ProjectMemberRole, error)
}

type PrincipalKind string

const PrincipalKindHuman PrincipalKind = "human"
const PrincipalKindServiceAccount PrincipalKind = "service_account"

type operationProjectRoleKey struct{}

func WithOperationProjectRole(ctx context.Context, role domain.ProjectMemberRole) context.Context {
	return context.WithValue(ctx, operationProjectRoleKey{}, role)
}

type Principal struct {
	ID             string
	Kind           PrincipalKind
	GlobalRole     domain.GlobalRole
	APIToken       *APITokenIdentity
	MachineScopes  []domain.APITokenScope
	oidcGeneration int64
}

func NewOIDCSessionPrincipal(id string, globalRole domain.GlobalRole, generation int64) Principal {
	principal := NewHumanPrincipal(id, globalRole)
	principal.oidcGeneration = generation
	return principal
}

func (p Principal) IsNativeOIDCSession() bool {
	return p.isAuthenticatedHuman() && p.oidcGeneration > 0 && p.APIToken == nil
}

func NewHumanPrincipal(id string, globalRole domain.GlobalRole) Principal {
	return Principal{ID: id, Kind: PrincipalKindHuman, GlobalRole: globalRole}
}

func (p Principal) isAuthenticatedHuman() bool {
	return p.Kind == PrincipalKindHuman && strings.TrimSpace(p.ID) != "" &&
		(p.GlobalRole == domain.GlobalRoleUser || p.GlobalRole == domain.GlobalRoleAdmin)
}

func (p Principal) IsGlobalAdmin() bool {
	return p.isAuthenticatedHuman() && IsGlobalAdmin(p.GlobalRole)
}

type APITokenIdentity struct {
	ID     string
	Scopes []domain.APITokenScope
}

type MissingAPITokenScopeError struct {
	Scope domain.APITokenScope
}

func (e *MissingAPITokenScopeError) Error() string {
	return "api token does not have the required scope: " + string(e.Scope)
}

type Authorizer struct {
	AuthDisabled bool
	Memberships  ProjectRoleLookup
}

func NewAuthorizer(authDisabled bool, memberships ProjectRoleLookup) Authorizer {
	return Authorizer{AuthDisabled: authDisabled, Memberships: memberships}
}

func IsGlobalAdmin(role domain.GlobalRole) bool {
	return role == domain.GlobalRoleAdmin
}

func HasProjectRole(ctx context.Context, lookup ProjectRoleLookup, principalID string, projectID string, minimum domain.ProjectMemberRole) (bool, error) {
	membership, err := lookup.GetProjectMembership(ctx, projectID, principalID)
	if err != nil {
		if errors.Is(err, repository.ErrProjectMembershipNotFound) {
			return false, nil
		}
		return false, err
	}
	return projectRoleRank(membership.Role) >= projectRoleRank(minimum), nil
}

func (a Authorizer) serviceAccountProjectRole(ctx context.Context, principal Principal) (domain.ProjectMemberRole, error) {
	role, _ := ctx.Value(operationProjectRoleKey{}).(domain.ProjectMemberRole)
	if a.AuthDisabled || principal.ID == "" || principal.GlobalRole != domain.GlobalRoleUser || role == "" {
		return "", ErrUnauthenticated
	}
	return role, nil
}

func (a Authorizer) CanAccessProject(ctx context.Context, principal Principal, projectID string, minimum domain.ProjectMemberRole) (bool, error) {
	if principal.Kind == PrincipalKindServiceAccount {
		role, roleErr := a.serviceAccountProjectRole(ctx, principal)
		if roleErr != nil {
			return false, roleErr
		}
		if strings.TrimSpace(projectID) == "" || role != domain.ProjectMemberRoleViewer || minimum != role {
			return false, ErrForbidden
		}
		if a.Memberships == nil {
			return false, ErrProjectAuthorizationNotConfigured
		}
		membership, err := a.Memberships.GetProjectMembership(ctx, projectID, principal.ID)
		if errors.Is(err, repository.ErrProjectMembershipNotFound) {
			return false, nil
		}
		return err == nil && membership.ProjectID == projectID && membership.PrincipalID == principal.ID && membership.Role == role, err
	}
	if a.AuthDisabled {
		return true, nil
	}
	if !principal.isAuthenticatedHuman() {
		return false, ErrUnauthenticated
	}
	if principal.IsGlobalAdmin() {
		return true, nil
	}
	if a.Memberships == nil {
		return false, ErrProjectAuthorizationNotConfigured
	}
	allowed, err := HasProjectRole(ctx, a.Memberships, principal.ID, projectID, minimum)
	if allowed || err != nil || minimum == domain.ProjectMemberRoleOwner || projectID == "" {
		return allowed, err
	}
	roles, err := a.directoryRoles(ctx, principal, []string{projectID})
	if err != nil {
		return false, err
	}
	return directoryRoleAllows(roles[projectID], minimum), nil
}

func (a Authorizer) directoryRoles(ctx context.Context, principal Principal, ids []string) (map[string]domain.ProjectMemberRole, error) {
	lookup, ok := a.Memberships.(DirectoryProjectRoleLookup)
	if !ok || a.AuthDisabled || !principal.IsNativeOIDCSession() {
		return nil, nil
	}
	return lookup.DirectoryProjectRoles(ctx, principal.ID, principal.oidcGeneration, ids)
}

func directoryRoleAllows(role, minimum domain.ProjectMemberRole) bool {
	return domain.IsDirectoryProjectRole(role) &&
		projectRoleRank(minimum) > 0 && projectRoleRank(role) >= projectRoleRank(minimum)
}

func (a Authorizer) RequireProjectRole(ctx context.Context, principal Principal, projectID string, minimum domain.ProjectMemberRole) error {
	if a.AuthDisabled {
		return nil
	}
	if strings.TrimSpace(projectID) == "" {
		return ErrProjectIDRequired
	}
	allowed, err := a.CanAccessProject(ctx, principal, projectID, minimum)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}

func (a Authorizer) RequireAPITokenScope(principal Principal, scope domain.APITokenScope) error {
	if principal.Kind == PrincipalKindServiceAccount && principal.APIToken == nil && !a.AuthDisabled &&
		principal.ID != "" && principal.GlobalRole == domain.GlobalRoleUser && domain.ValidServiceAccountCredentialScopes(principal.MachineScopes) {
		if domain.HasAPITokenScope(principal.MachineScopes, scope) {
			return nil
		}
		return &MissingAPITokenScopeError{Scope: scope}
	}
	if !a.AuthDisabled && !principal.isAuthenticatedHuman() {
		return ErrUnauthenticated
	}
	if principal.APIToken == nil {
		return nil
	}
	if strings.TrimSpace(principal.APIToken.ID) == "" {
		return ErrAPITokenIdentityUnavailable
	}
	if domain.HasAPITokenScope(principal.APIToken.Scopes, scope) {
		return nil
	}
	return &MissingAPITokenScopeError{Scope: scope}
}

func (a Authorizer) RequireCredentialScopes(principal Principal, scopes ...domain.APITokenScope) error {
	if a.AuthDisabled || (principal.APIToken == nil && principal.Kind != PrincipalKindServiceAccount) {
		return ErrUnauthenticated
	}
	if principal.Kind == PrincipalKindServiceAccount {
		if principal.APIToken != nil || principal.ID == "" || principal.GlobalRole != domain.GlobalRoleUser || !domain.ValidServiceAccountCredentialScopes(principal.MachineScopes) {
			return ErrUnauthenticated
		}
	} else if !principal.isAuthenticatedHuman() || strings.TrimSpace(principal.APIToken.ID) == "" {
		return ErrUnauthenticated
	}
	for _, scope := range scopes {
		if scopeErr := a.RequireAPITokenScope(principal, scope); scopeErr != nil {
			return scopeErr
		}
	}
	return nil
}

func (a Authorizer) FilterProjectIDs(ctx context.Context, principal Principal, projectIDs []string, minimum domain.ProjectMemberRole) (map[string]struct{}, error) {
	machine := principal.Kind == PrincipalKindServiceAccount
	if machine {
		if _, roleErr := a.serviceAccountProjectRole(ctx, principal); roleErr != nil {
			return nil, roleErr
		}
	} else if !a.AuthDisabled && !principal.isAuthenticatedHuman() {
		return nil, ErrUnauthenticated
	}
	uniqueProjectIDs := make(map[string]struct{}, len(projectIDs))
	for _, projectID := range projectIDs {
		if trimmedProjectID := strings.TrimSpace(projectID); trimmedProjectID != "" {
			uniqueProjectIDs[trimmedProjectID] = struct{}{}
		}
	}
	if len(uniqueProjectIDs) == 0 || a.AuthDisabled || principal.IsGlobalAdmin() {
		return uniqueProjectIDs, nil
	}
	if a.Memberships == nil {
		return nil, ErrProjectAuthorizationNotConfigured
	}

	lookup := a.Memberships
	if batchLookup, ok := a.Memberships.(ProjectMembershipBatchLookup); ok {
		memberships, err := batchLookup.ListProjectMembershipsByPrincipal(ctx, principal.ID)
		if err != nil {
			return nil, err
		}
		cachedMemberships := make(map[string]domain.ProjectMembership, len(memberships))
		for _, membership := range memberships {
			cachedMemberships[membership.ProjectID] = membership
		}
		lookup = staticProjectRoleLookup{memberships: cachedMemberships}
	}

	allowed := make(map[string]struct{}, len(uniqueProjectIDs))
	missing := make([]string, 0, len(uniqueProjectIDs))
	manual := NewAuthorizer(false, lookup)
	for projectID := range uniqueProjectIDs {
		var hasRole bool
		var err error
		if machine {
			hasRole, err = manual.CanAccessProject(ctx, principal, projectID, minimum)
		} else {
			hasRole, err = HasProjectRole(ctx, lookup, principal.ID, projectID, minimum)
		}
		if err != nil {
			return nil, err
		}
		if hasRole {
			allowed[projectID] = struct{}{}
		} else {
			missing = append(missing, projectID)
		}
	}
	if len(missing) > 0 && minimum != domain.ProjectMemberRoleOwner {
		roles, err := a.directoryRoles(ctx, principal, missing)
		if err != nil {
			return nil, err
		}
		for _, projectID := range missing {
			if directoryRoleAllows(roles[projectID], minimum) {
				allowed[projectID] = struct{}{}
			}
		}
	}
	return allowed, nil
}

type staticProjectRoleLookup struct {
	memberships map[string]domain.ProjectMembership
}

func (s staticProjectRoleLookup) GetProjectMembership(_ context.Context, projectID string, principalID string) (domain.ProjectMembership, error) {
	membership, ok := s.memberships[projectID]
	if !ok || membership.PrincipalID != principalID {
		return domain.ProjectMembership{}, repository.ErrProjectMembershipNotFound
	}
	return membership, nil
}

func projectRoleRank(role domain.ProjectMemberRole) int {
	switch role {
	case domain.ProjectMemberRoleOwner:
		return 3
	case domain.ProjectMemberRoleMaintainer:
		return 2
	case domain.ProjectMemberRoleViewer:
		return 1
	default:
		return 0
	}
}

package domain

import (
	"strings"
	"time"
)

type GlobalRole string

type PrincipalKind string
type PrincipalStatus string

const (
	PrincipalKindHuman      PrincipalKind   = "human"
	PrincipalStatusActive   PrincipalStatus = "active"
	PrincipalStatusInactive PrincipalStatus = "inactive"
)

const (
	GlobalRoleAdmin GlobalRole = "admin"
	GlobalRoleUser  GlobalRole = "user"
)

type ProjectMemberRole string

const (
	ProjectMemberRoleOwner      ProjectMemberRole = "owner"
	ProjectMemberRoleMaintainer ProjectMemberRole = "maintainer"
	ProjectMemberRoleViewer     ProjectMemberRole = "viewer"
)

type User struct {
	ID              string
	Email           string
	DisplayName     *string
	GlobalRole      GlobalRole
	PrincipalID     string
	PrincipalKind   PrincipalKind
	PrincipalStatus PrincipalStatus
	AuthGeneration  int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

func (user User) HasValidHumanPrincipal() bool {
	return strings.TrimSpace(user.ID) != "" && user.ID == user.PrincipalID && user.PrincipalKind == PrincipalKindHuman &&
		(user.GlobalRole == GlobalRoleAdmin || user.GlobalRole == GlobalRoleUser) &&
		(user.PrincipalStatus == PrincipalStatusActive || user.PrincipalStatus == PrincipalStatusInactive)
}

type APIToken struct {
	ID          string
	UserID      string
	Name        string
	Scopes      []APITokenScope
	TokenHash   string
	TokenPrefix string
	ExpiresAt   *time.Time
	LastUsedAt  *time.Time
	RevokedAt   *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type ProjectMembership struct {
	ProjectID   string
	PrincipalID string
	Role        ProjectMemberRole
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type ProjectMembershipWithUser struct {
	ProjectMembership
	Email           string
	DisplayName     *string
	PrincipalStatus PrincipalStatus
}

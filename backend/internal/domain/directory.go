package domain

import "time"

type DirectoryScope struct {
	RegistrationID string
	Provider       string
	TenantID       string
}

type DirectoryMapping struct {
	ID string
	DirectoryScope
	GroupID   string
	ProjectID string
	Role      ProjectMemberRole
	Revision  int64
}

type DirectoryStatus struct {
	State         string
	ObservedAt    *time.Time
	ExpiresAt     *time.Time
	NextAttemptAt *time.Time
	InProgress    bool
}

func IsDirectoryProjectRole(role ProjectMemberRole) bool {
	return role == ProjectMemberRoleViewer || role == ProjectMemberRoleMaintainer
}

type DirectoryAttempt struct {
	Mapping        DirectoryMapping
	PrincipalID    string
	Issuer         string
	Subject        string
	AuthGeneration int64
	Token          string
	StartedAt      time.Time
}

type DirectoryVerdict uint8

const (
	DirectoryUnknown DirectoryVerdict = iota
	DirectoryPresent
	DirectoryAbsent
)

type DirectoryReason string

const (
	DirectoryIdentityUnverified DirectoryReason = "identity_unverified"
	DirectoryWrongTenant        DirectoryReason = "wrong_tenant"
	DirectorySuspended          DirectoryReason = "suspended"
	DirectoryArchived           DirectoryReason = "archived"
	DirectoryDeleted            DirectoryReason = "deleted"
	DirectoryGroupUnverified    DirectoryReason = "group_unverified"
	DirectoryAPIFailure         DirectoryReason = "api_failure"
	DirectoryIncomplete         DirectoryReason = "incomplete"
)

type DirectoryObservation struct {
	Verdict DirectoryVerdict
	Reason  DirectoryReason
}

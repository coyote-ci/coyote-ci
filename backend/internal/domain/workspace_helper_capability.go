package domain

import "time"

type WorkspaceHelperRole string

const (
	WorkspaceHelperRolePrepare         WorkspaceHelperRole = "prepare"
	WorkspaceHelperRolePublish         WorkspaceHelperRole = "publish"
	WorkspaceHelperRoleCacheRestore    WorkspaceHelperRole = "cache-restore"
	WorkspaceHelperRoleCacheSave       WorkspaceHelperRole = "cache-save"
	WorkspaceHelperRoleArtifactCollect WorkspaceHelperRole = "artifact-collect"
	WorkspaceHelperRoleEvidenceLaunch  WorkspaceHelperRole = "evidence-launch"
	WorkspaceHelperRoleEvidenceObserve WorkspaceHelperRole = "evidence-observe"
)

func (r WorkspaceHelperRole) Valid() bool {
	return r == WorkspaceHelperRolePrepare || r == WorkspaceHelperRolePublish || r == WorkspaceHelperRoleCacheRestore || r == WorkspaceHelperRoleCacheSave || r == WorkspaceHelperRoleArtifactCollect
}

// WorkspaceHelperCapability is the provider-neutral, execution-scoped authority
// granted after a trusted workload identity exchange.
type WorkspaceHelperCapability struct {
	LaunchDigest   string
	PodName        string
	JobUID         string
	ExecutionJobID string
	PodUID         string
	Role           WorkspaceHelperRole
	ClaimDigest    string
	ExpiresAt      time.Time
}

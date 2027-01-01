package domain

import "time"

type WorkspaceHelperRole string

const (
	WorkspaceHelperRolePrepare              WorkspaceHelperRole = "prepare"
	WorkspaceHelperRolePublish              WorkspaceHelperRole = "publish"
	WorkspaceHelperRoleCacheRestore         WorkspaceHelperRole = "cache-restore"
	WorkspaceHelperRoleCacheSave            WorkspaceHelperRole = "cache-save"
	WorkspaceHelperRoleArtifactCollect      WorkspaceHelperRole = "artifact-collect"
	WorkspaceHelperRoleEvidenceLaunch       WorkspaceHelperRole = "evidence-launch"
	WorkspaceHelperRoleEvidenceObserve      WorkspaceHelperRole = "evidence-observe"
	WorkspaceHelperRoleEvidenceTimeout      WorkspaceHelperRole = "evidence-timeout-prepare"
	WorkspaceHelperRoleEvidencePrepare      WorkspaceHelperRole = "evidence-workspace-prepare"
	WorkspaceHelperRoleEvidencePublish      WorkspaceHelperRole = "evidence-workspace-publish"
	WorkspaceHelperRoleEvidenceCacheRestore WorkspaceHelperRole = "evidence-cache-restore"
	WorkspaceHelperRoleEvidenceCacheSave    WorkspaceHelperRole = "evidence-cache-save"
	WorkspaceHelperRoleEvidenceArtifact     WorkspaceHelperRole = "evidence-artifact-collect"
)

func (r WorkspaceHelperRole) EvidenceOperation() ExecutionEvidenceOperation {
	switch r {
	case WorkspaceHelperRoleEvidenceTimeout:
		return EvidenceTimeoutPrepare
	case WorkspaceHelperRoleEvidencePrepare:
		return EvidenceWorkspacePrepare
	case WorkspaceHelperRoleEvidencePublish:
		return EvidenceWorkspacePublish
	case WorkspaceHelperRoleEvidenceCacheRestore:
		return EvidenceCacheRestore
	case WorkspaceHelperRoleEvidenceCacheSave:
		return EvidenceCacheSave
	case WorkspaceHelperRoleEvidenceArtifact:
		return EvidenceArtifactCollect
	default:
		return ""
	}
}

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

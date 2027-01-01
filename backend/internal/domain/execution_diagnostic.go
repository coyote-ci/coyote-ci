package domain

type ExecutionDiagnosticCode string

const (
	DiagnosticWorkspacePrepare       ExecutionDiagnosticCode = "workspace_prepare_failed"
	DiagnosticWorkspacePrepareRetry  ExecutionDiagnosticCode = "workspace_prepare_retry_exhausted"
	DiagnosticWorkspaceHelperTimeout ExecutionDiagnosticCode = "workspace_helper_request_timeout"
	DiagnosticWorkspaceOOM           ExecutionDiagnosticCode = "workspace_prepare_oom"
	DiagnosticWorkspaceSource        ExecutionDiagnosticCode = "workspace_source_checkout_failed"
	DiagnosticWorkspaceRevision      ExecutionDiagnosticCode = "workspace_revision_unavailable"
	DiagnosticWorkspacePublish       ExecutionDiagnosticCode = "workspace_publish_failed"
	DiagnosticWorkspacePublishRetry  ExecutionDiagnosticCode = "workspace_publish_retry_exhausted"
	DiagnosticArtifactCollect        ExecutionDiagnosticCode = "artifact_collection_failed"
	DiagnosticArtifactCollectRetry   ExecutionDiagnosticCode = "artifact_collection_retry_exhausted"
	DiagnosticCacheRestore           ExecutionDiagnosticCode = "cache_restore_failed"
	DiagnosticCacheRestoreWarning    ExecutionDiagnosticCode = "cache_restore_warning"
	DiagnosticCacheSaveWarning       ExecutionDiagnosticCode = "cache_save_warning"
	DiagnosticCommandFailed          ExecutionDiagnosticCode = "command_failed"
	DiagnosticCommandTimeout         ExecutionDiagnosticCode = "command_timeout"
	DiagnosticExecutionDeadline      ExecutionDiagnosticCode = "execution_deadline_exceeded"
	DiagnosticExecutionEvicted       ExecutionDiagnosticCode = "execution_evicted"
	DiagnosticExecutionOOM           ExecutionDiagnosticCode = "execution_oom"
	DiagnosticExecutionConfiguration ExecutionDiagnosticCode = "execution_configuration_invalid"
	DiagnosticTimeoutTool            ExecutionDiagnosticCode = "command_timeout_tool_failed"
)

type ExecutionDiagnostic struct {
	Authoritative  bool                      `json:"authoritative,omitempty"`
	Code           ExecutionDiagnosticCode   `json:"code,omitempty"`
	ExitCode       *int                      `json:"exit_code,omitempty"`
	CommandStarted bool                      `json:"command_started,omitempty"`
	Notices        []ExecutionDiagnosticCode `json:"notices,omitempty"`
}

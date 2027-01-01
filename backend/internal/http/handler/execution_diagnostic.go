package handler

import (
	"fmt"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type executionDiagnosticDefinition struct {
	category, phase, commandState, message, timeoutScope string
	helperExit                                           bool
}

var executionDiagnosticDefinitions = map[domain.ExecutionDiagnosticCode]executionDiagnosticDefinition{
	domain.DiagnosticWorkspacePrepare:         {"infrastructure", "workspace_prepare", "not_started", "Workspace preparation failed. Command did not start.", "", true},
	domain.DiagnosticWorkspacePrepareRetry:    {"infrastructure", "workspace_prepare", "not_started", "Workspace preparation exhausted retries. Command did not start.", "", true},
	domain.DiagnosticWorkspaceHelperTimeout:   {"timeout", "workspace_prepare", "not_started", "A workspace preparation request timed out. Command did not start.", "helper_request", true},
	domain.DiagnosticWorkspaceOOM:             {"infrastructure", "workspace_prepare", "not_started", "The workspace preparation helper ran out of memory. Command did not start.", "", true},
	domain.DiagnosticWorkspaceSource:          {"infrastructure", "workspace_prepare", "not_started", "Could not check out the build source. Command did not start.", "", true},
	domain.DiagnosticWorkspaceRevision:        {"infrastructure", "workspace_prepare", "not_started", "The required workspace revision is unavailable. Command did not start.", "", true},
	domain.DiagnosticWorkspacePublish:         {"infrastructure", "workspace_publish", "unknown", "Workspace publication failed. Command outcome could not be confirmed.", "", true},
	domain.DiagnosticWorkspacePublishRetry:    {"infrastructure", "workspace_publish", "unknown", "Workspace publication exhausted retries. Command outcome could not be confirmed.", "", true},
	domain.DiagnosticArtifactCollect:          {"infrastructure", "artifact_collect", "unknown", "Artifact collection failed. Command outcome could not be confirmed.", "", true},
	domain.DiagnosticArtifactCollectRetry:     {"infrastructure", "artifact_collect", "unknown", "Artifact collection exhausted retries. Command outcome could not be confirmed.", "", true},
	domain.DiagnosticCacheRestore:             {"infrastructure", "cache_restore", "not_started", "The cache restore helper failed. Command did not start.", "", true},
	domain.DiagnosticCommandFailed:            {"command", "command", "started", "Command failed.", "", false},
	domain.DiagnosticCommandTimeout:           {"timeout", "command", "started", "Command timed out.", "command", false},
	domain.DiagnosticExecutionDeadline:        {"timeout", "", "unknown", "Execution deadline exceeded. Command start could not be confirmed.", "execution", false},
	domain.DiagnosticExecutionEvicted:         {"infrastructure", "", "unknown", "The execution workload was evicted. Command outcome could not be confirmed.", "", false},
	domain.DiagnosticExecutionOOM:             {"infrastructure", "", "unknown", "The execution workload ran out of memory. Command outcome could not be confirmed.", "", false},
	domain.DiagnosticExecutionConfiguration:   {"configuration", "setup", "not_started", "Execution configuration is incomplete or invalid. Command did not start.", "", false},
	domain.DiagnosticTimeoutTool:              {"infrastructure", "command_timeout_tool_install", "not_started", "The command timeout helper failed to initialize. Command did not start.", "", true},
	domain.DiagnosticExecutionEvidenceInvalid: {"infrastructure", "", "unknown", "Execution evidence was invalid.", "", false},
	domain.DiagnosticExecutionEvidenceMissing: {"infrastructure", "", "unknown", "Required execution evidence was not recorded.", "", false},
	domain.DiagnosticExecutionInterrupted:     {"infrastructure", "", "unknown", "The execution workload was interrupted.", "", false},
	domain.DiagnosticExecutionSupervisor:      {"infrastructure", "", "unknown", "The execution supervisor failed.", "", false},
	domain.DiagnosticCommandSignaled:          {"command", "command", "started", "Command terminated by a signal.", "", false},
}

func toExecutionDiagnosticResponse(job *domain.ExecutionJob) *api.ExecutionDiagnosticResponse {
	switch job.Status {
	case domain.ExecutionJobStatusCanceled:
		return &api.ExecutionDiagnosticResponse{Code: "execution_canceled", Category: "canceled", CommandState: "unknown", Message: "Execution canceled."}
	case domain.ExecutionJobStatusFailed:
		if evidence := job.Diagnostic; evidence != nil {
			if definition, ok := executionDiagnosticDefinitions[evidence.Code]; ok {
				response := &api.ExecutionDiagnosticResponse{
					Code: string(evidence.Code), Category: definition.category, Phase: definition.phase,
					CommandState: definition.commandState, Message: definition.message, TimeoutScope: definition.timeoutScope,
				}
				if evidence.Authoritative {
					if evidence.CommandStarted || evidence.ExitCode != nil {
						response.CommandState = "started"
					}
					response.CommandExitCode = evidence.ExitCode
					switch evidence.Code {
					case domain.DiagnosticWorkspacePublish:
						response.Message = "Required workspace publication did not complete."
					case domain.DiagnosticArtifactCollect:
						response.Message = "Required artifact collection did not complete."
					case domain.DiagnosticExecutionDeadline:
						response.Message = "The execution workload exceeded its deadline."
					case domain.DiagnosticExecutionEvicted:
						response.Message = "The execution workload was evicted."
					case domain.DiagnosticCommandFailed:
						if evidence.ExitCode != nil {
							response.Message = fmt.Sprintf("Command exited with code %d.", *evidence.ExitCode)
						}
					}
					return response
				}
				if evidence.Code == domain.DiagnosticExecutionDeadline && evidence.CommandStarted {
					response.CommandState = "started"
					response.Message = "Execution deadline exceeded after the command started."
				}
				if code := evidence.ExitCode; code != nil && *code >= 0 && *code <= 255 {
					if definition.helperExit {
						response.HelperExitCode = code
					} else if evidence.Code == domain.DiagnosticCommandFailed {
						response.CommandExitCode = code
						response.Message = fmt.Sprintf("Command exited with code %d.", *code)
					}
				}
				return response
			}
		}
		if job.FailureKind != nil && *job.FailureKind == domain.ExecutionFailureKindWorkspace {
			return &api.ExecutionDiagnosticResponse{Code: "workspace_failed", Category: "unknown", CommandState: "unknown", Message: "Workspace operation failed. Command outcome could not be confirmed."}
		}
		return &api.ExecutionDiagnosticResponse{Code: "execution_failed", Category: "unknown", CommandState: "unknown", Message: "Execution failed. Command outcome could not be confirmed."}
	default:
		return nil
	}
}

func toExecutionNotices(evidence *domain.ExecutionDiagnostic) []api.ExecutionNoticeResponse {
	var notices []api.ExecutionNoticeResponse
	if evidence == nil {
		return nil
	}
	for _, code := range evidence.Notices {
		switch code {
		case domain.DiagnosticCacheRestoreWarning:
			notices = append(notices, api.ExecutionNoticeResponse{Code: string(code), Phase: "cache_restore", Message: "Cache restore did not complete."})
		case domain.DiagnosticCacheSaveWarning:
			notices = append(notices, api.ExecutionNoticeResponse{Code: string(code), Phase: "cache_save", Message: "Cache save did not complete."})
		}
	}
	return notices
}

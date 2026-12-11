package workspace

const PrepareTerminationMessagePath = "/dev/termination-log"

const (
	HelperRetryExhausted = "coyote:retry_exhausted"
	HelperRecovered      = "coyote:recovered"
	HelperCacheWarning   = "coyote:cache_warning"
)

type PrepareDiagnostic string

const (
	PrepareCapabilityFailed         PrepareDiagnostic = "workspace_capability_failed"
	PrepareCapabilityConnectTimeout PrepareDiagnostic = "workspace_capability_connect_timeout"
	PrepareRevisionUnavailable      PrepareDiagnostic = "workspace_revision_unavailable"
	PrepareSourceCheckoutFailed     PrepareDiagnostic = "workspace_source_checkout_failed"
	PrepareDownloadFailed           PrepareDiagnostic = "workspace_archive_download_failed"
	PrepareDownloadConnectTimeout   PrepareDiagnostic = "workspace_archive_connect_timeout"
	PrepareRestoreFailed            PrepareDiagnostic = "workspace_archive_restore_failed"
	PrepareUnexpectedFailure        PrepareDiagnostic = "workspace_prepare_unexpected_failure"
)

func (diagnostic PrepareDiagnostic) Message() string {
	switch diagnostic {
	case PrepareCapabilityFailed:
		return "could not acquire a workspace capability from the internal Coyote server"
	case PrepareCapabilityConnectTimeout:
		return "connection to the internal Coyote server timed out while acquiring a workspace capability"
	case PrepareRevisionUnavailable:
		return "the required workspace revision is unavailable"
	case PrepareSourceCheckoutFailed:
		return "the internal Coyote server could not check out the build source"
	case PrepareDownloadFailed:
		return "could not download the workspace archive from the internal Coyote server"
	case PrepareDownloadConnectTimeout:
		return "connection to the internal Coyote server timed out while downloading the workspace archive"
	case PrepareRestoreFailed:
		return "could not verify or extract the workspace archive"
	case PrepareUnexpectedFailure:
		return "workspace helper terminated unexpectedly"
	default:
		return ""
	}
}

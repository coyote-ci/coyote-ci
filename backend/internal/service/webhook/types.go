package webhook

import "github.com/coyote-ci/coyote-ci/backend/internal/domain"

type WebhookMatchedBuild struct {
	Job   domain.Job
	Build domain.Build
}

type WebhookTriggerInput struct {
	ConnectionID         string
	SCMProvider          string
	EventType            string
	RepositoryOwner      string
	RepositoryName       string
	ProviderRepositoryID string
	RepositoryURL        string
	RawRef               string
	Ref                  string
	RefType              string
	RefName              string
	Deleted              bool
	CommitSHA            string
	PullRequest          *domain.PullRequestSnapshot
	DeliveryID           string
	Actor                string
	InstallationID       string
}

type WebhookTriggerResult struct {
	SCMProvider   string
	EventType     string
	RepositoryURL string
	RawRef        string
	Ref           string
	RefType       string
	RefName       string
	Deleted       bool
	CommitSHA     string
	MatchedJobs   int
	NoMatchReason *string
	Builds        []WebhookMatchedBuild
	Diagnostics   WebhookTriggerDiagnostics
}

type WebhookTriggerOutcome string

const (
	TriggerRepositoryNotFound         WebhookTriggerOutcome = "repository_association_not_found"
	TriggerRepositoryDisabled         WebhookTriggerOutcome = "repository_disabled"
	TriggerNoEligibleJobs             WebhookTriggerOutcome = "no_eligible_jobs"
	TriggerRefFiltered                WebhookTriggerOutcome = "ref_filtered"
	TriggerRepositoryResolutionFailed WebhookTriggerOutcome = "repository_resolution_failed"
	TriggerJobLookupFailed            WebhookTriggerOutcome = "job_lookup_failed"
	TriggerInputInvalid               WebhookTriggerOutcome = "trigger_input_invalid"
	TriggerBuildCreationFailed        WebhookTriggerOutcome = "build_creation_failed"
)

type WebhookTriggerDiagnostics struct {
	Outcome                WebhookTriggerOutcome
	RegisteredRepositoryID string
	EligibleJobs           *int
	FilterCounts           map[WebhookFilterDecisionReason]int
}

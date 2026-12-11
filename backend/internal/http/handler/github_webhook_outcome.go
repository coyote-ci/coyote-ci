package handler

import (
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	webhooksvc "github.com/coyote-ci/coyote-ci/backend/internal/service/webhook"
	"github.com/google/uuid"
)

type githubWebhookOutcome struct {
	level, code, stage           string
	status                       int
	eventType, correlationID     string
	deliveryID, registrationID   string
	installationID, connectionID string
	providerRepositoryID         string
	registeredRepositoryID       string
	eligibleJobs, matchedJobs    *int
	createdBuilds                *int
	filterCounts                 map[webhooksvc.WebhookFilterDecisionReason]int
	partial                      bool
	ledgerUpdateFailure          webhooksvc.DeliveryStage
}

func newGitHubWebhookOutcome(eventType string, deliveryID string) githubWebhookOutcome {
	result := githubWebhookOutcome{
		level: "ERROR", code: "processing_interrupted", stage: "request", status: 500,
		eventType: "other", correlationID: uuid.NewString(),
	}
	switch eventType {
	case "push", "pull_request", "ping", "installation", "installation_repositories":
		result.eventType = eventType
	case "":
		result.eventType = "unknown"
	}
	if len(deliveryID) == 36 {
		if id, parseErr := uuid.Parse(deliveryID); parseErr == nil && strings.EqualFold(id.String(), deliveryID) {
			result.deliveryID = id.String()
		}
	}
	return result
}

func (outcome *githubWebhookOutcome) set(level string, code string, stage string, status int) {
	outcome.level, outcome.code, outcome.stage, outcome.status = level, code, stage, status
}

func (outcome *githubWebhookOutcome) applyIngress(result webhooksvc.DeliveryIngressResult, failed bool) {
	trigger := result.Trigger
	diagnostics := trigger.Diagnostics
	outcome.registeredRepositoryID = diagnostics.RegisteredRepositoryID
	outcome.eligibleJobs = diagnostics.EligibleJobs
	outcome.filterCounts = diagnostics.FilterCounts
	outcome.ledgerUpdateFailure = result.BestEffortFailureStage
	created := len(trigger.Builds)
	if !failed || diagnostics.EligibleJobs != nil || result.FailureStage == webhooksvc.DeliveryStageMarkIgnored {
		outcome.matchedJobs = &trigger.MatchedJobs
		if created > 0 || diagnostics.Outcome != webhooksvc.TriggerBuildCreationFailed {
			outcome.createdBuilds = &created
		}
	}
	outcome.partial = failed && (created > 0 || trigger.MatchedJobs > 0)
	if result.FailureStage != "" {
		outcome.set("ERROR", "delivery_state_failed", string(result.FailureStage), http.StatusInternalServerError)
		return
	}
	if failed {
		code, stage := string(diagnostics.Outcome), "trigger"
		switch diagnostics.Outcome {
		case webhooksvc.TriggerRepositoryResolutionFailed:
			stage = "repository"
		case webhooksvc.TriggerJobLookupFailed:
			stage = "job_lookup"
		case webhooksvc.TriggerBuildCreationFailed:
			stage = "build_creation"
		case webhooksvc.TriggerInputInvalid:
			stage = "trigger_input"
		default:
			code = "trigger_failed"
		}
		outcome.set("ERROR", code, stage, http.StatusInternalServerError)
		return
	}
	switch diagnostics.Outcome {
	case webhooksvc.TriggerRepositoryNotFound, webhooksvc.TriggerRepositoryDisabled:
		outcome.set("WARN", string(diagnostics.Outcome), "repository", http.StatusOK)
	case webhooksvc.TriggerNoEligibleJobs:
		outcome.set("INFO", string(diagnostics.Outcome), "job_lookup", http.StatusOK)
	case webhooksvc.TriggerRefFiltered:
		outcome.set("INFO", string(diagnostics.Outcome), "job_matching", http.StatusOK)
	default:
		if created > 0 {
			outcome.set("INFO", "builds_queued", "build_creation", http.StatusOK)
		} else {
			outcome.set("INFO", "no_matching_job", "job_matching", http.StatusOK)
		}
	}
}

func (outcome githubWebhookOutcome) emit(startedAt time.Time) {
	if outcome.ledgerUpdateFailure != "" {
		outcome.level = "ERROR"
	}
	fields := []string{
		outcome.level, "github_webhook_outcome", "provider=github", "event_type=" + outcome.eventType,
		"outcome=" + outcome.code, "stage=" + outcome.stage, "http_status=" + strconv.Itoa(outcome.status),
		"duration_ms=" + strconv.FormatInt(time.Since(startedAt).Milliseconds(), 10),
		"correlation_id=" + outcome.correlationID,
	}
	for _, field := range []struct{ name, value string }{
		{"delivery_id", outcome.deliveryID}, {"registration_id", outcome.registrationID},
		{"installation_id", outcome.installationID}, {"connection_id", outcome.connectionID},
		{"provider_repository_id", outcome.providerRepositoryID},
		{"registered_repository_id", outcome.registeredRepositoryID},
	} {
		if safeWebhookLogID(field.value) {
			fields = append(fields, field.name+"="+field.value)
		}
	}
	for _, field := range []struct {
		name  string
		count *int
	}{
		{"eligible_jobs", outcome.eligibleJobs}, {"matched_jobs", outcome.matchedJobs}, {"created_builds", outcome.createdBuilds},
	} {
		if field.count != nil {
			fields = append(fields, field.name+"="+strconv.Itoa(*field.count))
		}
	}
	for _, reason := range []webhooksvc.WebhookFilterDecisionReason{
		webhooksvc.WebhookFilterDecisionDeletedRef, webhooksvc.WebhookFilterDecisionUnsupportedRefType,
		webhooksvc.WebhookFilterDecisionFilteredBranch, webhooksvc.WebhookFilterDecisionFilteredTag, webhooksvc.WebhookFilterDecisionFilteredByMode,
	} {
		if count := outcome.filterCounts[reason]; count > 0 {
			fields = append(fields, "filter_"+string(reason)+"="+strconv.Itoa(count))
		}
	}
	if outcome.partial {
		fields = append(fields, "partial=true")
	}
	if outcome.ledgerUpdateFailure != "" {
		fields = append(fields, "ledger_update_failed=true", "ledger_update_stage="+string(outcome.ledgerUpdateFailure))
	}
	log.Print(strings.Join(fields, " "))
}

func safeWebhookLogID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for _, char := range value {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '-', char == '_':
		default:
			return false
		}
	}
	return true
}

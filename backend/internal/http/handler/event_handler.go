package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	webhooksvc "github.com/coyote-ci/coyote-ci/backend/internal/service/webhook"
	githubwebhook "github.com/coyote-ci/coyote-ci/backend/internal/webhook/github"
)

type EventHandler struct {
	jobService     *service.JobService
	webhookService *webhooksvc.DeliveryIngressService
	metrics        observability.WebhookIngressMetrics
	githubResolver webhooksvc.GitHubWebhookConnectionResolver
}

func NewEventHandler(jobService *service.JobService, webhookService *webhooksvc.DeliveryIngressService, metrics observability.WebhookIngressMetrics, githubResolver webhooksvc.GitHubWebhookConnectionResolver) *EventHandler {
	if metrics == nil {
		metrics = observability.NewNoopWebhookIngressMetrics()
	}
	return &EventHandler{jobService: jobService, webhookService: webhookService, metrics: metrics, githubResolver: githubResolver}
}

// IngestPushEvent godoc
// @Summary Ingest push event
// @Description Triggers builds for matching enabled jobs configured for push events.
// @Tags events
// @Accept json
// @Produce json
// @Param request body api.PushEventRequest true "Push event payload"
// @Success 200 {object} api.PushEventEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Router /events/push [post]
func (h *EventHandler) IngestPushEvent(w http.ResponseWriter, r *http.Request) {
	var req api.PushEventRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}

	result, err := h.jobService.TriggerPushEvent(r.Context(), service.PushEventInput{
		RepositoryURL: req.RepositoryURL,
		Ref:           req.Ref,
		CommitSHA:     req.CommitSHA,
	})
	if err != nil {
		if isBadRequestError(err) {
			writeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	builds := make([]api.PushEventMatchedJob, 0, len(result.Builds))
	for _, item := range result.Builds {
		builds = append(builds, api.PushEventMatchedJob{
			JobID:       item.Job.ID,
			JobName:     item.Job.Name,
			BuildID:     item.Build.ID,
			BuildStatus: string(item.Build.Status),
		})
	}

	writeDataJSON(w, http.StatusOK, api.PushEventResponse{
		RepositoryURL: result.RepositoryURL,
		Ref:           result.Ref,
		CommitSHA:     result.CommitSHA,
		MatchedJobs:   result.MatchedJobs,
		CreatedBuilds: len(result.Builds),
		Builds:        builds,
	})
}

// IngestGitHubWebhook godoc
// @Summary Ingest GitHub webhook
// @Description Verifies a GitHub App registration-specific webhook signature, resolves the installation connection, and triggers builds for matching jobs on push events.
// @Tags webhooks
// @Produce json
// @Success 200 {object} api.PushEventEnvelope
// @Success 202 {object} api.PushEventEnvelope
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 503 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Param registrationID path string true "GitHub App registration ID"
// @Router /webhooks/github/apps/{registrationID} [post]
func (h *EventHandler) IngestGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	provider := "github"
	eventType := strings.ToLower(strings.TrimSpace(r.Header.Get("X-GitHub-Event")))
	deliveryID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	ctx := webhooksvc.WithWebhookLogContext(r.Context(), webhooksvc.WebhookLogContext{Provider: provider})
	record := newGitHubWebhookOutcome(eventType, deliveryID)
	reject := func(status int, level string, code string, stage string, responseCode string, message string) {
		record.set(level, code, stage, status)
		writeErrorJSON(w, status, responseCode, message)
	}
	outcome := observability.WebhookOutcomeFailedProcessing
	defer func() {
		h.metrics.ObserveIngressDuration(provider, eventType, outcome, time.Since(startedAt))
		record.emit(startedAt)
	}()

	h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeDeliveriesReceived)

	if h.webhookService == nil {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		reject(http.StatusInternalServerError, "ERROR", "ingress_unconfigured", "request", "internal_error", "webhook service not configured")
		return
	}
	registrationID := strings.TrimSpace(chi.URLParam(r, "registrationID"))
	if registrationID == "" {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		reject(http.StatusNotFound, "WARN", "registration_not_found", "registration", "not_found", "github app registration not found")
		return
	}
	if eventType == "" || deliveryID == "" {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		reject(http.StatusBadRequest, "WARN", "missing_headers", "request", "invalid_request", "missing required github webhook headers")
		return
	}
	if h.githubResolver == nil {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		reject(http.StatusInternalServerError, "ERROR", "ingress_unconfigured", "registration", "internal_error", "webhook identity resolver not configured")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1024*1024))
	if err != nil {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		reject(http.StatusBadRequest, "WARN", "body_read_failed", "request", "invalid_request", "invalid request body")
		return
	}
	secret, secretErr := h.githubResolver.ResolveRegistrationSecret(ctx, registrationID)
	if secretErr != nil {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		if errors.Is(secretErr, webhooksvc.ErrGitHubWebhookRegistrationNotFound) {
			reject(http.StatusNotFound, "WARN", "registration_not_found", "registration", "not_found", "github app registration not found")
			return
		}
		code := "registration_lookup_failed"
		if errors.Is(secretErr, webhooksvc.ErrGitHubWebhookSecretUnavailable) {
			code = "webhook_secret_unavailable"
		}
		reject(http.StatusServiceUnavailable, "ERROR", code, "registration", "misconfigured", "github webhook configuration is unavailable")
		return
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		reject(http.StatusServiceUnavailable, "ERROR", "webhook_secret_unavailable", "registration", "misconfigured", "github webhook configuration is unavailable")
		return
	}
	if !githubwebhook.VerifySignature(secret, body, r.Header.Get("X-Hub-Signature-256")) {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeInvalidSignature)
		outcome = observability.WebhookOutcomeInvalidSignature
		reject(http.StatusUnauthorized, "WARN", "invalid_signature", "signature", "unauthorized", "invalid signature")
		return
	}
	record.registrationID = registrationID

	envelope, envelopeErr := githubwebhook.ParseAppEnvelope(body)
	if envelopeErr != nil {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		reject(http.StatusBadRequest, "WARN", "invalid_installation_envelope", "installation", "invalid_request", "invalid github webhook payload")
		return
	}
	record.installationID = envelope.InstallationID
	connection, connectionErr := h.githubResolver.ResolveConnection(ctx, registrationID, envelope.InstallationID)
	if connectionErr != nil {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		code := "installation_lookup_failed"
		if errors.Is(connectionErr, webhooksvc.ErrGitHubWebhookConnectionIncompatible) {
			code = "installation_connection_incompatible"
		}
		reject(http.StatusInternalServerError, "ERROR", code, "installation", "internal_error", "internal server error")
		return
	}
	if connection.Found {
		record.connectionID = connection.ConnectionID
	}
	trigger := webhooksvc.WebhookTriggerInput{ConnectionID: connection.ConnectionID, SCMProvider: provider, EventType: eventType, DeliveryID: deliveryID, InstallationID: envelope.InstallationID}
	if !connection.Found || !connection.Enabled {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeNoMatchingJob)
		outcome = observability.WebhookOutcomeNoMatchingJob
		code := "installation_connection_not_found"
		if connection.Found {
			code = "installation_connection_disabled"
		}
		record.set("WARN", code, "installation", http.StatusOK)
		writeDataJSON(w, http.StatusOK, api.PushEventResponse{MatchedJobs: 0, CreatedBuilds: 0, Builds: []api.PushEventMatchedJob{}})
		return
	}
	claim, deliveryErr := h.webhookService.RegisterReceived(ctx, provider, deliveryID, eventType)
	if deliveryErr != nil {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		code := "delivery_claim_failed"
		if claim.FailureStage == webhooksvc.DeliveryStageDuplicateLookup {
			code = "duplicate_lookup_failed"
		}
		reject(http.StatusInternalServerError, "ERROR", code, string(claim.FailureStage), "internal_error", "internal server error")
		return
	}
	if claim.Duplicate {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeDuplicate)
		outcome = observability.WebhookOutcomeDuplicate
		record.set("INFO", "duplicate_delivery", "delivery_claim", http.StatusOK)
		record.ledgerUpdateFailure = claim.BestEffortFailureStage
		writeDataJSON(w, http.StatusOK, api.PushEventResponse{MatchedJobs: 0, CreatedBuilds: 0, Builds: []api.PushEventMatchedJob{}, Duplicate: true})
		return
	}
	delivery := claim.Delivery
	if eventType != "push" && eventType != "pull_request" {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeUnsupportedEvent)
		outcome = observability.WebhookOutcomeUnsupportedEvent
		if _, markErr := h.webhookService.MarkUnsupported(ctx, delivery, "unsupported event", trigger); markErr != nil {
			h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
			reject(http.StatusInternalServerError, "ERROR", "delivery_state_failed", "mark_unsupported", "internal_error", "internal server error")
			return
		}
		record.set("INFO", "unsupported_event", "event", http.StatusAccepted)
		writeDataJSON(w, http.StatusAccepted, api.PushEventResponse{MatchedJobs: 0, CreatedBuilds: 0, Builds: []api.PushEventMatchedJob{}})
		return
	}
	if eventType == "pull_request" {
		pullRequestEvent, parseErr := githubwebhook.ParsePullRequestEvent(r.Header, body)
		if parseErr != nil {
			h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
			if _, markErr := h.webhookService.MarkFailed(ctx, delivery, "invalid github webhook payload"); markErr != nil {
				record.ledgerUpdateFailure = webhooksvc.DeliveryStageMarkFailed
			}
			reject(http.StatusBadRequest, "WARN", "invalid_event_payload", "event", "invalid_request", "invalid github webhook payload")
			return
		}
		record.providerRepositoryID = pullRequestEvent.ProviderRepositoryID
		if !pullRequestEvent.SupportedAction || !pullRequestEvent.SameRepository {
			h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeUnsupportedEvent)
			outcome = observability.WebhookOutcomeUnsupportedEvent
			reason := "unsupported pull request action"
			code := "unsupported_pr_action"
			if pullRequestEvent.SupportedAction {
				reason = "pull request head repository is unsupported"
				code = "unsupported_pr_head_repository"
			}
			if _, markErr := h.webhookService.MarkUnsupported(ctx, delivery, reason, trigger); markErr != nil {
				reject(http.StatusInternalServerError, "ERROR", "delivery_state_failed", "mark_unsupported", "internal_error", "internal server error")
				return
			}
			record.set("INFO", code, "event", http.StatusAccepted)
			writeDataJSON(w, http.StatusAccepted, api.PushEventResponse{MatchedJobs: 0, CreatedBuilds: 0, Builds: []api.PushEventMatchedJob{}})
			return
		}
		trigger = webhooksvc.WebhookTriggerInput{
			ConnectionID:         connection.ConnectionID,
			SCMProvider:          provider,
			EventType:            pullRequestEvent.EventType,
			RepositoryOwner:      pullRequestEvent.RepositoryOwner,
			RepositoryName:       pullRequestEvent.RepositoryName,
			ProviderRepositoryID: pullRequestEvent.ProviderRepositoryID,
			RepositoryURL:        pullRequestEvent.RepositoryURL,
			RawRef:               pullRequestEvent.RawRef,
			Ref:                  pullRequestEvent.Ref,
			RefType:              pullRequestEvent.RefType,
			RefName:              pullRequestEvent.RefName,
			CommitSHA:            pullRequestEvent.CommitSHA,
			PullRequest:          pullRequestEvent.PullRequest,
			DeliveryID:           pullRequestEvent.DeliveryID,
			Actor:                pullRequestEvent.Actor,
			InstallationID:       pullRequestEvent.InstallationID,
		}
	} else {
		pushEvent, parseErr := githubwebhook.ParsePushEvent(r.Header, body)
		if parseErr != nil {
			h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
			if _, markErr := h.webhookService.MarkFailed(ctx, delivery, "invalid github webhook payload"); markErr != nil {
				record.ledgerUpdateFailure = webhooksvc.DeliveryStageMarkFailed
			}
			reject(http.StatusBadRequest, "WARN", "invalid_event_payload", "event", "invalid_request", "invalid github webhook payload")
			return
		}
		trigger = webhooksvc.WebhookTriggerInput{
			ConnectionID:         connection.ConnectionID,
			SCMProvider:          provider,
			EventType:            pushEvent.EventType,
			RepositoryOwner:      pushEvent.RepositoryOwner,
			RepositoryName:       pushEvent.RepositoryName,
			ProviderRepositoryID: pushEvent.ProviderRepositoryID,
			RepositoryURL:        pushEvent.RepositoryURL,
			RawRef:               pushEvent.RawRef,
			Ref:                  pushEvent.Ref,
			RefType:              pushEvent.RefType,
			RefName:              pushEvent.RefName,
			Deleted:              pushEvent.Deleted,
			CommitSHA:            pushEvent.CommitSHA,
			DeliveryID:           pushEvent.DeliveryID,
			Actor:                pushEvent.Actor,
			InstallationID:       pushEvent.InstallationID,
		}
	}

	record.providerRepositoryID = trigger.ProviderRepositoryID
	ingressResult, triggerErr := h.webhookService.ProcessVerifiedEvent(ctx, delivery, trigger)
	record.applyIngress(ingressResult, triggerErr != nil)
	if triggerErr != nil {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeFailedProcessing)
		if eventType == "push" && isBadRequestError(triggerErr) {
			record.status = http.StatusBadRequest
			if ingressResult.Trigger.Diagnostics.Outcome == webhooksvc.TriggerInputInvalid {
				record.level = "WARN"
			}
			writeErrorJSON(w, http.StatusBadRequest, "invalid_request", triggerErr.Error())
			return
		}
		writeErrorJSON(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	if ingressResult.Trigger.MatchedJobs == 0 {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeNoMatchingJob)
		outcome = observability.WebhookOutcomeNoMatchingJob
	} else {
		h.metrics.IncOutcome(provider, eventType, observability.WebhookOutcomeBuildQueued)
		outcome = observability.WebhookOutcomeBuildQueued
	}

	builds := make([]api.PushEventMatchedJob, 0, len(ingressResult.Trigger.Builds))
	for _, item := range ingressResult.Trigger.Builds {
		builds = append(builds, api.PushEventMatchedJob{
			JobID:       item.Job.ID,
			JobName:     item.Job.Name,
			BuildID:     item.Build.ID,
			BuildStatus: string(item.Build.Status),
		})
	}

	writeDataJSON(w, http.StatusOK, api.PushEventResponse{
		RepositoryURL: ingressResult.Trigger.RepositoryURL,
		Ref:           ingressResult.Trigger.Ref,
		CommitSHA:     ingressResult.Trigger.CommitSHA,
		MatchedJobs:   ingressResult.Trigger.MatchedJobs,
		CreatedBuilds: len(ingressResult.Trigger.Builds),
		Builds:        builds,
	})
}

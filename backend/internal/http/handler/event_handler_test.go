package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/observability"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	repositorymemory "github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
	webhooksvc "github.com/coyote-ci/coyote-ci/backend/internal/service/webhook"
)

func TestEventHandler_IngestPushEvent(t *testing.T) {
	buildRepo := repositorymemory.NewBuildRepository()
	jobRepo := repositorymemory.NewJobRepository()
	buildSvc := buildsvc.NewBuildService(buildRepo, nil, nil)
	jobSvc := service.NewJobService(jobRepo, buildSvc)
	webhookSvc := webhooksvc.NewDeliveryIngressService(repositorymemory.NewWebhookDeliveryRepository(), jobSvc)
	h := NewEventHandler(jobSvc, webhookSvc, observability.NewNoopWebhookIngressMetrics(), testGitHubWebhookResolver{})

	_, err := jobSvc.CreateJob(context.Background(), service.CreateJobInput{
		ProjectID:     "project-1",
		Name:          "backend-ci",
		RepositoryURL: "https://github.com/example/backend.git",
		DefaultRef:    "main",
		PushEnabled:   boolPtr(true),
		PushBranch:    strPtr("main"),
		PipelineYAML:  "version: 1\nsteps:\n  - name: test\n    run: go test ./...\n",
		Enabled:       boolPtr(true),
	})
	if err != nil {
		t.Fatalf("create job failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/events/push", bytes.NewBufferString(`{"repository_url":"https://github.com/example/backend.git","ref":"refs/heads/main","commit_sha":"abc123"}`))
	res := httptest.NewRecorder()
	h.IngestPushEvent(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d body=%s", http.StatusOK, res.Code, res.Body.String())
	}

	data := decodeDataMap(t, res)
	if data["matched_jobs"] != float64(1) {
		t.Fatalf("expected matched_jobs=1, got %v", data["matched_jobs"])
	}
	if data["created_builds"] != float64(1) {
		t.Fatalf("expected created_builds=1, got %v", data["created_builds"])
	}
	if data["ref"] != "main" {
		t.Fatalf("expected normalized ref main, got %v", data["ref"])
	}
}

func TestEventHandler_IngestPushEvent_BadRequest(t *testing.T) {
	buildRepo := repositorymemory.NewBuildRepository()
	jobRepo := repositorymemory.NewJobRepository()
	jobSvc := service.NewJobService(jobRepo, buildsvc.NewBuildService(buildRepo, nil, nil))
	h := NewEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(repositorymemory.NewWebhookDeliveryRepository(), jobSvc), observability.NewNoopWebhookIngressMetrics(), testGitHubWebhookResolver{})

	req := httptest.NewRequest(http.MethodPost, "/events/push", bytes.NewBufferString(`{"repository_url":"","ref":"","commit_sha":""}`))
	res := httptest.NewRecorder()
	h.IngestPushEvent(res, req)

	if res.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, res.Code)
	}
}

func TestEventHandler_IngestGitHubWebhook_IdempotentDuplicateNoSecondBuild(t *testing.T) {
	buildRepo := repositorymemory.NewBuildRepository()
	jobRepo := repositorymemory.NewJobRepository()
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	buildSvc := buildsvc.NewBuildService(buildRepo, nil, nil)
	jobSvc := service.NewJobService(jobRepo, buildSvc)
	webhookSvc := webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc)
	metrics := observability.NewInMemoryWebhookIngressMetrics()
	webhookSvc.SetMetrics(metrics)
	registrations := testWebhookRegistrations()
	connections, ctx := configureWebhookSCM(t, jobRepo, buildRepo, registrations)
	h := newTestGitHubEventHandler(jobSvc.WithSCMProjectAccess(connections), webhookSvc, metrics, "secret", registrations)

	input := service.CreateJobInput{
		ProjectID:     testWebhookProjectID,
		Name:          "backend-ci",
		RepositoryURL: "https://github.com/example/backend.git",
		DefaultRef:    "main",
		PushEnabled:   boolPtr(true),
		PushBranch:    strPtr("main"),
		PipelineYAML:  "version: 1\nsteps:\n  - name: test\n    run: go test ./...\n",
		Enabled:       boolPtr(true),
	}
	job, err := jobSvc.CreateJob(t.Context(), input)
	if err != nil {
		t.Fatalf("create job failed: %v", err)
	}
	staging := input
	staging.RepositoryURL, staging.Name, staging.RepositoryID, staging.PushEnabled = "", "staging", testWebhookRepositoryID, boolPtr(false)
	if _, createErr := jobSvc.CreateJob(ctx, staging); createErr != nil {
		t.Fatal(createErr)
	}
	baseline, err := buildRepo.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	body := []byte(`{
		"ref":"refs/heads/main",
		"after":"abc123",
		"installation":{"id":999},
		"repository":{
			"id":1001,
			"name":"backend",
			"html_url":"https://github.com/example/backend",
			"owner":{"login":"example"}
		},
		"sender":{"login":"octocat"}
	}`)
	sig := githubTestSignature("secret", body)

	deliver := func(id string, want map[string]string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-GitHub-Delivery", id)
		req.Header.Set("X-Hub-Signature-256", sig)

		res := httptest.NewRecorder()
		assertGitHubOutcome(t, res, want, func() { ingestTestGitHubWebhook(h, res, req) })
		if res.Code != http.StatusOK {
			t.Fatalf("delivery %s: got %d body=%s", id, res.Code, res.Body.String())
		}
		return decodeDataMap(t, res)
	}
	if data := deliver("before-binding", map[string]string{"outcome": "no_eligible_jobs", "eligible_jobs": "0", "matched_jobs": "0", "created_builds": "0"}); data["matched_jobs"] != float64(0) || data["created_builds"] != float64(0) {
		t.Fatalf("URL-only job or push-disabled sibling matched: %v", data)
	}
	if _, updateErr := jobSvc.UpdateJob(ctx, job.ID, service.UpdateJobInput{RepositoryIDSet: true, RepositoryID: strPtr(testWebhookRepositoryID)}); updateErr != nil {
		t.Fatal(updateErr)
	}
	if data := deliver("delivery-1", map[string]string{"outcome": "builds_queued", "eligible_jobs": "1", "matched_jobs": "1", "created_builds": "1"}); data["matched_jobs"] != float64(1) || data["created_builds"] != float64(1) {
		t.Fatalf("expected only bound push-enabled job: %v", data)
	}
	if data := deliver("delivery-1", map[string]string{"outcome": "duplicate_delivery", "eligible_jobs": "", "matched_jobs": "", "created_builds": ""}); data["duplicate"] != true {
		t.Fatalf("expected duplicate delivery: %v", data)
	}
	if revokeErr := connections.RevokeProjectAudited(ctx, testWebhookProjectID, testWebhookConnectionID, time.Now()); revokeErr != nil {
		t.Fatal(revokeErr)
	}
	deliver("denied-delivery", map[string]string{"outcome": "no_eligible_jobs", "eligible_jobs": "1", "matched_jobs": "0", "created_builds": "0"})
	if denied, lookupErr := deliveryRepo.GetByProviderDeliveryID(ctx, "github", "denied-delivery"); lookupErr != nil || denied.Status != domain.WebhookDeliveryStatusIgnoredNoMatch {
		t.Fatalf("denied delivery was not terminal: %+v, %v", denied, lookupErr)
	}

	builds, err := buildRepo.List(context.Background())
	if err != nil {
		t.Fatalf("list builds failed: %v", err)
	}
	if len(builds) != len(baseline)+1 {
		t.Fatalf("expected one new build, got %d", len(builds)-len(baseline))
	}
	for _, build := range builds {
		if slices.ContainsFunc(baseline, func(existing domain.Build) bool { return existing.ID == build.ID }) {
			continue
		}
		if build.JobID == nil || *build.JobID != job.ID || build.SourceSHA == nil || *build.SourceSHA != "abc123" || build.CommitSHA == nil || *build.CommitSHA != "abc123" {
			t.Fatalf("wrong queued job or source: %+v", build)
		}
	}

	delivery, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-1")
	if err != nil {
		t.Fatalf("expected delivery ledger record, got err=%v", err)
	}
	if delivery.Status != domain.WebhookDeliveryStatusDuplicate {
		t.Fatalf("expected duplicate status after replay, got %q", delivery.Status)
	}
	if got := metrics.OutcomeCount("github", "push", observability.WebhookOutcomeDuplicate); got != 1 {
		t.Fatalf("expected duplicate metric count 1, got %d", got)
	}
	if got := metrics.OutcomeCount("github", "push", observability.WebhookOutcomeDeliveriesVerified); got != 3 {
		t.Fatalf("expected deliveries_verified metric count 3, got %d", got)
	}
	if got := metrics.OutcomeCount("github", "push", observability.WebhookOutcomeBuildQueued); got != 1 {
		t.Fatalf("expected build_queued metric count 1, got %d", got)
	}
	if got := metrics.DurationSampleCount("github", "push", observability.WebhookOutcomeDuplicate); got != 1 {
		t.Fatalf("expected one duplicate duration sample, got %d", got)
	}
	if _, _, grantErr := connections.GrantProjectAudited(ctx, domain.SCMProjectConnectionGrant{ProjectID: testWebhookProjectID, ConnectionID: testWebhookConnectionID, CreatedAt: time.Now().UTC()}); grantErr != nil {
		t.Fatal(grantErr)
	}
	if data := deliver("denied-delivery", map[string]string{"outcome": "duplicate_delivery"}); data["duplicate"] != true {
		t.Fatalf("denied delivery replayed after grant restoration: %v", data)
	}
}

func TestEventHandler_IngestGitHubWebhook_PullRequestQueuesEnabledJobAndDeduplicates(t *testing.T) {
	buildRepo := repositorymemory.NewBuildRepository()
	jobRepo := repositorymemory.NewJobRepository()
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	buildSvc := buildsvc.NewBuildService(buildRepo, nil, nil)
	jobSvc := service.NewJobService(jobRepo, buildSvc)
	webhookSvc := webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc)
	registrations := testWebhookRegistrations()
	connections, ctx := configureWebhookSCM(t, jobRepo, buildRepo, registrations)
	h := newTestGitHubEventHandler(jobSvc.WithSCMProjectAccess(connections), webhookSvc, observability.NewNoopWebhookIngressMetrics(), "secret", registrations)

	job, err := jobSvc.CreateJob(ctx, service.CreateJobInput{
		ProjectID:          testWebhookProjectID,
		Name:               "pull-request-ci",
		RepositoryID:       testWebhookRepositoryID,
		DefaultRef:         "main",
		PullRequestEnabled: boolPtr(true),
		PushBranch:         strPtr("main"),
		PipelineYAML:       "version: 1\nsteps:\n  - name: test\n    run: go test ./...\n",
		Enabled:            boolPtr(true),
	})
	if err != nil {
		t.Fatalf("create pull-request job failed: %v", err)
	}

	body := []byte(`{"action":"synchronize","installation":{"id":999},"repository":{"id":1001,"name":"backend","html_url":"https://github.com/example/backend","owner":{"login":"example"}},"pull_request":{"number":42,"html_url":"https://github.example.com/example/backend/pull/42","base":{"ref":"main","sha":"base-sha"},"head":{"ref":"feature/pr-42","sha":"head-sha","repo":{"id":1001}}},"sender":{"login":"octocat"}}`)
	signature := githubTestSignature("secret", body)
	for attempt := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-GitHub-Delivery", "delivery-pr-1")
		req.Header.Set("X-Hub-Signature-256", signature)
		res := httptest.NewRecorder()
		want := map[string]string{"event_type": "pull_request", "outcome": "builds_queued", "created_builds": "1"}
		if attempt > 0 {
			want = map[string]string{"event_type": "pull_request", "outcome": "duplicate_delivery"}
		}
		assertGitHubOutcome(t, res, want, func() { ingestTestGitHubWebhook(h, res, req) })
		if res.Code != http.StatusOK {
			t.Fatalf("expected status %d on attempt %d, got %d body=%s", http.StatusOK, attempt+1, res.Code, res.Body.String())
		}
		data := decodeDataMap(t, res)
		if attempt == 0 {
			if data["matched_jobs"] != float64(1) || data["created_builds"] != float64(1) || data["commit_sha"] != "head-sha" || data["ref"] != "feature/pr-42" {
				t.Fatalf("expected queued pull-request build response, got %v", data)
			}
		} else if duplicate, _ := data["duplicate"].(bool); !duplicate {
			t.Fatalf("expected duplicate pull-request delivery response, got %v", data)
		}
	}

	builds, listErr := buildRepo.List(context.Background())
	if listErr != nil {
		t.Fatalf("list builds failed: %v", listErr)
	}
	webhookIndex := slices.IndexFunc(builds, func(build domain.Build) bool { return build.Trigger.Kind == domain.BuildTriggerKindWebhook })
	if len(builds) != 2 || webhookIndex == -1 {
		t.Fatalf("expected the initial build and one queued pull-request build, got %d", len(builds))
	}
	build := builds[webhookIndex]
	if build.JobID == nil || *build.JobID != job.ID {
		t.Fatalf("pull-request build does not belong to %s", job.ID)
	}
	if build.CommitSHA == nil || *build.CommitSHA != "head-sha" || build.SourceSHA == nil || *build.SourceSHA != "head-sha" {
		t.Fatalf("expected persisted pull-request head SHA, got %+v", build)
	}
	if build.Trigger.CommitSHA == nil || *build.Trigger.CommitSHA != "head-sha" || build.Trigger.PullRequest == nil || build.Trigger.PullRequest.Number != 42 || build.Trigger.PullRequest.BaseSHA != "base-sha" || build.Trigger.PullRequest.HeadSHA != "head-sha" || build.Trigger.PullRequest.SourceMode != domain.PullRequestSourceModeHead {
		t.Fatalf("expected persisted pull-request snapshot and head trigger SHA, got %+v", build.Trigger)
	}
	if build.RegisteredRepositoryID == nil || *build.RegisteredRepositoryID != testWebhookRepositoryID || build.SCMConnectionID == nil || *build.SCMConnectionID != testWebhookConnectionID || build.ProviderRepositoryID == nil || *build.ProviderRepositoryID != "1001" {
		t.Fatalf("expected persisted repository identity snapshot, got %+v", build)
	}
}

func TestEventHandler_IngestGitHubWebhook_PullRequestNoMatchRecorded(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	h := newTestGitHubEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc), observability.NewNoopWebhookIngressMetrics(), "secret")
	body := []byte(`{"action":"opened","installation":{"id":999},"repository":{"id":1001,"name":"backend","owner":{"login":"example"}},"pull_request":{"number":42,"html_url":"https://github.example.com/example/backend/pull/42","base":{"ref":"main","sha":"base-sha"},"head":{"ref":"feature","sha":"head-sha","repo":{"id":1001}}}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", "delivery-pr-no-match")
	req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))

	res := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d body=%s", http.StatusOK, res.Code, res.Body.String())
	}
	delivery, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-pr-no-match")
	if err != nil {
		t.Fatalf("expected ledger record, got %v", err)
	}
	if delivery.Status != domain.WebhookDeliveryStatusIgnoredNoMatch {
		t.Fatalf("expected ignored_no_match status, got %q", delivery.Status)
	}
}

func TestEventHandler_IngestGitHubWebhook_PullRequestForkAndMalformedDeliveryOutcomes(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		body       []byte
		deliveryID string
		wantStatus int
		wantState  domain.WebhookDeliveryStatus
		outcome    string
	}{
		{name: "cross-repository head", body: []byte(`{"action":"opened","installation":{"id":999},"repository":{"id":1001,"name":"backend","owner":{"login":"example"}},"pull_request":{"head":{"ref":"feature","sha":"head-sha","repo":{"id":2002}}}}`), deliveryID: "delivery-pr-fork", wantStatus: http.StatusAccepted, wantState: domain.WebhookDeliveryStatusUnsupported, outcome: "unsupported_pr_head_repository"},
		{name: "missing head repository", body: []byte(`{"action":"opened","installation":{"id":999},"repository":{"id":1001,"name":"backend","owner":{"login":"example"}},"pull_request":{"head":{"repo":null}}}`), deliveryID: "delivery-pr-no-head", wantStatus: http.StatusAccepted, wantState: domain.WebhookDeliveryStatusUnsupported, outcome: "unsupported_pr_head_repository"},
		{name: "malformed", body: []byte(`{"action":"opened","installation":{"id":999},"repository":{"id":1001,"name":"backend","owner":{"login":"example"}},"pull_request":{"head":{"ref":"","sha":"head-sha","repo":{"id":1001}}}}`), deliveryID: "delivery-pr-malformed", wantStatus: http.StatusBadRequest, wantState: domain.WebhookDeliveryStatusFailed, outcome: "invalid_event_payload"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
			jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
			h := newTestGitHubEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc), observability.NewNoopWebhookIngressMetrics(), "secret")
			req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(testCase.body))
			req.Header.Set("X-GitHub-Event", "pull_request")
			req.Header.Set("X-GitHub-Delivery", testCase.deliveryID)
			req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", testCase.body))

			res := httptest.NewRecorder()
			assertGitHubOutcome(t, res, map[string]string{"outcome": testCase.outcome}, func() { ingestTestGitHubWebhook(h, res, req) })
			if res.Code != testCase.wantStatus {
				t.Fatalf("expected status %d, got %d body=%s", testCase.wantStatus, res.Code, res.Body.String())
			}
			delivery, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", testCase.deliveryID)
			if err != nil {
				t.Fatalf("expected ledger record, got %v", err)
			}
			if delivery.Status != testCase.wantState {
				t.Fatalf("expected delivery status %q, got %q", testCase.wantState, delivery.Status)
			}
		})
	}
}

func TestEventHandler_IngestGitHubWebhook_UnsupportedEventRecorded(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	webhookSvc := webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc)
	h := newTestGitHubEventHandler(jobSvc, webhookSvc, observability.NewNoopWebhookIngressMetrics(), "secret")

	body := []byte(`{"action":"closed","installation":{"id":999},"repository":{"id":1001,"name":"backend","owner":{"login":"example"}},"pull_request":{"head":{"ref":"feature","sha":"head-sha","repo":{"id":1001}}}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", "delivery-unsupported")
	req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))

	res := httptest.NewRecorder()
	assertGitHubOutcome(t, res, map[string]string{"outcome": "unsupported_pr_action", "level": "INFO"}, func() { ingestTestGitHubWebhook(h, res, req) })
	if res.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d", http.StatusAccepted, res.Code)
	}

	delivery, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-unsupported")
	if err != nil {
		t.Fatalf("expected ledger record, got %v", err)
	}
	if delivery.Status != domain.WebhookDeliveryStatusUnsupported {
		t.Fatalf("expected unsupported status, got %q", delivery.Status)
	}
}

func TestEventHandler_IngestGitHubWebhook_UnsupportedEventRequiresConnectionIdentity(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		body         []byte
		resolution   webhooksvc.GitHubWebhookConnectionResolution
		wantStatus   int
		wantDelivery bool
	}{
		{name: "missing installation", body: []byte(`{}`), wantStatus: http.StatusBadRequest},
		{name: "fractional installation", body: []byte(`{"installation":{"id":1.5}}`), wantStatus: http.StatusBadRequest},
		{name: "unknown installation", body: []byte(`{"installation":{"id":999}}`), wantStatus: http.StatusOK},
		{name: "disabled connection", body: []byte(`{"installation":{"id":999}}`), resolution: webhooksvc.GitHubWebhookConnectionResolution{ConnectionID: "connection-1", Found: true}, wantStatus: http.StatusOK},
		{name: "enabled connection", body: []byte(`{"action":"closed","installation":{"id":999},"repository":{"id":1001,"name":"backend","owner":{"login":"example"}},"pull_request":{"head":{"ref":"feature","sha":"head-sha","repo":{"id":1001}}}}`), resolution: webhooksvc.GitHubWebhookConnectionResolution{ConnectionID: "connection-1", Found: true, Enabled: true}, wantStatus: http.StatusAccepted, wantDelivery: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
			jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
			h := NewEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc), observability.NewNoopWebhookIngressMetrics(), testGitHubWebhookResolver{secret: "secret", resolution: testCase.resolution})
			req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(testCase.body))
			req.Header.Set("X-GitHub-Event", "pull_request")
			req.Header.Set("X-GitHub-Delivery", "delivery-unsupported-identity")
			req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", testCase.body))
			res := httptest.NewRecorder()
			ingestTestGitHubWebhook(h, res, req)
			if res.Code != testCase.wantStatus {
				t.Fatalf("expected status %d, got %d body=%s", testCase.wantStatus, res.Code, res.Body.String())
			}
			_, deliveryErr := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-unsupported-identity")
			if testCase.wantDelivery && deliveryErr != nil {
				t.Fatalf("expected delivery to be recorded, got %v", deliveryErr)
			}
			if !testCase.wantDelivery && deliveryErr == nil {
				t.Fatal("invalid or unresolved connection identity must not claim a delivery")
			}
		})
	}
}

func TestEventHandler_IngestGitHubWebhook_UnsupportedDuplicateReturnsOK(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	h := newTestGitHubEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc), observability.NewNoopWebhookIngressMetrics(), "secret")
	body := []byte(`{"action":"closed","installation":{"id":999},"repository":{"id":1001,"name":"backend","owner":{"login":"example"}},"pull_request":{"head":{"ref":"feature","sha":"head-sha","repo":{"id":1001}}}}`)
	for attempt := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-GitHub-Delivery", "delivery-unsupported-duplicate")
		req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))
		res := httptest.NewRecorder()
		ingestTestGitHubWebhook(h, res, req)
		wantStatus := http.StatusAccepted
		if attempt == 1 {
			wantStatus = http.StatusOK
		}
		if res.Code != wantStatus {
			t.Fatalf("attempt %d: expected status %d, got %d body=%s", attempt+1, wantStatus, res.Code, res.Body.String())
		}
	}
}

func TestEventHandler_IngestGitHubWebhook_NoMatchRecorded(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	webhookSvc := webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc)
	metrics := observability.NewInMemoryWebhookIngressMetrics()
	webhookSvc.SetMetrics(metrics)
	h := newTestGitHubEventHandler(jobSvc, webhookSvc, metrics, "secret")

	body := []byte(`{
		"ref":"refs/heads/main",
		"after":"abc123",
		"installation":{"id":999},
		"repository":{
			"id":1001,
			"name":"backend",
			"html_url":"https://github.com/example/backend",
			"owner":{"login":"example"}
		},
		"sender":{"login":"octocat"}
	}`)

	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "delivery-no-match")
	req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))

	res := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, res.Code)
	}

	delivery, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-no-match")
	if err != nil {
		t.Fatalf("expected ledger record, got %v", err)
	}
	if delivery.Status != domain.WebhookDeliveryStatusIgnoredNoMatch {
		t.Fatalf("expected ignored_no_match status, got %q", delivery.Status)
	}
	if got := metrics.OutcomeCount("github", "push", observability.WebhookOutcomeNoMatchingJob); got != 1 {
		t.Fatalf("expected no_matching_job metric count 1, got %d", got)
	}
	if got := metrics.DurationSampleCount("github", "push", observability.WebhookOutcomeNoMatchingJob); got != 1 {
		t.Fatalf("expected one no_matching_job duration sample, got %d", got)
	}
}

func TestEventHandler_IngestGitHubWebhook_DeletePushIgnored(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	webhookSvc := webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc)
	h := newTestGitHubEventHandler(jobSvc, webhookSvc, observability.NewNoopWebhookIngressMetrics(), "secret")

	body := []byte(`{
		"ref":"refs/heads/main",
		"deleted":true,
		"after":"",
		"installation":{"id":999},
		"repository":{
			"id":1001,
			"name":"backend",
			"html_url":"https://github.com/example/backend",
			"owner":{"login":"example"}
		},
		"sender":{"login":"octocat"}
	}`)

	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "delivery-delete")
	req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))

	res := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, res.Code)
	}

	delivery, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-delete")
	if err != nil {
		t.Fatalf("expected ledger record, got %v", err)
	}
	if delivery.Status != domain.WebhookDeliveryStatusIgnoredNoMatch {
		t.Fatalf("expected ignored_no_match status, got %q", delivery.Status)
	}
	if delivery.Reason == nil || *delivery.Reason != string(webhooksvc.WebhookFilterDecisionDeletedRef) {
		t.Fatalf("expected reason deleted_ref, got %v", delivery.Reason)
	}
}

func TestEventHandler_IngestGitHubWebhook_FailedProcessingRecorded(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), nil)
	webhookSvc := webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc)
	h := newTestGitHubEventHandler(jobSvc, webhookSvc, observability.NewNoopWebhookIngressMetrics(), "secret")

	body := []byte(`{
		"ref":"refs/heads/main",
		"after":"abc123",
		"installation":{"id":999},
		"repository":{
			"id":1001,
			"name":"backend",
			"html_url":"https://github.com/example/backend",
			"owner":{"login":"example"}
		},
		"sender":{"login":"octocat"}
	}`)
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "delivery-failed")
	req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))

	res := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, res, req)
	if res.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d", http.StatusInternalServerError, res.Code)
	}

	delivery, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-failed")
	if err != nil {
		t.Fatalf("expected ledger record, got %v", err)
	}
	if delivery.Status != domain.WebhookDeliveryStatusFailed {
		t.Fatalf("expected failed status, got %q", delivery.Status)
	}
}

func TestEventHandler_IngestGitHubWebhook_InvalidSignatureRecorded(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	webhookSvc := webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc)
	metrics := observability.NewInMemoryWebhookIngressMetrics()
	webhookSvc.SetMetrics(metrics)
	h := newTestGitHubEventHandler(jobSvc, webhookSvc, metrics, "secret")

	body := validTestGitHubPushBody()
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "delivery-invalid-signature")
	req.Header.Set("X-Hub-Signature-256", "sha256=invalid")

	res := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, res, req)

	if res.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, res.Code)
	}

	_, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-invalid-signature")
	if err == nil {
		t.Fatal("invalid signature must not reserve a delivery ID")
	}

	validReq := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	validReq.Header.Set("X-GitHub-Event", "push")
	validReq.Header.Set("X-GitHub-Delivery", "delivery-invalid-signature")
	validReq.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))
	validRes := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, validRes, validReq)
	if validRes.Code != http.StatusOK {
		t.Fatalf("expected later valid delivery status %d, got %d body=%s", http.StatusOK, validRes.Code, validRes.Body.String())
	}
	if _, validErr := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-invalid-signature"); validErr != nil {
		t.Fatalf("expected later valid delivery to be recorded, got %v", validErr)
	}
	if got := metrics.OutcomeCount("github", "push", observability.WebhookOutcomeInvalidSignature); got != 1 {
		t.Fatalf("expected invalid_signature metric count 1, got %d", got)
	}
	if got := metrics.DurationSampleCount("github", "push", observability.WebhookOutcomeInvalidSignature); got != 1 {
		t.Fatalf("expected one invalid_signature duration sample, got %d", got)
	}
}

func TestEventHandler_IngestGitHubWebhook_RegistrationFailuresDoNotClaimDelivery(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		resolver   testGitHubWebhookResolver
		wantStatus int
	}{
		{name: "unknown registration", resolver: testGitHubWebhookResolver{registrationErr: webhooksvc.ErrGitHubWebhookRegistrationNotFound}, wantStatus: http.StatusNotFound},
		{name: "secret unavailable", resolver: testGitHubWebhookResolver{registrationErr: webhooksvc.ErrGitHubWebhookSecretUnavailable}, wantStatus: http.StatusServiceUnavailable},
		{name: "empty secret", resolver: testGitHubWebhookResolver{}, wantStatus: http.StatusServiceUnavailable},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
			jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
			h := NewEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc), observability.NewNoopWebhookIngressMetrics(), testCase.resolver)
			body := validTestGitHubPushBody()
			req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
			req.Header.Set("X-GitHub-Event", "push")
			req.Header.Set("X-GitHub-Delivery", "delivery-registration-failure")
			req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))
			res := httptest.NewRecorder()
			ingestTestGitHubWebhook(h, res, req)
			if res.Code != testCase.wantStatus {
				t.Fatalf("expected status %d, got %d body=%s", testCase.wantStatus, res.Code, res.Body.String())
			}
			if _, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-registration-failure"); err == nil {
				t.Fatal("registration failure must not claim a delivery")
			}
		})
	}
}

func TestEventHandler_IngestGitHubWebhook_InvalidIdentityDoesNotClaimDelivery(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	h := newTestGitHubEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc), observability.NewNoopWebhookIngressMetrics(), "secret")
	body := []byte(`{"ref":"refs/heads/main","after":"abc123","repository":{"name":"backend","html_url":"https://github.com/example/backend","owner":{"login":"example"}}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "delivery-invalid-installation")
	req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))
	res := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, res, req)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d body=%s", http.StatusBadRequest, res.Code, res.Body.String())
	}
	if _, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-invalid-installation"); err == nil {
		t.Fatal("malformed identity must not claim a delivery")
	}
}

func TestEventHandler_IngestGitHubWebhook_InvalidProviderRepositoryIDRecordsFailedDelivery(t *testing.T) {
	deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	h := newTestGitHubEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc), observability.NewNoopWebhookIngressMetrics(), "secret")
	body := []byte(`{"ref":"refs/heads/main","after":"abc123","installation":{"id":999},"repository":{"name":"backend","html_url":"https://github.com/example/backend","owner":{"login":"example"}}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "delivery-invalid-repository-id")
	req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))
	res := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, res, req)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d body=%s", http.StatusBadRequest, res.Code, res.Body.String())
	}
	delivery, err := deliveryRepo.GetByProviderDeliveryID(context.Background(), "github", "delivery-invalid-repository-id")
	if err != nil {
		t.Fatalf("expected attributed delivery record, got %v", err)
	}
	if delivery.Status != domain.WebhookDeliveryStatusFailed {
		t.Fatalf("expected failed delivery status, got %q", delivery.Status)
	}
}

func TestEventHandler_IngestGitHubWebhook_UnknownAndDisabledConnectionsAreNoOps(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		resolution webhooksvc.GitHubWebhookConnectionResolution
		outcome    string
	}{
		{name: "unknown installation", outcome: "installation_connection_not_found"},
		{name: "disabled connection", resolution: webhooksvc.GitHubWebhookConnectionResolution{ConnectionID: "connection-1", Found: true, Enabled: false}, outcome: "installation_connection_disabled"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			deliveryRepo := repositorymemory.NewWebhookDeliveryRepository()
			jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
			h := NewEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveryRepo, jobSvc), observability.NewNoopWebhookIngressMetrics(), testGitHubWebhookResolver{secret: "secret", resolution: testCase.resolution})
			body := validTestGitHubPushBody()
			deliveryID := uuid.NewString()
			req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
			req.Header.Set("X-GitHub-Event", "push")
			req.Header.Set("X-GitHub-Delivery", deliveryID)
			req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))
			res := httptest.NewRecorder()
			assertGitHubOutcome(t, res, map[string]string{
				"outcome": testCase.outcome, "level": "WARN", "delivery_id": deliveryID,
				"installation_id": "999", "registration_id": "registration-1", "connection_id": testCase.resolution.ConnectionID,
			}, func() { ingestTestGitHubWebhook(h, res, req) })
			if res.Code != http.StatusOK {
				t.Fatalf("expected status %d, got %d body=%s", http.StatusOK, res.Code, res.Body.String())
			}
			data := decodeDataMap(t, res)
			if data["repository_url"] != "" || data["matched_jobs"] != float64(0) || data["created_builds"] != float64(0) {
				t.Fatalf("expected empty response, got %v", data)
			}
			if _, lookupErr := deliveryRepo.GetByProviderDeliveryID(t.Context(), "github", deliveryID); !errors.Is(lookupErr, repository.ErrWebhookDeliveryNotFound) {
				t.Fatalf("no-op connection claimed a delivery: %v", lookupErr)
			}
		})
	}
}

func TestEventHandler_IngestGitHubWebhook_PropagatesConnectionID(t *testing.T) {
	triggerer := &recordingHandlerWebhookTriggerer{}
	deliverySvc := webhooksvc.NewDeliveryIngressService(repositorymemory.NewWebhookDeliveryRepository(), triggerer)
	h := NewEventHandler(nil, deliverySvc, observability.NewNoopWebhookIngressMetrics(), testGitHubWebhookResolver{secret: "secret", resolution: webhooksvc.GitHubWebhookConnectionResolution{ConnectionID: "connection-1", Found: true, Enabled: true}})
	body := validTestGitHubPushBody()
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "delivery-connection-id")
	req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))
	res := httptest.NewRecorder()
	ingestTestGitHubWebhook(h, res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d body=%s", http.StatusOK, res.Code, res.Body.String())
	}
	if triggerer.input.ConnectionID != "connection-1" || triggerer.input.InstallationID != "999" {
		t.Fatalf("expected propagated connection identity, got %+v", triggerer.input)
	}
}

func TestEventHandler_IngestGitHubWebhook_RejectsInvalidIngressStates(t *testing.T) {
	validBody := validTestGitHubPushBody()
	for _, testCase := range []struct {
		name       string
		handler    *EventHandler
		body       []byte
		eventType  string
		deliveryID string
		withRoute  bool
		wantStatus int
	}{
		{
			name:       "missing registration route parameter",
			handler:    newTestGitHubEventHandler(service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil)), webhooksvc.NewDeliveryIngressService(repositorymemory.NewWebhookDeliveryRepository(), service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))), observability.NewNoopWebhookIngressMetrics(), "secret"),
			body:       validBody,
			eventType:  "push",
			deliveryID: "delivery-missing-route",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "missing event headers",
			handler:    newTestGitHubEventHandler(service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil)), webhooksvc.NewDeliveryIngressService(repositorymemory.NewWebhookDeliveryRepository(), service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))), observability.NewNoopWebhookIngressMetrics(), "secret"),
			body:       validBody,
			withRoute:  true,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "identity resolver missing",
			handler:    NewEventHandler(nil, webhooksvc.NewDeliveryIngressService(repositorymemory.NewWebhookDeliveryRepository(), &recordingHandlerWebhookTriggerer{}), observability.NewNoopWebhookIngressMetrics(), nil),
			body:       validBody,
			eventType:  "push",
			deliveryID: "delivery-missing-resolver",
			withRoute:  true,
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "connection resolution failure",
			handler:    NewEventHandler(nil, webhooksvc.NewDeliveryIngressService(repositorymemory.NewWebhookDeliveryRepository(), &recordingHandlerWebhookTriggerer{}), observability.NewNoopWebhookIngressMetrics(), testGitHubWebhookResolver{secret: "secret", connectionErr: errors.New("database unavailable")}),
			body:       validBody,
			eventType:  "push",
			deliveryID: "delivery-connection-failure",
			withRoute:  true,
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "push payload invalid after identity validation",
			handler:    newTestGitHubEventHandler(service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil)), webhooksvc.NewDeliveryIngressService(repositorymemory.NewWebhookDeliveryRepository(), service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))), observability.NewNoopWebhookIngressMetrics(), "secret"),
			body:       []byte(`{"installation":{"id":999}}`),
			eventType:  "push",
			deliveryID: "delivery-invalid-push",
			withRoute:  true,
			wantStatus: http.StatusBadRequest,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(testCase.body))
			if testCase.eventType != "" {
				req.Header.Set("X-GitHub-Event", testCase.eventType)
			}
			if testCase.deliveryID != "" {
				req.Header.Set("X-GitHub-Delivery", testCase.deliveryID)
			}
			req.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", testCase.body))
			res := httptest.NewRecorder()
			if testCase.withRoute {
				ingestTestGitHubWebhook(testCase.handler, res, req)
			} else {
				testCase.handler.IngestGitHubWebhook(res, req)
			}
			if res.Code != testCase.wantStatus {
				t.Fatalf("expected status %d, got %d body=%s", testCase.wantStatus, res.Code, res.Body.String())
			}
		})
	}
}

func githubTestSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

const testWebhookProjectID = "00000000-0000-4000-8000-000000000101"
const testWebhookConnectionID = "00000000-0000-4000-8000-000000000102"
const testWebhookRepositoryID = "00000000-0000-4000-8000-000000000103"

func configureWebhookSCM(t *testing.T, jobs *repositorymemory.JobRepository, builds *repositorymemory.BuildRepository, registrations *repositorymemory.SCMRepositoryRegistrationRepository) (*repositorymemory.SCMConnectionRepository, context.Context) {
	t.Helper()
	ctx := domain.WithAuditActor(t.Context(), domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	projects := repositorymemory.NewProjectRepository(jobs)
	if _, projectErr := projects.Create(ctx, domain.Project{ID: testWebhookProjectID, Slug: "webhook"}); projectErr != nil {
		t.Fatal(projectErr)
	}
	connections := repositorymemory.NewSCMConnectionRepository().WithGrantProjects(projects)
	admin := service.NewSCMAdminService(connections, registrations)
	app, err := admin.CreateGitHubAppRegistration(ctx, service.CreateGitHubAppRegistrationInput{AppID: "12345", PrivateKeySecretRef: "test-key", WebhookSecretRef: "test-hook"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, connectionErr := connections.CreateGitHubAppInstallationConnection(ctx, domain.SCMConnectionDetail{
		Connection:            domain.SCMConnection{ID: testWebhookConnectionID, Provider: domain.SCMProviderGitHub, DeploymentKind: domain.SCMDeploymentKindCloud, DisplayName: "webhook", Enabled: true, CreatedAt: now, UpdatedAt: now},
		GitHubAppRegistration: &app,
		GitHubAppInstallation: &domain.GitHubAppInstallation{ConnectionID: testWebhookConnectionID, AppRegistrationID: app.ID, InstallationID: "999", AccountLogin: "example", AccountType: "Organization", AccountID: "321", CreatedAt: now, UpdatedAt: now},
	}); connectionErr != nil {
		t.Fatal(connectionErr)
	}
	if _, _, grantErr := connections.GrantProjectAudited(ctx, domain.SCMProjectConnectionGrant{ProjectID: testWebhookProjectID, ConnectionID: testWebhookConnectionID, CreatedAt: now}); grantErr != nil {
		t.Fatal(grantErr)
	}
	jobs.WithSCMBindings(connections, registrations, repositorymemory.NewQueuedPlanRepository(builds, repositorymemory.NewExecutionJobRepository(), repositorymemory.NewExecutionJobOutputRepository()))
	return connections, ctx
}

func testWebhookRegistrations() *repositorymemory.SCMRepositoryRegistrationRepository {
	registeredRepo := repositorymemory.NewSCMRepositoryRegistrationRepository()
	now := time.Now().UTC()
	if _, err := registeredRepo.Create(context.Background(), domain.SCMRepositoryRegistration{
		ID:                   testWebhookRepositoryID,
		ConnectionID:         testWebhookConnectionID,
		ProviderRepositoryID: "1001",
		Owner:                "example",
		Name:                 "backend",
		FullName:             "example/backend",
		CloneURL:             "https://github.com/example/backend.git",
		WebURL:               "https://github.com/example/backend",
		MetadataRefreshedAt:  now,
		CreatedAt:            now,
		UpdatedAt:            now,
	}); err != nil {
		panic(err)
	}
	return registeredRepo
}

func newTestGitHubEventHandler(jobSvc *service.JobService, deliverySvc *webhooksvc.DeliveryIngressService, metrics observability.WebhookIngressMetrics, secret string, registrations ...*repositorymemory.SCMRepositoryRegistrationRepository) *EventHandler {
	if len(registrations) == 0 {
		registrations = append(registrations, testWebhookRegistrations())
	}
	jobSvc.WithSCMRepositoryRegistrationRepository(registrations[0])
	return NewEventHandler(jobSvc, deliverySvc, metrics, testGitHubWebhookResolver{secret: secret, resolution: webhooksvc.GitHubWebhookConnectionResolution{ConnectionID: testWebhookConnectionID, Found: true, Enabled: true}})
}

func ingestTestGitHubWebhook(handler *EventHandler, recorder *httptest.ResponseRecorder, request *http.Request) {
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("registrationID", "registration-1")
	handler.IngestGitHubWebhook(recorder, request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeContext)))
}

type testGitHubWebhookResolver struct {
	secret          string
	resolution      webhooksvc.GitHubWebhookConnectionResolution
	registrationErr error
	connectionErr   error
}

func (r testGitHubWebhookResolver) ResolveRegistrationSecret(_ context.Context, registrationID string) (string, error) {
	if r.registrationErr != nil {
		return "", r.registrationErr
	}
	if registrationID != "registration-1" {
		return "", webhooksvc.ErrGitHubWebhookRegistrationNotFound
	}
	return r.secret, nil
}

func (r testGitHubWebhookResolver) ResolveConnection(_ context.Context, registrationID string, installationID string) (webhooksvc.GitHubWebhookConnectionResolution, error) {
	if r.connectionErr != nil {
		return webhooksvc.GitHubWebhookConnectionResolution{}, r.connectionErr
	}
	if registrationID != "registration-1" || installationID != "999" {
		return webhooksvc.GitHubWebhookConnectionResolution{}, nil
	}
	return r.resolution, nil
}

func validTestGitHubPushBody() []byte {
	return []byte(`{"ref":"refs/heads/main","after":"abc123","installation":{"id":999},"repository":{"id":1001,"name":"backend","html_url":"https://github.com/example/backend","owner":{"login":"example"}},"sender":{"login":"octocat"}}`)
}

func TestEventHandler_IngestGitHubWebhook_RoutingOutcome(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		registered    bool
		disabled      bool
		lookupFailure bool
		jobFailure    bool
		branches      []string
		badPipeline   int
		status        int
		builds        int
		want          map[string]string
	}{
		{name: "association missing", status: 200, want: map[string]string{"level": "WARN", "outcome": "repository_association_not_found", "eligible_jobs": "", "registered_repository_id": ""}},
		{name: "association disabled", registered: true, disabled: true, status: 200, want: map[string]string{"level": "WARN", "outcome": "repository_disabled", "eligible_jobs": "", "registered_repository_id": testWebhookRepositoryID}},
		{name: "repository lookup fails", lookupFailure: true, status: 500, want: map[string]string{"level": "ERROR", "outcome": "repository_resolution_failed", "matched_jobs": "", "created_builds": ""}},
		{name: "job lookup fails", registered: true, jobFailure: true, status: 500, want: map[string]string{"level": "ERROR", "outcome": "job_lookup_failed", "eligible_jobs": "", "registered_repository_id": testWebhookRepositoryID}},
		{name: "eligible job ref rejected", registered: true, branches: []string{"release"}, status: 200, want: map[string]string{"level": "INFO", "outcome": "ref_filtered", "eligible_jobs": "1", "matched_jobs": "0", "created_builds": "0", "filter_filtered_branch": "1"}},
		{name: "build failure with no confirmed creates", registered: true, branches: []string{"main"}, badPipeline: 1, status: 500, want: map[string]string{"level": "ERROR", "outcome": "build_creation_failed", "eligible_jobs": "1", "matched_jobs": "1", "created_builds": "", "partial": "true"}},
		{name: "build failure after confirmed create", registered: true, branches: []string{"main", "main", "main"}, badPipeline: 2, status: 500, builds: 1, want: map[string]string{"level": "ERROR", "outcome": "build_creation_failed", "eligible_jobs": "3", "matched_jobs": "2", "created_builds": "1", "partial": "true"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			buildRepo := repositorymemory.NewBuildRepository()
			jobs := &webhookOutcomeJobRepository{JobRepository: repositorymemory.NewJobRepository(), fail: testCase.jobFailure}
			registered := &webhookOutcomeRegistrationRepository{SCMRepositoryRegistrationRepository: repositorymemory.NewSCMRepositoryRegistrationRepository(), fail: testCase.lookupFailure}
			if testCase.registered {
				now := time.Unix(100, 0).UTC()
				_, registrationErr := registered.Create(t.Context(), domain.SCMRepositoryRegistration{
					ID: testWebhookRepositoryID, ConnectionID: testWebhookConnectionID, ProviderRepositoryID: "1001",
					Owner: "private-owner", Name: "private-repo", FullName: "private-owner/private-repo", Disabled: testCase.disabled,
					CloneURL: "https://example.test/private.git", WebURL: "https://example.test/private",
					MetadataRefreshedAt: now, CreatedAt: now, UpdatedAt: now,
				})
				if registrationErr != nil {
					t.Fatal(registrationErr)
				}
			}
			for index, branch := range testCase.branches {
				pipeline := "version: 1\nsteps:\n  - name: test\n    run: echo ok\n"
				if index+1 == testCase.badPipeline {
					pipeline = "version: [private-error-detail"
				}
				_, createErr := jobs.Create(t.Context(), domain.Job{
					ID: uuid.NewString(), Name: "private-job", ProjectID: testWebhookProjectID, RepositoryID: strPtr(testWebhookRepositoryID),
					RepositoryURL: "https://example.test/private.git", Enabled: true,
					PushEnabled: true, BranchAllowlist: []string{branch}, PipelineYAML: pipeline, CreatedAt: time.Unix(int64(100-index), 0),
				})
				if createErr != nil {
					t.Fatal(createErr)
				}
			}
			jobSvc := service.NewJobService(jobs, buildsvc.NewBuildService(buildRepo, nil, nil)).WithSCMRepositoryRegistrationRepository(registered)
			if len(testCase.branches) > 0 {
				connections, _ := configureWebhookSCM(t, jobs.JobRepository, buildRepo, registered.SCMRepositoryRegistrationRepository)
				jobSvc.WithSCMProjectAccess(connections)
			}
			deliveries := repositorymemory.NewWebhookDeliveryRepository()
			handler := NewEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveries, jobSvc), nil, enabledOutcomeResolver())
			deliveryID := uuid.NewString()
			response := httptest.NewRecorder()
			request := outcomeWebhookRequest("push", deliveryID, validTestGitHubPushBody())
			assertGitHubOutcome(t, response, testCase.want, func() { ingestTestGitHubWebhook(handler, response, request) })
			if response.Code != testCase.status {
				t.Fatalf("status=%d, want %d: %s", response.Code, testCase.status, response.Body)
			}
			if response.Code == http.StatusOK {
				if data := decodeDataMap(t, response); data["created_builds"] != float64(0) || data["repository_url"] != "https://github.com/example/backend" {
					t.Fatalf("expected no builds with parsed metadata: %v", data)
				}
			}
			builds, listErr := buildRepo.List(t.Context())
			if listErr != nil || len(builds) != testCase.builds {
				t.Fatalf("got %d builds, want %d (list error %v)", len(builds), testCase.builds, listErr)
			}
		})
	}
}

func TestEventHandler_IngestGitHubWebhook_LedgerOutcome(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		createFail bool
		lookupFail bool
		failUpdate domain.WebhookDeliveryStatus
		seed       bool
		event      string
		malformed  bool
		builds     bool
		status     int
		want       map[string]string
	}{
		{name: "claim fails", createFail: true, status: 500, want: map[string]string{"outcome": "delivery_claim_failed", "stage": "delivery_claim"}},
		{name: "duplicate lookup fails", seed: true, lookupFail: true, status: 500, want: map[string]string{"outcome": "duplicate_lookup_failed", "stage": "duplicate_lookup"}},
		{name: "duplicate mark fails", seed: true, failUpdate: domain.WebhookDeliveryStatusDuplicate, status: 200, want: map[string]string{"outcome": "duplicate_delivery", "ledger_update_failed": "true", "ledger_update_stage": "mark_duplicate"}},
		{name: "malformed mark fails", malformed: true, failUpdate: domain.WebhookDeliveryStatusFailed, status: 400, want: map[string]string{"outcome": "invalid_event_payload", "ledger_update_failed": "true", "ledger_update_stage": "mark_failed"}},
		{name: "unsupported mark fails", event: "installation", failUpdate: domain.WebhookDeliveryStatusUnsupported, status: 500, want: map[string]string{"outcome": "delivery_state_failed", "stage": "mark_unsupported"}},
		{name: "verified mark fails", failUpdate: domain.WebhookDeliveryStatusVerified, status: 500, want: map[string]string{"outcome": "delivery_state_failed", "stage": "mark_verified", "created_builds": ""}},
		{name: "ignored mark fails", failUpdate: domain.WebhookDeliveryStatusIgnoredNoMatch, status: 500, want: map[string]string{"outcome": "delivery_state_failed", "stage": "mark_ignored", "created_builds": "0", "partial": ""}},
		{name: "matched mark fails", builds: true, failUpdate: domain.WebhookDeliveryStatusMatched, status: 500, want: map[string]string{"outcome": "delivery_state_failed", "stage": "mark_matched", "created_builds": "1", "partial": "true"}},
		{name: "queued mark fails", builds: true, failUpdate: domain.WebhookDeliveryStatusQueued, status: 500, want: map[string]string{"outcome": "delivery_state_failed", "stage": "mark_queued", "created_builds": "1", "partial": "true"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			store := repositorymemory.NewWebhookDeliveryRepository()
			deliveryID := uuid.NewString()
			if testCase.seed {
				if _, seedErr := store.Create(t.Context(), domain.WebhookDelivery{Provider: "github", DeliveryID: deliveryID}); seedErr != nil {
					t.Fatal(seedErr)
				}
			}
			repo := &webhookOutcomeDeliveryRepository{WebhookDeliveryRepository: store, createFail: testCase.createFail, lookupFail: testCase.lookupFail, failUpdate: testCase.failUpdate}
			buildRepo := repositorymemory.NewBuildRepository()
			jobs := repositorymemory.NewJobRepository()
			jobSvc := service.NewJobService(jobs, buildsvc.NewBuildService(buildRepo, nil, nil))
			registrations := testWebhookRegistrations()
			handler := newTestGitHubEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(repo, jobSvc), nil, "secret", registrations)
			if testCase.builds {
				connections, _ := configureWebhookSCM(t, jobs, buildRepo, registrations)
				jobSvc.WithSCMProjectAccess(connections)
				_, createErr := jobs.Create(t.Context(), domain.Job{
					ID: "private-job", ProjectID: testWebhookProjectID, RepositoryID: strPtr(testWebhookRepositoryID),
					RepositoryURL: "https://github.com/example/backend.git", Enabled: true, PushEnabled: true,
					PipelineYAML: "version: 1\nsteps:\n  - name: test\n    run: echo ok\n",
				})
				if createErr != nil {
					t.Fatal(createErr)
				}
			}
			event, body := testCase.event, validTestGitHubPushBody()
			if event == "" {
				event = "push"
			}
			if testCase.malformed {
				body = []byte(`{"installation":{"id":999}}`)
			}
			response := httptest.NewRecorder()
			request := outcomeWebhookRequest(event, deliveryID, body)
			testCase.want["level"] = "ERROR"
			assertGitHubOutcome(t, response, testCase.want, func() { ingestTestGitHubWebhook(handler, response, request) })
			if response.Code != testCase.status {
				t.Fatalf("status=%d, want %d: %s", response.Code, testCase.status, response.Body)
			}
			if testCase.seed && response.Code == http.StatusOK && decodeDataMap(t, response)["duplicate"] != true {
				t.Fatal("best-effort ledger failure changed duplicate response")
			}
			builds, listErr := buildRepo.List(t.Context())
			if listErr != nil || (len(builds) == 1) != testCase.builds || len(builds) > 1 {
				t.Fatalf("unexpected build count %d (list error %v)", len(builds), listErr)
			}
		})
	}
}

func TestEventHandler_IngestGitHubWebhook_TriggerRejectionWithLedgerFailure(t *testing.T) {
	for _, failUpdate := range []bool{false, true} {
		t.Run(strconv.FormatBool(failUpdate), func(t *testing.T) {
			deliveries := &webhookOutcomeDeliveryRepository{WebhookDeliveryRepository: repositorymemory.NewWebhookDeliveryRepository()}
			want := map[string]string{"outcome": "trigger_input_invalid", "stage": "trigger_input", "level": "WARN"}
			if failUpdate {
				deliveries.failUpdate = domain.WebhookDeliveryStatusFailed
				want["level"], want["ledger_update_failed"], want["ledger_update_stage"] = "ERROR", "true", "mark_failed"
			}
			triggerer := &recordingHandlerWebhookTriggerer{
				result: webhooksvc.WebhookTriggerResult{Diagnostics: webhooksvc.WebhookTriggerDiagnostics{Outcome: webhooksvc.TriggerInputInvalid}},
				err:    service.ErrPushEventRefRequired,
			}
			handler := NewEventHandler(nil, webhooksvc.NewDeliveryIngressService(deliveries, triggerer), nil, enabledOutcomeResolver())
			deliveryID := uuid.NewString()
			response := httptest.NewRecorder()
			request := outcomeWebhookRequest("push", deliveryID, validTestGitHubPushBody())
			assertGitHubOutcome(t, response, want, func() { ingestTestGitHubWebhook(handler, response, request) })
			if response.Code != http.StatusBadRequest {
				t.Fatalf("ledger update changed request rejection: %d %s", response.Code, response.Body)
			}
			delivery, lookupErr := deliveries.GetByProviderDeliveryID(t.Context(), "github", deliveryID)
			wantStatus := domain.WebhookDeliveryStatusFailed
			if failUpdate {
				wantStatus = domain.WebhookDeliveryStatusVerified
			}
			if lookupErr != nil || delivery.Status != wantStatus {
				t.Fatalf("delivery state=%s, want %s (lookup error %v)", delivery.Status, wantStatus, lookupErr)
			}
		})
	}
}

func TestEventHandler_IngestGitHubWebhook_SanitizedOutcome(t *testing.T) {
	deliveries := repositorymemory.NewWebhookDeliveryRepository()
	jobSvc := service.NewJobService(repositorymemory.NewJobRepository(), buildsvc.NewBuildService(repositorymemory.NewBuildRepository(), nil, nil))
	handler := newTestGitHubEventHandler(jobSvc, webhooksvc.NewDeliveryIngressService(deliveries, jobSvc), nil, "secret")
	canonicalID := uuid.NewString()
	body := []byte(`{"ref":"refs/heads/private-branch","after":"private-sha","installation":{"id":999},"repository":{"id":1001,"name":"private-repo","clone_url":"https://secret-user:secret-password@example.test/private.git","owner":{"login":"private-owner"}},"sender":{"login":"private-sender"}}`)
	for _, testCase := range []struct {
		name, event, delivery string
		status                int
		want                  map[string]string
	}{
		{name: "canonicalized delivery", event: "push", delivery: strings.ToUpper(canonicalID), status: 200, want: map[string]string{"outcome": "no_eligible_jobs", "delivery_id": canonicalID}},
		{name: "hostile headers", event: "private-event\nforged=true", delivery: "private-delivery\r\nforged=true", status: 202, want: map[string]string{"outcome": "unsupported_event", "event_type": "other", "delivery_id": ""}},
		{name: "oversized delivery", event: "ping", delivery: strings.Repeat("d", 512), status: 202, want: map[string]string{"outcome": "unsupported_event", "event_type": "ping", "delivery_id": ""}},
		{name: "bad uuid", event: "installation_repositories", delivery: strings.Repeat("z", 36), status: 202, want: map[string]string{"outcome": "unsupported_event", "delivery_id": ""}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := outcomeWebhookRequest(testCase.event, testCase.delivery, body)
			request.Header.Set("Authorization", "Bearer private-token")
			request.Header.Set("X-Request-ID", "private-request-id\nforged=true")
			line := assertGitHubOutcome(t, response, testCase.want, func() { ingestTestGitHubWebhook(handler, response, request) })
			if response.Code != testCase.status || strings.Contains(line, request.Header.Get("X-Hub-Signature-256")) || strings.Contains(line, "forged=true") {
				t.Fatalf("unexpected response %d or unsafe log: %s", response.Code, line)
			}
			if _, lookupErr := deliveries.GetByProviderDeliveryID(t.Context(), "github", testCase.delivery); lookupErr != nil {
				t.Fatalf("log validation must not change the delivery claim key: %v", lookupErr)
			}
		})
	}
}

func TestEventHandler_IngestGitHubWebhook_RejectedOutcome(t *testing.T) {
	for _, testCase := range []struct {
		name, outcome string
		status        int
		configure     func(*EventHandler, *http.Request)
	}{
		{name: "missing service", outcome: "ingress_unconfigured", status: 500, configure: func(handler *EventHandler, _ *http.Request) { handler.webhookService = nil }},
		{name: "missing headers", outcome: "missing_headers", status: 400, configure: func(_ *EventHandler, req *http.Request) { req.Header.Del("X-GitHub-Event") }},
		{name: "body read error", outcome: "body_read_failed", status: 400, configure: func(_ *EventHandler, req *http.Request) { req.Body = io.NopCloser(webhookOutcomeBrokenBody{}) }},
		{name: "bad signature", outcome: "invalid_signature", status: 401, configure: func(_ *EventHandler, req *http.Request) { req.Header.Set("X-Hub-Signature-256", "private-signature") }},
		{name: "unknown registration", outcome: "registration_not_found", status: 404, configure: func(handler *EventHandler, _ *http.Request) {
			handler.githubResolver = testGitHubWebhookResolver{registrationErr: webhooksvc.ErrGitHubWebhookRegistrationNotFound}
		}},
		{name: "registration error", outcome: "registration_lookup_failed", status: 503, configure: func(handler *EventHandler, _ *http.Request) {
			handler.githubResolver = testGitHubWebhookResolver{registrationErr: errPrivateWebhookDetail}
		}},
		{name: "configured secret unavailable", outcome: "webhook_secret_unavailable", status: 503, configure: func(handler *EventHandler, _ *http.Request) {
			handler.githubResolver = testGitHubWebhookResolver{registrationErr: webhooksvc.ErrGitHubWebhookSecretUnavailable}
		}},
		{name: "incompatible installation", outcome: "installation_connection_incompatible", status: 500, configure: func(handler *EventHandler, _ *http.Request) {
			handler.githubResolver = testGitHubWebhookResolver{secret: "secret", connectionErr: webhooksvc.ErrGitHubWebhookConnectionIncompatible}
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			deliveries := repositorymemory.NewWebhookDeliveryRepository()
			handler := NewEventHandler(nil, webhooksvc.NewDeliveryIngressService(deliveries, &recordingHandlerWebhookTriggerer{}), nil, enabledOutcomeResolver())
			deliveryID := uuid.NewString()
			request := outcomeWebhookRequest("push", deliveryID, validTestGitHubPushBody())
			testCase.configure(handler, request)
			response := httptest.NewRecorder()
			assertGitHubOutcome(t, response, map[string]string{"outcome": testCase.outcome, "connection_id": ""}, func() { ingestTestGitHubWebhook(handler, response, request) })
			if response.Code != testCase.status {
				t.Fatalf("status=%d, want %d", response.Code, testCase.status)
			}
			if _, lookupErr := deliveries.GetByProviderDeliveryID(t.Context(), "github", deliveryID); !errors.Is(lookupErr, repository.ErrWebhookDeliveryNotFound) {
				t.Fatalf("failed request claimed a delivery: %v", lookupErr)
			}
		})
	}
}

func assertGitHubOutcome(t *testing.T, response *httptest.ResponseRecorder, want map[string]string, handle func()) string {
	t.Helper()
	var output bytes.Buffer
	original := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(original)
	handle()
	logged := output.String()
	if strings.Count(logged, " github_webhook_outcome ") != 1 || strings.Contains(logged, "INFO webhook ") {
		t.Fatalf("expected exactly one GitHub outcome and no legacy summaries, got %q", logged)
	}
	for _, line := range strings.Split(logged, "\n") {
		prefix, body, found := strings.Cut(line, " github_webhook_outcome ")
		if !found {
			continue
		}
		fields := map[string]string{"level": strings.Fields(prefix)[len(strings.Fields(prefix))-1]}
		for _, field := range strings.Fields(body) {
			key, value, ok := strings.Cut(field, "=")
			if !ok || fields[key] != "" {
				t.Fatalf("malformed or duplicate field %q in %s", field, line)
			}
			fields[key] = value
		}
		if fields["provider"] != "github" || fields["http_status"] != strconv.Itoa(response.Code) || uuid.Validate(fields["correlation_id"]) != nil {
			t.Fatalf("invalid required fields: %s", line)
		}
		if duration, parseErr := strconv.Atoi(fields["duration_ms"]); parseErr != nil || duration < 0 {
			t.Fatalf("invalid duration: %s", line)
		}
		for key, value := range want {
			if fields[key] != value {
				t.Errorf("%s=%q, want %q: %s", key, fields[key], value, line)
			}
		}
		for _, forbidden := range []string{"private-", "secret-password", "refs/", "https://", "authorization", "job_id=", "build_id=", "err="} {
			if strings.Contains(line, forbidden) {
				t.Errorf("unsafe outcome contains %q: %s", forbidden, line)
			}
		}
		return line
	}
	t.Fatal("outcome line missing")
	return ""
}

func outcomeWebhookRequest(event, deliveryID string, body []byte) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/api/webhooks/github/apps/registration-1", bytes.NewReader(body))
	request.Header.Set("X-GitHub-Event", event)
	request.Header.Set("X-GitHub-Delivery", deliveryID)
	request.Header.Set("X-Hub-Signature-256", githubTestSignature("secret", body))
	return request
}

func enabledOutcomeResolver() testGitHubWebhookResolver {
	return testGitHubWebhookResolver{secret: "secret", resolution: webhooksvc.GitHubWebhookConnectionResolution{ConnectionID: testWebhookConnectionID, Found: true, Enabled: true}}
}

var errPrivateWebhookDetail = errors.New("private-error-detail with https://secret-user:secret-password@example.test/private.git")

type webhookOutcomeBrokenBody struct{}

func (webhookOutcomeBrokenBody) Read([]byte) (int, error) { return 0, errPrivateWebhookDetail }

type webhookOutcomeRegistrationRepository struct {
	*repositorymemory.SCMRepositoryRegistrationRepository
	fail bool
}

func (repo *webhookOutcomeRegistrationRepository) GetByConnectionIDAndProviderRepositoryID(ctx context.Context, connectionID, providerRepositoryID string) (domain.SCMRepositoryRegistration, error) {
	if repo.fail {
		return domain.SCMRepositoryRegistration{}, errPrivateWebhookDetail
	}
	return repo.SCMRepositoryRegistrationRepository.GetByConnectionIDAndProviderRepositoryID(ctx, connectionID, providerRepositoryID)
}

type webhookOutcomeJobRepository struct {
	*repositorymemory.JobRepository
	fail bool
}

func (repo *webhookOutcomeJobRepository) ListPushEnabledByRepositoryID(ctx context.Context, repositoryID string) ([]domain.Job, error) {
	if repo.fail {
		return nil, errPrivateWebhookDetail
	}
	return repo.JobRepository.ListPushEnabledByRepositoryID(ctx, repositoryID)
}

type webhookOutcomeDeliveryRepository struct {
	*repositorymemory.WebhookDeliveryRepository
	createFail, lookupFail bool
	failUpdate             domain.WebhookDeliveryStatus
}

func (repo *webhookOutcomeDeliveryRepository) Create(ctx context.Context, delivery domain.WebhookDelivery) (domain.WebhookDelivery, error) {
	if repo.createFail {
		return domain.WebhookDelivery{}, errPrivateWebhookDetail
	}
	return repo.WebhookDeliveryRepository.Create(ctx, delivery)
}

func (repo *webhookOutcomeDeliveryRepository) GetByProviderDeliveryID(ctx context.Context, provider, deliveryID string) (domain.WebhookDelivery, error) {
	if repo.lookupFail {
		return domain.WebhookDelivery{}, errPrivateWebhookDetail
	}
	return repo.WebhookDeliveryRepository.GetByProviderDeliveryID(ctx, provider, deliveryID)
}

func (repo *webhookOutcomeDeliveryRepository) Update(ctx context.Context, delivery domain.WebhookDelivery) (domain.WebhookDelivery, error) {
	if delivery.Status == repo.failUpdate {
		return domain.WebhookDelivery{}, errPrivateWebhookDetail
	}
	return repo.WebhookDeliveryRepository.Update(ctx, delivery)
}

type recordingHandlerWebhookTriggerer struct {
	input  webhooksvc.WebhookTriggerInput
	result webhooksvc.WebhookTriggerResult
	err    error
}

func (t *recordingHandlerWebhookTriggerer) TriggerWebhookEvent(_ context.Context, input webhooksvc.WebhookTriggerInput) (webhooksvc.WebhookTriggerResult, error) {
	t.input = input
	return t.result, t.err
}

func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }

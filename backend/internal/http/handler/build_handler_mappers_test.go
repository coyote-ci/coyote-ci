package handler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func TestToBuildResponse_MapsOptionalPullRequestSnapshot(t *testing.T) {
	build := domain.Build{
		ID:        "build-1",
		ProjectID: "project-1",
		Status:    domain.BuildStatusQueued,
		CreatedAt: time.Now().UTC(),
		Trigger: domain.BuildTrigger{PullRequest: &domain.PullRequestSnapshot{
			Number:     42,
			Action:     "opened",
			URL:        "https://github.example.com/acme/repo/pull/42",
			BaseRef:    "main",
			BaseSHA:    "base-sha",
			HeadRef:    "feature/pr-42",
			HeadSHA:    "head-sha",
			SourceMode: domain.PullRequestSourceModeHead,
		}},
	}
	response := toBuildResponse(build)
	if response.PullRequest == nil || response.PullRequest.Number != 42 || response.PullRequest.HeadSHA != "head-sha" || response.PullRequest.SourceMode != "head" {
		t.Fatalf("expected mapped pull-request snapshot, got %+v", response.PullRequest)
	}

	response = toBuildResponse(domain.Build{ID: "build-2", ProjectID: "project-1", Status: domain.BuildStatusQueued, CreatedAt: time.Now().UTC()})
	if response.PullRequest != nil {
		t.Fatalf("expected no pull-request snapshot for non-PR build, got %+v", response.PullRequest)
	}
}

func TestToBuildResponse_MapsApplicationVersion(t *testing.T) {
	version := "0.0.9"
	response := toBuildResponse(domain.Build{
		ID:                 "build-1",
		ProjectID:          "project-1",
		Status:             domain.BuildStatusQueued,
		CreatedAt:          time.Now().UTC(),
		ApplicationVersion: &version,
	})
	if response.ApplicationVersion == nil || *response.ApplicationVersion != version {
		t.Fatalf("application version=%v, want %q", response.ApplicationVersion, version)
	}

	response = toBuildResponse(domain.Build{
		ID:        "build-2",
		ProjectID: "project-1",
		Status:    domain.BuildStatusQueued,
		CreatedAt: time.Now().UTC(),
	})
	if response.ApplicationVersion != nil {
		t.Fatalf("application version=%v, want nil", response.ApplicationVersion)
	}
}

func TestToPATBuildResponse_ExposesOnlyMetadata(t *testing.T) {
	private := "private-configuration"
	jobID, commit := "saved-job-1", "source-commit"
	build := domain.Build{
		ID: "build-1", ProjectID: "project-1", JobID: &jobID, Status: domain.BuildStatusQueued,
		PipelineConfigYAML: &private, SourceAuthorEmail: &private, ErrorMessage: &private,
		RegisteredRepositoryID: &private, RerunOfBuildID: &private, SourceSHA: &commit,
		Trigger: domain.BuildTrigger{PullRequest: &domain.PullRequestSnapshot{URL: private}},
	}
	payload, marshalErr := json.Marshal(toPATBuildResponse(build))
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	var fields map[string]any
	if decodeErr := json.Unmarshal(payload, &fields); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if fields["id"] != build.ID || fields["job_id"] != jobID || fields["project_id"] != build.ProjectID || fields["source_sha"] != commit {
		t.Fatalf("missing PAT build metadata: %s", payload)
	}
	for _, key := range []string{"pipeline_config_yaml", "source_author_email", "error_message", "registered_repository_id", "rerun_of_build_id", "pull_request"} {
		if _, exposed := fields[key]; exposed {
			t.Errorf("PAT payload contains %s", key)
		}
	}
	if strings.Contains(string(payload), private) {
		t.Fatal("private build data appeared elsewhere in the PAT projection")
	}
}

func TestToPATBuildArtifactResponse_PreservesDownloadIntegrityMetadata(t *testing.T) {
	stepID, checksum := "private-step", "test-sha256"
	artifact := domain.BuildArtifact{ID: "artifact-1", BuildID: "build-1", StepID: &stepID, ChecksumSHA256: &checksum, SizeBytes: 42}
	payload, marshalErr := json.Marshal(toPATBuildArtifactResponse(artifact))
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if strings.Contains(string(payload), "step_id") || strings.Contains(string(payload), stepID) {
		t.Fatal("PAT artifact exposes a linked build step")
	}
	for _, field := range []string{`"checksum_sha256":"test-sha256"`, `"size_bytes":42`, `"download_url_path":"/builds/build-1/artifacts/artifact-1/download"`} {
		if !strings.Contains(string(payload), field) {
			t.Errorf("PAT artifact is missing %s", field)
		}
	}
}

func TestToExecutionJobResponseResourceVisibility(t *testing.T) {
	resources := domain.ExecutionResources{Profile: "large", CPUMillis: 4000, MemoryMiB: 8192}
	spec := domain.ExecutionJobSpec{Version: 2, ExecutionKind: domain.ExecutionKindShell, Resources: &resources}
	encoded, err := spec.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	job := domain.ExecutionJob{SpecVersion: 2, ResolvedSpecJSON: encoded, SpecDigest: domain.BuildSpecDigest(encoded), Environment: map[string]string{"SECRET": "private-value"}}
	response := toExecutionJobResponse(&job, nil)
	if response.Resources == nil || response.Resources.Profile != "large" || response.Resources.RequestedCPU != 4000 || response.Resources.Observed != nil {
		t.Fatal(response.Resources)
	}
	job.Timing = &domain.ExecutionTiming{ObservedAllocation: &domain.ObservedExecutionAllocation{CPUMillis: 4000, MemoryMiB: 8192, ObservedAt: time.Unix(100, 0)}}
	response = toExecutionJobResponse(&job, nil)
	if response.Resources.Observed == nil || response.Resources.Observed.MemoryMiB != 8192 {
		t.Fatal(response.Resources)
	}
	body, marshalErr := json.Marshal(response)
	if marshalErr != nil || strings.Contains(string(body), "private-value") || strings.Contains(string(body), "resolved_spec") {
		t.Fatal("unsafe job response", marshalErr)
	}
	if toExecutionJobResponse(&domain.ExecutionJob{}, nil).Resources != nil {
		t.Fatal("legacy job has a resource summary")
	}
}

func TestExecutionDiagnosticHistoricalFallback(t *testing.T) {
	legacyError, legacyExit := "token=secret http://internal.example", 124
	legacyKind := domain.ExecutionFailureKindTimeout
	for _, test := range []struct {
		status domain.ExecutionJobStatus
		code   string
	}{
		{domain.ExecutionJobStatusFailed, "execution_failed"},
		{domain.ExecutionJobStatusCanceled, "execution_canceled"},
		{domain.ExecutionJobStatusSuccess, ""},
	} {
		job := domain.ExecutionJob{Status: test.status, ErrorMessage: &legacyError, ExitCode: &legacyExit, FailureKind: &legacyKind}
		response := toExecutionJobResponse(&job, nil)
		if response.ErrorMessage != &legacyError {
			t.Fatal("legacy error contract changed")
		}
		diagnostic := response.Diagnostic
		if test.code == "" {
			if diagnostic != nil {
				t.Fatalf("unexpected diagnostic: %+v", diagnostic)
			}
			continue
		}
		if diagnostic == nil || diagnostic.Code != test.code || diagnostic.CommandState != "unknown" || diagnostic.CommandExitCode != nil || diagnostic.HelperExitCode != nil || diagnostic.TimeoutScope != "" || diagnostic.Message == legacyError {
			t.Fatalf("unexpected legacy attribution: %+v", diagnostic)
		}
	}
}

func TestExecutionDiagnosticAttribution(t *testing.T) {
	legacyExit := 124
	for _, test := range []struct {
		code                     domain.ExecutionDiagnosticCode
		category, state, timeout string
		commandExit, helperExit  bool
	}{
		{domain.DiagnosticWorkspacePrepare, "infrastructure", "not_started", "", false, true},
		{domain.DiagnosticWorkspacePrepareRetry, "infrastructure", "not_started", "", false, true},
		{domain.DiagnosticWorkspaceHelperTimeout, "timeout", "not_started", "helper_request", false, true},
		{domain.DiagnosticWorkspaceOOM, "infrastructure", "not_started", "", false, true},
		{domain.DiagnosticWorkspaceSource, "infrastructure", "not_started", "", false, true},
		{domain.DiagnosticWorkspaceRevision, "infrastructure", "not_started", "", false, true},
		{domain.DiagnosticWorkspacePublish, "infrastructure", "unknown", "", false, true},
		{domain.DiagnosticWorkspacePublishRetry, "infrastructure", "unknown", "", false, true},
		{domain.DiagnosticArtifactCollect, "infrastructure", "unknown", "", false, true},
		{domain.DiagnosticArtifactCollectRetry, "infrastructure", "unknown", "", false, true},
		{domain.DiagnosticCacheRestore, "infrastructure", "not_started", "", false, true},
		{domain.DiagnosticCommandFailed, "command", "started", "", true, false},
		{domain.DiagnosticCommandTimeout, "timeout", "started", "command", false, false},
		{domain.DiagnosticExecutionDeadline, "timeout", "unknown", "execution", false, false},
		{domain.DiagnosticExecutionEvicted, "infrastructure", "unknown", "", false, false},
		{domain.DiagnosticExecutionOOM, "infrastructure", "unknown", "", false, false},
		{domain.DiagnosticExecutionConfiguration, "configuration", "not_started", "", false, false},
		{domain.DiagnosticTimeoutTool, "infrastructure", "not_started", "", false, true},
		{"token=secret", "unknown", "unknown", "", false, false},
	} {
		t.Run(string(test.code), func(t *testing.T) {
			evidence := &domain.ExecutionDiagnostic{Code: test.code, ExitCode: &legacyExit, Notices: []domain.ExecutionDiagnosticCode{domain.DiagnosticCacheSaveWarning, "secret", domain.DiagnosticCacheRestoreWarning}}
			job := domain.ExecutionJob{Status: domain.ExecutionJobStatusFailed, Diagnostic: evidence}
			response := toExecutionJobResponse(&job, nil)
			diagnostic := response.Diagnostic
			if diagnostic.Category != test.category || diagnostic.CommandState != test.state || diagnostic.TimeoutScope != test.timeout || (diagnostic.CommandExitCode != nil) != test.commandExit || (diagnostic.HelperExitCode != nil) != test.helperExit || strings.Contains(diagnostic.Code, "secret") || strings.Contains(diagnostic.Message, "secret") {
				t.Fatalf("unexpected diagnostic: %+v", diagnostic)
			}
			if len(response.Notices) != 2 || response.Notices[0].Code != "cache_save_warning" || response.Notices[1].Code != "cache_restore_warning" {
				t.Fatalf("unexpected notices: %+v", response.Notices)
			}
		})
	}
}

func TestAuthoritativeExecutionDiagnostic(t *testing.T) {
	zero, nonzero := 0, 123
	for _, test := range []struct {
		code                   domain.ExecutionDiagnosticCode
		category, commandState string
		started                bool
		exit                   *int
	}{
		{domain.DiagnosticWorkspacePublish, "infrastructure", "started", true, &zero},
		{domain.DiagnosticArtifactCollect, "infrastructure", "started", true, &zero},
		{domain.DiagnosticCommandFailed, "command", "started", true, &nonzero},
		{domain.DiagnosticCommandSignaled, "command", "started", true, nil},
		{domain.DiagnosticExecutionDeadline, "timeout", "started", true, nil},
		{domain.DiagnosticExecutionEvicted, "infrastructure", "unknown", false, nil},
		{domain.DiagnosticExecutionEvidenceInvalid, "infrastructure", "unknown", false, nil},
		{domain.DiagnosticExecutionEvidenceMissing, "infrastructure", "unknown", false, nil},
		{domain.DiagnosticExecutionSupervisor, "infrastructure", "started", true, nil},
		{domain.DiagnosticExecutionInterrupted, "infrastructure", "unknown", false, nil},
	} {
		t.Run(string(test.code), func(t *testing.T) {
			job := domain.ExecutionJob{Status: domain.ExecutionJobStatusFailed, Diagnostic: &domain.ExecutionDiagnostic{
				Authoritative: true, Code: test.code, CommandStarted: test.started, ExitCode: test.exit,
			}}
			got := toExecutionDiagnosticResponse(&job)
			if got.Code != string(test.code) || got.Category != test.category || got.CommandState != test.commandState ||
				got.CommandExitCode != test.exit || got.HelperExitCode != nil || (test.exit != nil && strings.Contains(got.Message, "could not be confirmed")) {
				t.Fatalf("unexpected authoritative diagnostic: %+v", got)
			}
		})
	}
}

func TestExecutionDeadlineCommandStartEvidence(t *testing.T) {
	for _, test := range []struct {
		name           string
		started        bool
		state, message string
	}{
		{"confirmed start", true, "started", "Execution deadline exceeded after the command started."},
		{"unconfirmed start", false, "unknown", "Execution deadline exceeded. Command start could not be confirmed."},
	} {
		t.Run(test.name, func(t *testing.T) {
			job := domain.ExecutionJob{
				Status:     domain.ExecutionJobStatusFailed,
				Diagnostic: &domain.ExecutionDiagnostic{Code: domain.DiagnosticExecutionDeadline, CommandStarted: test.started},
			}
			diagnostic := toExecutionJobResponse(&job, nil).Diagnostic
			if diagnostic == nil || diagnostic.Code != string(domain.DiagnosticExecutionDeadline) || diagnostic.Category != "timeout" || diagnostic.TimeoutScope != "execution" || diagnostic.CommandState != test.state || diagnostic.Message != test.message || diagnostic.CommandExitCode != nil || diagnostic.HelperExitCode != nil {
				t.Fatalf("unexpected deadline diagnostic: %+v", diagnostic)
			}
		})
	}
}

func TestToExecutionJobResponse_MapsOptionalTiming(t *testing.T) {
	startedAt := time.Date(2026, time.September, 14, 10, 0, 0, 0, time.UTC)
	finishedAt := startedAt.Add(5 * time.Minute)
	response := toExecutionJobResponse(&domain.ExecutionJob{
		ID:        "job-1",
		BuildID:   "build-1",
		StepID:    "step-1",
		CreatedAt: startedAt,
		Timing: &domain.ExecutionTiming{Phases: []domain.ExecutionPhaseTiming{
			{Name: "scheduling", StartedAt: &startedAt, FinishedAt: &finishedAt},
			{Name: "workspace_prepare"},
		}},
	}, nil)
	if response == nil || response.Timing == nil || len(response.Timing.Phases) != 2 {
		t.Fatalf("response=%+v", response)
	}
	phase := response.Timing.Phases[0]
	if phase.Name != "scheduling" || phase.StartedAt == nil || phase.FinishedAt == nil || *phase.StartedAt != startedAt.Format(time.RFC3339) || *phase.FinishedAt != finishedAt.Format(time.RFC3339) {
		t.Fatalf("phase=%+v", phase)
	}
	if response.Timing.Phases[1].StartedAt != nil || response.Timing.Phases[1].FinishedAt != nil {
		t.Fatalf("expected missing timestamps to remain omitted, phase=%+v", response.Timing.Phases[1])
	}
	if toExecutionJobResponse(nil, nil) != nil || toExecutionTimingResponse(nil) != nil {
		t.Fatal("expected nil job and timing responses")
	}
}

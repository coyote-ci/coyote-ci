package build

import (
	"testing"
	"time"

	"github.com/radiation/coyote-ci/backend/internal/domain"

	"github.com/radiation/coyote-ci/backend/internal/platform/config"
	"github.com/radiation/coyote-ci/backend/internal/repository"
	"github.com/radiation/coyote-ci/backend/internal/repository/memory"
)

func TestResourceProfileAdmissionAndReplay(t *testing.T) {
	const project = "688f295a-7656-4dee-b432-11920f2698ce"
	const data = "version: 1\npipeline:\n  name: compile\nsteps:\n  - name: prepare\n    run: pwd\n  - name: compile\n    resource_profile: large\n    run: make\n"
	jobs, outputs := memory.NewExecutionJobRepository(), memory.NewExecutionJobOutputRepository()
	builds := memory.NewQueuedPlanRepository(memory.NewBuildRepository(), jobs, outputs)
	profiles := config.ExecutionProfiles{"large": {CPUMillis: 4000, MemoryMiB: 8192, ProjectIDs: []string{project}}}
	svc := NewBuildServiceFromConfig(builds, nil, nil, BuildServiceConfig{ExecutionBackend: "kubernetes", ResourceProfiles: profiles, ExecutionJobRepo: jobs, ExecutionOutputRepo: outputs})
	input := CreatePipelineBuildInput{ProjectID: "forbidden", PipelineYAML: data}
	if _, denied := svc.CreateBuildFromPipeline(t.Context(), input); denied == nil {
		t.Fatal("missing project grant")
	}
	input.ProjectID = project
	for _, backend := range []string{"inprocess", "docker"} {
		svc.executionBackend = backend
		if _, denied := svc.CreateBuildFromPipeline(t.Context(), input); denied == nil {
			t.Fatal("unsupported backend admitted", backend)
		}
	}
	svc.executionBackend = "kubernetes"
	build, err := svc.CreateBuildFromPipeline(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := jobs.GetJobsByBuildID(t.Context(), build.ID)
	if err != nil || len(prior) != 2 {
		t.Fatal(prior, err)
	}
	compile := prior[1]
	snapshot, err := compile.ResourceSnapshot()
	if err != nil || snapshot == nil || snapshot.CPUMillis != 4000 {
		t.Fatal(snapshot, err)
	}
	expanded := profiles["large"]
	expanded.CPUMillis = 8000
	profiles["large"] = expanded
	now := time.Now().UTC()
	if _, statusErr := builds.UpdateStatus(t.Context(), build.ID, domain.BuildStatusRunning, nil); statusErr != nil {
		t.Fatal(statusErr)
	}
	if _, claimed, claimErr := jobs.ClaimJobByStepID(t.Context(), compile.StepID, repository.StepClaim{ClaimToken: "source", WorkerID: "worker", ClaimedAt: now, LeaseExpiresAt: now.Add(time.Hour)}); claimErr != nil || !claimed {
		t.Fatal(claimed, claimErr)
	}
	if _, outcome, failureErr := jobs.CompleteJobFailure(t.Context(), compile.ID, "source", now, "fixture", domain.ExecutionFailureKindExecution, nil, nil); failureErr != nil || outcome != repository.StepCompletionCompleted {
		t.Fatal(outcome, failureErr)
	}
	if _, statusErr := builds.UpdateStatus(t.Context(), build.ID, domain.BuildStatusFailed, nil); statusErr != nil {
		t.Fatal(statusErr)
	}
	replay, err := svc.RerunBuild(t.Context(), build.ID)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := jobs.GetJobsByBuildID(t.Context(), replay.ID)
	if err != nil || len(runs) != 2 || *runs[1].SpecDigest != *compile.SpecDigest {
		t.Fatal(runs, err)
	}
	partial, partialErr := svc.RerunBuildFromStep(t.Context(), build.ID, compile.StepIndex)
	if partialErr != nil {
		t.Fatal(partialErr)
	}
	retry, retryErr := svc.RetryJob(t.Context(), compile.ID)
	if retryErr != nil || *retry.Job.SpecDigest != *compile.SpecDigest {
		t.Fatal(retry, retryErr)
	}
	for _, attempt := range []domain.Build{partial, retry.Build} {
		replayed, listErr := jobs.GetJobsByBuildID(t.Context(), attempt.ID)
		if listErr != nil || len(replayed) != 1 || *replayed[0].SpecDigest != *compile.SpecDigest {
			t.Fatal(replayed, listErr)
		}
		if job := replayed[0]; job.StepIndex != 0 || job.NodeID != compile.NodeID {
			t.Errorf("replayed job at index %d has node %q; want index 0 and original node %q", job.StepIndex, job.NodeID, compile.NodeID)
		}
	}
	assertDenied := func() {
		t.Helper()
		if _, denied := svc.RerunBuild(t.Context(), build.ID); denied == nil {
			t.Fatal("full rerun admitted")
		}
		if _, denied := svc.RerunBuildFromStep(t.Context(), build.ID, compile.StepIndex); denied == nil {
			t.Fatal("partial rerun admitted")
		}
		if _, denied := svc.RetryJob(t.Context(), compile.ID); denied == nil {
			t.Fatal("retry admitted")
		}
	}
	for _, change := range []config.ExecutionProfile{
		{CPUMillis: 3900, MemoryMiB: 8192, ProjectIDs: []string{project}},
		{CPUMillis: 4000, MemoryMiB: 8191, ProjectIDs: []string{project}},
		{CPUMillis: 4000, MemoryMiB: 8192},
	} {
		profiles["large"] = change
		assertDenied()
	}
	delete(profiles, "large")
	assertDenied()
}

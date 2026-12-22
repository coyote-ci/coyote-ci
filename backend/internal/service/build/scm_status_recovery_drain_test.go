package build

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	memoryrepo "github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/runner"
)

const scmStatusFixtureConnectionID = "00000000-0000-4000-8000-000000000001"

func seedSCMStatusBuild(t *testing.T, builds *memoryrepo.BuildRepository, build domain.Build, steps []domain.BuildStep) domain.Build {
	t.Helper()
	now := time.Now().UTC()
	ctx := domain.WithAuditActor(t.Context(), domain.AuditActor{Origin: domain.AuditOriginAuthDisabled, RequestID: uuid.NewString()})
	jobs := memoryrepo.NewJobRepository()
	projects := memoryrepo.NewProjectRepository(jobs)
	if build.ProjectID == "" {
		build.ProjectID = uuid.NewString()
	}
	if _, err := projects.Create(ctx, domain.Project{ID: build.ProjectID, Slug: "test"}); err != nil {
		t.Fatal(err)
	}
	connections := memoryrepo.NewSCMConnectionRepository().WithGrantProjects(projects)
	app, err := connections.CreateGitHubAppRegistration(ctx, domain.GitHubAppRegistration{ID: uuid.NewString(), AppID: "123", APIBaseURL: "https://api.github.com", WebBaseURL: "https://github.com", PrivateKeySecretRef: "test-key", WebhookSecretRef: "test-hook", CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	build.SCMConnectionID = strPtr(scmStatusFixtureConnectionID)
	identity := domain.RepositoryIdentitySnapshot{RegisteredRepositoryID: *build.RegisteredRepositoryID, SCMConnectionID: *build.SCMConnectionID, ProviderRepositoryID: *build.ProviderRepositoryID}
	if _, connectionErr := connections.CreateGitHubAppInstallationConnection(ctx, domain.SCMConnectionDetail{
		Connection:            domain.SCMConnection{ID: identity.SCMConnectionID, Provider: domain.SCMProviderGitHub, DisplayName: "test", DeploymentKind: "cloud", APIBaseURL: app.APIBaseURL, WebBaseURL: app.WebBaseURL, Enabled: true, CreatedAt: now, UpdatedAt: now},
		GitHubAppRegistration: &app,
		GitHubAppInstallation: &domain.GitHubAppInstallation{ConnectionID: identity.SCMConnectionID, AppRegistrationID: app.ID, InstallationID: "123", AccountLogin: "test", AccountType: "Organization", AccountID: "456", CreatedAt: now, UpdatedAt: now},
	}); connectionErr != nil {
		t.Fatal(connectionErr)
	}
	registrations := memoryrepo.NewSCMRepositoryRegistrationRepository()
	if build.RepoURL == nil {
		build.RepoURL = strPtr("https://github.com/test/project.git")
	}
	registration, registerErr := registrations.Create(ctx, domain.SCMRepositoryRegistration{ID: identity.RegisteredRepositoryID, ConnectionID: identity.SCMConnectionID, ProviderRepositoryID: identity.ProviderRepositoryID,
		Owner: "test", Name: "project", FullName: "test/project", CloneURL: *build.RepoURL, WebURL: "https://github.com/test/project", CreatedAt: now, UpdatedAt: now, MetadataRefreshedAt: now})
	if registerErr != nil {
		t.Fatal(registerErr)
	}
	build.RepoURL = &registration.CloneURL
	if _, _, grantErr := connections.GrantProjectAudited(ctx, domain.SCMProjectConnectionGrant{ProjectID: build.ProjectID, ConnectionID: identity.SCMConnectionID, CreatedAt: time.Now()}); grantErr != nil {
		t.Fatal(grantErr)
	}
	jobs.WithSCMBindings(connections, registrations, memoryrepo.NewQueuedPlanRepository(builds, memoryrepo.NewExecutionJobRepository(), memoryrepo.NewExecutionJobOutputRepository()))
	_, stored, createErr := jobs.CreateAuthorizedSCMJob(ctx, domain.Job{ID: *build.JobID, ProjectID: build.ProjectID, RepositoryID: build.RegisteredRepositoryID, RepositoryURL: *build.RepoURL, Enabled: true}, &repository.InitialJobBuildPlan{Build: build, Steps: steps}, identity)
	if createErr != nil {
		t.Fatal(createErr)
	}
	switch build.Status {
	case domain.BuildStatusCanceled:
		stored, _, err = builds.CancelBuild(ctx, build.ID, "", *build.FinishedAt)
	case domain.BuildStatusRunning, domain.BuildStatusSuccess, domain.BuildStatusFailed:
		stored, err = builds.UpdateStatus(ctx, build.ID, build.Status, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func newTerminalTestDrain(t *testing.T, builds *memoryrepo.BuildRepository, publisher *recordingSCMPublisher, batchSize int) *SCMStatusRecoveryDrain {
	t.Helper()
	reporter, err := NewSCMStatusReporter(SCMStatusReporterConfig{BuildRepo: builds, DeliveryRepo: memoryrepo.NewSCMStatusDeliveryRepository(), Publisher: publisher, ProjectRepo: &fakeSCMProjectRepository{project: domain.Project{Slug: "test"}}})
	if err != nil {
		t.Fatal(err)
	}
	drain, err := NewSCMStatusRecoveryDrain(SCMStatusRecoveryDrainConfig{Reporter: reporter, ListTerminalBuilds: builds.ListSCMTerminalBuilds, Interval: time.Second, BatchSize: batchSize})
	if err != nil {
		t.Fatal(err)
	}
	return drain
}

func TestSCMStatusDiscoveryReusesContextAfterProjectRename(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	builds := memoryrepo.NewBuildRepository()
	build := seedSCMStatusBuild(t, builds, scmMappedBuild(domain.Build{ID: "build", JobID: strPtr("job"), CommitSHA: strPtr("sha"), CreatedAt: now, Status: domain.BuildStatusRunning}), nil)
	publisher := &recordingSCMPublisher{}
	drain := newTerminalTestDrain(t, builds, publisher, 2)
	if notifyErr := drain.reporter.NotifyBuildStatus(ctx, build); notifyErr != nil {
		t.Fatal(notifyErr)
	}
	if _, finishErr := builds.UpdateStatus(ctx, build.ID, domain.BuildStatusSuccess, nil); finishErr != nil {
		t.Fatal(finishErr)
	}
	for _, slug := range []string{"renamed", "renamed-again"} {
		drain.reporter.projectRepo = &fakeSCMProjectRepository{project: domain.Project{Slug: slug}}
		if _, scanErr := drain.RunIteration(ctx); scanErr != nil {
			t.Fatal(scanErr)
		}
	}
	if len(publisher.reqs) != 2 || publisher.reqs[0].State != domain.SCMCommitStatusStatePending || publisher.reqs[1].State != domain.SCMCommitStatusStateSuccess || publisher.reqs[0].Context != "coyote/test/job" || publisher.reqs[1].Context != publisher.reqs[0].Context {
		t.Fatalf("expected pending then success on original context only: %+v", publisher.reqs)
	}
}

func TestSCMStatusDiscoveryAfterWorkerCompletion(t *testing.T) {
	for _, path := range []string{"synchronous", "kubernetes-result"} {
		for _, status := range []runner.RunStepStatus{runner.RunStepStatusSuccess, runner.RunStepStatusFailed} {
			t.Run(path+"/"+string(status), func(t *testing.T) {
				ctx := context.Background()
				worker, builds, _, request := newAtomicSynchronousSourceFixture(t, true, false, true)
				publisher := &recordingSCMPublisher{}
				drain := newTerminalTestDrain(t, builds, publisher, 2)
				build, err := builds.GetByID(ctx, request.BuildID)
				if err != nil {
					t.Fatal(err)
				}
				if notifyErr := drain.reporter.NotifyBuildStatus(ctx, build); notifyErr != nil {
					t.Fatal(notifyErr)
				}
				if _, scanErr := drain.RunIteration(ctx); scanErr != nil || len(publisher.reqs) != 1 || publisher.reqs[0].State != domain.SCMCommitStatusStatePending {
					t.Fatalf("before completion: %+v %v", publisher.reqs, scanErr)
				}
				now := time.Now().UTC()
				result := runner.RunStepResult{Status: status, StartedAt: now, FinishedAt: now}
				if path == "synchronous" {
					worker.runner = &fakeRunner{result: result}
					_, _, err = worker.RunStep(ctx, request)
				} else {
					request.RequireAtomicExecutionCompletion = true
					_, err = worker.HandleStepResult(ctx, request, result)
				}
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if _, scanErr := drain.RunIteration(ctx); scanErr != nil {
						t.Fatal(scanErr)
					}
				}
				want := domain.SCMCommitStatusStateSuccess
				if status == runner.RunStepStatusFailed {
					want = domain.SCMCommitStatusStateFailure
				}
				if len(publisher.reqs) != 2 || publisher.reqs[1].State != want {
					t.Fatalf("posts: %+v, want pending then %s", publisher.reqs, want)
				}
			})
		}
	}
}

func TestSCMStatusDiscoveryPagesAndWraps(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	builds := memoryrepo.NewBuildRepository()
	publisher := &recordingSCMPublisher{}
	drain := newTerminalTestDrain(t, builds, publisher, 1)
	drain.now = func() time.Time { return now }
	create := func(id string, finished time.Time, sha *string, mapped bool) domain.Build {
		build := domain.Build{ID: id, JobID: strPtr("job"), CreatedAt: finished, FinishedAt: &finished, Status: domain.BuildStatusCanceled, CommitSHA: sha, RepoURL: strPtr("https://github.com/test/project")}
		if mapped {
			return seedSCMStatusBuild(t, builds, scmMappedBuild(build), nil)
		}
		build.JobID = strPtr("legacy-job")
		stored, err := builds.Create(ctx, build)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	converged := create("c", now, strPtr("c"), true)
	if err := drain.reporter.NotifyBuildStatus(ctx, converged); err != nil {
		t.Fatal(err)
	}
	create("b", now, nil, true)
	canceled := create("a", now, strPtr("a"), true)
	canceled.Status = domain.BuildStatusRunning
	if err := drain.reporter.NotifyBuildStatus(ctx, canceled); err != nil {
		t.Fatal(err)
	}
	create("old", now.Add(-7*24*time.Hour-time.Second), strPtr("old"), true)
	create("legacy", now, strPtr("legacy"), false)
	for index, count := range []int{2, 2, 3, 3, 4} {
		if _, err := drain.RunIteration(ctx); err != nil {
			t.Fatal(err)
		}
		if len(publisher.reqs) != count {
			t.Fatalf("page %d: %+v", index, publisher.reqs)
		}
		if index == 0 {
			create("d", now, strPtr("d"), true)
		}
	}
	if publisher.reqs[2].CommitSHA != "a" || publisher.reqs[2].State != domain.SCMCommitStatusStateError || publisher.reqs[3].CommitSHA != "d" {
		t.Fatalf("unexpected terminal posts: %+v", publisher.reqs)
	}
}

type unavailableRetryScan struct {
	scmStatusDeliveryRepository
	err error
}

type failingIntentLookup struct {
	scmStatusDeliveryRepository
	err error
}

func (repo failingIntentLookup) GetByRepositoryIdentity(ctx context.Context, connection, providerID, sha, contextName string) (domain.SCMStatusDelivery, error) {
	if sha == "unavailable" {
		return domain.SCMStatusDelivery{}, repo.err
	}
	return repo.scmStatusDeliveryRepository.GetByRepositoryIdentity(ctx, connection, providerID, sha, contextName)
}

func TestSCMStatusDiscoveryContinuesAfterIntentLookupError(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	builds := memoryrepo.NewBuildRepository()
	publisher := &recordingSCMPublisher{}
	drain := newTerminalTestDrain(t, builds, publisher, 3)
	for _, sha := range []string{"unavailable", "available"} {
		seedSCMStatusBuild(t, builds, scmMappedBuild(domain.Build{ID: sha, JobID: strPtr("job"), CommitSHA: strPtr(sha), Status: domain.BuildStatusSuccess, CreatedAt: now}), nil)
	}
	deliveries := drain.reporter.deliveryRepo
	failure := errors.New("identity lookup unavailable")
	drain.reporter.deliveryRepo = failingIntentLookup{deliveries, failure}
	if _, err := drain.RunIteration(ctx); !errors.Is(err, failure) {
		t.Fatalf("expected discovery error, got %v", err)
	}
	if len(publisher.reqs) != 1 || publisher.reqs[0].CommitSHA != "available" {
		t.Fatalf("posts during lookup failure: %+v", publisher.reqs)
	}
	drain.reporter.deliveryRepo = deliveries
	if _, err := drain.RunIteration(ctx); err != nil {
		t.Fatal(err)
	}
	if len(publisher.reqs) != 2 || publisher.reqs[1].CommitSHA != "unavailable" {
		t.Fatalf("posts after lookup recovered: %+v", publisher.reqs)
	}
}

func (repo unavailableRetryScan) ListRecoverable(context.Context, repository.SCMStatusDeliveryRecoverableScanInput) ([]domain.SCMStatusDelivery, error) {
	return nil, repo.err
}

func TestSCMStatusDiscoveryContinuesWhenRetryScanFails(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	builds := memoryrepo.NewBuildRepository()
	publisher := &recordingSCMPublisher{}
	drain := newTerminalTestDrain(t, builds, publisher, 4)
	failure := errors.New("retry scan failed")
	drain.reporter.deliveryRepo = unavailableRetryScan{drain.reporter.deliveryRepo, failure}
	for _, attempt := range []int{1, 2} {
		id := "older"
		if attempt == 2 {
			id = "newer"
		}
		seedSCMStatusBuild(t, builds, scmMappedBuild(domain.Build{ID: id, CreatedAt: now, Status: domain.BuildStatusSuccess, JobID: strPtr("job"), CommitSHA: strPtr("sha"), AttemptNumber: attempt}), nil)
	}
	for range 2 {
		if _, err := drain.RunIteration(ctx); !errors.Is(err, failure) {
			t.Fatalf("retry error: %v", err)
		}
	}
	row, err := drain.reporter.deliveryRepo.GetByRepositoryIdentity(ctx, scmStatusFixtureConnectionID, "provider-repository-1", "sha", "coyote/test/job")
	if err != nil || row.BuildID != "newer" || len(publisher.reqs) != 1 {
		t.Fatalf("delivery: %+v posts: %+v error: %v", row, publisher.reqs, err)
	}
}

func TestSCMStatusDiscoveryLeavesTerminalFailuresAlone(t *testing.T) {
	for _, failure := range []error{errors.New("invalid configuration"), timeoutPublisherError{}} {
		t.Run(failure.Error(), func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			builds := memoryrepo.NewBuildRepository()
			build := seedSCMStatusBuild(t, builds, scmMappedBuild(domain.Build{ID: "build", CreatedAt: now, Status: domain.BuildStatusFailed, JobID: strPtr("job"), CommitSHA: strPtr("sha")}), nil)
			publisher := &recordingSCMPublisher{err: failure}
			drain := newTerminalTestDrain(t, builds, publisher, 2)
			drain.reporter.retryPolicy.maxAttempts = 1
			if notifyErr := drain.reporter.NotifyBuildStatus(ctx, build); notifyErr == nil {
				t.Fatal("expected failure")
			}
			if _, scanErr := drain.RunIteration(ctx); scanErr != nil || len(publisher.reqs) != 1 {
				t.Fatalf("terminal failure retried: %+v %v", publisher.reqs, scanErr)
			}
		})
	}
}

func TestSCMStatusRecoveryDrain_RunIteration_ReclaimsAndConverges(t *testing.T) {
	jobID := "job-1"
	build := scmMappedBuild(domain.Build{
		ID:            "build-1",
		ProjectID:     "project-1",
		JobID:         &jobID,
		AttemptNumber: 1,
		CreatedAt:     time.Date(2026, 7, 16, 19, 0, 0, 0, time.UTC),
		Status:        domain.BuildStatusQueued,
		CommitSHA:     strPtr("deadbeef"),
		RepoURL:       strPtr("https://github.com/octo/repo.git"),
	})
	buildRepo := &multiBuildRepository{builds: map[string]domain.Build{"build-1": build}, byJob: map[string][]domain.Build{jobID: {build}}}
	deliveryRepo := memoryrepo.NewSCMStatusDeliveryRepository()
	publisher := &recordingSCMPublisher{err: timeoutPublisherError{}}
	reporter, err := NewSCMStatusReporter(SCMStatusReporterConfig{
		BuildRepo:    buildRepo,
		ProjectRepo:  &fakeSCMProjectRepository{project: domain.Project{ID: "project-1", Slug: "payments"}},
		DeliveryRepo: deliveryRepo,
		Publisher:    publisher,
	})
	if err != nil {
		t.Fatalf("new reporter failed: %v", err)
	}
	now := time.Date(2026, 7, 16, 19, 1, 0, 0, time.UTC)
	reporter.now = func() time.Time { return now }
	if notifyErr := reporter.NotifyBuildStatus(context.Background(), build); notifyErr == nil {
		t.Fatal("expected initial retryable failure")
	}

	delivery, getErr := deliveryRepo.GetByRepositoryIdentity(context.Background(), "scm-connection-1", "provider-repository-1", "deadbeef", "coyote/payments/job-1")
	if getErr != nil {
		t.Fatalf("get delivery failed: %v", getErr)
	}
	if delivery.Status != domain.SCMStatusDeliveryStatusRetryWaiting || delivery.NextAttemptAt == nil {
		t.Fatalf("expected retry_waiting delivery, got %+v", delivery)
	}

	publisher.err = nil
	drain, drainErr := NewSCMStatusRecoveryDrain(SCMStatusRecoveryDrainConfig{Reporter: reporter, Interval: time.Second, BatchSize: 10})
	if drainErr != nil {
		t.Fatalf("new drain failed: %v", drainErr)
	}
	recoveryNow := delivery.NextAttemptAt.Add(time.Second)
	reporter.now = func() time.Time { return recoveryNow }
	drain.now = func() time.Time { return recoveryNow }
	scanFailure := errors.New("terminal scan failed")
	drain.listTerminalBuilds = func(context.Context, time.Time, time.Time, string, int) ([]domain.Build, error) {
		return nil, scanFailure
	}

	result, runErr := drain.RunIteration(context.Background())
	if !errors.Is(runErr, scanFailure) {
		t.Fatalf("run iteration failed: %v", runErr)
	}
	if result.Scanned != 1 || result.RetryClaimed != 1 || result.Sent != 1 || result.Errors != 0 {
		t.Fatalf("unexpected recovery iteration result: %+v", result)
	}

	recovered, recoveredErr := deliveryRepo.GetByRepositoryIdentity(context.Background(), "scm-connection-1", "provider-repository-1", "deadbeef", "coyote/payments/job-1")
	if recoveredErr != nil {
		t.Fatalf("get recovered delivery failed: %v", recoveredErr)
	}
	if recovered.Status != domain.SCMStatusDeliveryStatusSent {
		t.Fatalf("expected sent delivery after recovery, got %+v", recovered)
	}
}

func TestSCMStatusRecoveryDrain_RunIteration_ReassertsAfterInterruptedReplacement(t *testing.T) {
	jobID := "job-1"
	build := scmMappedBuild(domain.Build{
		ID:            "build-2",
		ProjectID:     "project-1",
		JobID:         &jobID,
		AttemptNumber: 2,
		CreatedAt:     time.Date(2026, 7, 16, 20, 0, 0, 0, time.UTC),
		Status:        domain.BuildStatusSuccess,
		CommitSHA:     strPtr("deadbeef"),
		RepoURL:       strPtr("https://github.com/octo/repo.git"),
	})
	buildRepo := &multiBuildRepository{builds: map[string]domain.Build{"build-2": build}, byJob: map[string][]domain.Build{jobID: {build}}}
	deliveryRepo := memoryrepo.NewSCMStatusDeliveryRepository()
	publisher := newBlockingSCMPublisher(nil, nil)
	reporter, err := NewSCMStatusReporter(SCMStatusReporterConfig{
		BuildRepo:    buildRepo,
		ProjectRepo:  &fakeSCMProjectRepository{project: domain.Project{ID: "project-1", Slug: "payments"}},
		DeliveryRepo: deliveryRepo,
		Publisher:    publisher,
	})
	if err != nil {
		t.Fatalf("new reporter failed: %v", err)
	}
	now := time.Date(2026, 7, 16, 20, 1, 0, 0, time.UTC)
	reporter.now = func() time.Time { return now }

	planned, ok, planErr := reporter.planDelivery(context.Background(), build)
	if planErr != nil || !ok {
		t.Fatalf("plan delivery failed: ok=%v err=%v", ok, planErr)
	}
	claimResult, claimErr := deliveryRepo.AcquireForDelivery(context.Background(), repository.SCMStatusDeliveryClaimInput{
		Delivery:      planned,
		ClaimOwner:    reporter.claimOwner,
		Now:           now,
		ClaimDuration: reporter.claimDuration,
		MaxAttempts:   reporter.retryPolicy.maxAttempts,
	})
	if claimErr != nil {
		t.Fatalf("acquire delivery failed: %v", claimErr)
	}
	reassertAt := now.Add(2 * time.Second)
	_, updateErr := deliveryRepo.RecordRetryableFailure(context.Background(), repository.SCMStatusDeliveryRecordFailureInput{
		DeliveryID:      claimResult.Delivery.ID,
		ClaimOwner:      reporter.claimOwner,
		ClaimedAt:       *claimResult.Delivery.ClaimedAt,
		FailedAt:        now,
		NextAttemptAt:   &reassertAt,
		FailureCategory: domain.SCMStatusDeliveryFailureCategoryRetryable,
		FailureReason:   scmStatusFailureReasonAuthoritativeReassert,
	})
	if updateErr != nil {
		t.Fatalf("schedule authoritative reassert failed: %v", updateErr)
	}
	publisher.forceRemote(SCMCommitStatusPublishRequest{
		Provider:        "github",
		RepositoryOwner: "repository-snapshot",
		RepositoryName:  "repository-snapshot",
		CommitSHA:       "deadbeef",
		Context:         "coyote/payments/job-1",
		State:           domain.SCMCommitStatusStatePending,
		Description:     "Coyote build is queued",
	})

	drain, drainErr := NewSCMStatusRecoveryDrain(SCMStatusRecoveryDrainConfig{Reporter: reporter, Interval: time.Second, BatchSize: 10})
	if drainErr != nil {
		t.Fatalf("new drain failed: %v", drainErr)
	}
	recoveryNow := reassertAt.Add(time.Second)
	reporter.now = func() time.Time { return recoveryNow }
	drain.now = func() time.Time { return recoveryNow }

	result, runErr := drain.RunIteration(context.Background())
	if runErr != nil {
		t.Fatalf("run iteration failed: %v", runErr)
	}
	if result.Scanned != 1 || result.RetryClaimed != 1 || result.Sent != 1 || result.Errors != 0 {
		t.Fatalf("unexpected recovery iteration result: %+v", result)
	}

	finalRemote, ok := publisher.remoteState("github", "repository-snapshot", "repository-snapshot", "deadbeef", "coyote/payments/job-1")
	if !ok || finalRemote.State != domain.SCMCommitStatusStateSuccess {
		t.Fatalf("expected authoritative success state after recovery, got ok=%v req=%+v", ok, finalRemote)
	}
	recovered, recoveredErr := deliveryRepo.GetByRepositoryIdentity(context.Background(), "scm-connection-1", "provider-repository-1", "deadbeef", "coyote/payments/job-1")
	if recoveredErr != nil {
		t.Fatalf("get recovered delivery failed: %v", recoveredErr)
	}
	if recovered.Status != domain.SCMStatusDeliveryStatusSent {
		t.Fatalf("expected sent delivery after authoritative reassert recovery, got %+v", recovered)
	}
}

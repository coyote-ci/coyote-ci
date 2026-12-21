package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestExternalImageBuildRepositoryCreatesIdempotentIntentAndCopiesSubmissionTime(t *testing.T) {
	repo := NewExternalImageBuildRepository()
	now := time.Date(2026, time.September, 13, 12, 0, 0, 0, time.UTC)
	repo.now = func() time.Time { return now }
	ctx := context.Background()

	created, createErr := repo.CreateIntent(ctx, domain.ExternalImageBuild{ExecutionJobID: "execution-1", Provider: domain.ImageBuildProviderCloudBuild, TargetImageReference: "coyote-ci/backend", PublishedImageReference: "registry.example/ci/coyote-ci/backend:1.2.3"})
	if createErr != nil || created.SubmissionState != domain.ExternalImageBuildSubmissionIntent || !created.CreatedAt.Equal(now) {
		t.Fatalf("created=%+v err=%v", created, createErr)
	}
	duplicate, duplicateErr := repo.CreateIntent(ctx, domain.ExternalImageBuild{ExecutionJobID: "execution-1", Provider: domain.ImageBuildProviderCloudBuild, TargetImageReference: "other"})
	if duplicateErr != nil || duplicate.TargetImageReference != "coyote-ci/backend" {
		t.Fatalf("duplicate=%+v err=%v", duplicate, duplicateErr)
	}

	submittedAt := now.Add(time.Minute)
	created.SubmissionState = domain.ExternalImageBuildSubmissionSubmitted
	created.SubmittedAt = &submittedAt
	created.PublishedImageDigestReference = "registry.example/ci/coyote-ci/backend@sha256:abc"
	updated, updateErr := repo.Update(ctx, created)
	if updateErr != nil || updated.SubmittedAt == nil || !updated.SubmittedAt.Equal(submittedAt) || updated.PublishedImageDigestReference != "registry.example/ci/coyote-ci/backend@sha256:abc" {
		t.Fatalf("updated=%+v err=%v", updated, updateErr)
	}
	*updated.SubmittedAt = time.Time{}
	stored, getErr := repo.GetByExecutionJobID(ctx, "execution-1")
	if getErr != nil || stored.SubmittedAt == nil || !stored.SubmittedAt.Equal(submittedAt) {
		t.Fatalf("stored=%+v err=%v", stored, getErr)
	}
}

func TestExternalImageBuildRepositoryRejectsUnknownReadsAndUpdates(t *testing.T) {
	repo := NewExternalImageBuildRepository()
	if _, getErr := repo.GetByExecutionJobID(context.Background(), "missing"); !errors.Is(getErr, repository.ErrExternalImageBuildNotFound) {
		t.Fatalf("get error=%v", getErr)
	}
	if _, updateErr := repo.Update(context.Background(), domain.ExternalImageBuild{ExecutionJobID: "missing"}); !errors.Is(updateErr, repository.ErrExternalImageBuildNotFound) {
		t.Fatalf("update error=%v", updateErr)
	}
}

func TestExternalImageBuildRepository_JobBackedIntentRequiresLiveClaim(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	activeUntil := now.Add(time.Minute)
	jobs := NewExecutionJobRepository()
	intents := jobs.ExternalImageBuilds()
	intents.now = func() time.Time { return now }
	if _, createErr := jobs.CreateJobsForBuild(ctx, []domain.ExecutionJob{
		{ID: "queued", Status: domain.ExecutionJobStatusQueued},
		{ID: "canceled", Status: domain.ExecutionJobStatusCanceled, ClaimToken: stringPtr("claim"), ClaimExpiresAt: &activeUntil},
		{ID: "unclaimed", Status: domain.ExecutionJobStatusRunning, ClaimExpiresAt: &activeUntil},
		{ID: "no-expiry", Status: domain.ExecutionJobStatusRunning, ClaimToken: stringPtr("claim")},
		{ID: "expired", Status: domain.ExecutionJobStatusRunning, ClaimToken: stringPtr("claim"), ClaimExpiresAt: &now},
	}); createErr != nil {
		t.Fatal(createErr)
	}
	for _, jobID := range []string{"missing", "queued", "canceled", "unclaimed", "no-expiry", "expired"} {
		t.Run(jobID, func(t *testing.T) {
			if _, intentErr := intents.CreateIntent(ctx, domain.ExternalImageBuild{ExecutionJobID: jobID}); !errors.Is(intentErr, repository.ErrExternalImageBuildNotFound) {
				t.Fatalf("create intent error=%v", intentErr)
			}
			if _, getErr := intents.GetByExecutionJobID(ctx, jobID); !errors.Is(getErr, repository.ErrExternalImageBuildNotFound) {
				t.Fatalf("read intent error=%v", getErr)
			}
		})
	}
}

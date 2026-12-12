package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type credentialIssueRepository struct {
	repository.ServiceAccountCredentialRepository
	calls int
}

func (repo *credentialIssueRepository) IssueCredential(_ context.Context, credential domain.ServiceAccountCredential, _ string, _ domain.AuditActor) (domain.ServiceAccountCredential, error) {
	repo.calls++
	return credential, nil
}

func TestMachineCredentialLifetimePrecision(t *testing.T) {
	clock := time.Date(2026, time.January, 1, 2, 3, 4, 111222333, time.UTC)
	base := clock.Truncate(time.Microsecond)
	account := uuid.NewString()
	actor := domain.AuditActor{PrincipalID: uuid.NewString(), RequestID: uuid.NewString()}
	for _, test := range []struct {
		name               string
		defaults, max, age time.Duration
		want               time.Duration
		useDefault         bool
		invalid            bool
	}{
		{"default", time.Hour, 2 * time.Hour, 0, time.Hour, true, false},
		{"exact max", time.Hour, 2 * time.Hour, 2 * time.Hour, 2 * time.Hour, false, false},
		{"just over max", time.Hour, 2 * time.Hour, 2*time.Hour + time.Nanosecond, 0, false, true},
		{"fractional usec rounded down", time.Hour, 2 * time.Hour, 1999 * time.Nanosecond, time.Microsecond, false, false},
		{"sub-microsecond rejected", time.Hour, 2 * time.Hour, 999 * time.Nanosecond, 0, false, true},
		{"one microsecond policy", time.Microsecond, time.Microsecond, 0, time.Microsecond, true, false},
		{"not in the future", time.Hour, 2 * time.Hour, 0, 0, false, true},
		{"prospective reduced default", 10 * time.Minute, 20 * time.Minute, 0, 10 * time.Minute, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &credentialIssueRepository{}
			svc := NewServiceAccountCredentialService(repo, true, test.defaults, test.max)
			svc.now = func() time.Time { return clock }
			expires := base.Add(test.age)
			requested := &expires
			if test.useDefault {
				requested = nil
			}
			created, err := svc.Issue(t.Context(), account, "rotation", []string{"artifact:read"}, requested, actor)
			if test.invalid {
				if !errors.Is(err, repository.ErrServiceAccountCredentialExpiration) || repo.calls != 0 || created.Secret != "" {
					t.Fatalf("invalid expiry reached repository or generated a response: %v", err)
				}
				return
			}
			if err != nil || repo.calls != 1 || created.Secret == "" || !created.Credential.CreatedAt.Equal(base) || !created.Credential.ExpiresAt.Equal(base.Add(test.want)) {
				t.Fatalf("unexpected issue result: %+v %v", created.Credential, err)
			}
		})
	}
}

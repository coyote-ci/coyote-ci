package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/artifact"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestExecutionArtifactAuthorityRequiresQuiescedBoundRuntime(t *testing.T) {
	ctx := t.Context()
	authority, identity, repo, job := newExecutionTransferFixture(t)
	repo.evidence.Descriptor.Operations[domain.EvidenceArtifactCollect] = domain.EvidenceConditional
	repo.evidence.Launch = &domain.ExecutionLaunchGrant{RuntimeInstanceID: identity.runtime}
	now, code := time.Now().UTC(), 17
	repo.evidence.Facts[string(domain.EvidenceCommandExited)] = domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code, ObservedAt: now}
	role := domain.WorkspaceHelperRoleEvidenceArtifact
	if _, earlyErr := authority.Exchange(ctx, "projected", job.ID, "pod-1", role, false); !errors.Is(earlyErr, repository.ErrExecutionEvidencePrerequisite) {
		t.Fatalf("terminal-only runtime got artifact authority: %v", earlyErr)
	}
	repo.evidence.Facts[string(domain.EvidenceWorkspaceQuiesced)] = domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: now}
	for _, other := range []domain.WorkspaceHelperRole{domain.WorkspaceHelperRoleEvidencePublish, domain.WorkspaceHelperRoleEvidenceCacheSave} {
		if _, exchangeErr := authority.Exchange(ctx, "projected", job.ID, "pod-1", other, false); !errors.Is(exchangeErr, repository.ErrExecutionEvidencePrerequisite) {
			t.Fatalf("failed command got %s authority: %v", other, exchangeErr)
		}
	}
	token, err := authority.Exchange(ctx, "projected", job.ID, "pod-1", role, false)
	if err != nil {
		t.Fatal(err)
	}
	service := &ExecutionArtifactService{authority: authority}
	identity.draining = true
	if _, _, startErr := service.authorize(ctx, token, true); !errors.Is(startErr, ErrResourceEvidenceUnavailable) {
		t.Fatalf("terminating workload could start collection: %v", startErr)
	}
	if _, workload, drainErr := service.authorize(ctx, token, false); drainErr != nil || workload.RuntimeInstanceID != identity.runtime {
		t.Fatalf("bound workload could not drain: %+v %v", workload, drainErr)
	}
	identity.gone = true
	if _, _, goneErr := service.authorize(ctx, token, false); !errors.Is(goneErr, ErrResourceEvidenceUnavailable) {
		t.Fatalf("disappeared workload could drain: %v", goneErr)
	}
}

func TestExecutionArtifactPlannerPreservesLegacyRules(t *testing.T) {
	pipeline := `version: 1
steps:
  - name: first
    run: true
    artifacts:
      - name: earlier
        path: out.txt
  - name: last
    run: true
    working_dir: nested
    artifacts:
      - name: first-match
        path: '*.txt'
      - name: later-match
        path: out.txt
artifacts:
  - nested/out.txt
`
	build := domain.Build{PipelineConfigYAML: &pipeline}
	steps := []domain.BuildStep{{ID: "first", ArtifactPaths: []string{"out.txt"}}, {ID: "last", StepIndex: 1, WorkingDir: "nested", ArtifactPaths: []string{"*.txt", "out.txt"}}}
	for _, test := range []struct {
		name        string
		index       int
		succeeded   bool
		firstStatus domain.BuildStepStatus
		wantKeys    []string
		wantName    string
	}{
		{"success before later step", 0, true, domain.BuildStepStatusRunning, []string{"first"}, "earlier"},
		{"success with unfinished prior step", 1, true, domain.BuildStepStatusRunning, []string{"last"}, "first-match"},
		{"success at final step", 1, true, domain.BuildStepStatusSuccess, []string{"last", "build"}, "first-match"},
		{"failure waits for earlier step", 1, false, domain.BuildStepStatusRunning, nil, ""},
		{"failure after earlier step", 1, false, domain.BuildStepStatusSuccess, []string{"first", "last", "build"}, "first-match"},
		{"failure before later step", 0, false, domain.BuildStepStatusRunning, []string{"first", "last", "build"}, "earlier"},
	} {
		t.Run(test.name, func(t *testing.T) {
			steps[0].Status = test.firstStatus
			job := domain.ExecutionJob{StepID: steps[test.index].ID, StepIndex: test.index, NodeID: fmt.Sprintf("node-%03d", test.index)}
			definitions, err := planExecutionArtifacts(build, job, steps, test.succeeded)
			if err != nil || len(definitions) != len(test.wantKeys) {
				t.Fatalf("unexpected plan: %+v, %v", definitions, err)
			}
			matchPath := "out.txt"
			if test.index == 1 {
				matchPath = "nested/out.txt"
			}
			for index, definition := range definitions {
				wantPatterns := map[string][]string{"first": {"out.txt"}, "last": {"nested/*.txt", "nested/out.txt"}, "build": {"nested/out.txt"}}
				if definition.Key() != test.wantKeys[index] || !slices.Equal(definition.Patterns, wantPatterns[definition.Key()]) || matchingArtifactDeclaration(definition.Declarations, matchPath).Name != test.wantName {
					t.Fatalf("unexpected scope or executing-node declaration order: %+v", definition)
				}
			}
		})
	}
}

type artifactUploadRepository struct {
	repository.ExecutionArtifactCollectionRepository
	target       repository.ExecutionArtifactUploadTarget
	ack          domain.ExecutionArtifactAck
	candidates   []domain.BuildArtifact
	commitErr    error
	afterCommit  func()
	readAckCalls int
}

func (repo *artifactUploadRepository) ReadExecutionArtifactAdmission(context.Context, repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, repository.ExecutionArtifactUploadTarget, error) {
	return repo.ack, repo.target, nil
}

func (repo *artifactUploadRepository) ReadExecutionArtifactAck(context.Context, repository.ExecutionEvidenceClaim, repository.ExecutionEvidenceWorkload, domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	repo.readAckCalls++
	return repo.ack, nil
}

func (repo *artifactUploadRepository) CommitExecutionArtifactUpload(_ context.Context, _ repository.ExecutionEvidenceClaim, _ repository.ExecutionEvidenceWorkload, upload domain.ExecutionArtifactUpload, candidate domain.BuildArtifact) (domain.ExecutionArtifactAck, error) {
	repo.candidates = append(repo.candidates, candidate)
	if repo.commitErr != nil {
		return domain.ExecutionArtifactAck{}, repo.commitErr
	}
	if repo.afterCommit != nil {
		repo.afterCommit()
	}
	return domain.ExecutionArtifactAck{ExecutionArtifactUpload: upload, ArtifactID: repo.candidates[0].ID}, nil
}

func TestExecutionArtifactUploadValidatesReplayAndIsolatesStorage(t *testing.T) {
	for _, test := range []struct {
		name, body                    string
		changeSize                    int64
		replay, fence, rotate, expire bool
		cancelAfterCommit             bool
		commitErr, wantErr            error
		wantCandidates, wantReads     int
	}{
		{name: "exact replay", body: "data", replay: true, wantReads: 1},
		{name: "capability expires during replay", body: "data", replay: true, expire: true, wantReads: 1},
		{name: "capability expires during upload", body: "data", expire: true, wantCandidates: 1},
		{name: "conflicting replay body", body: "evil", replay: true, wantErr: repository.ErrExecutionEvidenceInvalid},
		{name: "short replay body", body: "dat", replay: true, wantErr: repository.ErrExecutionEvidenceInvalid},
		{name: "duplicate in flight", body: "data", wantCandidates: 1},
		{name: "request canceled after commit", body: "data", cancelAfterCommit: true, wantCandidates: 1},
		{name: "uncertain commit", body: "data", commitErr: io.ErrUnexpectedEOF, wantErr: io.ErrUnexpectedEOF, wantCandidates: 1},
		{name: "valid bytes for conflicting publication", body: "evil", commitErr: repository.ErrExecutionEvidenceConflict, wantErr: repository.ErrExecutionEvidenceConflict, wantCandidates: 1},
		{name: "wrong checksum", body: "evil", wantErr: repository.ErrExecutionEvidenceInvalid},
		{name: "short stream", body: "data", changeSize: 1, wantErr: repository.ErrExecutionEvidenceInvalid},
		{name: "long stream", body: "data", changeSize: -1, wantErr: repository.ErrExecutionEvidenceInvalid},
		{name: "identity lost while streaming", body: "data", fence: true, wantErr: ErrResourceMismatch},
		{name: "claim rotated while streaming", body: "data", rotate: true, expire: true, wantErr: repository.ErrWorkloadLeaseTransition},
		{name: "workload lost during replay", body: "data", replay: true, fence: true, expire: true, wantErr: ErrResourceMismatch},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := artifact.NewFilesystemStore(t.TempDir())
			authority, identity, evidence, job := newExecutionTransferFixture(t)
			now := authority.capabilities.now()
			authority.capabilities.now = func() time.Time { return now }
			*job.ClaimExpiresAt = now.Add(2 * workspaceHelperCapabilityLifetime)
			evidence.evidence.Descriptor.Operations[domain.EvidenceArtifactCollect] = domain.EvidenceConditional
			evidence.evidence.Launch = &domain.ExecutionLaunchGrant{RuntimeInstanceID: identity.runtime}
			code := 0
			evidence.evidence.Facts[string(domain.EvidenceCommandExited)] = domain.ExecutionEvidenceFact{Kind: domain.EvidenceCommandExited, ExitCode: &code, ObservedAt: now}
			evidence.evidence.Facts[string(domain.EvidenceWorkspaceQuiesced)] = domain.ExecutionEvidenceFact{Kind: domain.EvidenceWorkspaceQuiesced, ObservedAt: now}
			token, err := authority.Exchange(t.Context(), "projected", job.ID, "pod-1", domain.WorkspaceHelperRoleEvidenceArtifact, false)
			if err != nil {
				t.Fatal(err)
			}
			repo := &artifactUploadRepository{target: repository.ExecutionArtifactUploadTarget{BuildID: "build-id", Definition: domain.ExecutionArtifactDefinition{Declarations: []domain.ArtifactDeclaration{{Path: "out.txt", Name: "name"}}}}}
			service := &ExecutionArtifactService{authority: authority, repository: repo, collector: artifact.NewCollector(store)}
			upload := domain.ExecutionArtifactUpload{ExecutionArtifactScopeRef: domain.ExecutionArtifactScopeRef{PlanDigest: strings.Repeat("a", 64), ScopeKey: "build"}, ExecutionArtifactEntry: domain.ExecutionArtifactEntry{LogicalPath: "out.txt", Size: 4, Checksum: fmt.Sprintf("%x", sha256.Sum256([]byte("data")))}}
			ack, err := service.Upload(t.Context(), token, upload, strings.NewReader("data"))
			if err != nil || len(repo.candidates) != 1 || repo.candidates[0].Name != "name" {
				t.Fatalf("initial publication: %+v %v", repo.candidates, err)
			}
			if test.replay {
				repo.ack = ack
			}
			repo.commitErr = test.commitErr
			if test.commitErr != nil {
				upload.Checksum = fmt.Sprintf("%x", sha256.Sum256([]byte(test.body)))
			}
			upload.Size += test.changeSize
			source := &rotationReader{source: strings.NewReader(test.body), rotate: func() {
				if test.expire {
					now = now.Add(workspaceHelperCapabilityLifetime)
				}
				if test.fence {
					identity.err = ErrResourceMismatch
				}
				if test.rotate {
					*job.ClaimToken = "rotated"
				}
			}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancelAfterCommit {
				repo.afterCommit = cancel
			}
			actual, uploadErr := service.Upload(ctx, token, upload, source)
			if !errors.Is(uploadErr, test.wantErr) || (uploadErr == nil && actual != ack) || len(repo.candidates) != 1+test.wantCandidates || repo.readAckCalls != test.wantReads {
				t.Fatalf("upload result=%+v err=%v pushes=%d ack reads=%d", actual, uploadErr, len(repo.candidates), repo.readAckCalls)
			}
			if test.expire {
				unread := &rotationReader{source: strings.NewReader(test.body), rotate: func() { t.Error("expired request read the body") }}
				if _, expiredErr := service.Upload(t.Context(), token, upload, unread); !errors.Is(expiredErr, ErrEvidenceCapabilityExpired) {
					t.Fatalf("expired capability started a fresh upload: %v", expiredErr)
				}
			}
			published := repo.candidates[0]
			if len(repo.candidates) > 1 {
				staged := repo.candidates[1].StorageKey
				if staged == published.StorageKey {
					t.Fatal("candidate storage key reused published key")
				}
				if exists, existsErr := store.Exists(t.Context(), staged); existsErr != nil || exists != (test.commitErr != nil) {
					t.Fatalf("unexpected staged blob state: exists=%v, err=%v", exists, existsErr)
				}
			}
			file, openErr := store.Open(t.Context(), published.StorageKey)
			if openErr != nil {
				t.Fatal(openErr)
			}
			defer func() { _ = file.Close() }()
			if body, readErr := io.ReadAll(file); readErr != nil || string(body) != "data" {
				t.Fatalf("published bytes changed: %q, %v", body, readErr)
			}
		})
	}
}

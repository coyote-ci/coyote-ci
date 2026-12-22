package postgres

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	platformgithubapp "github.com/coyote-ci/coyote-ci/backend/internal/platform/githubapp"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
	"github.com/coyote-ci/coyote-ci/backend/internal/source"
)

type runtimeTestConnections struct {
	*SCMConnectionRepository
	detail domain.SCMConnectionDetail
}

func (connections runtimeTestConnections) GetByID(context.Context, string) (domain.SCMConnectionDetail, error) {
	return connections.detail, nil
}

type runtimeTestSecret string

func (secret runtimeTestSecret) Resolve(context.Context, string) (string, error) {
	return string(secret), nil
}

type runtimeTestGitHub struct {
	*platformgithubapp.Client
	afterToken func(context.Context)
}

func (client runtimeTestGitHub) GetInstallationToken(ctx context.Context, request platformgithubapp.InstallationTokenRequest) (platformgithubapp.InstallationToken, error) {
	token, err := client.Client.GetInstallationToken(ctx, request)
	if err == nil && client.afterToken != nil {
		client.afterToken(ctx)
	}
	return token, err
}

func TestSCMRuntimeCredentialHandoffPostgres(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secret := runtimeTestSecret(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	for _, test := range []struct {
		name             string
		warmCache        bool
		metadataRefresh  bool
		checkoutRetry    bool
		blockExchangeAt  int32
		blockMetadataAt  int32
		blockCachedToken bool
		regrant          bool
		wantExchanges    int32
		wantMetadata     int32
		wantConsumers    int
	}{
		{name: "cache miss", wantExchanges: 1, wantMetadata: 1, wantConsumers: 1},
		{name: "cache hit", warmCache: true, wantExchanges: 1, wantMetadata: 2, wantConsumers: 1},
		{name: "metadata refresh", warmCache: true, metadataRefresh: true, wantExchanges: 2, wantMetadata: 3, wantConsumers: 1},
		{name: "checkout refresh", checkoutRetry: true, wantExchanges: 2, wantMetadata: 1, wantConsumers: 2},
		{name: "revoked during exchange", blockExchangeAt: 1, wantExchanges: 1},
		{name: "regranted during exchange", blockExchangeAt: 1, regrant: true, wantExchanges: 1},
		{name: "revoked after cache hit", warmCache: true, blockCachedToken: true, wantExchanges: 1, wantMetadata: 1},
		{name: "regranted during metadata lookup", blockMetadataAt: 1, regrant: true, wantExchanges: 1, wantMetadata: 1},
		{name: "regranted during metadata refresh", warmCache: true, metadataRefresh: true, blockExchangeAt: 2, regrant: true, wantExchanges: 2, wantMetadata: 2},
		{name: "revoked during checkout refresh", checkoutRetry: true, blockExchangeAt: 2, wantExchanges: 2, wantMetadata: 1, wantConsumers: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newExecutionGrantFixture(t)
			build, _, _ := fixture.work(t, domain.BuildStatusQueued, domain.BuildSourceRegisteredSCM, 1)
			fixture.exec(t, `UPDATE scm_registered_repositories SET provider_repository_id='123' WHERE id=$1`, *build.RegisteredRepositoryID)
			identity := domain.RepositoryIdentitySnapshot{RegisteredRepositoryID: *build.RegisteredRepositoryID, SCMConnectionID: fixture.connection, ProviderRepositoryID: "123"}
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			waitForRevocation := func(ctx context.Context) bool {
				close(entered)
				select {
				case <-release:
					return true
				case <-ctx.Done():
					return false
				}
			}
			var exchangeCalls, metadataCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/app/installations/456/access_tokens":
					if exchangeCalls.Add(1) == test.blockExchangeAt && !waitForRevocation(request.Context()) {
						return
					}
					writer.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(writer).Encode(map[string]string{"token": "test-installation-token", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
				case "/repositories/123":
					call := metadataCalls.Add(1)
					if call == test.blockMetadataAt && !waitForRevocation(request.Context()) {
						return
					}
					if call == 2 && test.metadataRefresh {
						writer.WriteHeader(http.StatusUnauthorized)
						return
					}
					_, _ = writer.Write([]byte(`{"id":123,"name":"repo","full_name":"acme/repo","owner":{"login":"acme"},"clone_url":"https://github.com/acme/repo.git","html_url":"https://github.com/acme/repo"}`))
				default:
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			defer unblock()
			connections := runtimeTestConnections{SCMConnectionRepository: fixture.connections, detail: domain.SCMConnectionDetail{
				Connection:            domain.SCMConnection{ID: fixture.connection, Provider: domain.SCMProviderGitHub, APIBaseURL: server.URL, Enabled: true},
				GitHubAppRegistration: &domain.GitHubAppRegistration{ID: "app", AppID: "123", APIBaseURL: server.URL, PrivateKeySecretRef: "test-key"},
				GitHubAppInstallation: &domain.GitHubAppInstallation{InstallationID: "456"},
			}}
			var tokenCalls atomic.Int32
			client := runtimeTestGitHub{Client: platformgithubapp.NewClient(server.Client()), afterToken: func(ctx context.Context) {
				if tokenCalls.Add(1) == 2 && test.blockCachedToken {
					waitForRevocation(ctx)
				}
			}}
			resolver, newErr := buildsvc.NewRepositoryAwareCheckoutResolver(buildsvc.RepositoryAwareCheckoutResolverConfig{
				Connections: connections, Registrations: NewSCMRepositoryRegistrationRepository(fixture.db), Secrets: secret, GitHub: client,
			})
			if newErr != nil {
				t.Fatal(newErr)
			}
			if test.warmCache {
				if _, warmErr := resolver.Resolve(fixture.ctx, build.ProjectID, identity); warmErr != nil {
					t.Fatal(warmErr)
				}
			}
			type result struct {
				checkout  buildsvc.RepositoryAwareCheckout
				consumers int
				err       error
			}
			completed := make(chan result, 1)
			go func() {
				checkout, resolveErr := resolver.Resolve(fixture.ctx, build.ProjectID, identity)
				outcome := result{checkout: checkout, err: resolveErr}
				if resolveErr == nil {
					outcome.err = checkout.RunWithCredentialRetry(fixture.ctx, func(source.HTTPSCredential) error {
						outcome.consumers++
						if test.checkoutRetry && outcome.consumers == 1 {
							return errors.New("remote: bad credentials")
						}
						return nil
					})
				}
				completed <- outcome
			}()
			blocked := test.blockExchangeAt != 0 || test.blockMetadataAt != 0 || test.blockCachedToken
			if blocked {
				select {
				case <-entered:
				case early := <-completed:
					t.Fatalf("acquisition finished before barrier: %v", early.err)
				case <-fixture.ctx.Done():
					t.Fatal("acquisition did not reach barrier")
				}
				revokeCtx, cancel := context.WithTimeout(fixture.ctx, 5*time.Second)
				defer cancel()
				if revokeErr := fixture.connections.RevokeProjectAudited(revokeCtx, fixture.project, fixture.connection, time.Now()); revokeErr != nil {
					t.Fatalf("revocation must commit before releasing credential acquisition: %v", revokeErr)
				}
				if test.regrant {
					fixture.grant(t)
				}
				unblock()
			}
			select {
			case outcome := <-completed:
				if blocked && (!errors.Is(outcome.err, repository.ErrSCMProjectAccessDenied) || (!test.checkoutRetry && outcome.checkout.Credential.Password != "")) {
					t.Fatalf("expected the losing acquisition to deny delivery: %v", outcome.err)
				}
				if !blocked && (outcome.err != nil || outcome.checkout.Credential.Password == "") {
					t.Fatalf("expected authorized credential delivery: %v", outcome.err)
				}
				if exchangeCalls.Load() != test.wantExchanges || metadataCalls.Load() != test.wantMetadata || outcome.consumers != test.wantConsumers {
					t.Fatalf("exchange=%d metadata=%d consumer=%d", exchangeCalls.Load(), metadataCalls.Load(), outcome.consumers)
				}
			case <-fixture.ctx.Done():
				t.Fatal("acquisition did not complete")
			}
		})
	}
}

func TestSCMRuntimeReassertionDenialPostgres(t *testing.T) {
	fixture := newExecutionGrantFixture(t)
	build, _, _ := fixture.work(t, domain.BuildStatusSuccess, domain.BuildSourceRegisteredSCM, 1)
	repo := NewSCMStatusDeliveryRepository(fixture.db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	delivery := domain.SCMStatusDelivery{BuildID: build.ID, BuildCreatedAt: now, Provider: "github", RepositoryOwner: "acme", RepositoryName: "repo", CommitSHA: "sha", Context: "coyote/test",
		RegisteredRepositoryID: build.RegisteredRepositoryID, SCMConnectionID: build.SCMConnectionID, ProviderRepositoryID: build.ProviderRepositoryID,
		DesiredState: domain.SCMCommitStatusStateSuccess, Description: "Coyote build succeeded"}
	claim, err := repo.AcquireForDelivery(fixture.ctx, repository.SCMStatusDeliveryClaimInput{Delivery: delivery, ClaimOwner: "worker", Now: now, ClaimDuration: time.Minute, MaxAttempts: 3})
	if err != nil || claim.Outcome != repository.SCMStatusDeliveryClaimOutcomeCreatedClaimed {
		t.Fatalf("claim: %s %v", claim.Outcome, err)
	}
	denial := repository.SCMStatusDeliveryRecordFailureInput{DeliveryID: claim.Delivery.ID, FailedAt: now.Add(2 * time.Second), FailureCategory: domain.SCMStatusDeliveryFailureCategoryPermanent, FailureReason: "scm_project_access_denied", UnclaimedReassertion: &claim.Delivery}
	if result, guardErr := repo.RecordPermanentFailure(fixture.ctx, denial); guardErr != nil || result.Outcome != repository.SCMStatusDeliveryUpdateOutcomeLostClaim {
		t.Fatalf("reassertion denial replaced an active claim: %s %v", result.Outcome, guardErr)
	}
	sent, err := repo.MarkSent(fixture.ctx, repository.SCMStatusDeliveryMarkSentInput{DeliveryID: claim.Delivery.ID, ClaimOwner: "worker", ClaimedAt: now, SentAt: now.Add(time.Second), State: delivery.DesiredState})
	if err != nil || sent.Outcome != repository.SCMStatusDeliveryUpdateOutcomeUpdated {
		t.Fatalf("mark sent: %s %v", sent.Outcome, err)
	}
	denial.UnclaimedReassertion = &sent.Delivery
	failed, err := repo.RecordPermanentFailure(fixture.ctx, denial)
	if err != nil || failed.Delivery.Status != domain.SCMStatusDeliveryStatusFailedPermanent || failed.Delivery.NextAttemptAt != nil || failed.Delivery.SentAt != nil {
		t.Fatalf("permanent reassertion denial: %s %v", failed.Delivery.Status, err)
	}
	claim, err = repo.AcquireForDelivery(fixture.ctx, repository.SCMStatusDeliveryClaimInput{Delivery: delivery, ClaimOwner: "worker", Now: now.Add(time.Minute), ClaimDuration: time.Minute, MaxAttempts: 3})
	if err != nil || claim.Outcome != repository.SCMStatusDeliveryClaimOutcomePermanentlyFailed {
		t.Fatalf("denied delivery was recoverable: %s %v", claim.Outcome, err)
	}
}

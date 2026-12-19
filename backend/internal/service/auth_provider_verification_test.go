package service

import (
	"errors"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func TestAuthProviderCandidateSettings(t *testing.T) {
	catalog := domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{{ID: "existing", Kind: "oidc", Label: "Existing"}}}
	admin := &AuthProviderAdministration{catalog: &AuthProviderCatalog{policy: domain.AuthProviderRevisionPolicy{Application: true, Epoch: 1}}}
	provider := domain.AuthProviderSettings{ID: "existing", Label: " New label ", ClientID: " client ",
		Issuer: " https://id.example.test ", GoogleHostedDomain: " Example.TEST "}
	updated, err := admin.candidateSettings(t.Context(), ResolvedApplicationConfiguration[domain.AuthProviderCatalog]{Settings: catalog, Application: true},
		AuthProviderVerificationRequest{Kind: "upsert_provider", Provider: &provider})
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.Providers) != 1 || updated.Providers[0].Label != "New label" || updated.Providers[0].ClientID != "client" ||
		updated.Providers[0].Issuer != "https://id.example.test" || updated.Providers[0].GoogleHostedDomain != "example.test" ||
		updated.Providers[0].Kind != "oidc" || catalog.Providers[0].Label != "Existing" {
		t.Fatalf("candidate was not normalized without mutating the catalog: %+v", updated)
	}
	for _, test := range []struct {
		name    string
		active  bool
		request AuthProviderVerificationRequest
		want    error
	}{
		{"upsert without active catalog", false, AuthProviderVerificationRequest{Kind: "upsert_provider", Provider: &provider}, ErrApplicationConfigurationIneligible},
		{"activate existing application", true, AuthProviderVerificationRequest{Kind: "activate_catalog"}, ErrApplicationConfigurationIneligible},
		{"mixed upsert shape", true, AuthProviderVerificationRequest{Kind: "upsert_provider", Provider: &provider, HistoricalRevision: 1}, domain.ErrApplicationConfigurationInvalid},
		{"mixed restore shape", true, AuthProviderVerificationRequest{Kind: "restore_revision", Provider: &provider}, domain.ErrApplicationConfigurationInvalid},
		{"oversized activation", false, AuthProviderVerificationRequest{Kind: "activate_catalog", Providers: make([]domain.AuthProviderSettings, maxManagedAuthProviders+1)}, domain.ErrApplicationConfigurationInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, candidateErr := admin.candidateSettings(t.Context(), ResolvedApplicationConfiguration[domain.AuthProviderCatalog]{Application: test.active}, test.request)
			if !errors.Is(candidateErr, test.want) {
				t.Fatalf("candidate error = %v, want %v", candidateErr, test.want)
			}
		})
	}
}

func TestAuthProviderCandidateOAuthMaterialChanges(t *testing.T) {
	provider := domain.AuthProviderSettings{ID: "provider", Label: "Old label", ClientID: "client", Issuer: "https://id.example.test"}
	for _, test := range []struct {
		name   string
		change func(*domain.AuthProviderSettings)
		same   bool
	}{
		{"label", func(next *domain.AuthProviderSettings) { next.Label = "New label" }, true},
		{"defaults", func(next *domain.AuthProviderSettings) {
			next.Kind, next.Scopes = "oidc", []string{"openid", "email", "profile"}
		}, true},
		{"kind", func(next *domain.AuthProviderSettings) { next.Kind = "github" }, false},
		{"client", func(next *domain.AuthProviderSettings) { next.ClientID = "other" }, false},
		{"issuer", func(next *domain.AuthProviderSettings) { next.Issuer += "/other" }, false},
		{"domain", func(next *domain.AuthProviderSettings) { next.GoogleHostedDomain = "example.test" }, false},
		{"tenant", func(next *domain.AuthProviderSettings) { next.DirectoryTenantID = "tenant" }, false},
		{"scope", func(next *domain.AuthProviderSettings) { next.Scopes = []string{"openid"} }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			next := provider
			test.change(&next)
			if got := sameOAuthSettings(provider, next); got != test.same {
				t.Fatalf("same OAuth settings = %v, want %v", got, test.same)
			}
		})
	}
}

func TestAuthProviderVerificationStatus(t *testing.T) {
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	future := now.Add(time.Minute)
	for _, test := range []struct {
		name, state, providerState string
		deadline                   time.Time
		requireMatch, satisfied    bool
		result                     *domain.AuthProviderVerificationResult
	}{
		{"pending", "pending", "pending", future, false, true, nil},
		{"verified ordinary change", "verified", "verified", future, false, true, &domain.AuthProviderVerificationResult{ExpiresAt: future, Endpoints: "digest"}},
		{"verified activating administrator", "verified", "verified", future, true, true, &domain.AuthProviderVerificationResult{ExpiresAt: future, Endpoints: "digest", AdminMatch: true}},
		{"different activating identity", "pending", "verified", future, true, false, &domain.AuthProviderVerificationResult{ExpiresAt: future, Endpoints: "digest"}},
		{"failed exchange", "failed", "failed", future, false, true, &domain.AuthProviderVerificationResult{ExpiresAt: future, Failed: true}},
		{"retry after proof expiry", "pending", "expired", future, true, false, &domain.AuthProviderVerificationResult{ExpiresAt: now, Endpoints: "digest", AdminMatch: true}},
		{"legacy proof without fingerprint", "pending", "pending", future, true, false, &domain.AuthProviderVerificationResult{ExpiresAt: future, AdminMatch: true}},
		{"operation expired", "expired", "pending", now, false, true, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			verification := domain.AuthProviderVerification{ExpiresAt: test.deadline, ObservedAt: now,
				Spec: domain.AuthProviderVerificationSpec{Callbacks: map[string]string{"provider": "/auth/callback/provider"}, RequireAdminMatch: test.requireMatch}}
			if test.result != nil {
				verification.Results = map[string]domain.AuthProviderVerificationResult{"provider": *test.result}
			}
			status := verificationStatus(verification)
			if status.State != test.state || status.Providers["provider"] != test.providerState || status.AdminMatchRequired != test.requireMatch ||
				status.AdminMatchSatisfied != test.satisfied || status.PublicationEligible != (test.state == "verified") {
				t.Fatalf("status = %+v, want %s/%s", status, test.state, test.providerState)
			}
		})
	}
}

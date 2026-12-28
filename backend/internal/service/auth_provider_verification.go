package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/google/uuid"
)

const maxManagedAuthProviders = 16

type authProviderVerificationStore interface {
	CreateVerification(context.Context, domain.AuthProviderVerification) error
	GetVerification(context.Context, uuid.UUID, domain.AuthProviderAdministrator) (domain.AuthProviderVerification, error)
	CreateVerificationAttempt(context.Context, uuid.UUID, domain.AuthProviderAdministrator, domain.AuthProviderVerificationAttempt) error
	CheckVerificationAttempt(context.Context, uuid.UUID, domain.OIDCLoginCorrelation) error
	ClaimVerificationAttempt(context.Context, uuid.UUID, domain.AuthProviderAdministrator, domain.OIDCLoginCorrelation) (domain.AuthProviderVerificationAttempt, error)
	RecordVerificationResult(context.Context, uuid.UUID, domain.AuthProviderAdministrator, domain.AuthProviderVerificationAttempt, bool, bool) error
	VerificationAdministratorBinding(context.Context, domain.AuthProviderAdministrator) (string, string, error)
	VerificationTargetGeneration(context.Context, domain.AuthProviderRecoveryTarget) (int64, error)
	ProviderRevisionHistory(context.Context, uuid.UUID, int64) ([]domain.AuthProviderHistoricalRevision, error)
	PublishAsAdministrator(context.Context, domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog], []domain.OIDCRegistrationPin, domain.AuthProviderPublicationGuard) (int64, error)
}

type AuthProviderVerificationOAuth struct {
	Begin    func(context.Context, ApplicationConfigurationValues[domain.AuthProviderCatalog], [32]byte, uuid.UUID, string) (domain.AuthProviderVerificationStart, error)
	Complete func(context.Context, ApplicationConfigurationValues[domain.AuthProviderCatalog], domain.AuthProviderVerificationAttempt, url.Values) (issuer, subject string, err error)
	Discover func(context.Context, ApplicationConfigurationValues[domain.AuthProviderCatalog]) (map[string][32]byte, error)
}

type AuthProviderAdministration struct {
	catalog   *AuthProviderCatalog
	store     authProviderVerificationStore
	oauth     AuthProviderVerificationOAuth
	mode      string
	publicURL string
}

func NewAuthProviderAdministration(catalog *AuthProviderCatalog, store authProviderVerificationStore, oauth AuthProviderVerificationOAuth, mode, publicURL string) *AuthProviderAdministration {
	if mode == "" {
		mode = "deployment"
	}
	return &AuthProviderAdministration{catalog: catalog, store: store, oauth: oauth, mode: mode, publicURL: strings.TrimSuffix(publicURL, "/")}
}

type AuthProviderAdminCatalog struct {
	Settings       domain.AuthProviderCatalog
	Owner          domain.ApplicationConfigurationOwner
	Mode           string
	Revision       int64
	CanWrite       bool
	ActivationOnly bool
}

type AuthProviderVerificationRequest struct {
	Kind               string
	ExpectedRevision   int64
	Providers          []domain.AuthProviderSettings
	Provider           *domain.AuthProviderSettings
	HistoricalRevision int64
	Replacements       map[string][]byte
	RecoveryTarget     *domain.AuthProviderRecoveryTarget
}

type AuthProviderVerificationStatus struct {
	ID                  uuid.UUID
	State               string
	ExpiresAt           time.Time
	ExpectedRevision    int64
	Providers           map[string]string
	AdminMatchRequired  bool
	AdminMatchSatisfied bool
	PublicationEligible bool
}

func (admin *AuthProviderAdministration) current(ctx context.Context) (ResolvedApplicationConfiguration[domain.AuthProviderCatalog], error) {
	metadata, err := admin.catalog.metadata(ctx)
	if err != nil || admin.recoveryMode() {
		return metadata, err
	}
	if metadata.Ownership.ActivationEpoch > admin.catalog.policy.Epoch {
		return metadata, domain.ErrApplicationConfigurationInvalid
	}
	if !metadata.Application || metadata.Ownership.ActivationEpoch != admin.catalog.policy.Epoch {
		metadata.Application = false
		return metadata, nil
	}
	return admin.catalog.configuration.ResolveSnapshot(ctx, nil)
}

func (admin *AuthProviderAdministration) recoveryMode() bool {
	return !admin.catalog.policy.Application
}

func (admin *AuthProviderAdministration) mayWrite() bool {
	return admin.catalog.policy.Application || (admin.recoveryMode() && admin.catalog.policy.Epoch > 0)
}

func (admin *AuthProviderAdministration) actorAllowed(ctx context.Context, actor domain.AuthProviderAdministrator) bool {
	if !admin.catalog.matchesNativeLifecycle(ctx) {
		return false
	}
	identity, recovery := domain.LocalRecoveryIdentityFromContext(ctx)
	if !admin.recoveryMode() {
		return !recovery && actor.RecoveryGeneration == 0
	}
	return recovery && actor.RecoveryGeneration > 0 && identity.UserID == actor.ID &&
		identity.AuthGeneration == actor.Generation && identity.CredentialGeneration == actor.RecoveryGeneration
}

func (admin *AuthProviderAdministration) Effective(ctx context.Context) (AuthProviderAdminCatalog, error) {
	if !admin.catalog.matchesNativeLifecycle(ctx) {
		return AuthProviderAdminCatalog{}, ErrApplicationConfigurationIneligible
	}
	current, err := admin.current(ctx)
	if err != nil {
		return AuthProviderAdminCatalog{}, err
	}
	defer clearApplicationCredentials(current.Credentials)
	owner := domain.ApplicationConfigurationDeployment
	if current.Application {
		owner = domain.ApplicationConfigurationApplication
	}
	canWrite := admin.mayWrite()
	if admin.recoveryMode() && canWrite {
		_, keyErr := admin.cipher()
		canWrite = keyErr == nil
	}
	return AuthProviderAdminCatalog{Settings: current.Settings, Owner: owner, Mode: admin.mode, Revision: current.Revision,
		CanWrite: canWrite, ActivationOnly: admin.catalog.policy.Application && !current.Application}, nil
}

func (admin *AuthProviderAdministration) History(ctx context.Context, before int64) ([]domain.AuthProviderHistoricalRevision, error) {
	current, err := admin.current(ctx)
	if err != nil {
		return nil, err
	}
	defer clearApplicationCredentials(current.Credentials)
	if current.GroupID == uuid.Nil {
		return []domain.AuthProviderHistoricalRevision{}, nil
	}
	if before == 0 || before > current.Revision {
		before = current.Revision
	}
	return admin.store.ProviderRevisionHistory(ctx, current.GroupID, before)
}

func (admin *AuthProviderAdministration) Create(ctx context.Context, actor domain.AuthProviderAdministrator, request AuthProviderVerificationRequest) (AuthProviderVerificationStatus, error) {
	defer clearApplicationCredentials(request.Replacements)
	if !admin.actorAllowed(ctx, actor) {
		return AuthProviderVerificationStatus{}, ErrApplicationConfigurationIneligible
	}
	current, revision, err := admin.currentForWrite(ctx, request.ExpectedRevision)
	if err != nil {
		return AuthProviderVerificationStatus{}, err
	}
	defer clearApplicationCredentials(current.Credentials)
	settings, err := admin.candidateSettings(ctx, current, request)
	if err != nil {
		return AuthProviderVerificationStatus{}, err
	}
	activate := request.Kind == "activate_catalog"
	var target *domain.AuthProviderRecoveryTarget
	if admin.recoveryMode() {
		if request.RecoveryTarget == nil || request.RecoveryTarget.ID == actor.ID || uuid.Validate(request.RecoveryTarget.ID) != nil ||
			request.RecoveryTarget.Issuer == "" || request.RecoveryTarget.Subject == "" || providerIndex(settings.Providers, request.RecoveryTarget.RegistrationID) < 0 {
			return AuthProviderVerificationStatus{}, domain.ErrApplicationConfigurationInvalid
		}
		intent := *request.RecoveryTarget
		pins, pinErr := admin.catalog.pinsFor(settings)
		if pinErr != nil || !slices.ContainsFunc(pins, func(pin domain.OIDCRegistrationPin) bool {
			return pin.RegistrationID == intent.RegistrationID && pin.AcceptsExactSubject(intent.Issuer, intent.Subject)
		}) {
			return AuthProviderVerificationStatus{}, domain.ErrApplicationConfigurationInvalid
		}
		intent.Generation, err = admin.store.VerificationTargetGeneration(ctx, intent)
		if err != nil {
			return AuthProviderVerificationStatus{}, err
		}
		target = &intent
		activate = !current.Application || current.Ownership.ActivationEpoch != admin.catalog.policy.Epoch
	} else if request.RecoveryTarget != nil {
		return AuthProviderVerificationStatus{}, domain.ErrApplicationConfigurationInvalid
	}
	verification := domain.AuthProviderVerification{ID: uuid.New(), Administrator: actor, ExpectedRevision: request.ExpectedRevision, EffectiveRevision: revision,
		Spec: domain.AuthProviderVerificationSpec{Settings: settings, HistoricalRevision: request.HistoricalRevision, Activate: activate,
			RequireAdminMatch: activate || target != nil, Callbacks: make(map[string]string), RecoveryGeneration: actor.RecoveryGeneration, RecoveryTarget: target}}
	replacements := make(ApplicationCredentialChanges, len(request.Replacements))
	for providerID, replacement := range request.Replacements {
		if len(bytes.TrimSpace(replacement)) == 0 || len(replacement) > secret.MaxCredentialBytes ||
			providerIndex(settings.Providers, providerID) < 0 || (request.Provider != nil && request.Provider.ID != providerID) {
			return AuthProviderVerificationStatus{}, domain.ErrApplicationConfigurationInvalid
		}
		replacements[domain.AuthProviderCredentialSlot(providerID)] = replacement
	}
	for _, provider := range settings.Providers {
		index := providerIndex(current.Settings.Providers, provider.ID)
		if target != nil || activate || index < 0 || replacements[domain.AuthProviderCredentialSlot(provider.ID)] != nil ||
			!sameOAuthSettings(current.Settings.Providers[index], provider) {
			verification.Spec.Callbacks[provider.ID] = admin.publicURL + "/auth/callback/" + provider.ID
		}
	}
	if _, err = admin.candidateValues(current, verification.Spec, replacements); err != nil {
		return AuthProviderVerificationStatus{}, err
	}
	ring, err := admin.cipher()
	if err != nil {
		return AuthProviderVerificationStatus{}, err
	}
	verification.Replacements = make(map[string]domain.EncryptedApplicationCredential, len(replacements))
	for slot, replacement := range replacements {
		envelope, sealErr := ring.Encrypt(verification.ID, "test_"+slot, replacement)
		if sealErr != nil {
			return AuthProviderVerificationStatus{}, domain.ErrApplicationConfigurationPersistence
		}
		verification.Replacements[slot] = envelope
	}
	if err = admin.store.CreateVerification(ctx, verification); err != nil {
		return AuthProviderVerificationStatus{}, err
	}
	return admin.Status(ctx, actor, verification.ID)
}

func (admin *AuthProviderAdministration) candidateSettings(ctx context.Context, current ResolvedApplicationConfiguration[domain.AuthProviderCatalog], request AuthProviderVerificationRequest) (domain.AuthProviderCatalog, error) {
	if admin.recoveryMode() {
		if request.Kind != "repair_catalog" || request.Provider != nil || request.HistoricalRevision != 0 || len(request.Providers) == 0 || len(request.Providers) > maxManagedAuthProviders {
			return domain.AuthProviderCatalog{}, domain.ErrApplicationConfigurationInvalid
		}
		settings := domain.AuthProviderCatalog{Providers: make([]domain.AuthProviderSettings, 0, len(request.Providers))}
		for _, provider := range request.Providers {
			settings.Providers = append(settings.Providers, normalizedAuthProvider(provider))
		}
		return settings, nil
	}
	if current.Application == (request.Kind == "activate_catalog") {
		return domain.AuthProviderCatalog{}, ErrApplicationConfigurationIneligible
	}
	var settings domain.AuthProviderCatalog
	switch request.Kind {
	case "activate_catalog":
		if request.Provider != nil || request.HistoricalRevision != 0 {
			return settings, domain.ErrApplicationConfigurationInvalid
		}
		for _, provider := range request.Providers {
			settings.Providers = append(settings.Providers, normalizedAuthProvider(provider))
		}
	case "upsert_provider":
		if request.Provider == nil || len(request.Providers) != 0 || request.HistoricalRevision != 0 {
			return settings, domain.ErrApplicationConfigurationInvalid
		}
		settings.Providers = slices.Clone(current.Settings.Providers)
		provider := normalizedAuthProvider(*request.Provider)
		if index := providerIndex(settings.Providers, provider.ID); index >= 0 {
			settings.Providers[index] = provider
		} else {
			settings.Providers = append(settings.Providers, provider)
		}
	case "restore_revision":
		if request.Provider != nil || len(request.Providers) != 0 {
			return settings, domain.ErrApplicationConfigurationInvalid
		}
		historical, err := admin.catalog.configuration.store.GetRestoreSnapshot(ctx, current.Revision, request.HistoricalRevision)
		if err != nil {
			return settings, err
		}
		settings = historical.Settings
	default:
		return settings, domain.ErrApplicationConfigurationInvalid
	}
	if len(settings.Providers) > maxManagedAuthProviders {
		return domain.AuthProviderCatalog{}, domain.ErrApplicationConfigurationInvalid
	}
	return settings, nil
}

func normalizedAuthProvider(provider domain.AuthProviderSettings) domain.AuthProviderSettings {
	provider.Label = strings.TrimSpace(provider.Label)
	provider.ClientID = strings.TrimSpace(provider.ClientID)
	provider.Issuer = strings.TrimSpace(provider.Issuer)
	provider.GoogleHostedDomain = strings.ToLower(strings.TrimSpace(provider.GoogleHostedDomain))
	provider.DirectoryTenantID = strings.TrimSpace(provider.DirectoryTenantID)
	if provider.Kind == "" {
		provider.Kind = "oidc"
	}
	if provider.Kind == "oidc" && len(provider.Scopes) == 0 {
		provider.Scopes = []string{"openid", "email", "profile"}
	}
	return provider
}

func sameOAuthSettings(previous, next domain.AuthProviderSettings) bool {
	previous, next = normalizedAuthProvider(previous), normalizedAuthProvider(next)
	return previous.ID == next.ID && previous.Kind == next.Kind && previous.Issuer == next.Issuer && previous.ClientID == next.ClientID &&
		previous.GoogleHostedDomain == next.GoogleHostedDomain && previous.DirectoryTenantID == next.DirectoryTenantID && slices.Equal(previous.Scopes, next.Scopes)
}

func providerIndex(providers []domain.AuthProviderSettings, id string) int {
	return slices.IndexFunc(providers, func(provider domain.AuthProviderSettings) bool { return provider.ID == id })
}

func (admin *AuthProviderAdministration) currentForWrite(ctx context.Context, expected int64) (ResolvedApplicationConfiguration[domain.AuthProviderCatalog], [32]byte, error) {
	var zero ResolvedApplicationConfiguration[domain.AuthProviderCatalog]
	if !admin.mayWrite() {
		return zero, [32]byte{}, ErrApplicationConfigurationIneligible
	}
	current, err := admin.current(ctx)
	if err != nil {
		return zero, [32]byte{}, domain.ErrApplicationConfigurationPersistence
	}
	revision, err := admin.catalog.policy.Token(current.GroupID, current.Revision, current.Ownership)
	if admin.recoveryMode() {
		revision, err = admin.catalog.policy.RecoveryToken(current.GroupID, current.Revision, current.Ownership, current.storage)
	}
	if err != nil || current.Revision != expected {
		clearApplicationCredentials(current.Credentials)
		return zero, [32]byte{}, domain.ErrApplicationConfigurationConflict
	}
	return current, revision, nil
}

func (admin *AuthProviderAdministration) candidateValues(current ResolvedApplicationConfiguration[domain.AuthProviderCatalog], spec domain.AuthProviderVerificationSpec, replacements ApplicationCredentialChanges) (ApplicationConfigurationValues[domain.AuthProviderCatalog], error) {
	values := ApplicationConfigurationValues[domain.AuthProviderCatalog]{Settings: spec.Settings, Credentials: make(map[string][]byte)}
	for _, provider := range spec.Settings.Providers {
		slot := domain.AuthProviderCredentialSlot(provider.ID)
		if replacement, exists := replacements[slot]; exists {
			values.Credentials[slot] = replacement
		} else if spec.RecoveryTarget != nil {
			return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, domain.ErrApplicationConfigurationInvalid
		} else if !spec.Activate {
			index := providerIndex(current.Settings.Providers, provider.ID)
			if index < 0 {
				return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, domain.ErrApplicationConfigurationInvalid
			}
			previous, candidate := normalizedAuthProvider(current.Settings.Providers[index]), normalizedAuthProvider(provider)
			if previous.Kind != candidate.Kind || previous.Issuer != candidate.Issuer {
				return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, domain.ErrApplicationConfigurationInvalid
			}
			values.Credentials[slot] = current.Credentials[slot]
		}
	}
	if admin.catalog.configuration.validate(values) != nil {
		return ApplicationConfigurationValues[domain.AuthProviderCatalog]{}, domain.ErrApplicationConfigurationInvalid
	}
	return values, nil
}

func (admin *AuthProviderAdministration) cipher() (*secret.CredentialCipher, error) {
	if admin.catalog.configuration.loadCipher != nil {
		ring, err := admin.catalog.configuration.loadCipher()
		if err == nil && ring != nil {
			return ring, nil
		}
	}
	return nil, domain.ErrApplicationConfigurationPersistence
}

func (admin *AuthProviderAdministration) openReplacements(verification domain.AuthProviderVerification) (ApplicationCredentialChanges, error) {
	replacements := make(ApplicationCredentialChanges, len(verification.Replacements))
	if len(verification.Replacements) == 0 {
		return replacements, nil
	}
	ring, err := admin.cipher()
	if err != nil {
		return nil, err
	}
	for slot, envelope := range verification.Replacements {
		plaintext, openErr := ring.Decrypt(verification.ID, "test_"+slot, envelope)
		if openErr != nil {
			clearApplicationCredentials(replacements)
			return nil, domain.ErrApplicationConfigurationPersistence
		}
		replacements[slot] = plaintext
	}
	return replacements, nil
}

func verificationStatus(verification domain.AuthProviderVerification) AuthProviderVerificationStatus {
	status := AuthProviderVerificationStatus{ID: verification.ID, State: "pending", ExpiresAt: verification.ExpiresAt,
		ExpectedRevision: verification.ExpectedRevision, Providers: make(map[string]string, len(verification.Spec.Callbacks)),
		AdminMatchRequired: verification.Spec.RequireAdminMatch, AdminMatchSatisfied: !verification.Spec.RequireAdminMatch}
	for id := range verification.Spec.Callbacks {
		state := "pending"
		if result, exists := verification.Results[id]; exists {
			switch {
			case !result.ExpiresAt.After(verification.ObservedAt):
				state = "expired"
			case result.Failed:
				state = "failed"
			case result.VerifiedAt(verification.ObservedAt):
				state = "verified"
				status.AdminMatchSatisfied = status.AdminMatchSatisfied || result.AdminMatch
			}
		}
		status.Providers[id] = state
	}
	switch {
	case !verification.ExpiresAt.After(verification.ObservedAt):
		status.State = "expired"
	case verification.VerifiedAt(verification.ObservedAt):
		status.State = "verified"
		status.PublicationEligible = true
	default:
		for _, state := range status.Providers {
			if state == "failed" {
				status.State = "failed"
				break
			}
		}
	}
	return status
}

func (admin *AuthProviderAdministration) Status(ctx context.Context, actor domain.AuthProviderAdministrator, id uuid.UUID) (AuthProviderVerificationStatus, error) {
	if !admin.mayWrite() || !admin.actorAllowed(ctx, actor) {
		return AuthProviderVerificationStatus{}, ErrApplicationConfigurationIneligible
	}
	verification, err := admin.store.GetVerification(ctx, id, actor)
	if err != nil {
		return AuthProviderVerificationStatus{}, err
	}
	status := verificationStatus(verification)
	if status.State == "expired" {
		return status, nil
	}
	current, revision, err := admin.currentForWrite(ctx, verification.ExpectedRevision)
	if errors.Is(err, domain.ErrApplicationConfigurationConflict) || (err == nil && revision != verification.EffectiveRevision) {
		clearApplicationCredentials(current.Credentials)
		status.State = "stale"
		status.PublicationEligible = false
		return status, nil
	}
	if err != nil {
		return AuthProviderVerificationStatus{}, err
	}
	clearApplicationCredentials(current.Credentials)
	return status, nil
}

func (admin *AuthProviderAdministration) pending(ctx context.Context, actor domain.AuthProviderAdministrator, id uuid.UUID) (domain.AuthProviderVerification, ResolvedApplicationConfiguration[domain.AuthProviderCatalog], error) {
	var zero ResolvedApplicationConfiguration[domain.AuthProviderCatalog]
	if !admin.mayWrite() || !admin.actorAllowed(ctx, actor) {
		return domain.AuthProviderVerification{}, zero, ErrApplicationConfigurationIneligible
	}
	verification, err := admin.store.GetVerification(ctx, id, actor)
	if err != nil {
		return domain.AuthProviderVerification{}, zero, err
	}
	if !verification.ExpiresAt.After(verification.ObservedAt) {
		return domain.AuthProviderVerification{}, zero, domain.ErrApplicationConfigurationConflict
	}
	current, revision, err := admin.currentForWrite(ctx, verification.ExpectedRevision)
	if err != nil {
		return domain.AuthProviderVerification{}, zero, err
	}
	if revision != verification.EffectiveRevision {
		clearApplicationCredentials(current.Credentials)
		return domain.AuthProviderVerification{}, zero, domain.ErrApplicationConfigurationConflict
	}
	return verification, current, nil
}

func (admin *AuthProviderAdministration) Authorize(ctx context.Context, actor domain.AuthProviderAdministrator, id uuid.UUID, providerID string) (domain.AuthProviderVerificationStart, error) {
	verification, current, err := admin.pending(ctx, actor, id)
	if err != nil {
		return domain.AuthProviderVerificationStart{}, err
	}
	defer clearApplicationCredentials(current.Credentials)
	callback, exists := verification.Spec.Callbacks[providerID]
	if !exists {
		return domain.AuthProviderVerificationStart{}, domain.ErrApplicationConfigurationNotFound
	}
	replacements, err := admin.openReplacements(verification)
	if err != nil {
		return domain.AuthProviderVerificationStart{}, err
	}
	defer clearApplicationCredentials(replacements)
	values, err := admin.candidateValues(current, verification.Spec, replacements)
	if err != nil {
		return domain.AuthProviderVerificationStart{}, err
	}
	start, err := admin.oauth.Begin(ctx, values, verification.EffectiveRevision, id, providerID)
	if err != nil || start.Attempt.Correlation.CallbackURI != callback || start.Attempt.Correlation.RegistrationID != providerID ||
		start.Attempt.Correlation.Revision != verification.EffectiveRevision {
		return domain.AuthProviderVerificationStart{}, domain.ErrApplicationConfigurationInvalid
	}
	start.Attempt.Correlation.BrowserDigest = OIDCBrowserDigest(ctx, "verification", start.BrowserBinding)
	if err = admin.store.CreateVerificationAttempt(ctx, id, actor, start.Attempt); err != nil {
		return domain.AuthProviderVerificationStart{}, err
	}
	return start, nil
}

func (admin *AuthProviderAdministration) CheckCallback(ctx context.Context, id uuid.UUID, providerID, host, path, state, browser string) error {
	callback := admin.publicURL + "/auth/callback/" + providerID
	expected, err := url.Parse(callback)
	if admin.store == nil || err != nil || !admin.catalog.matchesNativeLifecycle(ctx) || !domain.ValidOIDCRegistrationID(providerID) || expected.Host != host || expected.EscapedPath() != path {
		return domain.ErrApplicationConfigurationConflict
	}
	return admin.store.CheckVerificationAttempt(ctx, id, domain.OIDCLoginCorrelation{
		StateDigest: sha256.Sum256([]byte(state)), BrowserDigest: OIDCBrowserDigest(ctx, "verification", browser),
		RegistrationID: providerID, CallbackURI: callback,
	})
}

func (admin *AuthProviderAdministration) Complete(ctx context.Context, actor domain.AuthProviderAdministrator, id uuid.UUID, providerID, path, state, browser string, response url.Values) error {
	verification, current, err := admin.pending(ctx, actor, id)
	if err != nil {
		return err
	}
	defer clearApplicationCredentials(current.Credentials)
	callback := verification.Spec.Callbacks[providerID]
	expected, err := url.Parse(callback)
	if err != nil || callback == "" || path != expected.EscapedPath() {
		return domain.ErrApplicationConfigurationConflict
	}
	key := domain.OIDCLoginCorrelation{StateDigest: sha256.Sum256([]byte(state)), BrowserDigest: OIDCBrowserDigest(ctx, "verification", browser),
		RegistrationID: providerID, CallbackURI: callback, Revision: verification.EffectiveRevision}
	attempt, err := admin.store.ClaimVerificationAttempt(ctx, id, actor, key)
	if err != nil {
		return err
	}
	replacements, err := admin.openReplacements(verification)
	if err != nil {
		return err
	}
	defer clearApplicationCredentials(replacements)
	values, err := admin.candidateValues(current, verification.Spec, replacements)
	if err != nil {
		return err
	}
	issuer, subject, err := admin.oauth.Complete(ctx, values, attempt, response)
	if err != nil || issuer == "" || subject == "" {
		if recordErr := admin.store.RecordVerificationResult(ctx, id, actor, attempt, false, false); recordErr != nil {
			return recordErr
		}
		return domain.ErrApplicationConfigurationInvalid
	}
	if target := verification.Spec.RecoveryTarget; target != nil {
		selected := target.RegistrationID == providerID
		matched := selected && target.Issuer == issuer && target.Subject == subject
		return admin.store.RecordVerificationResult(ctx, id, actor, attempt, !selected || matched, matched)
	}
	boundIssuer, boundSubject, err := admin.store.VerificationAdministratorBinding(ctx, actor)
	if err != nil {
		return err
	}
	matched := verification.Spec.RequireAdminMatch && issuer == boundIssuer && subject == boundSubject
	return admin.store.RecordVerificationResult(ctx, id, actor, attempt, true, matched)
}

func (admin *AuthProviderAdministration) Publish(ctx context.Context, actor domain.AuthProviderAdministrator, id uuid.UUID, expected int64) (int64, error) {
	verification, current, err := admin.pending(ctx, actor, id)
	if errors.Is(err, domain.ErrApplicationConfigurationNotFound) {
		return 0, domain.ErrApplicationConfigurationConflict
	}
	if err != nil {
		return 0, err
	}
	clearApplicationCredentials(current.Credentials)
	if verification.ExpectedRevision != expected || !verification.VerifiedAt(verification.ObservedAt) {
		return 0, domain.ErrApplicationConfigurationConflict
	}
	replacements, err := admin.openReplacements(verification)
	if err != nil {
		return 0, err
	}
	defer clearApplicationCredentials(replacements)
	guard := domain.AuthProviderPublicationGuard{Administrator: actor, Policy: admin.catalog.policy, Revision: verification.EffectiveRevision, Verification: &verification}
	commit := admin.commit(guard)
	configuration := *admin.catalog.configuration
	configuration.prepare = nil
	if len(verification.Spec.Callbacks) != 0 {
		configuration.prepare = func(ctx context.Context, values ApplicationConfigurationValues[domain.AuthProviderCatalog]) error {
			tested := ApplicationConfigurationValues[domain.AuthProviderCatalog]{Credentials: make(map[string][]byte, len(verification.Spec.Callbacks))}
			for _, provider := range values.Settings.Providers {
				if _, required := verification.Spec.Callbacks[provider.ID]; required {
					tested.Settings.Providers = append(tested.Settings.Providers, provider)
					slot := domain.AuthProviderCredentialSlot(provider.ID)
					tested.Credentials[slot] = values.Credentials[slot]
				}
			}
			endpoints, discoverErr := admin.oauth.Discover(ctx, tested)
			if discoverErr != nil {
				return domain.ErrApplicationConfigurationInvalid
			}
			for providerID := range verification.Spec.Callbacks {
				digest, found := endpoints[providerID]
				if !found || hex.EncodeToString(digest[:]) != verification.Results[providerID].Endpoints {
					return domain.ErrApplicationConfigurationConflict
				}
			}
			return nil
		}
	}
	if historical := verification.Spec.HistoricalRevision; historical != 0 {
		return configuration.restoreWith(ctx, expected, historical, replacements, commit)
	}
	return configuration.publishWith(ctx, expected, ApplicationConfigurationCandidate[domain.AuthProviderCatalog]{
		Settings: verification.Spec.Settings, Credentials: replacements}, verification.Spec.Activate, commit)
}

func (admin *AuthProviderAdministration) Arrange(ctx context.Context, actor domain.AuthProviderAdministrator, expected int64, order []string, retire string) (int64, error) {
	if admin.recoveryMode() || !admin.actorAllowed(ctx, actor) {
		return 0, ErrApplicationConfigurationIneligible
	}
	current, revision, err := admin.currentForWrite(ctx, expected)
	if err != nil {
		return 0, err
	}
	defer clearApplicationCredentials(current.Credentials)
	if !current.Application {
		return 0, ErrApplicationConfigurationIneligible
	}
	providers := current.Settings.Providers
	settings := domain.AuthProviderCatalog{Providers: make([]domain.AuthProviderSettings, 0, len(providers))}
	if retire != "" {
		if len(order) != 0 || len(providers) <= 1 || providerIndex(providers, retire) < 0 {
			return 0, domain.ErrApplicationConfigurationInvalid
		}
		for _, provider := range providers {
			if provider.ID != retire {
				settings.Providers = append(settings.Providers, provider)
			}
		}
	} else {
		if len(order) != len(providers) {
			return 0, domain.ErrApplicationConfigurationInvalid
		}
		for _, id := range order {
			index := providerIndex(providers, id)
			if index < 0 || providerIndex(settings.Providers, id) >= 0 {
				return 0, domain.ErrApplicationConfigurationInvalid
			}
			settings.Providers = append(settings.Providers, providers[index])
		}
	}
	guard := domain.AuthProviderPublicationGuard{Administrator: actor, Policy: admin.catalog.policy, Revision: revision}
	configuration := *admin.catalog.configuration
	configuration.prepare = nil
	return configuration.publishWith(ctx, expected, ApplicationConfigurationCandidate[domain.AuthProviderCatalog]{Settings: settings}, false, admin.commit(guard))
}

func (admin *AuthProviderAdministration) commit(guard domain.AuthProviderPublicationGuard) func(context.Context, domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog]) (int64, error) {
	return func(ctx context.Context, prepared domain.PreparedApplicationConfiguration[domain.AuthProviderCatalog]) (int64, error) {
		pins, err := admin.catalog.pinsFor(prepared.Snapshot.Settings)
		if err != nil {
			return 0, err
		}
		origin := domain.AuditOriginOIDC
		if guard.Administrator.RecoveryGeneration > 0 {
			origin = domain.AuditOriginLocalRecovery
		}
		actor := domain.HumanAuditActor(guard.Administrator.ID, origin, domain.AuditRequestID(ctx))
		return admin.store.PublishAsAdministrator(domain.WithAuditActor(ctx, actor), prepared, pins, guard)
	}
}

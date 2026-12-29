package service

import (
	"context"
	"crypto/sha256"
	"net/url"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
	"github.com/google/uuid"
)

type installationWizardStore interface {
	WizardProgress(context.Context, domain.InstallationLifecyclePolicy, [32]byte,
		func(*domain.InstallationWizardProgress, time.Time, time.Time) error) (domain.InstallationWizardProgress, error)
	CompleteWizard(context.Context, domain.InstallationLifecyclePolicy, [32]byte, domain.InstallationCompletionCandidate) error
}

type InstallationWizard struct {
	store      installationWizardStore
	policy     domain.InstallationLifecyclePolicy
	loadCipher func() (*secret.CredentialCipher, error)
	pins       func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error)
	oauth      AuthProviderVerificationOAuth
}

func NewInstallationWizard(store installationWizardStore, policy domain.InstallationLifecyclePolicy,
	loadCipher func() (*secret.CredentialCipher, error), pins func(domain.AuthProviderCatalog) ([]domain.OIDCRegistrationPin, error),
	oauth AuthProviderVerificationOAuth) *InstallationWizard {
	return &InstallationWizard{store: store, policy: policy, loadCipher: loadCipher, pins: pins, oauth: oauth}
}

type InstallationWizardStatus struct {
	Revision         int64                        `json:"revision"`
	StorageValidated bool                         `json:"storage_validated"`
	Provider         *domain.AuthProviderSettings `json:"provider,omitempty"`
	ProofExpiresAt   *time.Time                   `json:"proof_expires_at,omitempty"`
}

func (wizard *InstallationWizard) progress(ctx context.Context, token string,
	update func(*domain.InstallationWizardProgress, [32]byte, time.Time, time.Time) error) (domain.InstallationWizardProgress, error) {
	if !validSetupCredential(token, 32) {
		return domain.InstallationWizardProgress{}, domain.ErrInstallationWizardSession
	}
	session := setupDigest("session", token)
	var apply func(*domain.InstallationWizardProgress, time.Time, time.Time) error
	if update != nil {
		apply = func(progress *domain.InstallationWizardProgress, now, expiresAt time.Time) error {
			return update(progress, session, now, expiresAt)
		}
	}
	return wizard.store.WizardProgress(ctx, wizard.policy, session, apply)
}

func (wizard *InstallationWizard) Status(ctx context.Context, token, storageFingerprint string) (InstallationWizardStatus, error) {
	progress, err := wizard.progress(ctx, token, nil)
	if err != nil {
		return InstallationWizardStatus{}, err
	}
	status := InstallationWizardStatus{Revision: progress.Revision,
		StorageValidated: storageFingerprint != "" && progress.StorageFingerprint == storageFingerprint}
	if progress.Draft != nil {
		status.Provider = &progress.Draft.Settings.Providers[0]
	}
	if progress.Verification != nil && progress.Verification.Proof != nil {
		status.ProofExpiresAt = &progress.Verification.Proof.ExpiresAt
	}
	return status, nil
}

func (wizard *InstallationWizard) ValidateStorage(ctx context.Context, token, fingerprint string, probe func(context.Context) error) error {
	if _, authErr := wizard.progress(ctx, token, nil); authErr != nil {
		return authErr
	}
	if fingerprint == "" || probe == nil {
		return domain.ErrApplicationConfigurationInvalid
	}
	attempt := uuid.New()
	_, err := wizard.progress(ctx, token, func(progress *domain.InstallationWizardProgress, _ [32]byte, _, _ time.Time) error {
		progress.StorageFingerprint = ""
		progress.StorageValidationAttempt = attempt
		return nil
	})
	if err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if probeErr := probe(probeCtx); probeErr != nil || probeCtx.Err() != nil {
		return domain.ErrApplicationConfigurationInvalid
	}
	_, err = wizard.progress(ctx, token, func(progress *domain.InstallationWizardProgress, _ [32]byte, _, _ time.Time) error {
		if progress.StorageValidationAttempt != attempt {
			return domain.ErrApplicationConfigurationConflict
		}
		progress.StorageFingerprint = fingerprint
		return nil
	})
	return err
}

func (wizard *InstallationWizard) SaveProvider(ctx context.Context, token string, expected int64, provider domain.AuthProviderSettings, credential []byte) (int64, error) {
	if _, authErr := wizard.progress(ctx, token, nil); authErr != nil {
		return 0, authErr
	}
	settings := domain.AuthProviderCatalog{Providers: []domain.AuthProviderSettings{normalizedAuthProvider(provider)}}
	if len(credential) == 0 || len(credential) > 4096 {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	if _, pinErr := wizard.pins(settings); pinErr != nil {
		return 0, domain.ErrApplicationConfigurationInvalid
	}
	ring, ringErr := wizard.loadCipher()
	if ringErr != nil || ring == nil {
		return 0, domain.ErrApplicationConfigurationPersistence
	}
	id := uuid.New()
	envelope, encryptErr := ring.Encrypt(id, domain.AuthProviderCredentialSlot(settings.Providers[0].ID), credential)
	if encryptErr != nil {
		return 0, domain.ErrApplicationConfigurationPersistence
	}
	progress, err := wizard.progress(ctx, token, func(progress *domain.InstallationWizardProgress, _ [32]byte, _, _ time.Time) error {
		if progress.Revision != expected {
			return domain.ErrApplicationConfigurationConflict
		}
		progress.Revision++
		progress.Draft = &domain.InstallationProviderDraft{ID: id, Settings: settings, Credential: envelope}
		progress.Verification = nil
		return nil
	})
	return progress.Revision, err
}

func (wizard *InstallationWizard) values(draft *domain.InstallationProviderDraft) (ApplicationConfigurationValues[domain.AuthProviderCatalog], error) {
	var values ApplicationConfigurationValues[domain.AuthProviderCatalog]
	ring, ringErr := wizard.loadCipher()
	if ringErr != nil || ring == nil {
		return values, domain.ErrApplicationConfigurationPersistence
	}
	slot := domain.AuthProviderCredentialSlot(draft.Settings.Providers[0].ID)
	plaintext, decryptErr := ring.Decrypt(draft.ID, slot, draft.Credential)
	if decryptErr != nil {
		return values, domain.ErrApplicationConfigurationPersistence
	}
	return ApplicationConfigurationValues[domain.AuthProviderCatalog]{Settings: draft.Settings, Credentials: map[string][]byte{slot: plaintext}}, nil
}

func (wizard *InstallationWizard) AuthorizeProvider(ctx context.Context, token string, expected int64) (string, error) {
	progress, err := wizard.progress(ctx, token, nil)
	if err != nil {
		return "", err
	}
	if progress.Revision != expected || progress.Draft == nil {
		return "", domain.ErrApplicationConfigurationConflict
	}
	values, valuesErr := wizard.values(progress.Draft)
	if valuesErr != nil {
		return "", valuesErr
	}
	defer clearApplicationCredentials(values.Credentials)
	draft := progress.Draft
	start, startErr := wizard.oauth.Begin(ctx, values, sha256.Sum256(draft.ID[:]), draft.ID, draft.Settings.Providers[0].ID)
	if startErr != nil {
		return "", domain.ErrApplicationConfigurationInvalid
	}
	_, err = wizard.progress(ctx, token, func(current *domain.InstallationWizardProgress, session [32]byte, now, expiresAt time.Time) error {
		if current.Revision != expected {
			return domain.ErrApplicationConfigurationConflict
		}
		start.Attempt.Correlation.BrowserDigest = session
		start.Attempt.ExpiresAt = minTime(now.Add(10*time.Minute), expiresAt)
		current.Verification = &domain.InstallationProviderVerification{Session: session, Attempt: &start.Attempt}
		return nil
	})
	if err != nil {
		return "", err
	}
	return start.URL, nil
}

func (wizard *InstallationWizard) FinalizeProvider(ctx context.Context, token string, draftID uuid.UUID, callbackURI string, response url.Values) error {
	state := response["state"]
	if len(state) != 1 || state[0] == "" {
		return domain.ErrApplicationConfigurationInvalid
	}
	digest := sha256.Sum256([]byte(state[0]))
	progress, err := wizard.progress(ctx, token, func(current *domain.InstallationWizardProgress, session [32]byte, now, _ time.Time) error {
		verification := current.Verification
		if current.Draft == nil || current.Draft.ID != draftID || verification == nil || verification.Claimed || verification.Attempt == nil {
			return domain.ErrApplicationConfigurationConflict
		}
		attempt := verification.Attempt
		if !now.Before(attempt.ExpiresAt) || attempt.Correlation.StateDigest != digest ||
			attempt.Correlation.BrowserDigest != session || attempt.Correlation.CallbackURI != callbackURI {
			return domain.ErrApplicationConfigurationConflict
		}
		verification.Claimed = true
		return nil
	})
	if err != nil {
		return err
	}
	values, valuesErr := wizard.values(progress.Draft)
	if valuesErr != nil {
		return valuesErr
	}
	defer clearApplicationCredentials(values.Credentials)
	attempt := *progress.Verification.Attempt
	issuer, subject, exchangeErr := wizard.oauth.Complete(ctx, values, attempt, response)
	pins, pinErr := wizard.pins(values.Settings)
	if exchangeErr != nil || pinErr != nil || len(pins) != 1 || pins[0].RegistrationID != attempt.Correlation.RegistrationID || !pins[0].AcceptsExactSubject(issuer, subject) {
		return domain.ErrApplicationConfigurationInvalid
	}
	_, err = wizard.progress(ctx, token, func(current *domain.InstallationWizardProgress, session [32]byte, now, expiresAt time.Time) error {
		verification := current.Verification
		if current.Revision != progress.Revision || verification == nil || !verification.Claimed || verification.Attempt == nil ||
			verification.Attempt.Correlation != attempt.Correlation || !now.Before(attempt.ExpiresAt) {
			return domain.ErrApplicationConfigurationConflict
		}
		current.Verification = &domain.InstallationProviderVerification{Session: session, Proof: &domain.InstallationProviderProof{
			Pin: pins[0], Issuer: issuer, Subject: subject, Endpoints: attempt.Endpoints, ExpiresAt: minTime(now.Add(5*time.Minute), expiresAt)}}
		return nil
	})
	return err
}

func (wizard *InstallationWizard) Complete(ctx context.Context, token string, expected int64, fingerprint, email string,
	displayName *string, preflight func(context.Context, domain.OIDCRegistrationPin) error) error {
	progress, err := wizard.progress(ctx, token, nil)
	if err != nil {
		return err
	}
	if progress.Revision != expected {
		return domain.ErrApplicationConfigurationConflict
	}
	email = NormalizeEmail(email)
	if email == "" || len(email) > 254 || fingerprint == "" || progress.StorageFingerprint != fingerprint ||
		progress.StorageValidationAttempt == uuid.Nil || progress.Draft == nil || progress.Verification == nil || progress.Verification.Proof == nil {
		return domain.ErrApplicationConfigurationInvalid
	}
	values, valuesErr := wizard.values(progress.Draft)
	if valuesErr != nil {
		return valuesErr
	}
	defer clearApplicationCredentials(values.Credentials)
	proof := *progress.Verification.Proof
	pins, pinErr := wizard.pins(values.Settings)
	if pinErr != nil || len(pins) != 1 || pins[0] != proof.Pin || !proof.Pin.AcceptsExactSubject(proof.Issuer, proof.Subject) {
		return domain.ErrApplicationConfigurationConflict
	}
	if preflight == nil {
		return domain.ErrApplicationConfigurationPersistence
	}
	if preflightErr := preflight(ctx, proof.Pin); preflightErr != nil {
		return preflightErr
	}
	endpoints, discoverErr := wizard.oauth.Discover(ctx, values)
	if current, found := endpoints[proof.Pin.RegistrationID]; discoverErr != nil || !found || current != proof.Endpoints {
		return domain.ErrApplicationConfigurationConflict
	}
	ring, ringErr := wizard.loadCipher()
	if ringErr != nil || ring == nil {
		return domain.ErrApplicationConfigurationPersistence
	}
	slot := domain.AuthProviderCredentialSlot(proof.Pin.RegistrationID)
	credential, encryptErr := ring.Encrypt(progress.Draft.ID, slot, values.Credentials[slot])
	if encryptErr != nil {
		return domain.ErrApplicationConfigurationPersistence
	}
	return wizard.store.CompleteWizard(ctx, wizard.policy, setupDigest("session", token), domain.InstallationCompletionCandidate{
		Revision: expected, DraftID: progress.Draft.ID, StorageFingerprint: fingerprint, StorageAttempt: progress.StorageValidationAttempt,
		Proof: proof, Credential: credential, Administrator: domain.User{ID: uuid.NewString(), Email: email, DisplayName: normalizeStringPtr(displayName)},
	})
}

func minTime(first, second time.Time) time.Time {
	if first.Before(second) {
		return first
	}
	return second
}

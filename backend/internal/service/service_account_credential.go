package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var ErrMachineCredentialsDisabled = errors.New("service account credential issuance is disabled")
var ErrMachineCredentialInvalid = errors.New("invalid service account credential")
var ErrMachineCredentialName = errors.New("credential name must contain 1 to 120 characters")
var ErrMachineCredentialScopes = errors.New("credential scopes must be a nonempty subset of build:read and artifact:read")

type ServiceAccountCredentialService struct {
	credentials                  repository.ServiceAccountCredentialRepository
	enabled                      bool
	defaultLifetime, maxLifetime time.Duration
	now                          func() time.Time
}

func NewServiceAccountCredentialService(credentials repository.ServiceAccountCredentialRepository, enabled bool, defaultLifetime, maxLifetime time.Duration) *ServiceAccountCredentialService {
	return &ServiceAccountCredentialService{credentials: credentials, enabled: enabled, defaultLifetime: defaultLifetime, maxLifetime: maxLifetime, now: time.Now}
}

type CreatedServiceAccountCredential struct {
	Credential domain.ServiceAccountCredential
	Secret     string
}

func (svc *ServiceAccountCredentialService) Issue(ctx context.Context, accountID, name string, rawScopes []string, expiration *time.Time, actor domain.AuditActor) (CreatedServiceAccountCredential, error) {
	if !svc.enabled {
		return CreatedServiceAccountCredential{}, ErrMachineCredentialsDisabled
	}
	account, err := uuid.Parse(accountID)
	if err != nil {
		return CreatedServiceAccountCredential{}, ErrServiceAccountIDInvalid
	}
	name = strings.TrimSpace(name)
	if name == "" || !validServiceAccountText(name, 120) {
		return CreatedServiceAccountCredential{}, ErrMachineCredentialName
	}
	scopes, scopeErr := domain.NormalizeAPITokenScopes(rawScopes)
	if scopeErr != nil || len(scopes) != len(rawScopes) || !domain.ValidServiceAccountCredentialScopes(scopes) {
		return CreatedServiceAccountCredential{}, ErrMachineCredentialScopes
	}
	now := svc.now().UTC().Truncate(time.Microsecond)
	expires := now.Add(svc.defaultLifetime)
	if expiration != nil {
		expires = expiration.UTC()
	}
	if expires.After(now.Add(svc.maxLifetime)) || !expires.Truncate(time.Microsecond).After(now) || expires.Year() > 9999 {
		return CreatedServiceAccountCredential{}, repository.ErrServiceAccountCredentialExpiration
	}
	secret, generateErr := generateBearer(rand.Reader, domain.ServiceAccountCredentialPrefix)
	if generateErr != nil {
		return CreatedServiceAccountCredential{}, generateErr
	}
	credential, issueErr := svc.credentials.IssueCredential(ctx, domain.ServiceAccountCredential{
		ID: uuid.NewString(), ServiceAccountID: account.String(), Name: name, Scopes: scopes,
		DisplayPrefix: secret[:len(domain.ServiceAccountCredentialPrefix)+8], CreatedAt: now, ExpiresAt: expires.Truncate(time.Microsecond),
	}, HashAPIToken(secret), actor)
	if issueErr != nil {
		return CreatedServiceAccountCredential{}, issueErr
	}
	return CreatedServiceAccountCredential{Credential: credential, Secret: secret}, nil
}

func (svc *ServiceAccountCredentialService) List(ctx context.Context, accountID string) ([]domain.ServiceAccountCredential, error) {
	account, err := uuid.Parse(accountID)
	if err != nil {
		return nil, ErrServiceAccountIDInvalid
	}
	return svc.credentials.ListCredentials(ctx, account.String())
}

func (svc *ServiceAccountCredentialService) Revoke(ctx context.Context, accountID, credentialID string, actor domain.AuditActor) error {
	account, err := uuid.Parse(accountID)
	if err != nil {
		return ErrServiceAccountIDInvalid
	}
	credential, parseErr := uuid.Parse(credentialID)
	if parseErr != nil {
		return repository.ErrServiceAccountCredentialNotFound
	}
	return svc.credentials.RevokeCredential(ctx, account.String(), credential.String(), actor)
}

func (svc *ServiceAccountCredentialService) Authenticate(ctx context.Context, secret string) (domain.ServiceAccountCredential, error) {
	encoded, found := strings.CutPrefix(secret, domain.ServiceAccountCredentialPrefix)
	if !svc.enabled || !found || len(encoded) != base64.RawURLEncoding.EncodedLen(32) {
		return domain.ServiceAccountCredential{}, ErrMachineCredentialInvalid
	}
	decoded, decodeErr := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if decodeErr != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != encoded {
		return domain.ServiceAccountCredential{}, ErrMachineCredentialInvalid
	}
	credential, err := svc.credentials.ResolveCredential(ctx, HashAPIToken(secret))
	if errors.Is(err, repository.ErrServiceAccountCredentialNotFound) {
		return domain.ServiceAccountCredential{}, ErrMachineCredentialInvalid
	}
	if err != nil {
		return domain.ServiceAccountCredential{}, err
	}
	if uuid.Validate(credential.ID) != nil || uuid.Validate(credential.ServiceAccountID) != nil ||
		credential.RevokedAt != nil || !credential.ExpiresAt.After(credential.CreatedAt) ||
		!domain.ValidServiceAccountCredentialScopes(credential.Scopes) {
		return domain.ServiceAccountCredential{}, ErrMachineCredentialInvalid
	}
	return credential, nil
}

func (svc *ServiceAccountCredentialService) RecordUse(ctx context.Context, credential domain.ServiceAccountCredential) {
	if credential.LastUsedAt == nil || !credential.LastUsedAt.After(svc.now().Add(-5*time.Minute)) {
		_ = svc.credentials.TouchCredentialLastUsed(ctx, credential.ServiceAccountID, credential.ID)
	}
}

package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

const APITokenPrefix = "coyote_pat_"

const apiTokenLastUsedUpdateInterval = 5 * time.Minute

var ErrAPITokenNameRequired = errors.New("api token name is required")
var ErrAPITokenInvalid = errors.New("api token is invalid")
var ErrAPITokenExpirationInvalid = errors.New("expires_at must be in the future")
var ErrAPITokenInvalidFormat = errors.New("api token format is invalid")
var ErrAPITokenNotFound = errors.New("api token was not found")
var ErrAPITokenRevoked = errors.New("api token is revoked")
var ErrAPITokenExpired = errors.New("api token is expired")
var ErrAPITokenRepositoryFailure = errors.New("api token repository failure")
var ErrAPITokenOwnerResolutionFailure = errors.New("api token owner resolution failure")
var ErrAPITokenOwnerInvalid = errors.New("api token owner is not an active human principal")
var ErrAPITokenScopesInvalid = errors.New("api token contains invalid stored scopes")

type APITokenService struct {
	tokens repository.APITokenRepository
	audit  AuditedAPITokenRepository
	users  repository.UserRepository
	now    func() time.Time
	random io.Reader
}

type AuditedAPITokenRepository interface {
	repository.APITokenRepository
	CreateAudited(context.Context, domain.APIToken, domain.AuditActor) (domain.APIToken, error)
	RevokeAudited(context.Context, string, string, time.Time, domain.AuditActor) error
}

func NewAPITokenService(tokens repository.APITokenRepository, users repository.UserRepository) *APITokenService {
	return &APITokenService{tokens: tokens, users: users, now: time.Now, random: rand.Reader}
}

func NewAuditedAPITokenService(tokens AuditedAPITokenRepository, users repository.UserRepository) *APITokenService {
	service := NewAPITokenService(tokens, users)
	service.audit = tokens
	return service
}

type CreateAPITokenInput struct {
	UserID     string
	Name       string
	ExpiresAt  *time.Time
	Scopes     []string
	AuditActor *domain.AuditActor
}

type CreatedAPIToken struct {
	Token          domain.APIToken
	PlaintextToken string
}

type AuthenticatedAPIToken struct {
	User  domain.User
	Token domain.APIToken
}

func (s *APITokenService) CreateAPIToken(ctx context.Context, input CreateAPITokenInput) (CreatedAPIToken, error) {
	userID := strings.TrimSpace(input.UserID)
	if userID == "" {
		return CreatedAPIToken{}, repository.ErrUserNotFound
	}
	if _, err := s.users.GetByID(ctx, userID); err != nil {
		return CreatedAPIToken{}, err
	}

	name := strings.TrimSpace(input.Name)
	if name == "" {
		return CreatedAPIToken{}, ErrAPITokenNameRequired
	}
	scopes, err := domain.NormalizeHumanAPITokenScopes(input.Scopes)
	if err != nil {
		return CreatedAPIToken{}, err
	}
	now := s.now().UTC()
	var expiresAt *time.Time
	if input.ExpiresAt != nil {
		normalizedExpiresAt := input.ExpiresAt.UTC()
		if !normalizedExpiresAt.After(now) {
			return CreatedAPIToken{}, ErrAPITokenExpirationInvalid
		}
		expiresAt = &normalizedExpiresAt
	}

	plaintext, tokenErr := s.generatePlaintextToken()
	if tokenErr != nil {
		return CreatedAPIToken{}, tokenErr
	}
	token := domain.APIToken{
		ID:          uuid.NewString(),
		UserID:      userID,
		Name:        name,
		Scopes:      scopes,
		TokenHash:   HashAPIToken(plaintext),
		TokenPrefix: DisplayAPITokenPrefix(plaintext),
		ExpiresAt:   expiresAt,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	var created domain.APIToken
	if s.audit != nil {
		if !validPATActor(input.AuditActor, userID) {
			return CreatedAPIToken{}, errors.New("PAT audit actor unavailable")
		}
		created, err = s.audit.CreateAudited(ctx, token, *input.AuditActor)
	} else {
		created, err = s.tokens.Create(ctx, token)
	}
	if err != nil {
		return CreatedAPIToken{}, err
	}
	return CreatedAPIToken{Token: created, PlaintextToken: plaintext}, nil
}

func (s *APITokenService) ListAPITokens(ctx context.Context, userID string) ([]domain.APIToken, error) {
	trimmedUserID := strings.TrimSpace(userID)
	if trimmedUserID == "" {
		return nil, repository.ErrUserNotFound
	}
	return s.tokens.ListByUserID(ctx, trimmedUserID)
}

func (s *APITokenService) RevokeAPIToken(ctx context.Context, userID string, tokenID string, auditActor ...*domain.AuditActor) error {
	trimmedUserID := strings.TrimSpace(userID)
	trimmedTokenID := strings.TrimSpace(tokenID)
	if trimmedUserID == "" || trimmedTokenID == "" {
		return repository.ErrAPITokenNotFound
	}
	if s.audit != nil {
		if len(auditActor) != 1 || !validPATActor(auditActor[0], trimmedUserID) {
			return errors.New("PAT audit actor unavailable")
		}
		return s.audit.RevokeAudited(ctx, trimmedUserID, trimmedTokenID, s.now().UTC(), *auditActor[0])
	}
	return s.tokens.RevokeByID(ctx, trimmedUserID, trimmedTokenID, s.now().UTC())
}

func validPATActor(actor *domain.AuditActor, userID string) bool {
	return actor != nil && actor.PrincipalID == userID && uuid.Validate(actor.PrincipalID) == nil && uuid.Validate(actor.RequestID) == nil
}

func (s *APITokenService) AuthenticateAPIToken(ctx context.Context, plaintext string) (AuthenticatedAPIToken, error) {
	trimmed := strings.TrimSpace(plaintext)
	if !strings.HasPrefix(trimmed, APITokenPrefix) {
		return AuthenticatedAPIToken{}, invalidAPITokenError(ErrAPITokenInvalidFormat)
	}
	token, user, err := s.tokens.GetByHashWithOwner(ctx, HashAPIToken(trimmed))
	if err != nil && !errors.Is(err, repository.ErrAPITokenOwnerLookup) {
		if errors.Is(err, repository.ErrAPITokenNotFound) {
			return AuthenticatedAPIToken{}, invalidAPITokenError(ErrAPITokenNotFound)
		}
		if errors.Is(err, domain.ErrUnknownAPITokenScope) {
			return AuthenticatedAPIToken{}, invalidAPITokenError(ErrAPITokenScopesInvalid)
		}
		return AuthenticatedAPIToken{}, fmt.Errorf("%w: %w", ErrAPITokenRepositoryFailure, err)
	}
	for _, scope := range token.Scopes {
		if !domain.IsAPITokenScope(scope) {
			return AuthenticatedAPIToken{}, invalidAPITokenError(ErrAPITokenScopesInvalid)
		}
	}
	now := s.now().UTC()
	if token.RevokedAt != nil {
		return AuthenticatedAPIToken{}, invalidAPITokenError(ErrAPITokenRevoked)
	}
	if token.ExpiresAt != nil && !token.ExpiresAt.After(now) {
		return AuthenticatedAPIToken{}, invalidAPITokenError(ErrAPITokenExpired)
	}
	if err != nil {
		if IsHumanIdentityRejection(err) {
			return AuthenticatedAPIToken{}, invalidAPITokenError(ErrAPITokenOwnerInvalid)
		}
		return AuthenticatedAPIToken{}, fmt.Errorf("%w: %w", ErrAPITokenOwnerResolutionFailure, err)
	}
	if identityErr := ValidateHumanIdentity(user, token.UserID); identityErr != nil {
		return AuthenticatedAPIToken{}, invalidAPITokenError(ErrAPITokenOwnerInvalid)
	}
	if shouldTouchAPITokenLastUsed(token, now) {
		_ = s.tokens.TouchLastUsed(ctx, token.ID, now)
	}
	return AuthenticatedAPIToken{User: user, Token: token}, nil
}

func invalidAPITokenError(reason error) error {
	return fmt.Errorf("%w: %w", ErrAPITokenInvalid, reason)
}

func shouldTouchAPITokenLastUsed(token domain.APIToken, now time.Time) bool {
	return token.LastUsedAt == nil || !token.LastUsedAt.After(now.Add(-apiTokenLastUsedUpdateInterval))
}

func HashAPIToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

func DisplayAPITokenPrefix(plaintext string) string {
	if len(plaintext) <= len(APITokenPrefix)+8 {
		return plaintext
	}
	return plaintext[:len(APITokenPrefix)+8]
}

func (s *APITokenService) generatePlaintextToken() (string, error) {
	return generateBearer(s.random, APITokenPrefix)
}

func generateBearer(random io.Reader, prefix string) (string, error) {
	buf := make([]byte, 32)
	if _, err := io.ReadFull(random, buf); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

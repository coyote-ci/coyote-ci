package memory

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type apiTokenOwnerReader interface {
	GetByID(context.Context, string) (domain.User, error)
}

type APITokenRepository struct {
	mu     sync.RWMutex
	tokens map[string]domain.APIToken
	owners apiTokenOwnerReader
}

func NewAPITokenRepository(owners apiTokenOwnerReader) *APITokenRepository {
	tokens := &APITokenRepository{tokens: map[string]domain.APIToken{}, owners: owners}
	if local, ok := owners.(*UserRepository); ok {
		local.mu.Lock()
		defer local.mu.Unlock()
		local.apiTokenRepos = append(local.apiTokenRepos, tokens)
	}
	return tokens
}

func (r *APITokenRepository) Create(_ context.Context, token domain.APIToken) (domain.APIToken, error) {
	if local, ok := r.owners.(*UserRepository); ok {
		local.mu.RLock()
		defer local.mu.RUnlock()
		owner, exists := local.users[token.UserID]
		if exists && owner.PrincipalStatus != domain.PrincipalStatusActive {
			return domain.APIToken{}, repository.ErrInactiveHumanIdentity
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if token.ID == "" {
		token.ID = uuid.NewString()
	}
	token.Scopes = domain.CloneAPITokenScopes(token.Scopes)
	r.tokens[token.ID] = token
	return cloneAPIToken(token), nil
}

func (r *APITokenRepository) ListByUserID(_ context.Context, userID string) ([]domain.APIToken, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]domain.APIToken, 0)
	for _, token := range r.tokens {
		if token.UserID == userID {
			out = append(out, cloneAPIToken(token))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (r *APITokenRepository) GetByHash(_ context.Context, tokenHash string) (domain.APIToken, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, token := range r.tokens {
		if token.TokenHash == tokenHash {
			return cloneAPIToken(token), nil
		}
	}
	return domain.APIToken{}, repository.ErrAPITokenNotFound
}

func (r *APITokenRepository) GetByHashWithOwner(ctx context.Context, tokenHash string) (domain.APIToken, domain.User, error) {
	if local, ok := r.owners.(*UserRepository); ok {
		local.mu.RLock()
		defer local.mu.RUnlock()
		token, lookupErr := r.GetByHash(ctx, tokenHash)
		if lookupErr != nil {
			return domain.APIToken{}, domain.User{}, lookupErr
		}
		owner, exists := local.users[token.UserID]
		if !exists {
			return token, domain.User{}, errors.Join(repository.ErrAPITokenOwnerLookup, repository.ErrUserNotFound)
		}
		return token, owner, nil
	}
	token, lookupErr := r.GetByHash(ctx, tokenHash)
	if lookupErr != nil {
		return domain.APIToken{}, domain.User{}, lookupErr
	}
	owner, ownerErr := r.owners.GetByID(ctx, token.UserID)
	if ownerErr != nil {
		return token, domain.User{}, errors.Join(repository.ErrAPITokenOwnerLookup, ownerErr)
	}
	return token, owner, nil
}

func (r *APITokenRepository) revokeForUser(userID string, revokedAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, token := range r.tokens {
		if token.UserID == userID && token.RevokedAt == nil {
			token.RevokedAt = &revokedAt
			token.UpdatedAt = revokedAt
			r.tokens[id] = token
		}
	}
}

func (r *APITokenRepository) RevokeByID(_ context.Context, userID string, tokenID string, revokedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	token, ok := r.tokens[tokenID]
	if !ok || token.UserID != userID {
		return repository.ErrAPITokenNotFound
	}
	token.RevokedAt = &revokedAt
	token.UpdatedAt = revokedAt
	r.tokens[tokenID] = token
	return nil
}

func (r *APITokenRepository) TouchLastUsed(_ context.Context, tokenID string, lastUsedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	token, ok := r.tokens[tokenID]
	if !ok {
		return repository.ErrAPITokenNotFound
	}
	token.LastUsedAt = &lastUsedAt
	token.UpdatedAt = lastUsedAt
	r.tokens[tokenID] = token
	return nil
}

func cloneAPIToken(token domain.APIToken) domain.APIToken {
	token.Scopes = domain.CloneAPITokenScopes(token.Scopes)
	return token
}

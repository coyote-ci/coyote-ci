package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
)

func TestAPITokenService_MemoryDisablePermanentlyRevokesPATs(t *testing.T) {
	ctx := context.Background()
	users := memory.NewUserRepository()
	tokens := memory.NewAPITokenRepository(users)
	service := NewAPITokenService(tokens, users)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	createUser := func(email string) domain.User {
		t.Helper()
		user, createErr := users.Create(ctx, domain.User{Email: email})
		if createErr != nil {
			t.Fatal(createErr)
		}
		return user
	}
	owner := createUser("owner@example.test")
	other := createUser("other@example.test")
	issue := func(userID, name string, expiresAt time.Time) CreatedAPIToken {
		t.Helper()
		created, createErr := service.CreateAPIToken(ctx, CreateAPITokenInput{
			UserID: userID, Name: name, Scopes: []string{string(domain.APITokenScopeBuildRead)}, ExpiresAt: &expiresAt,
		})
		if createErr != nil {
			t.Fatal(createErr)
		}
		return created
	}
	active := issue(owner.ID, "active", now.Add(time.Hour))
	expired := issue(owner.ID, "expired", now.Add(time.Minute))
	prior := issue(owner.ID, "previously revoked", now.Add(time.Hour))
	unaffected := issue(other.ID, "unaffected", now.Add(time.Hour))
	priorRevokedAt := now
	if revokeErr := service.RevokeAPIToken(ctx, owner.ID, prior.Token.ID); revokeErr != nil {
		t.Fatal(revokeErr)
	}
	checkAuth := func(token CreatedAPIToken, expected error) {
		t.Helper()
		if _, authErr := service.AuthenticateAPIToken(ctx, token.PlaintextToken); !errors.Is(authErr, expected) {
			t.Fatalf("authenticate %s: got %v, want %v", token.Token.Name, authErr, expected)
		}
	}
	checkAuth(active, nil)
	now = now.Add(2 * time.Minute)
	checkAuth(expired, ErrAPITokenExpired)
	disabledAt := now
	setStatus := func(status domain.PrincipalStatus) {
		t.Helper()
		if _, statusErr := users.SetHumanStatus(ctx, owner.ID, status, domain.AuditActor{}, now); statusErr != nil {
			t.Fatal(statusErr)
		}
	}
	setStatus(domain.PrincipalStatusInactive)
	checkAuth(active, ErrAPITokenRevoked)
	if _, issueErr := service.CreateAPIToken(ctx, CreateAPITokenInput{
		UserID: owner.ID, Name: "inactive", Scopes: []string{string(domain.APITokenScopeBuildRead)},
	}); !errors.Is(issueErr, repository.ErrInactiveHumanIdentity) {
		t.Fatalf("issue while inactive: %v", issueErr)
	}
	now = now.Add(time.Minute)
	setStatus(domain.PrincipalStatusInactive)
	setStatus(domain.PrincipalStatusActive)
	checkAuth(active, ErrAPITokenRevoked)
	checkAuth(expired, ErrAPITokenRevoked)
	checkAuth(unaffected, nil)
	checkAuth(issue(owner.ID, "replacement", now.Add(time.Hour)), nil)
	for _, entry := range []struct {
		created CreatedAPIToken
		want    time.Time
	}{{active, disabledAt}, {expired, disabledAt}, {prior, priorRevokedAt}} {
		stored, lookupErr := tokens.GetByHash(ctx, entry.created.Token.TokenHash)
		if lookupErr != nil || stored.RevokedAt == nil || !stored.RevokedAt.Equal(entry.want) || !stored.UpdatedAt.Equal(entry.want) {
			t.Fatalf("%s: wanted revocation at %v, got %v (updated %v), err %v", entry.created.Token.Name, entry.want, stored.RevokedAt, stored.UpdatedAt, lookupErr)
		}
	}
}

func TestAPITokenService_CreateStoresHashAndReturnsPlaintextOnce(t *testing.T) {
	ctx := context.Background()
	userRepo := memory.NewUserRepository()
	tokenRepo := memory.NewAPITokenRepository(userRepo)
	userService := NewUserService(userRepo)
	user, err := userService.CreateUser(ctx, CreateUserInput{Email: "dev@example.com"})
	if err != nil {
		t.Fatalf("create user failed: %v", err)
	}

	tokenService := NewAPITokenService(tokenRepo, userRepo)
	created, err := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "fixtures", Scopes: []string{"build:logs", "artifact:read", "build:logs"}})
	if err != nil {
		t.Fatalf("create token failed: %v", err)
	}
	if !strings.HasPrefix(created.PlaintextToken, APITokenPrefix) {
		t.Fatalf("expected token prefix %q, got %q", APITokenPrefix, created.PlaintextToken)
	}
	if created.Token.TokenHash == "" || created.Token.TokenHash == created.PlaintextToken {
		t.Fatalf("expected stored hash, got %q", created.Token.TokenHash)
	}
	if created.Token.TokenHash != HashAPIToken(created.PlaintextToken) {
		t.Fatalf("stored hash does not match plaintext token")
	}
	if created.Token.TokenPrefix == "" || created.Token.TokenPrefix == created.PlaintextToken {
		t.Fatalf("expected short display prefix, got %q", created.Token.TokenPrefix)
	}
	if got, want := created.Token.Scopes, []domain.APITokenScope{domain.APITokenScopeArtifactRead, domain.APITokenScopeBuildLogs}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("expected canonical scopes %v, got %v", want, got)
	}

	listed, err := tokenService.ListAPITokens(ctx, user.ID)
	if err != nil {
		t.Fatalf("list tokens failed: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("expected one token, got %d", len(listed))
	}
	if listed[0].TokenHash == created.PlaintextToken || listed[0].TokenPrefix == created.PlaintextToken {
		t.Fatalf("plaintext token leaked into stored metadata: %+v", listed[0])
	}
	if got := listed[0].Scopes; len(got) != 2 || got[0] != domain.APITokenScopeArtifactRead || got[1] != domain.APITokenScopeBuildLogs {
		t.Fatalf("expected scopes in list response, got %v", got)
	}
}

func TestAPITokenService_AuthenticateAndRejectInvalidStates(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	userRepo := memory.NewUserRepository()
	tokenRepo := memory.NewAPITokenRepository(userRepo)
	userService := NewUserService(userRepo)
	user, err := userService.CreateUser(ctx, CreateUserInput{Email: "dev@example.com"})
	if err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	tokenService := NewAPITokenService(tokenRepo, userRepo)
	tokenService.now = func() time.Time { return now }

	created, err := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "cli", Scopes: []string{"project:read"}})
	if err != nil {
		t.Fatalf("create token failed: %v", err)
	}
	authenticated, err := tokenService.AuthenticateAPIToken(ctx, created.PlaintextToken)
	if err != nil {
		t.Fatalf("authenticate token failed: %v", err)
	}
	if authenticated.User.ID != user.ID {
		t.Fatalf("expected owner %q, got %q", user.ID, authenticated.User.ID)
	}
	if authenticated.Token.ID != created.Token.ID {
		t.Fatalf("expected token id %q, got %q", created.Token.ID, authenticated.Token.ID)
	}
	stored, err := tokenRepo.GetByHash(ctx, HashAPIToken(created.PlaintextToken))
	if err != nil {
		t.Fatalf("get stored token failed: %v", err)
	}
	if stored.LastUsedAt == nil || !stored.LastUsedAt.Equal(now) {
		t.Fatalf("expected last_used_at %s, got %v", now, stored.LastUsedAt)
	}

	tokenService.now = func() time.Time { return now.Add(apiTokenLastUsedUpdateInterval / 2) }
	if _, authErr := tokenService.AuthenticateAPIToken(ctx, created.PlaintextToken); authErr != nil {
		t.Fatalf("authenticate token inside touch interval failed: %v", authErr)
	}
	stored, err = tokenRepo.GetByHash(ctx, HashAPIToken(created.PlaintextToken))
	if err != nil {
		t.Fatalf("get stored token after throttled auth failed: %v", err)
	}
	if stored.LastUsedAt == nil || !stored.LastUsedAt.Equal(now) {
		t.Fatalf("expected throttled last_used_at to remain %s, got %v", now, stored.LastUsedAt)
	}

	staleAt := now.Add(apiTokenLastUsedUpdateInterval)
	tokenService.now = func() time.Time { return staleAt }
	if _, authErr := tokenService.AuthenticateAPIToken(ctx, created.PlaintextToken); authErr != nil {
		t.Fatalf("authenticate token after touch interval failed: %v", authErr)
	}
	stored, err = tokenRepo.GetByHash(ctx, HashAPIToken(created.PlaintextToken))
	if err != nil {
		t.Fatalf("get stored token after stale auth failed: %v", err)
	}
	if stored.LastUsedAt == nil || !stored.LastUsedAt.Equal(staleAt) {
		t.Fatalf("expected stale last_used_at update %s, got %v", staleAt, stored.LastUsedAt)
	}

	if _, err := tokenService.AuthenticateAPIToken(ctx, APITokenPrefix+"missing"); !errors.Is(err, ErrAPITokenInvalid) {
		t.Fatalf("expected invalid token error, got %v", err)
	}
	if _, err := tokenService.AuthenticateAPIToken(ctx, APITokenPrefix+"missing"); !errors.Is(err, ErrAPITokenNotFound) {
		t.Fatalf("expected missing token classification, got %v", err)
	}
	if _, err := tokenService.AuthenticateAPIToken(ctx, "not-a-coyote-token"); !errors.Is(err, ErrAPITokenInvalid) {
		t.Fatalf("expected invalid prefix error, got %v", err)
	}
	if _, err := tokenService.AuthenticateAPIToken(ctx, "not-a-coyote-token"); !errors.Is(err, ErrAPITokenInvalidFormat) {
		t.Fatalf("expected invalid format classification, got %v", err)
	}
}

func TestAPITokenService_RevokedAndExpiredTokensAreRejected(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	userRepo := memory.NewUserRepository()
	tokenRepo := memory.NewAPITokenRepository(userRepo)
	userService := NewUserService(userRepo)
	user, err := userService.CreateUser(ctx, CreateUserInput{Email: "dev@example.com"})
	if err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	tokenService := NewAPITokenService(tokenRepo, userRepo)
	tokenService.now = func() time.Time { return now }

	created, err := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "cli", Scopes: []string{"build:cancel"}})
	if err != nil {
		t.Fatalf("create token failed: %v", err)
	}
	if revokeErr := tokenService.RevokeAPIToken(ctx, user.ID, created.Token.ID); revokeErr != nil {
		t.Fatalf("revoke token failed: %v", revokeErr)
	}
	if _, authErr := tokenService.AuthenticateAPIToken(ctx, created.PlaintextToken); !errors.Is(authErr, ErrAPITokenInvalid) {
		t.Fatalf("expected revoked token to be invalid, got %v", authErr)
	}
	if _, authErr := tokenService.AuthenticateAPIToken(ctx, created.PlaintextToken); !errors.Is(authErr, ErrAPITokenRevoked) {
		t.Fatalf("expected revoked token classification, got %v", authErr)
	}

	expiresAt := now.Add(time.Hour)
	expiring, err := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "short-lived", Scopes: []string{"version:assign"}, ExpiresAt: &expiresAt})
	if err != nil {
		t.Fatalf("create expiring token failed: %v", err)
	}
	tokenService.now = func() time.Time { return now.Add(2 * time.Hour) }
	if _, authErr := tokenService.AuthenticateAPIToken(ctx, expiring.PlaintextToken); !errors.Is(authErr, ErrAPITokenInvalid) {
		t.Fatalf("expected expired token to be invalid, got %v", authErr)
	}
	if _, authErr := tokenService.AuthenticateAPIToken(ctx, expiring.PlaintextToken); !errors.Is(authErr, ErrAPITokenExpired) {
		t.Fatalf("expected expired token classification, got %v", authErr)
	}

	past := now.Add(-time.Minute)
	if _, createErr := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "past", Scopes: []string{"channel:promote"}, ExpiresAt: &past}); !errors.Is(createErr, ErrAPITokenExpirationInvalid) {
		t.Fatalf("expected invalid expiration error, got %v", createErr)
	}
}

func TestAPITokenService_RevokeMissingToken(t *testing.T) {
	userRepo := memory.NewUserRepository()
	tokenService := NewAPITokenService(memory.NewAPITokenRepository(userRepo), userRepo)
	if err := tokenService.RevokeAPIToken(context.Background(), "user-1", "missing"); !errors.Is(err, repository.ErrAPITokenNotFound) {
		t.Fatalf("expected ErrAPITokenNotFound, got %v", err)
	}
}

func TestAPITokenService_ValidationAndDependencyErrors(t *testing.T) {
	ctx := context.Background()
	userRepo := memory.NewUserRepository()
	userService := NewUserService(userRepo)
	user, err := userService.CreateUser(ctx, CreateUserInput{Email: "dev@example.com"})
	if err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	tokenService := NewAPITokenService(memory.NewAPITokenRepository(userRepo), userRepo)

	if _, createErr := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{Name: "missing-user"}); !errors.Is(createErr, repository.ErrUserNotFound) {
		t.Fatalf("expected missing user id error, got %v", createErr)
	}
	if _, createErr := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: "missing-user", Name: "cli"}); !errors.Is(createErr, repository.ErrUserNotFound) {
		t.Fatalf("expected unknown user error, got %v", createErr)
	}
	if _, createErr := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "   "}); !errors.Is(createErr, ErrAPITokenNameRequired) {
		t.Fatalf("expected name required error, got %v", createErr)
	}
	if _, createErr := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "cli", Scopes: []string{"invalid:scope"}}); !errors.Is(createErr, domain.ErrUnknownAPITokenScope) {
		t.Fatalf("expected invalid scope error, got %v", createErr)
	}

	tokenService.random = strings.NewReader("short")
	if _, createErr := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "cli"}); !errors.Is(createErr, domain.ErrAPITokenScopesRequired) {
		t.Fatalf("expected empty scope error, got %v", createErr)
	}
	if _, createErr := tokenService.CreateAPIToken(ctx, CreateAPITokenInput{UserID: user.ID, Name: "cli", Scopes: []string{"project:read"}}); createErr == nil {
		t.Fatal("expected random reader error, got nil")
	}

	if _, listErr := tokenService.ListAPITokens(ctx, "   "); !errors.Is(listErr, repository.ErrUserNotFound) {
		t.Fatalf("expected empty list user error, got %v", listErr)
	}
	if revokeErr := tokenService.RevokeAPIToken(ctx, user.ID, "   "); !errors.Is(revokeErr, repository.ErrAPITokenNotFound) {
		t.Fatalf("expected empty revoke token error, got %v", revokeErr)
	}

	short := APITokenPrefix + "short"
	if got := DisplayAPITokenPrefix(short); got != short {
		t.Fatalf("expected short display prefix %q, got %q", short, got)
	}
}

func TestAPITokenScopeNormalization(t *testing.T) {
	scopes, err := domain.NormalizeAPITokenScopes([]string{" build:run ", "build:read", "artifact:read", "build:read"})
	if err != nil {
		t.Fatalf("normalize scopes failed: %v", err)
	}
	want := []domain.APITokenScope{domain.APITokenScopeArtifactRead, domain.APITokenScopeBuildRead, domain.APITokenScopeBuildRun}
	if len(scopes) != len(want) {
		t.Fatalf("expected %d scopes, got %d (%v)", len(want), len(scopes), scopes)
	}
	for idx := range want {
		if scopes[idx] != want[idx] {
			t.Fatalf("expected scope[%d]=%q, got %q", idx, want[idx], scopes[idx])
		}
	}
	if _, err := domain.NormalizeAPITokenScopes([]string{"build:read", "unknown"}); err == nil {
		t.Fatal("expected unknown scope normalization error")
	}
}

func TestAPITokenService_AuthenticateDependencyErrors(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	plaintext := APITokenPrefix + "abcdefghijklmnopqrstuvwxyz"

	missingUsers := memory.NewUserRepository()
	missingUserTokenRepo := memory.NewAPITokenRepository(missingUsers)
	if _, err := missingUserTokenRepo.Create(ctx, domain.APIToken{ID: "token-1", UserID: "missing-user", Name: "cli", TokenHash: HashAPIToken(plaintext), CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("create token fixture failed: %v", err)
	}
	missingUserService := NewAPITokenService(missingUserTokenRepo, missingUsers)
	if _, authErr := missingUserService.AuthenticateAPIToken(ctx, plaintext); !errors.Is(authErr, ErrAPITokenInvalid) || !errors.Is(authErr, ErrAPITokenOwnerInvalid) {
		t.Fatalf("expected missing owner error, got %v", authErr)
	}

	userRepo := memory.NewUserRepository()
	userService := NewUserService(userRepo)
	user, err := userService.CreateUser(ctx, CreateUserInput{Email: "dev@example.com"})
	if err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	tokenService := NewAPITokenService(touchErrorAPITokenRepository{token: domain.APIToken{ID: "token-1", UserID: user.ID, Name: "cli", TokenHash: HashAPIToken(plaintext), CreatedAt: now, UpdatedAt: now}, owner: user, err: errors.New("touch failed")}, userRepo)
	authenticated, authErr := tokenService.AuthenticateAPIToken(ctx, plaintext)
	if authErr != nil {
		t.Fatalf("expected touch failure to be ignored, got %v", authErr)
	}
	if authenticated.User.ID != user.ID {
		t.Fatalf("expected authenticated user %q, got %q", user.ID, authenticated.User.ID)
	}

	repositoryFailure := errors.New("repository unavailable")
	failingRepositoryService := NewAPITokenService(getByHashErrorAPITokenRepository{
		APITokenRepository: memory.NewAPITokenRepository(userRepo),
		err:                repositoryFailure,
	}, userRepo)
	if _, authErr := failingRepositoryService.AuthenticateAPIToken(ctx, plaintext); !errors.Is(authErr, ErrAPITokenRepositoryFailure) || !errors.Is(authErr, repositoryFailure) {
		t.Fatalf("expected token repository failure, got %v", authErr)
	}
}

func TestAPITokenService_DeniedPrincipalDoesNotTouchToken(t *testing.T) {
	ctx := context.Background()
	const ownerID = "owner"
	plaintext := APITokenPrefix + "principal-validation-fixture"
	now := time.Now().UTC()
	unavailable := errors.New("storage unavailable")
	for _, test := range []struct {
		name      string
		alter     func(*domain.User)
		lookupErr error
	}{
		{name: "no matching owner", lookupErr: repository.ErrUserNotFound},
		{name: "owner lookup outage", lookupErr: unavailable},
		{name: "missing principal", alter: func(user *domain.User) { user.PrincipalID = "" }},
		{name: "mismatched principal", alter: func(user *domain.User) { user.PrincipalID = "other" }},
		{name: "mismatched owner", alter: func(user *domain.User) { user.ID, user.PrincipalID = "other", "other" }},
		{name: "unsupported kind", alter: func(user *domain.User) { user.PrincipalKind = "machine" }},
		{name: "invalid role", alter: func(user *domain.User) { user.GlobalRole = "unknown" }},
		{name: "invalid status", alter: func(user *domain.User) { user.PrincipalStatus = "deleted" }},
		{name: "inactive", alter: func(user *domain.User) { user.PrincipalStatus = domain.PrincipalStatusInactive }},
	} {
		t.Run(test.name, func(t *testing.T) {
			owner := domain.User{ID: ownerID, PrincipalID: ownerID, PrincipalKind: domain.PrincipalKindHuman, PrincipalStatus: domain.PrincipalStatusActive, GlobalRole: domain.GlobalRoleUser}
			if test.alter != nil {
				test.alter(&owner)
			}
			owners := tokenOwnerLookup{owner: owner, err: test.lookupErr}
			tokens := memory.NewAPITokenRepository(owners)
			if _, createErr := tokens.Create(ctx, domain.APIToken{ID: "token", UserID: ownerID, TokenHash: HashAPIToken(plaintext), CreatedAt: now, UpdatedAt: now}); createErr != nil {
				t.Fatal(createErr)
			}
			_, authErr := NewAPITokenService(tokens, owners).AuthenticateAPIToken(ctx, plaintext)
			if test.lookupErr == unavailable {
				if !errors.Is(authErr, ErrAPITokenOwnerResolutionFailure) || !errors.Is(authErr, unavailable) || errors.Is(authErr, ErrAPITokenInvalid) {
					t.Fatalf("expected owner resolution failure, got %v", authErr)
				}
			} else if !errors.Is(authErr, ErrAPITokenInvalid) || !errors.Is(authErr, ErrAPITokenOwnerInvalid) {
				t.Fatalf("expected invalid token owner, got %v", authErr)
			}
			stored, lookupErr := tokens.GetByHash(ctx, HashAPIToken(plaintext))
			if lookupErr != nil || stored.LastUsedAt != nil {
				t.Fatalf("denied PAT touched last-used timestamp: %v %v", stored.LastUsedAt, lookupErr)
			}
		})
	}
}

type tokenOwnerLookup struct {
	repository.UserRepository
	owner domain.User
	err   error
}

func (lookup tokenOwnerLookup) GetByID(context.Context, string) (domain.User, error) {
	return lookup.owner, lookup.err
}

type getByHashErrorAPITokenRepository struct {
	repository.APITokenRepository
	err error
}

func (r getByHashErrorAPITokenRepository) GetByHashWithOwner(context.Context, string) (domain.APIToken, domain.User, error) {
	return domain.APIToken{}, domain.User{}, r.err
}

type touchErrorAPITokenRepository struct {
	token domain.APIToken
	owner domain.User
	err   error
}

func (r touchErrorAPITokenRepository) Create(context.Context, domain.APIToken) (domain.APIToken, error) {
	return domain.APIToken{}, errors.New("create failed")
}

func (r touchErrorAPITokenRepository) ListByUserID(context.Context, string) ([]domain.APIToken, error) {
	return nil, errors.New("list failed")
}

func (r touchErrorAPITokenRepository) GetByHash(_ context.Context, tokenHash string) (domain.APIToken, error) {
	if tokenHash != r.token.TokenHash {
		return domain.APIToken{}, repository.ErrAPITokenNotFound
	}
	return r.token, nil
}

func (r touchErrorAPITokenRepository) GetByHashWithOwner(ctx context.Context, tokenHash string) (domain.APIToken, domain.User, error) {
	token, err := r.GetByHash(ctx, tokenHash)
	if err != nil {
		return domain.APIToken{}, domain.User{}, err
	}
	return token, r.owner, nil
}

func (r touchErrorAPITokenRepository) RevokeByID(context.Context, string, string, time.Time) error {
	return repository.ErrAPITokenNotFound
}

func (r touchErrorAPITokenRepository) TouchLastUsed(context.Context, string, time.Time) error {
	return r.err
}

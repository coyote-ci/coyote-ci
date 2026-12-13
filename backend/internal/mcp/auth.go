package mcp

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type principalContextKey struct{}

type apiTokenAuthenticationFailure string

const (
	apiTokenAuthenticationFailureInvalidFormat apiTokenAuthenticationFailure = "invalid_token_format"
	apiTokenAuthenticationFailureTokenNotFound apiTokenAuthenticationFailure = "token_not_found"
	apiTokenAuthenticationFailureTokenRevoked  apiTokenAuthenticationFailure = "token_revoked"
	apiTokenAuthenticationFailureTokenExpired  apiTokenAuthenticationFailure = "token_expired"
	apiTokenAuthenticationFailureOwnerInvalid  apiTokenAuthenticationFailure = "token_owner_invalid"
	apiTokenAuthenticationFailureScopesInvalid apiTokenAuthenticationFailure = "token_scopes_invalid"
	apiTokenAuthenticationFailureRepository    apiTokenAuthenticationFailure = "token_repository_failure"
	apiTokenAuthenticationFailureOwner         apiTokenAuthenticationFailure = "token_owner_resolution_failure"
	apiTokenAuthenticationFailureUnexpected    apiTokenAuthenticationFailure = "unexpected_internal_failure"
)

func withPATAuthentication(tokens *service.APITokenService) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, attempted := auth.BearerToken(r)
			if !attempted || !strings.HasPrefix(token, service.APITokenPrefix) {
				log.Printf("MCP API token authentication failed: reason=missing_or_malformed_bearer")
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
			authenticated, err := tokens.AuthenticateAPIToken(r.Context(), token)
			if err != nil {
				failure := classifyAPITokenAuthenticationFailure(err)
				log.Printf("MCP API token authentication failed: reason=%s", failure)
				switch failure {
				case apiTokenAuthenticationFailureInvalidFormat,
					apiTokenAuthenticationFailureTokenNotFound,
					apiTokenAuthenticationFailureTokenRevoked,
					apiTokenAuthenticationFailureTokenExpired, apiTokenAuthenticationFailureOwnerInvalid, apiTokenAuthenticationFailureScopesInvalid:
					http.Error(w, "invalid api token", http.StatusUnauthorized)
				case apiTokenAuthenticationFailureRepository,
					apiTokenAuthenticationFailureOwner:
					http.Error(w, "authentication service unavailable", http.StatusServiceUnavailable)
				default:
					http.Error(w, "authentication failed", http.StatusInternalServerError)
				}
				return
			}

			ctx, identityErr := auth.WithValidatedHuman(r.Context(), authenticated.User, authenticated.Token.UserID)
			if identityErr != nil || strings.TrimSpace(authenticated.Token.ID) == "" {
				http.Error(w, "invalid api token", http.StatusUnauthorized)
				return
			}
			ctx = auth.WithAuthMethod(ctx, auth.MethodAPIToken)
			ctx = auth.WithAuthenticatedAPIToken(ctx, authenticated.Token.ID, authenticated.Token.Scopes)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func classifyAPITokenAuthenticationFailure(err error) apiTokenAuthenticationFailure {
	switch {
	case errors.Is(err, service.ErrAPITokenInvalidFormat):
		return apiTokenAuthenticationFailureInvalidFormat
	case errors.Is(err, service.ErrAPITokenNotFound):
		return apiTokenAuthenticationFailureTokenNotFound
	case errors.Is(err, service.ErrAPITokenRevoked):
		return apiTokenAuthenticationFailureTokenRevoked
	case errors.Is(err, service.ErrAPITokenExpired):
		return apiTokenAuthenticationFailureTokenExpired
	case errors.Is(err, service.ErrAPITokenOwnerInvalid):
		return apiTokenAuthenticationFailureOwnerInvalid
	case errors.Is(err, service.ErrAPITokenScopesInvalid):
		return apiTokenAuthenticationFailureScopesInvalid
	case errors.Is(err, service.ErrAPITokenRepositoryFailure):
		return apiTokenAuthenticationFailureRepository
	case errors.Is(err, service.ErrAPITokenOwnerResolutionFailure):
		return apiTokenAuthenticationFailureOwner
	default:
		return apiTokenAuthenticationFailureUnexpected
	}
}

func withDisabledAuthentication(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, attempted := auth.BearerToken(r); attempted {
			http.Error(w, "api token auth is not configured", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalContextKey{}, authorization.Principal{})))
	})
}

func currentPrincipal(ctx context.Context) (authorization.Principal, bool) {
	if _, found := auth.CurrentCredential(ctx); found {
		principal, principalErr := auth.PrincipalFromContext(ctx)
		return principal, principalErr == nil
	}
	principal, ok := ctx.Value(principalContextKey{}).(authorization.Principal)
	return principal, ok
}

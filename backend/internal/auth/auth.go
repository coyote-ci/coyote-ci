package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/api"
	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type Mode string

const (
	ModeDisabled Mode = "disabled"
	ModeHeader   Mode = "header"
	ModeOIDC     Mode = "oidc"
)

type contextKey struct{}
type principalContextKey struct{}
type authMethodContextKey struct{}
type credentialContextKey struct{}
type patRecheckContextKey struct{}
type humanRecheckContextKey struct{}
type nativeLifecycleResolverKey struct{}

func WithNativeLifecycleResolver(ctx context.Context, resolve func(context.Context) domain.NativeAuthLifecycle) context.Context {
	return context.WithValue(ctx, nativeLifecycleResolverKey{}, resolve)
}

type humanRecheck struct {
	resolver   UserResolver
	session    Session
	nativeOIDC bool
}
type machineUseContextKey struct{}

type Method string

const (
	MethodHeader            Method = "header"
	MethodOIDC              Method = "oidc"
	MethodLocalRecovery     Method = "local_recovery"
	MethodAPIToken          Method = "api_token"
	MethodMachineCredential Method = "machine_credential"
)

type UserResolver interface {
	ResolveHeaderUser(ctx context.Context, email string, displayName *string) (domain.User, error)
	GetUser(ctx context.Context, id string) (domain.User, error)
}

type MiddlewareConfig struct {
	Mode                Mode
	Sessions            SessionManager
	APITokens           APITokenAuthenticator
	LocalRecovery       LocalRecoverySessionAuthenticator
	DisableOIDCSessions bool
}

type LocalRecoverySessionAuthenticator interface {
	AuthenticateSession(context.Context, domain.LocalRecoverySessionIdentity) (domain.User, error)
}

type APITokenAuthenticator interface {
	AuthenticateAPIToken(ctx context.Context, plaintext string) (service.AuthenticatedAPIToken, error)
}

func ParseMode(value string) Mode {
	switch Mode(strings.ToLower(strings.TrimSpace(value))) {
	case ModeHeader:
		return ModeHeader
	case ModeOIDC:
		return ModeOIDC
	default:
		return ModeDisabled
	}
}

func ParseBootstrapAdminEmails(value string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, part := range strings.Split(value, ",") {
		email := service.NormalizeEmail(part)
		if email == "" {
			continue
		}
		out[email] = struct{}{}
	}
	return out
}

func Middleware(cfg MiddlewareConfig, resolver UserResolver) func(http.Handler) http.Handler {
	mode := cfg.Mode
	if mode == "" {
		mode = ModeDisabled
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, reserved := MachineBearer(r); reserved {
				if IsMachine(r.Context()) && mode != ModeDisabled {
					next.ServeHTTP(w, r)
					return
				}
				RejectMachineBearer(w)
				return
			}
			if mode == ModeDisabled {
				if _, attempted := bearerToken(r); attempted {
					writeUnauthorized(w, "api token auth is not configured")
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			if token, attempted := bearerToken(r); attempted {
				if token == "" {
					writeUnauthorized(w, "invalid api token")
					return
				}
				if cfg.APITokens == nil {
					writeUnauthorized(w, "api token auth is not configured")
					return
				}
				authenticated, err := cfg.APITokens.AuthenticateAPIToken(r.Context(), token)
				if err != nil {
					if errors.Is(err, service.ErrAPITokenInvalid) {
						writeUnauthorized(w, "invalid api token")
					} else {
						writeAuthenticationUnavailable(w)
					}
					return
				}

				ctx, identityErr := WithValidatedHuman(r.Context(), authenticated.User, authenticated.Token.UserID)
				if identityErr != nil || strings.TrimSpace(authenticated.Token.ID) == "" {
					writeUnauthorized(w, "invalid api token")
					return
				}
				ctx = WithAuthMethod(ctx, MethodAPIToken)
				ctx = WithAuthenticatedAPIToken(ctx, authenticated.Token.ID, authenticated.Token.Scopes)
				ctx = context.WithValue(ctx, patRecheckContextKey{}, cfg.APITokens)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			if mode == ModeOIDC {
				if cfg.Sessions == nil {
					writeUnauthorized(w, "session auth is not configured")
					return
				}

				session, sessionErr := cfg.Sessions.Session(r)
				if sessionErr != nil {
					writeUnauthorized(w, "authentication required")
					return
				}
				if session.RecoveryGeneration > 0 {
					if cfg.LocalRecovery == nil {
						writeUnauthorized(w, "authentication required")
						return
					}
					identity := domain.LocalRecoverySessionIdentity{UserID: session.UserID, AuthGeneration: session.Generation, CredentialGeneration: session.RecoveryGeneration}
					user, resolveErr := cfg.LocalRecovery.AuthenticateSession(r.Context(), identity)
					ctx, identityErr := WithValidatedHuman(r.Context(), user, session.UserID)
					if resolveErr != nil || identityErr != nil || user.GlobalRole != domain.GlobalRoleAdmin || user.AuthGeneration != session.Generation {
						writeUnauthorized(w, "authentication required")
						return
					}
					ctx = WithAuthMethod(domain.WithLocalRecoveryIdentity(ctx, identity), MethodLocalRecovery)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				if cfg.DisableOIDCSessions {
					writeUnauthorized(w, "authentication required")
					return
				}

				user, resolveErr := resolver.GetUser(r.Context(), session.UserID)
				if resolveErr != nil {
					writeIdentityError(w, resolveErr, "unable to resolve session user")
					return
				}

				ctx, identityErr := WithValidatedHuman(r.Context(), user, session.UserID)
				if identityErr != nil || session.Generation <= 0 || user.AuthGeneration != session.Generation {
					writeUnauthorized(w, "unable to resolve session user")
					return
				}
				ctx = WithAuthMethod(ctx, MethodOIDC)
				ctx = withOIDCSessionPrincipal(ctx, user, session.Generation)
				ctx = context.WithValue(ctx, humanRecheckContextKey{}, humanRecheck{resolver: resolver, session: session, nativeOIDC: true})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			email := strings.TrimSpace(r.Header.Get("X-Coyote-User-Email"))
			if email == "" {
				writeUnauthorized(w, "missing user email header")
				return
			}
			var displayName *string
			if name := strings.TrimSpace(r.Header.Get("X-Coyote-User-Name")); name != "" {
				displayName = &name
			}

			user, err := resolver.ResolveHeaderUser(r.Context(), email, displayName)
			if err != nil {
				writeIdentityError(w, err, "unable to resolve user")
				return
			}

			ctx, identityErr := WithValidatedHuman(r.Context(), user, user.ID)
			if identityErr != nil {
				writeUnauthorized(w, "unable to resolve user")
				return
			}
			ctx = WithAuthMethod(ctx, MethodHeader)
			ctx = context.WithValue(ctx, humanRecheckContextKey{}, humanRecheck{resolver: resolver, session: Session{UserID: user.ID, Generation: user.AuthGeneration}})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func WithUser(ctx context.Context, user domain.User) context.Context {
	return context.WithValue(ctx, contextKey{}, user)
}

func withOIDCSessionPrincipal(ctx context.Context, user domain.User, generation int64) context.Context {
	return context.WithValue(ctx, principalContextKey{}, authorization.NewOIDCSessionPrincipal(user.PrincipalID, user.GlobalRole, generation))
}

func WithValidatedHuman(ctx context.Context, user domain.User, expectedID string) (context.Context, error) {
	if err := service.ValidateHumanIdentity(user, expectedID); err != nil {
		return nil, err
	}
	principal := authorization.NewHumanPrincipal(user.PrincipalID, user.GlobalRole)
	return context.WithValue(WithUser(ctx, user), principalContextKey{}, principal), nil
}

func CurrentUser(ctx context.Context) (domain.User, bool) {
	user, ok := ctx.Value(contextKey{}).(domain.User)
	return user, ok
}

func WithAuthMethod(ctx context.Context, method Method) context.Context {
	return context.WithValue(ctx, authMethodContextKey{}, method)
}

func CurrentAuthMethod(ctx context.Context) (Method, bool) {
	method, ok := ctx.Value(authMethodContextKey{}).(Method)
	return method, ok
}

type AuthenticatedAPIToken struct {
	ID     string
	Scopes []domain.APITokenScope
}

type CredentialKind string

const (
	CredentialHumanPAT CredentialKind = "human_pat"
	CredentialMachine  CredentialKind = "machine"
)

type Credential struct {
	Kind   CredentialKind
	ID     string
	Scopes []domain.APITokenScope
}

func CurrentCredential(ctx context.Context) (Credential, bool) {
	credential, ok := ctx.Value(credentialContextKey{}).(Credential)
	credential.Scopes = domain.CloneAPITokenScopes(credential.Scopes)
	return credential, ok
}

func IsMachine(ctx context.Context) bool {
	credential, ok := ctx.Value(credentialContextKey{}).(Credential)
	return ok && credential.Kind == CredentialMachine
}

func WithMachineCredential(ctx context.Context, authenticated domain.ServiceAccountCredential, recordUse func(context.Context, domain.ServiceAccountCredential)) context.Context {
	principal := authorization.Principal{ID: authenticated.ServiceAccountID, Kind: authorization.PrincipalKindServiceAccount, GlobalRole: domain.GlobalRoleUser}
	ctx = context.WithValue(ctx, principalContextKey{}, principal)
	ctx = WithAuthMethod(ctx, MethodMachineCredential)
	ctx = context.WithValue(ctx, credentialContextKey{}, Credential{Kind: CredentialMachine, ID: authenticated.ID, Scopes: domain.CloneAPITokenScopes(authenticated.Scopes)})
	return context.WithValue(ctx, machineUseContextKey{}, func(ctx context.Context) { recordUse(ctx, authenticated) })
}

func RecordMachineCredentialUse(ctx context.Context) {
	if record, ok := ctx.Value(machineUseContextKey{}).(func(context.Context)); ok {
		record(ctx)
	}
}

func WithAuthenticatedAPIToken(ctx context.Context, tokenID string, scopes []domain.APITokenScope) context.Context {
	return context.WithValue(ctx, credentialContextKey{}, Credential{Kind: CredentialHumanPAT, ID: tokenID, Scopes: domain.CloneAPITokenScopes(scopes)})
}

func CurrentAuthenticatedAPIToken(ctx context.Context) (AuthenticatedAPIToken, bool) {
	credential, ok := CurrentCredential(ctx)
	if !ok || credential.Kind != CredentialHumanPAT {
		return AuthenticatedAPIToken{}, false
	}
	return AuthenticatedAPIToken{ID: credential.ID, Scopes: credential.Scopes}, true
}

func MachineBearer(r *http.Request) (string, bool) {
	headers := r.Header.Values("Authorization")
	for _, header := range headers {
		fields := strings.Fields(strings.ReplaceAll(strings.ToLower(header), ",", " "))
		for _, field := range fields {
			if strings.HasPrefix(field, "bearer"+domain.ServiceAccountCredentialPrefix) {
				return "", true
			}
			if !strings.HasPrefix(strings.TrimLeft(field, `"'`), domain.ServiceAccountCredentialPrefix) {
				continue
			}
			if len(headers) != 1 || strings.Contains(header, ",") || len(fields) != 2 || fields[0] != "bearer" ||
				!strings.HasPrefix(fields[1], domain.ServiceAccountCredentialPrefix) {
				return "", true
			}
			token, _ := bearerToken(r)
			return token, true
		}
	}
	return "", false
}

func RejectMachineBearer(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	writeUnauthorized(w, "invalid service account credential")
}

func WriteMachineAuthenticationError(w http.ResponseWriter, err error) {
	if errors.Is(err, service.ErrMachineCredentialInvalid) {
		RejectMachineBearer(w)
		return
	}
	writeAuthenticationUnavailable(w)
}

func PrincipalFromContext(ctx context.Context) (authorization.Principal, error) {
	principal, ok := ctx.Value(principalContextKey{}).(authorization.Principal)
	if !ok {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	if principal.Kind == authorization.PrincipalKindServiceAccount {
		credential, found := CurrentCredential(ctx)
		if !found || credential.Kind != CredentialMachine || credential.ID == "" || !domain.ValidServiceAccountCredentialScopes(credential.Scopes) {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		principal.MachineScopes = credential.Scopes
		return principal, nil
	}
	method, ok := CurrentAuthMethod(ctx)
	if !ok || method != MethodAPIToken {
		return principal, nil
	}
	token, ok := CurrentAuthenticatedAPIToken(ctx)
	if !ok || strings.TrimSpace(token.ID) == "" {
		return authorization.Principal{}, authorization.ErrAPITokenIdentityUnavailable
	}
	principal.APIToken = &authorization.APITokenIdentity{
		ID:     token.ID,
		Scopes: domain.CloneAPITokenScopes(token.Scopes),
	}
	return principal, nil
}

func bearerToken(r *http.Request) (string, bool) {
	headers := r.Header.Values("Authorization")
	for _, header := range headers {
		for value := range strings.SplitSeq(header, ",") {
			parts := strings.Fields(value)
			if len(parts) == 0 || !strings.EqualFold(parts[0], "Bearer") {
				continue
			}
			if len(headers) != 1 || value != header || len(parts) != 2 {
				return "", true
			}
			return parts[1], true
		}
	}
	return "", false
}

func BearerToken(request *http.Request) (string, bool) {
	return bearerToken(request)
}

func RecheckAPIToken(ctx context.Context, request *http.Request) (authorization.Principal, error) {
	previous, principalErr := PrincipalFromContext(request.Context())
	authenticator, configured := request.Context().Value(patRecheckContextKey{}).(APITokenAuthenticator)
	token, _ := bearerToken(request)
	if principalErr != nil || previous.APIToken == nil || !configured || token == "" {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	current, authErr := authenticator.AuthenticateAPIToken(ctx, token)
	if authErr != nil || current.Token.ID != previous.APIToken.ID || current.Token.UserID != previous.ID {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	trusted, identityErr := WithValidatedHuman(ctx, current.User, current.Token.UserID)
	if identityErr != nil {
		return authorization.Principal{}, identityErr
	}
	trusted = WithAuthMethod(trusted, MethodAPIToken)
	return PrincipalFromContext(WithAuthenticatedAPIToken(trusted, current.Token.ID, current.Token.Scopes))
}

func RecheckHumanSession(ctx context.Context, request *http.Request) (authorization.Principal, error) {
	snapshot, ok := request.Context().Value(humanRecheckContextKey{}).(humanRecheck)
	if !ok || snapshot.session.Generation <= 0 ||
		(snapshot.session.ExpiresAt != 0 && snapshot.session.ExpiresAt <= time.Now().Unix()) {
		return authorization.Principal{}, ErrSessionInvalid
	}
	if snapshot.nativeOIDC {
		resolve, _ := request.Context().Value(nativeLifecycleResolverKey{}).(func(context.Context) domain.NativeAuthLifecycle)
		if resolve != nil {
			current := resolve(ctx)
			if current.Policy.Mode != domain.InstallationLifecycleManaged || !snapshot.session.matchesLifecycle(domain.WithNativeAuthLifecycle(ctx, current)) {
				return authorization.Principal{}, ErrSessionInvalid
			}
		} else if snapshot.session.Lifecycle != nil {
			return authorization.Principal{}, ErrSessionInvalid
		}
	}
	user, err := snapshot.resolver.GetUser(ctx, snapshot.session.UserID)
	if err != nil {
		return authorization.Principal{}, err
	}
	if user.AuthGeneration != snapshot.session.Generation {
		return authorization.Principal{}, ErrSessionInvalid
	}
	verified, err := WithValidatedHuman(ctx, user, snapshot.session.UserID)
	if err != nil {
		return authorization.Principal{}, err
	}
	if snapshot.nativeOIDC {
		verified = withOIDCSessionPrincipal(verified, user, snapshot.session.Generation)
	}
	return PrincipalFromContext(verified)
}

func DisabledModeUser() domain.User {
	displayName := "Local development"
	return domain.User{
		ID:          "disabled-mode-user",
		Email:       "dev@local.coyote-ci",
		DisplayName: &displayName,
		GlobalRole:  domain.GlobalRoleAdmin,
	}
}

func IsGlobalAdmin(principal authorization.Principal) bool {
	return principal.IsGlobalAdmin()
}

func CanManageUsers(mode Mode, principal authorization.Principal) bool {
	if mode == ModeDisabled {
		return true
	}
	return principal.IsGlobalAdmin()
}

type ProjectRoleLookup = authorization.ProjectRoleLookup

func CanViewProjectMembers(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return CanReadProject(ctx, lookup, mode, principal, projectID)
}

func CanManageProjectMembers(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return CanUpdateProject(ctx, lookup, mode, principal, projectID)
}

func CanReadProject(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return canAccessProject(ctx, lookup, mode, principal, projectID, domain.ProjectMemberRoleViewer)
}

func CanUpdateProject(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return canAccessProject(ctx, lookup, mode, principal, projectID, domain.ProjectMemberRoleOwner)
}

func CanManageProjectJobs(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return canAccessProject(ctx, lookup, mode, principal, projectID, domain.ProjectMemberRoleMaintainer)
}

func CanTriggerBuild(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return CanManageProjectJobs(ctx, lookup, mode, principal, projectID)
}

func CanCancelBuild(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return CanManageProjectJobs(ctx, lookup, mode, principal, projectID)
}

func CanReadProjectResources(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return CanReadProject(ctx, lookup, mode, principal, projectID)
}

func CanDownloadArtifact(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string) (bool, error) {
	return CanReadProject(ctx, lookup, mode, principal, projectID)
}

func CanManageCredentials(mode Mode, principal authorization.Principal) bool {
	return CanManageUsers(mode, principal)
}

func canAccessProject(ctx context.Context, lookup ProjectRoleLookup, mode Mode, principal authorization.Principal, projectID string, minimum domain.ProjectMemberRole) (bool, error) {
	authorizer := authorization.NewAuthorizer(mode == ModeDisabled, lookup)
	return authorizer.CanAccessProject(ctx, principal, projectID, minimum)
}

func writeUnauthorized(w http.ResponseWriter, message string) {
	writeAuthenticationError(w, http.StatusUnauthorized, "unauthorized", message)
}

func writeIdentityError(w http.ResponseWriter, err error, message string) {
	if service.IsHumanIdentityRejection(err) {
		writeUnauthorized(w, message)
		return
	}
	writeAuthenticationUnavailable(w)
}

func writeAuthenticationUnavailable(w http.ResponseWriter) {
	writeAuthenticationError(w, http.StatusServiceUnavailable, "authentication_unavailable", "authentication service unavailable")
}

func writeAuthenticationError(w http.ResponseWriter, status int, code string, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(api.ErrorResponse{
		Error: api.ErrorBody{Code: code, Message: message},
	})
}

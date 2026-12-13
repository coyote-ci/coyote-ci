package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestMiddleware_HeaderModeMissingEmailReturnsUnauthorized(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	middleware := Middleware(MiddlewareConfig{Mode: ModeHeader}, userService)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, res.Code)
	}
}

func TestMiddleware_HeaderModeLoadsExistingUser(t *testing.T) {
	userRepo := memory.NewUserRepository()
	userService := service.NewUserService(userRepo)
	created, err := userService.CreateUser(context.Background(), service.CreateUserInput{Email: "dev@example.com"})
	if err != nil {
		t.Fatalf("create user failed: %v", err)
	}

	var got domain.User
	middleware := Middleware(MiddlewareConfig{Mode: ModeHeader}, userService)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		got, ok = CurrentUser(r.Context())
		if !ok {
			t.Fatalf("expected current user in context")
		}
		if principal := requireHumanPrincipal(t, r.Context(), created); principal.APIToken != nil {
			t.Fatal("trusted-header principal unexpectedly has token credentials")
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Coyote-User-Email", "DEV@example.com")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, res.Code)
	}
	if got.ID != created.ID {
		t.Fatalf("expected existing user %q, got %q", created.ID, got.ID)
	}
}

func TestMiddleware_HeaderModeRejectsUnknownUser(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	middleware := Middleware(MiddlewareConfig{Mode: ModeHeader}, userService)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Coyote-User-Email", "unknown@example.com")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)

	if res.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, res.Code)
	}
}

func TestMiddleware_DisabledModePreservesRequest(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	middleware := Middleware(MiddlewareConfig{Mode: ModeDisabled}, userService)
	called := false
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if _, ok := CurrentUser(r.Context()); ok {
			t.Fatalf("did not expect disabled mode to inject user")
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	handler.ServeHTTP(res, req)
	if !called || res.Code != http.StatusNoContent {
		t.Fatalf("expected request to pass through, called=%v status=%d", called, res.Code)
	}

	for _, test := range []struct {
		name    string
		headers []string
	}{
		{"malformed bearer", []string{"Bearer"}},
		{"unverified PAT", []string{"Bearer coyote_pat_test"}},
		{"duplicate headers", []string{"Basic fixture", "Bearer coyote_pat_test"}},
		{"joined headers", []string{"Basic fixture, Bearer coyote_pat_test"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			called = false
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, header := range test.headers {
				request.Header.Add("Authorization", header)
			}
			handler.ServeHTTP(response, request)
			if called || response.Code != http.StatusUnauthorized {
				t.Fatalf("expected bearer attempt to be rejected, called=%v status=%d", called, response.Code)
			}
		})
	}
}

func TestMiddleware_BearerTokenAuthenticatesAsOwner(t *testing.T) {
	ctx := context.Background()
	userRepo := memory.NewUserRepository()
	tokenRepo := memory.NewAPITokenRepository(userRepo)
	userService := service.NewUserService(userRepo)
	user, err := userService.CreateUser(ctx, service.CreateUserInput{Email: "dev@example.com"})
	if err != nil {
		t.Fatalf("create user failed: %v", err)
	}

	tokenService := service.NewAPITokenService(tokenRepo, userRepo)
	created, err := tokenService.CreateAPIToken(ctx, service.CreateAPITokenInput{UserID: user.ID, Name: "cli", Scopes: []string{"build:read"}})
	if err != nil {
		t.Fatalf("create token failed: %v", err)
	}

	var got domain.User
	var method Method
	var token AuthenticatedAPIToken
	middleware := Middleware(MiddlewareConfig{Mode: ModeOIDC, APITokens: tokenService}, userService)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		got, ok = CurrentUser(r.Context())
		if !ok {
			t.Fatalf("expected current user in context")
		}
		method, ok = CurrentAuthMethod(r.Context())
		if !ok {
			t.Fatalf("expected auth method in context")
		}
		token, ok = CurrentAuthenticatedAPIToken(r.Context())
		if !ok {
			t.Fatalf("expected authenticated token in context")
		}
		principal := requireHumanPrincipal(t, r.Context(), user)
		if principal.APIToken == nil || principal.APIToken.ID != created.Token.ID || len(principal.APIToken.Scopes) != 1 || principal.APIToken.Scopes[0] != domain.APITokenScopeBuildRead {
			t.Fatalf("expected resolved token identity with build:read, got %+v", principal.APIToken)
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+created.PlaintextToken)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d body=%s", http.StatusOK, res.Code, res.Body.String())
	}
	if got.ID != user.ID {
		t.Fatalf("expected token owner %q, got %q", user.ID, got.ID)
	}
	if method != MethodAPIToken {
		t.Fatalf("expected api_token auth method, got %q", method)
	}
	if token.ID != created.Token.ID {
		t.Fatalf("expected token id %q, got %q", created.Token.ID, token.ID)
	}
	if len(token.Scopes) != 1 || token.Scopes[0] != domain.APITokenScopeBuildRead {
		t.Fatalf("expected exactly build:read, got %v", token.Scopes)
	}
}

func requireHumanPrincipal(t *testing.T, ctx context.Context, user domain.User) authorization.Principal {
	t.Helper()
	principal, err := PrincipalFromContext(ctx)
	if err != nil {
		t.Fatalf("principal from context failed: %v", err)
	}
	if principal.Kind != authorization.PrincipalKindHuman || principal.ID != user.ID || principal.GlobalRole != user.GlobalRole {
		t.Fatalf("expected human principal for %q with role %q, got %+v", user.ID, user.GlobalRole, principal)
	}
	return principal
}

func TestPrincipalFromContextPreservesAPITokenIdentity(t *testing.T) {
	user := domain.User{ID: "user-1", GlobalRole: domain.GlobalRoleAdmin}
	ctx := withTestHuman(t, context.Background(), user)
	ctx = WithAuthMethod(ctx, MethodAPIToken)
	ctx = WithAuthenticatedAPIToken(ctx, "token-1", []domain.APITokenScope{domain.APITokenScopeBuildRead})

	principal := requireHumanPrincipal(t, ctx, user)
	if principal.APIToken == nil || principal.APIToken.ID != "token-1" {
		t.Fatalf("expected token identity, got %+v", principal.APIToken)
	}
	if !domain.HasAPITokenScope(principal.APIToken.Scopes, domain.APITokenScopeBuildRead) {
		t.Fatalf("expected copied token scope, got %v", principal.APIToken.Scopes)
	}
	principal.APIToken.Scopes[0] = domain.APITokenScopeBuildRun
	if next := requireHumanPrincipal(t, ctx, user); !domain.HasAPITokenScope(next.APIToken.Scopes, domain.APITokenScopeBuildRead) {
		t.Fatalf("changing principal scopes must not affect request authentication: %v", next.APIToken.Scopes)
	}
}

func withTestHuman(t *testing.T, ctx context.Context, user domain.User) context.Context {
	t.Helper()
	user.PrincipalID = user.ID
	user.PrincipalKind = domain.PrincipalKindHuman
	user.PrincipalStatus = domain.PrincipalStatusActive
	authenticated, err := WithValidatedHuman(ctx, user, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	return authenticated
}

func TestPrincipalFromContextRejectsIncompleteAuthentication(t *testing.T) {
	ctx := context.Background()
	tokenCtx := WithAuthMethod(withTestHuman(t, ctx, domain.User{ID: "user-1", GlobalRole: domain.GlobalRoleUser}), MethodAPIToken)
	for _, test := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{name: "missing user", ctx: ctx, want: authorization.ErrUnauthenticated},
		{name: "bare admin profile", ctx: WithUser(ctx, domain.User{ID: "admin-1", GlobalRole: domain.GlobalRoleAdmin}), want: authorization.ErrUnauthenticated},
		{name: "missing user ID", ctx: WithUser(ctx, domain.User{GlobalRole: domain.GlobalRoleAdmin}), want: authorization.ErrUnauthenticated},
		{name: "missing token context", ctx: tokenCtx, want: authorization.ErrAPITokenIdentityUnavailable},
		{name: "missing token ID", ctx: WithAuthenticatedAPIToken(tokenCtx, " ", []domain.APITokenScope{domain.APITokenScopeBuildRead}), want: authorization.ErrAPITokenIdentityUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, principalErr := PrincipalFromContext(test.ctx); !errors.Is(principalErr, test.want) {
				t.Fatalf("expected %v, got %v", test.want, principalErr)
			}
		})
	}
}

func TestMiddleware_InvalidBearerTokenReturnsUnauthorized(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	userRepo := memory.NewUserRepository()
	tokenService := service.NewAPITokenService(memory.NewAPITokenRepository(userRepo), userRepo)
	middleware := Middleware(MiddlewareConfig{Mode: ModeHeader, APITokens: tokenService}, userService)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, authorization := range []string{"Bearer coyote_pat_missing", "Bearer", "Bearer coyote_sa_unsupported"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", authorization)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("expected status %d for %q, got %d", http.StatusUnauthorized, authorization, res.Code)
		}
	}
}

func TestMiddleware_BearerTokenWithoutAuthenticatorReturnsUnauthorized(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	middleware := Middleware(MiddlewareConfig{Mode: ModeHeader}, userService)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer coyote_pat_missing")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, res.Code)
	}
}

func TestMiddleware_OIDCModeRequiresSession(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	sessions, err := NewCookieSessionManager(CookieSessionConfig{Secret: "test-session-secret"})
	if err != nil {
		t.Fatalf("create session manager failed: %v", err)
	}
	middleware := Middleware(MiddlewareConfig{Mode: ModeOIDC, Sessions: sessions}, userService)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, res.Code)
	}
}

func TestMiddleware_OIDCModeLoadsSessionUser(t *testing.T) {
	userRepo := memory.NewUserRepository()
	userService := service.NewUserService(userRepo)
	created, err := userService.CreateUser(context.Background(), service.CreateUserInput{Email: "dev@example.com"})
	if err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	sessions, err := NewCookieSessionManager(CookieSessionConfig{Secret: "test-session-secret"})
	if err != nil {
		t.Fatalf("create session manager failed: %v", err)
	}
	loginRes := httptest.NewRecorder()
	if err := sessions.CreateSession(loginRes, created.ID, created.AuthGeneration); err != nil {
		t.Fatalf("create session failed: %v", err)
	}

	var got domain.User
	middleware := Middleware(MiddlewareConfig{Mode: ModeOIDC, Sessions: sessions}, userService)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		got, ok = CurrentUser(r.Context())
		if !ok {
			t.Fatalf("expected current user in context")
		}
		if principal := requireHumanPrincipal(t, r.Context(), created); principal.APIToken != nil {
			t.Fatal("session principal unexpectedly has token credentials")
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, cookie := range loginRes.Result().Cookies() {
		req.AddCookie(cookie)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, res.Code)
	}
	if got.ID != created.ID {
		t.Fatalf("expected session user %q, got %q", created.ID, got.ID)
	}
}

func TestMiddleware_RejectsIdentityAndAuthenticationFailures(t *testing.T) {
	const userID = "user-1"
	validUser := domain.User{
		ID: userID, Email: "dev@example.com", GlobalRole: domain.GlobalRoleUser,
		PrincipalID: userID, PrincipalKind: domain.PrincipalKindHuman, PrincipalStatus: domain.PrincipalStatusActive,
	}
	sessions, err := NewCookieSessionManager(CookieSessionConfig{Secret: "test-session-secret"})
	if err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRecorder()
	if sessionErr := sessions.CreateSession(login, userID, 1); sessionErr != nil {
		t.Fatal(sessionErr)
	}
	cookies := login.Result().Cookies()
	outage := errors.New("identity store unavailable")
	tests := []struct {
		name       string
		method     Method
		alterUser  func(*domain.User)
		lookupErr  error
		wantStatus int
	}{
		{name: "inactive principal", alterUser: func(user *domain.User) { user.PrincipalStatus = domain.PrincipalStatusInactive }, wantStatus: http.StatusUnauthorized},
		{name: "missing principal", alterUser: func(user *domain.User) { user.PrincipalID = "" }, wantStatus: http.StatusUnauthorized},
		{name: "profile and principal IDs differ", alterUser: func(user *domain.User) { user.PrincipalID = "another-user" }, wantStatus: http.StatusUnauthorized},
		{name: "unsupported principal kind", alterUser: func(user *domain.User) { user.PrincipalKind = "unsupported" }, wantStatus: http.StatusUnauthorized},
		{name: "dependency outage", lookupErr: outage, wantStatus: http.StatusServiceUnavailable},
		{name: "session and resolved user IDs differ", method: MethodOIDC, alterUser: func(user *domain.User) { user.ID, user.PrincipalID = "another-user", "another-user" }, wantStatus: http.StatusUnauthorized},
		{name: "session generation differs", method: MethodOIDC, alterUser: func(user *domain.User) { user.AuthGeneration = 2 }, wantStatus: http.StatusUnauthorized},
		{name: "token owner and resolved user IDs differ", method: MethodAPIToken, alterUser: func(user *domain.User) { user.ID, user.PrincipalID = "another-user", "another-user" }, wantStatus: http.StatusUnauthorized},
		{name: "resolver rejects malformed identity", method: MethodOIDC, lookupErr: repository.ErrInvalidHumanIdentity, wantStatus: http.StatusUnauthorized},
		{name: "resolver rejects inactive identity", method: MethodHeader, lookupErr: repository.ErrInactiveHumanIdentity, wantStatus: http.StatusUnauthorized},
		{name: "authenticator rejects token owner", method: MethodAPIToken, lookupErr: errors.Join(service.ErrAPITokenInvalid, service.ErrAPITokenOwnerInvalid), wantStatus: http.StatusUnauthorized},
	}
	for _, method := range []Method{MethodOIDC, MethodHeader, MethodAPIToken} {
		t.Run(string(method), func(t *testing.T) {
			for _, test := range tests {
				if test.method != "" && test.method != method {
					continue
				}
				t.Run(test.name, func(t *testing.T) {
					user := validUser
					if test.alterUser != nil {
						test.alterUser(&user)
					}
					req := httptest.NewRequest(http.MethodGet, "/", nil)
					cfg := MiddlewareConfig{Mode: ModeOIDC, Sessions: sessions}
					var resolver UserResolver = stubUserResolver{user: user, err: test.lookupErr}
					switch method {
					case MethodOIDC:
						for _, cookie := range cookies {
							req.AddCookie(cookie)
						}
					case MethodHeader:
						cfg.Mode = ModeHeader
						req.Header.Set("X-Coyote-User-Email", validUser.Email)
					case MethodAPIToken:
						resolver = nil
						cfg.APITokens = stubAPITokenAuthenticator{
							authenticated: service.AuthenticatedAPIToken{User: user, Token: domain.APIToken{ID: "token-1", UserID: userID}},
							err:           test.lookupErr,
						}
						req.Header.Set("Authorization", "Bearer coyote_pat_fixture")
					}
					res := httptest.NewRecorder()
					Middleware(cfg, resolver)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
						t.Fatal("downstream handler called after authentication failure")
					})).ServeHTTP(res, req)
					if res.Code != test.wantStatus {
						t.Fatalf("expected status %d, got %d: %s", test.wantStatus, res.Code, res.Body.String())
					}
				})
			}
		})
	}
}

func TestMachineBearerReservedHeaders(t *testing.T) {
	const machine = "coyote_sa_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const pat = "Bearer coyote_pat_regular"
	for _, test := range []struct {
		name     string
		headers  []string
		token    string
		reserved bool
	}{
		{"absent", nil, "", false},
		{"normal PAT", []string{pat}, "", false},
		{"unrelated substring", []string{"Basic unrelated_" + machine}, "", false},
		{"valid", []string{"bEaReR\t" + machine}, machine, true},
		{"malformed token forwarded for validation", []string{"Bearer coyote_sa_"}, "coyote_sa_", true},
		{"extra field", []string{"Bearer " + machine + " extra"}, "", true},
		{"missing space", []string{"Bearer" + machine}, "", true},
		{"bare namespace", []string{machine}, "", true},
		{"quoted", []string{`Bearer "` + machine + `"`}, "", true},
		{"wrong scheme", []string{"Basic " + machine}, "", true},
		{"ambiguous comma", []string{pat + ", Bearer " + machine}, "", true},
		{"duplicate", []string{"Bearer " + machine, "Bearer " + machine}, "", true},
		{"human first", []string{pat, "Bearer " + machine}, "", true},
		{"machine first", []string{"Bearer " + machine, pat}, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, value := range test.headers {
				req.Header.Add("Authorization", value)
			}
			if token, reserved := MachineBearer(req); token != test.token || reserved != test.reserved {
				t.Fatalf("unexpected reserved header classification: token present=%t reserved=%t", token != "", reserved)
			}
		})
	}
}

type stubUserResolver struct {
	user domain.User
	err  error
}

func TestHumanStreamRecheckUsesOriginalAuthentication(t *testing.T) {
	for _, mode := range []Mode{ModeOIDC, ModeHeader} {
		t.Run(string(mode), func(t *testing.T) {
			const userID = "human"
			resolver := &stubUserResolver{user: domain.User{ID: userID, Email: "human@example.test", PrincipalID: userID,
				PrincipalKind: domain.PrincipalKindHuman, PrincipalStatus: domain.PrincipalStatusActive, GlobalRole: domain.GlobalRoleUser, AuthGeneration: 1}}
			sessions, err := NewCookieSessionManager(CookieSessionConfig{Secret: "test-secret"})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			if mode == ModeOIDC {
				response := httptest.NewRecorder()
				if createErr := sessions.CreateSession(response, userID, 1); createErr != nil {
					t.Fatal(createErr)
				}
				request.AddCookie(response.Result().Cookies()[0])
			} else {
				request.Header.Set("X-Coyote-User-Email", resolver.user.Email)
			}
			var authenticated *http.Request
			Middleware(MiddlewareConfig{Mode: mode, Sessions: sessions}, resolver)(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				authenticated = req
			})).ServeHTTP(httptest.NewRecorder(), request)
			if authenticated == nil {
				t.Fatal("failed to establish authenticated request")
			}
			if _, checkErr := RecheckHumanSession(t.Context(), authenticated); checkErr != nil {
				t.Fatal(checkErr)
			}
			if mode == ModeOIDC {
				expired := humanRecheck{resolver: resolver, session: Session{UserID: userID, Generation: 1, ExpiresAt: time.Now().Add(-time.Minute).Unix()}}
				expiredRequest := authenticated.WithContext(context.WithValue(authenticated.Context(), humanRecheckContextKey{}, expired))
				if _, checkErr := RecheckHumanSession(t.Context(), expiredRequest); !errors.Is(checkErr, ErrSessionInvalid) {
					t.Fatalf("expired session accepted: %v", checkErr)
				}
			}
			outage := errors.New("identity store unavailable")
			resolver.err = outage
			if _, checkErr := RecheckHumanSession(t.Context(), authenticated); !errors.Is(checkErr, outage) {
				t.Fatalf("identity outage ignored: %v", checkErr)
			}
			resolver.err = nil
			resolver.user.PrincipalStatus = domain.PrincipalStatusInactive
			if _, checkErr := RecheckHumanSession(t.Context(), authenticated); !errors.Is(checkErr, repository.ErrInactiveHumanIdentity) {
				t.Fatalf("inactive snapshot accepted: %v", checkErr)
			}
			resolver.user.PrincipalStatus = domain.PrincipalStatusActive
			resolver.user.AuthGeneration++
			if _, checkErr := RecheckHumanSession(t.Context(), authenticated); !errors.Is(checkErr, ErrSessionInvalid) {
				t.Fatalf("prior generation accepted: %v", checkErr)
			}
		})
	}
}

func (resolver stubUserResolver) GetUser(context.Context, string) (domain.User, error) {
	return resolver.user, resolver.err
}

func (resolver stubUserResolver) ResolveHeaderUser(context.Context, string, *string) (domain.User, error) {
	return resolver.user, resolver.err
}

type stubAPITokenAuthenticator struct {
	authenticated service.AuthenticatedAPIToken
	err           error
}

func (authenticator stubAPITokenAuthenticator) AuthenticateAPIToken(context.Context, string) (service.AuthenticatedAPIToken, error) {
	return authenticator.authenticated, authenticator.err
}

func TestCanViewProjectMembers(t *testing.T) {
	lookup := stubProjectRoleLookup{
		membership: domain.ProjectMembership{
			ProjectID:   "project-1",
			PrincipalID: "user-1",
			Role:        domain.ProjectMemberRoleViewer,
		},
	}
	viewer := domain.User{ID: "user-1", GlobalRole: domain.GlobalRoleUser}
	admin := domain.User{ID: "admin-1", GlobalRole: domain.GlobalRoleAdmin}

	allowed, err := CanViewProjectMembers(context.Background(), lookup, ModeDisabled, authorization.Principal{}, "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected disabled mode to allow access, allowed=%v err=%v", allowed, err)
	}

	allowed, err = CanViewProjectMembers(context.Background(), lookup, ModeHeader, authorization.NewHumanPrincipal(admin.ID, admin.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected admin to allow access, allowed=%v err=%v", allowed, err)
	}

	allowed, err = CanViewProjectMembers(context.Background(), lookup, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected viewer membership to allow access, allowed=%v err=%v", allowed, err)
	}

	allowed, err = CanViewProjectMembers(context.Background(), stubProjectRoleLookup{err: repository.ErrProjectMembershipNotFound}, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if err != nil || allowed {
		t.Fatalf("expected missing membership to deny without error, allowed=%v err=%v", allowed, err)
	}

	expectedErr := errors.New("lookup failed")
	allowed, err = CanViewProjectMembers(context.Background(), stubProjectRoleLookup{err: expectedErr}, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if !errors.Is(err, expectedErr) || allowed {
		t.Fatalf("expected lookup error to bubble, allowed=%v err=%v", allowed, err)
	}
}

func TestProjectRoleCapabilities(t *testing.T) {
	maintainerLookup := stubProjectRoleLookup{membership: domain.ProjectMembership{ProjectID: "project-1", PrincipalID: "user-1", Role: domain.ProjectMemberRoleMaintainer}}
	viewerLookup := stubProjectRoleLookup{membership: domain.ProjectMembership{ProjectID: "project-1", PrincipalID: "user-1", Role: domain.ProjectMemberRoleViewer}}
	user := domain.User{ID: "user-1", GlobalRole: domain.GlobalRoleUser}

	allowed, err := CanManageProjectJobs(context.Background(), maintainerLookup, ModeHeader, authorization.NewHumanPrincipal(user.ID, user.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected maintainer to manage jobs, allowed=%v err=%v", allowed, err)
	}

	allowed, err = CanManageProjectJobs(context.Background(), viewerLookup, ModeHeader, authorization.NewHumanPrincipal(user.ID, user.GlobalRole), "project-1")
	if err != nil || allowed {
		t.Fatalf("expected viewer to be denied job management, allowed=%v err=%v", allowed, err)
	}

	allowed, err = CanDownloadArtifact(context.Background(), viewerLookup, ModeHeader, authorization.NewHumanPrincipal(user.ID, user.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected viewer to download artifacts, allowed=%v err=%v", allowed, err)
	}
}

func TestParseModeAndBootstrapAdminEmails(t *testing.T) {
	if ParseMode(" OIDC ") != ModeOIDC {
		t.Fatalf("expected oidc mode")
	}
	if ParseMode("header") != ModeHeader {
		t.Fatalf("expected header mode")
	}
	if ParseMode("unknown") != ModeDisabled {
		t.Fatalf("expected unknown mode to disable auth")
	}

	emails := ParseBootstrapAdminEmails(" admin@example.com, ,OWNER@example.com ")
	if _, ok := emails["admin@example.com"]; !ok {
		t.Fatalf("expected normalized admin email in bootstrap set")
	}
	if _, ok := emails["owner@example.com"]; !ok {
		t.Fatalf("expected normalized owner email in bootstrap set")
	}
}

func TestCurrentUserHelpersAndPermissionChecks(t *testing.T) {
	admin := domain.User{ID: "admin-1", GlobalRole: domain.GlobalRoleAdmin}
	viewer := domain.User{ID: "user-1", GlobalRole: domain.GlobalRoleUser}
	lookup := stubProjectRoleLookup{membership: domain.ProjectMembership{ProjectID: "project-1", PrincipalID: "user-1", Role: domain.ProjectMemberRoleViewer}}
	maintainerLookup := stubProjectRoleLookup{membership: domain.ProjectMembership{ProjectID: "project-1", PrincipalID: "user-1", Role: domain.ProjectMemberRoleMaintainer}}
	ownerLookup := stubProjectRoleLookup{membership: domain.ProjectMembership{ProjectID: "project-1", PrincipalID: "user-1", Role: domain.ProjectMemberRoleOwner}}

	ctx := WithUser(context.Background(), viewer)
	current, ok := CurrentUser(ctx)
	if !ok || current.ID != viewer.ID {
		t.Fatalf("expected current user %q, got %+v ok=%v", viewer.ID, current, ok)
	}
	disabled := DisabledModeUser()
	if disabled.GlobalRole != domain.GlobalRoleAdmin {
		t.Fatalf("expected disabled mode user to be admin, got %q", disabled.GlobalRole)
	}
	if !IsGlobalAdmin(authorization.NewHumanPrincipal(admin.ID, admin.GlobalRole)) || IsGlobalAdmin(authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole)) {
		t.Fatalf("unexpected global admin detection")
	}
	if !CanManageUsers(ModeDisabled, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole)) || CanManageUsers(ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole)) {
		t.Fatalf("unexpected user management permissions")
	}
	if !CanManageCredentials(ModeHeader, authorization.NewHumanPrincipal(admin.ID, admin.GlobalRole)) || CanManageCredentials(ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole)) {
		t.Fatalf("unexpected credential permissions")
	}

	allowed, err := CanReadProject(context.Background(), lookup, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected viewer read access, allowed=%v err=%v", allowed, err)
	}
	allowed, err = CanUpdateProject(context.Background(), lookup, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if err != nil || allowed {
		t.Fatalf("expected viewer update denied, allowed=%v err=%v", allowed, err)
	}
	allowed, err = CanTriggerBuild(context.Background(), maintainerLookup, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected maintainer trigger access, allowed=%v err=%v", allowed, err)
	}
	allowed, err = CanCancelBuild(context.Background(), maintainerLookup, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected maintainer cancel access, allowed=%v err=%v", allowed, err)
	}
	allowed, err = CanReadProjectResources(context.Background(), lookup, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected viewer resource access, allowed=%v err=%v", allowed, err)
	}
	allowed, err = CanManageProjectMembers(context.Background(), ownerLookup, ModeHeader, authorization.NewHumanPrincipal(viewer.ID, viewer.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected owner membership management access, allowed=%v err=%v", allowed, err)
	}
	allowed, err = CanManageProjectMembers(context.Background(), ownerLookup, ModeHeader, authorization.NewHumanPrincipal(admin.ID, admin.GlobalRole), "project-1")
	if err != nil || !allowed {
		t.Fatalf("expected global admin membership management access, allowed=%v err=%v", allowed, err)
	}
}

type stubProjectRoleLookup struct {
	membership domain.ProjectMembership
	err        error
}

func (s stubProjectRoleLookup) GetProjectMembership(_ context.Context, _ string, _ string) (domain.ProjectMembership, error) {
	if s.err != nil {
		return domain.ProjectMembership{}, s.err
	}
	return s.membership, nil
}

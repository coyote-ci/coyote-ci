package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

type fakeOIDCAuthenticator struct {
	email            string
	displayName      *string
	denyFirstBinding bool
	err              error
	lastState        string
	beginErr         error
}

func (f *fakeOIDCAuthenticator) Begin(context.Context, string) (auth.OIDCLoginStart, error) {
	f.lastState = strings.Repeat("A", 43)
	return auth.OIDCLoginStart{URL: "/provider/auth?state=" + f.lastState, State: f.lastState, BrowserBinding: strings.Repeat("Y", 43)}, f.beginErr
}

func (f *fakeOIDCAuthenticator) SecureCookies() bool { return true }

func (f *fakeOIDCAuthenticator) CompleteWithRevision(_ context.Context, path, binding string, response url.Values) (auth.ExternalIdentityEvidence, [32]byte, error) {
	if path != "/auth/callback/google" || binding != strings.Repeat("Y", 43) || response.Get("state") != f.lastState || response.Get("code") != "code" {
		return auth.ExternalIdentityEvidence{}, [32]byte{}, auth.ErrOIDCInvalidCallback
	}
	if f.err != nil {
		return auth.ExternalIdentityEvidence{}, [32]byte{}, f.err
	}
	return auth.ExternalIdentityEvidence{Issuer: "https://accounts.google.com", Subject: "subject", Email: f.email, DisplayName: f.displayName,
		Admission: domain.OIDCAdmission{OIDCAuthority: callbackAuthority, TenantVerified: !f.denyFirstBinding, EmailVerified: true}}, [32]byte{1}, nil
}

var callbackAuthority = domain.OIDCAuthority{RegistrationID: "google", Tenant: "example.com"}

func callbackUsers(repo repository.UserRepository) *service.UserService {
	users := service.NewUserService(repo)
	users.WithCatalogOIDCAdmission(nil, nil, func(ctx context.Context, evidence domain.AuthProviderAdmission, now time.Time) (domain.User, error) {
		if evidence.Revision != ([32]byte{1}) {
			return domain.User{}, domain.ErrApplicationConfigurationConflict
		}
		return repo.ResolveOIDC(ctx, evidence.Issuer, evidence.Subject, evidence.Email, evidence.DisplayName, now, evidence.OIDC)
	})
	return users
}

func callbackUserRepository(t *testing.T) (*memory.UserRepository, domain.OIDCApproval) {
	t.Helper()
	repo := memory.NewUserRepository()
	if pinErr := repo.PinOIDCRegistration(t.Context(), domain.OIDCRegistrationPin{OIDCAuthority: callbackAuthority,
		Issuer: "https://accounts.google.com", HostedDomain: "example.com"}); pinErr != nil {
		t.Fatal(pinErr)
	}
	return repo, domain.OIDCApproval{OIDCAuthority: callbackAuthority, Method: domain.OIDCVerifiedEmail}
}

func TestAuthHandler_CallbackTenantAdmissionAndEstablishedBinding(t *testing.T) {
	repo, approval := callbackUserRepository(t)
	users := callbackUsers(repo)
	const email = "admin@example.com"
	admin, err := users.CreateUser(t.Context(), service.CreateUserInput{Email: email, GlobalRole: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if approveErr := repo.SetOIDCApproval(t.Context(), admin.ID, &approval, domain.AuditActor{}, time.Now()); approveErr != nil {
		t.Fatal(approveErr)
	}
	provider := &fakeOIDCAuthenticator{email: email, denyFirstBinding: true}
	sessions := newTestSessionManager(t)
	handler := NewDurableAuthHandler(provider, sessions, users, AuthHandlerConfig{})
	callback := func() *httptest.ResponseRecorder {
		login := httptest.NewRecorder()
		handler.Login(login, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
		request := httptest.NewRequest(http.MethodGet, "/auth/callback/google?state="+provider.lastState+"&code=code", nil)
		for _, cookie := range login.Result().Cookies() {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.Callback(response, request)
		return response
	}
	if response := callback(); response.Code != http.StatusForbidden {
		t.Fatalf("out-of-tenant first bind returned %d", response.Code)
	}
	provider.denyFirstBinding = false
	if response := callback(); response.Code != http.StatusFound {
		t.Fatalf("eligible first bind returned %d", response.Code)
	}
	provider.denyFirstBinding = true
	provider.email = ""
	if response := callback(); response.Code != http.StatusFound {
		t.Fatalf("established ordinary admin returned %d", response.Code)
	}
}

func TestAuthHandler_CallbackCreatesSessionForPreauthorizedUser(t *testing.T) {
	for _, managed := range []bool{false, true} {
		name := "legacy"
		if managed {
			name = "managed"
		}
		t.Run(name, func(t *testing.T) { testCallbackCreatesSessionForPreauthorizedUser(t, managed) })
	}
}

func testCallbackCreatesSessionForPreauthorizedUser(t *testing.T, managed bool) {
	t.Helper()
	ctx := t.Context()
	lifecycle := service.NativeAuthLifecycle{Policy: domain.InstallationLifecyclePolicy{
		Mode: domain.InstallationLifecycleManaged, Epoch: 7, Intent: domain.InstallationIntentNormal,
	}, State: domain.InstallationInitialized}
	if managed {
		ctx = service.WithNativeAuthLifecycle(ctx, lifecycle)
	}
	repo, approval := callbackUserRepository(t)
	userService := callbackUsers(callbackSnapshotRepository{UserRepository: repo})
	sessions := newTestSessionManager(t)
	displayName := "Admin User"
	fakeOIDC := &fakeOIDCAuthenticator{email: "ADMIN@example.com", displayName: &displayName}
	created, createErr := userService.CreateUser(context.Background(), service.CreateUserInput{Email: "admin@example.com", GlobalRole: "admin"})
	if createErr != nil {
		t.Fatalf("preauthorize user failed: %v", createErr)
	}
	if approveErr := repo.SetOIDCApproval(t.Context(), created.ID, &approval, domain.AuditActor{}, time.Now()); approveErr != nil {
		t.Fatal(approveErr)
	}
	h := NewDurableAuthHandler(fakeOIDC, sessions, userService, AuthHandlerConfig{})

	loginRes := httptest.NewRecorder()
	h.Login(loginRes, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	if loginRes.Code != http.StatusFound {
		t.Fatalf("expected login redirect, got %d", loginRes.Code)
	}

	callbackReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "/auth/callback/google?state="+fakeOIDC.lastState+"&code=code", nil)
	for _, cookie := range loginRes.Result().Cookies() {
		callbackReq.AddCookie(cookie)
	}
	callbackRes := httptest.NewRecorder()
	h.Callback(callbackRes, callbackReq)
	if callbackRes.Code != http.StatusFound {
		t.Fatalf("expected callback redirect, got %d body=%s", callbackRes.Code, callbackRes.Body.String())
	}
	if location := callbackRes.Result().Header.Get("Location"); location != "/" {
		t.Fatalf("expected default post-login redirect to /, got %q", location)
	}

	users, err := userService.ListUsers(context.Background())
	if err != nil {
		t.Fatalf("list users failed: %v", err)
	}
	if len(users) != 1 {
		t.Fatalf("expected one preauthorized user, got %d", len(users))
	}
	if users[0].ID != created.ID || users[0].DisplayName == nil || *users[0].DisplayName != displayName {
		t.Fatalf("expected preauthorized user display name update, got %+v", users[0])
	}

	sessionReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	for _, cookie := range callbackRes.Result().Cookies() {
		sessionReq.AddCookie(cookie)
	}
	session, sessionErr := sessions.Session(sessionReq)
	userID := session.UserID
	if sessionErr != nil {
		t.Fatalf("expected session cookie, got %v", sessionErr)
	}
	if userID != created.ID || session.Generation != 7 {
		t.Fatalf("expected committed identity snapshot for %q, got %+v", created.ID, session)
	}
	if managed {
		lifecycle.Policy.Epoch++
		if _, staleErr := sessions.Session(sessionReq.WithContext(service.WithNativeAuthLifecycle(t.Context(), lifecycle))); staleErr == nil {
			t.Fatal("callback session accepted under a newer lifecycle")
		}
	}
}

type callbackSnapshotRepository struct{ repository.UserRepository }

func (repo callbackSnapshotRepository) ResolveOIDC(ctx context.Context, issuer, subject, email string, name *string, now time.Time, admission domain.OIDCAdmission) (domain.User, error) {
	user, err := repo.UserRepository.ResolveOIDC(ctx, issuer, subject, email, name, now, admission)
	user.AuthGeneration = 7
	return user, err
}

func (repo callbackSnapshotRepository) GetByID(ctx context.Context, id string) (domain.User, error) {
	user, err := repo.UserRepository.GetByID(ctx, id)
	user.AuthGeneration = 8
	return user, err
}

func TestAuthHandler_CallbackRejectsUnknownUserWithoutSession(t *testing.T) {
	userService := callbackUsers(memory.NewUserRepository())
	sessions := newTestSessionManager(t)
	fakeOIDC := &fakeOIDCAuthenticator{email: "unknown@example.com"}
	h := NewDurableAuthHandler(fakeOIDC, sessions, userService, AuthHandlerConfig{})

	loginRes := httptest.NewRecorder()
	h.Login(loginRes, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	callbackReq := httptest.NewRequest(http.MethodGet, "/auth/callback/google?state="+fakeOIDC.lastState+"&code=code", nil)
	for _, cookie := range loginRes.Result().Cookies() {
		callbackReq.AddCookie(cookie)
	}
	callbackRes := httptest.NewRecorder()
	h.Callback(callbackRes, callbackReq)

	if callbackRes.Code != http.StatusForbidden {
		t.Fatalf("expected status %d, got %d body=%s", http.StatusForbidden, callbackRes.Code, callbackRes.Body.String())
	}
	if !strings.Contains(callbackRes.Body.String(), "invite-only") {
		t.Fatalf("expected invite-only response, got %q", callbackRes.Body.String())
	}
	users, listErr := userService.ListUsers(context.Background())
	if listErr != nil {
		t.Fatalf("list users failed: %v", listErr)
	}
	if len(users) != 0 {
		t.Fatalf("expected no unknown-user provisioning, got %+v", users)
	}
	for _, cookie := range callbackRes.Result().Cookies() {
		if cookie.Name == "coyote_session" && cookie.MaxAge > 0 {
			t.Fatalf("unexpected session cookie for unknown user: %#v", cookie)
		}
	}
}

func TestAuthHandler_CallbackRedirectsConfiguredFrontend(t *testing.T) {
	repo, approval := callbackUserRepository(t)
	userService := callbackUsers(repo)
	user, createErr := userService.CreateUser(context.Background(), service.CreateUserInput{Email: "user@example.com"})
	if createErr != nil {
		t.Fatalf("preauthorize user failed: %v", createErr)
	}
	if approveErr := repo.SetOIDCApproval(t.Context(), user.ID, &approval, domain.AuditActor{}, time.Now()); approveErr != nil {
		t.Fatal(approveErr)
	}
	sessions := newTestSessionManager(t)
	fakeOIDC := &fakeOIDCAuthenticator{email: "user@example.com"}
	h := NewDurableAuthHandler(fakeOIDC, sessions, userService, AuthHandlerConfig{
		PostLoginRedirectURL: "http://localhost:3000/",
	})

	loginRes := httptest.NewRecorder()
	h.Login(loginRes, httptest.NewRequest(http.MethodGet, "/auth/login", nil))

	callbackReq := httptest.NewRequest(http.MethodGet, "/auth/callback/google?state="+fakeOIDC.lastState+"&code=code", nil)
	for _, cookie := range loginRes.Result().Cookies() {
		callbackReq.AddCookie(cookie)
	}
	callbackRes := httptest.NewRecorder()
	h.Callback(callbackRes, callbackReq)
	if callbackRes.Code != http.StatusFound {
		t.Fatalf("expected status %d, got %d", http.StatusFound, callbackRes.Code)
	}
	if location := callbackRes.Result().Header.Get("Location"); location != "http://localhost:3000/" {
		t.Fatalf("expected redirect to configured frontend, got %q", location)
	}
}

func TestAuthHandler_CallbackRejectsInvalidState(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	sessions := newTestSessionManager(t)
	fakeOIDC := &fakeOIDCAuthenticator{email: "user@example.com"}
	h := NewDurableAuthHandler(fakeOIDC, sessions, userService, AuthHandlerConfig{})

	loginRes := httptest.NewRecorder()
	h.Login(loginRes, httptest.NewRequest(http.MethodGet, "/auth/login", nil))

	callbackReq := httptest.NewRequest(http.MethodGet, "/auth/callback/google?state=wrong&code=code", nil)
	for _, cookie := range loginRes.Result().Cookies() {
		callbackReq.AddCookie(cookie)
	}
	callbackRes := httptest.NewRecorder()
	h.Callback(callbackRes, callbackReq)
	if callbackRes.Code != http.StatusBadRequest {
		t.Fatalf("expected invalid state status %d, got %d", http.StatusBadRequest, callbackRes.Code)
	}
}

func TestAuthHandler_LoginRejectsUnconfiguredAuth(t *testing.T) {
	h := NewDurableAuthHandler(nil, nil, service.NewUserService(memory.NewUserRepository()), AuthHandlerConfig{})
	response := httptest.NewRecorder()

	h.Login(response, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d", http.StatusInternalServerError, response.Code)
	}
}

func TestAuthHandler_LoginRejectsAttemptStartFailure(t *testing.T) {
	h := NewDurableAuthHandler(&fakeOIDCAuthenticator{beginErr: errors.New("persist failed")}, nil, service.NewUserService(memory.NewUserRepository()), AuthHandlerConfig{})
	response := httptest.NewRecorder()

	h.Login(response, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d", http.StatusInternalServerError, response.Code)
	}
}

func TestAuthHandler_CallbackRequiresStateAndCode(t *testing.T) {
	h := NewDurableAuthHandler(&fakeOIDCAuthenticator{}, newTestSessionManager(t), service.NewUserService(memory.NewUserRepository()), AuthHandlerConfig{})
	response := httptest.NewRecorder()

	h.Callback(response, httptest.NewRequest(http.MethodGet, "/auth/callback/google", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, response.Code)
	}
}

func TestAuthHandler_CallbackRequiresCatalogAdmission(t *testing.T) {
	repo, approval := callbackUserRepository(t)
	users := service.NewUserService(repo)
	const email = "invited@example.com"
	user, err := users.CreateUser(t.Context(), service.CreateUserInput{Email: email, GlobalRole: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if approveErr := repo.SetOIDCApproval(t.Context(), user.ID, &approval, domain.AuditActor{}, time.Now()); approveErr != nil {
		t.Fatal(approveErr)
	}
	provider := &fakeOIDCAuthenticator{email: email}
	handler := NewDurableAuthHandler(provider, newTestSessionManager(t), users, AuthHandlerConfig{})
	login := httptest.NewRecorder()
	handler.Login(login, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	callback := httptest.NewRequest(http.MethodGet, "/auth/callback/google?state="+provider.lastState+"&code=code", nil)
	for _, cookie := range login.Result().Cookies() {
		callback.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	handler.Callback(response, callback)
	if response.Code != http.StatusForbidden || len(response.Result().Cookies()) != 1 || response.Result().Cookies()[0].MaxAge != -1 {
		t.Fatalf("callback bypassed catalog admission: status=%d", response.Code)
	}
}

func TestAuthHandler_CallbackRejectsUnapprovedIdentityWithoutEmail(t *testing.T) {
	userService := callbackUsers(memory.NewUserRepository())
	sessions := newTestSessionManager(t)
	fakeOIDC := &fakeOIDCAuthenticator{}
	h := NewDurableAuthHandler(fakeOIDC, sessions, userService, AuthHandlerConfig{})

	loginRes := httptest.NewRecorder()
	h.Login(loginRes, httptest.NewRequest(http.MethodGet, "/auth/login", nil))

	callbackReq := httptest.NewRequest(http.MethodGet, "/auth/callback/google?state="+fakeOIDC.lastState+"&code=code", nil)
	for _, cookie := range loginRes.Result().Cookies() {
		callbackReq.AddCookie(cookie)
	}
	callbackRes := httptest.NewRecorder()
	h.Callback(callbackRes, callbackReq)
	if callbackRes.Code != http.StatusForbidden {
		t.Fatalf("expected invite-only status %d, got %d", http.StatusForbidden, callbackRes.Code)
	}
}

func TestAuthHandler_CallbackConcealsProviderError(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	sessions := newTestSessionManager(t)
	fakeOIDC := &fakeOIDCAuthenticator{err: errors.Join(auth.ErrOIDCLoginFailed, errors.New("private provider error"))}
	h := NewDurableAuthHandler(fakeOIDC, sessions, userService, AuthHandlerConfig{})

	loginRes := httptest.NewRecorder()
	h.Login(loginRes, httptest.NewRequest(http.MethodGet, "/auth/login", nil))

	callbackReq := httptest.NewRequest(http.MethodGet, "/auth/callback/google?state="+fakeOIDC.lastState+"&code=code", nil)
	for _, cookie := range loginRes.Result().Cookies() {
		callbackReq.AddCookie(cookie)
	}
	callbackRes := httptest.NewRecorder()
	h.Callback(callbackRes, callbackReq)
	if callbackRes.Code != http.StatusUnauthorized {
		t.Fatalf("expected provider failure status %d, got %d", http.StatusUnauthorized, callbackRes.Code)
	}
	if strings.Contains(callbackRes.Body.String(), "private provider error") {
		t.Fatalf("provider error was exposed: %q", callbackRes.Body.String())
	}
}

func TestAuthHandler_CallbackRejectsInvalidProviderProof(t *testing.T) {
	userService := service.NewUserService(memory.NewUserRepository())
	sessions := newTestSessionManager(t)
	fakeOIDC := &fakeOIDCAuthenticator{email: "user@example.com"}
	h := NewDurableAuthHandler(fakeOIDC, sessions, userService, AuthHandlerConfig{})

	loginRes := httptest.NewRecorder()
	h.Login(loginRes, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	fakeOIDC.err = auth.ErrOIDCLoginFailed

	callbackReq := httptest.NewRequest(http.MethodGet, "/auth/callback/google?state="+fakeOIDC.lastState+"&code=code", nil)
	for _, cookie := range loginRes.Result().Cookies() {
		callbackReq.AddCookie(cookie)
	}
	callbackRes := httptest.NewRecorder()
	h.Callback(callbackRes, callbackReq)
	if callbackRes.Code != http.StatusUnauthorized {
		t.Fatalf("expected status %d, got %d", http.StatusUnauthorized, callbackRes.Code)
	}
	if !strings.Contains(callbackRes.Body.String(), "oidc login failed") {
		t.Fatalf("expected oidc login failure, got %q", callbackRes.Body.String())
	}
}

func TestAuthHandler_LogoutClearsSession(t *testing.T) {
	sessions := newTestSessionManager(t)
	h := NewDurableAuthHandler(&fakeOIDCAuthenticator{}, sessions, service.NewUserService(memory.NewUserRepository()), AuthHandlerConfig{})

	res := httptest.NewRecorder()
	h.Logout(res, httptest.NewRequest(http.MethodPost, "/auth/logout", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("expected logout status %d, got %d", http.StatusOK, res.Code)
	}
	if len(res.Result().Cookies()) == 0 || res.Result().Cookies()[0].MaxAge != -1 {
		t.Fatalf("expected clearing session cookie, got %#v", res.Result().Cookies())
	}
}

func TestAuthHandler_LogoutRedirectsHTMLClients(t *testing.T) {
	sessions := newTestSessionManager(t)
	h := NewDurableAuthHandler(&fakeOIDCAuthenticator{}, sessions, service.NewUserService(memory.NewUserRepository()), AuthHandlerConfig{PostLogoutRedirectURL: "/signed-out"})
	request := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()

	h.Logout(response, request)
	if response.Code != http.StatusFound {
		t.Fatalf("expected status %d, got %d", http.StatusFound, response.Code)
	}
	if location := response.Result().Header.Get("Location"); location != "/signed-out" {
		t.Fatalf("expected redirect to /signed-out, got %q", location)
	}
}

func newTestSessionManager(t *testing.T) *auth.CookieSessionManager {
	t.Helper()
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "test-session-secret", Secure: false})
	if err != nil {
		t.Fatalf("create session manager failed: %v", err)
	}
	return sessions
}

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	coyotehttp "github.com/coyote-ci/coyote-ci/backend/internal/http"
	"github.com/coyote-ci/coyote-ci/backend/internal/http/handler"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/postgres"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	"github.com/google/uuid"
)

const testAuthRecoveryPassword = "a local recovery passphrase"

func TestInstallationServerAccessAndBackground(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	completion := service.NewInstallationCompletion(func(context.Context) (*time.Time, error) {
		completedAt := time.Now()
		return &completedAt, nil
	})
	routerCalls := 0
	router := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		routerCalls++
		w.WriteHeader(http.StatusNoContent)
	})
	mux := http.NewServeMux()
	mux.Handle("/", router)
	for _, path := range []string{"/readyz", "/api/readyz", "/debug/vars", "/swagger/"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	}
	managed := installationServerHandler(router, mux, completion)
	check := func(handler http.Handler, method, path, bearer string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != want {
			t.Errorf("%s %s: got %d, want %d", method, path, response.Code, want)
		}
	}
	check(managed, "GET", "/readyz", "", http.StatusOK)
	check(managed, "GET", "/api/healthz", "", http.StatusNoContent)
	check(managed, "GET", "/api/public/projects", "", http.StatusServiceUnavailable)
	check(managed, "GET", "/api/builds", "fixture-pat", http.StatusServiceUnavailable)
	check(managed, "POST", "/api/builds", "fixture-machine", http.StatusServiceUnavailable)
	check(managed, "POST", "/api/webhooks/github/apps/fixture", "", http.StatusServiceUnavailable)
	check(managed, "POST", "/api/internal/workspace-helper/publish", "fixture-capability", http.StatusServiceUnavailable)
	check(managed, "GET", "/debug/vars", "", http.StatusServiceUnavailable)
	check(managed, "GET", "/swagger/doc.json", "", http.StatusServiceUnavailable)
	if routerCalls != 1 {
		t.Fatalf("blocked requests reached router: %d calls", routerCalls)
	}
	check(installationServerHandler(router, mux, nil), "GET", "/debug/vars", "", http.StatusOK)
	check(installationServerHandler(router, mux, nil), "GET", "/debug/vars", "fixture-pat", http.StatusUnauthorized)
	started := make(chan int, 2)
	runInstallationBackground(ctx, completion, time.Millisecond,
		func(context.Context) { started <- 1 }, backgroundDrain("fixture", nil),
		backgroundDrain("fixture", func(context.Context) error {
			started <- 2
			return errors.New("fixture failure")
		}))
	if len(started) != 2 {
		t.Fatal("confirmed installation did not start each deferred loop once")
	}
	first, second := <-started, <-started
	if first == second {
		t.Fatal("a deferred loop started twice")
	}
	check(managed, "GET", "/api/builds", "fixture-pat", http.StatusNoContent)
	check(managed, "GET", "/debug/vars", "fixture-pat", http.StatusUnauthorized)
	blocked := service.NewInstallationCompletion(func(context.Context) (*time.Time, error) {
		cancel()
		return nil, nil
	})
	runInstallationBackground(ctx, blocked, time.Hour, func(context.Context) {
		t.Error("canceled wait started a background loop")
	})
	runInstallationBackground(ctx, nil, time.Hour, func(context.Context) {
		t.Error("canceled legacy context started a background loop")
	})
}

func TestInstallationServerNativeAuthDoesNotFallBack(t *testing.T) {
	completion := service.NewInstallationCompletion(nil)
	legacy := func(context.Context) service.NativeAuthLifecycle {
		return service.NativeAuthLifecycle{Policy: domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleLegacy}}
	}
	if resolver := installationNativeAuthResolver(nil, legacy); resolver != nil {
		t.Fatal("legacy composition installed a managed resolver")
	}
	for _, resolver := range []func(context.Context) service.NativeAuthLifecycle{nil, legacy} {
		state := installationNativeAuthResolver(completion, resolver)(t.Context())
		if state.State != domain.InstallationBlocked || state.Policy.Mode != domain.InstallationLifecycleManaged {
			t.Fatalf("managed composition did not fail closed: %+v", state)
		}
	}
	managed := service.NativeAuthLifecycle{Policy: domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 7,
		Intent: domain.InstallationIntentRecovery}, State: domain.InstallationRecovering}
	if state := installationNativeAuthResolver(completion, func(context.Context) service.NativeAuthLifecycle { return managed })(t.Context()); state != managed {
		t.Fatalf("installation access gate altered recovery authority: %+v", state)
	}
}

func TestInstallationManagedAuthRuntimePostgres(t *testing.T) {
	const origin = "https://ci.example"
	const login = "/auth/recovery/login"
	db, replica, _ := applicationTestDatabases(t)
	ctx := t.Context()
	hash, err := auth.HashRecoveryPassword([]byte(testAuthRecoveryPassword))
	if err != nil {
		t.Fatal(err)
	}
	descriptor := config.LocalAuthRecovery{AdministratorID: uuid.New(), Username: "recovery", PasswordHash: hash, Generation: 1}
	accepted := domain.LocalRecoveryDescriptorIdentity{AdministratorID: descriptor.AdministratorID, Generation: descriptor.Generation, Fingerprint: descriptor.Fingerprint()}
	if initErr := postgres.NewLocalAuthRecoveryRepository(db).Initialize(ctx, accepted, domain.AuditActor{
		Origin: domain.AuditOriginSystem, RequestID: uuid.NewString(),
	}); initErr != nil {
		t.Fatal(initErr)
	}
	users := service.NewUserService(postgres.NewUserRepository(replica))
	recovery := service.NewLocalAuthRecovery(postgres.NewLocalAuthRecoveryRepository(replica), descriptor, auth.VerifyRecoveryPassword)
	sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "managed runtime fixture", Secure: true})
	if err != nil {
		t.Fatal(err)
	}
	recoveryHandler, err := handler.NewLocalAuthRecoveryHandler(recovery, sessions, origin)
	if err != nil {
		t.Fatal(err)
	}
	normal := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 1, Intent: domain.InstallationIntentNormal}
	read := managedNativeAuthResolver(replica, normal, nil)
	var reads int
	router := coyotehttp.NewRouter(&handler.BuildHandler{}, &handler.ArtifactHandler{}, &handler.JobHandler{}, &handler.ProjectHandler{},
		&handler.VersionTagHandler{}, &handler.SourceCredentialHandler{}, &handler.EventHandler{}, "fixture",
		coyotehttp.WithUserHandler(handler.NewUserHandler(users, auth.ModeOIDC)),
		coyotehttp.WithLocalAuthRecoveryHandler(recoveryHandler),
		coyotehttp.WithAuthMiddleware(auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions, LocalRecovery: recovery}, users)),
		coyotehttp.WithManagedNativeAuth(func(ctx context.Context) service.NativeAuthLifecycle { reads++; return read(ctx) }))
	serve := func(req *http.Request, status int, body string) *httptest.ResponseRecorder {
		t.Helper()
		before := reads
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != status || reads != before+1 || !strings.Contains(response.Body.String(), body) {
			t.Fatalf("%s %s: status=%d reads=%d body=%s", req.Method, req.URL.Path, response.Code, reads-before, response.Body)
		}
		return response
	}
	get := func(path string) *http.Request { return httptest.NewRequest(http.MethodGet, origin+path, nil) }
	writeFixture := func(statement string) {
		t.Helper()
		if _, writeErr := db.ExecContext(ctx, statement); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	serve(get("/api/auth/config"), 200, `"login_url":null`)
	writeFixture(`INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent) VALUES (1, 'normal')`)
	if state := read(ctx).State; state != domain.InstallationCommissioned {
		t.Fatalf("commissioned state=%v", state)
	}
	writeFixture(`UPDATE installation_lifecycle SET completed_at = now()`)
	if state := read(ctx).State; state != domain.InstallationInitialized {
		t.Fatalf("initialized state=%v", state)
	}
	writeFixture(`UPDATE installation_lifecycle SET accepted_epoch = 2, accepted_intent = 'recovery'`)
	serve(get("/api/auth/config"), 503, "unavailable")
	recoveryPolicy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: 2, Intent: domain.InstallationIntentRecovery}
	read = managedNativeAuthResolver(replica, recoveryPolicy, nil)
	serve(get(login), 503, "unavailable")
	wrong := accepted
	wrong.Generation++
	read = managedNativeAuthResolver(replica, recoveryPolicy, &wrong)
	serve(get(login), 503, "unavailable")
	read = managedNativeAuthResolver(replica, recoveryPolicy, &accepted)
	serve(get("/api/auth/config"), 200, `"login_url":"/auth/recovery/login"`)
	form := serve(get(login), 200, "<form").Result().Cookies()
	if len(form) != 1 {
		t.Fatal("expected a recovery CSRF cookie")
	}
	values := url.Values{"username": {descriptor.Username}, "password": {testAuthRecoveryPassword}, "csrf": {form[0].Value}}
	post := httptest.NewRequest(http.MethodPost, origin+login, strings.NewReader(values.Encode()))
	post.Header.Set("Origin", origin)
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.AddCookie(form[0])
	var session *http.Cookie
	for _, cookie := range serve(post, 303, "").Result().Cookies() {
		if cookie.Name == "coyote_session" {
			session = cookie
		}
	}
	if session == nil {
		t.Fatal("no recovery session issued")
	}
	me := func(path string) *http.Request {
		req := get(path)
		req.AddCookie(session)
		return req
	}
	serve(me("/api/me"), 200, `"auth_method":"local_recovery"`)
	serve(me("/api/projects"), 403, "recovery session is not permitted")
	writeFixture(`UPDATE installation_lifecycle SET accepted_intent = 'normal'`)
	normal.Epoch = 2
	read = managedNativeAuthResolver(replica, normal, nil)
	serve(me("/api/me"), 401, "")
	writeFixture(`ALTER TABLE installation_lifecycle RENAME TO inaccessible_installation_lifecycle`)
	failed := serve(me("/api/me"), 503, "unavailable")
	if failed.Header().Get("Cache-Control") != "no-store" || strings.Contains(failed.Body.String(), "installation_lifecycle") {
		t.Fatal("lifecycle database failure was not sanitized and marked no-store")
	}
}

func TestAuthRecoveryNativeStartupAndCommandsPostgres(t *testing.T) {
	db, replica, dsn := applicationTestDatabases(t)
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "descriptor.yaml")
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("DATABASE_URL_FILE", "")
	t.Setenv("COYOTE_LOCAL_AUTH_RECOVERY_FILE", path)
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "recovery")
	t.Setenv("COYOTE_APPLICATION_CONFIG_EPOCH", "1")
	principal := uuid.New()
	hash, err := auth.HashRecoveryPassword([]byte(testAuthRecoveryPassword))
	if err != nil {
		t.Fatal(err)
	}
	mount := func(generation int, username string) {
		t.Helper()
		data := fmt.Appendf(nil, "administrator_id: %s\nusername: %s\npassword_hash: '%s'\ngeneration: %d\n", principal, username, hash, generation)
		if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	start := func() (nativeAuthentication, error) {
		users := postgres.NewUserRepository(replica)
		return configureNativeAuthentication(ctx, config.Config{PublicURL: "https://ci.example"}, replica, users,
			service.NewUserService(users), postgres.NewOIDCLoginRepository(replica))
	}
	requireStartupError := func(message string) {
		t.Helper()
		if configured, startErr := start(); startErr == nil || !strings.Contains(startErr.Error(), message) || configured.login != nil || configured.recovery != nil {
			t.Fatalf("startup did not fail closed for %q: %v", message, startErr)
		}
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "invalid")
	requireStartupError("invalid application configuration deployment policy")
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "recovery")
	requireStartupError("invalid local authentication recovery descriptor")
	mount(1, "recovery")
	requireStartupError("not initialized or does not match")
	if applyErr := dispatchAuthRecoveryCommand(ctx, []string{"apply-generation"}, nil); !errors.Is(applyErr, domain.ErrLocalRecoveryNotInitialized) {
		t.Fatalf("apply before initialization: %v", applyErr)
	}
	t.Setenv("DATABASE_URL_FILE", filepath.Join(t.TempDir(), "missing-db-url"))
	if initErr := dispatchAuthRecoveryCommand(ctx, []string{"initialize"}, nil); !errors.Is(initErr, errAuthRecoveryDatabase) {
		t.Fatalf("unavailable database configuration: %v", initErr)
	}
	t.Setenv("DATABASE_URL_FILE", "")
	if initErr := dispatchAuthRecoveryCommand(ctx, []string{"initialize"}, nil); initErr != nil {
		t.Fatal(initErr)
	}
	configured, err := start()
	if err != nil || configured.recovery == nil || !configured.disableOrdinaryOIDC || configured.providers == nil || configured.login == nil {
		t.Fatalf("startup did not enable only local recovery: %v", err)
	}
	if providers := configured.login.Providers(); len(providers) != 0 {
		t.Fatalf("recovery startup exposed ordinary providers: %+v", providers)
	}
	identity, err := configured.recovery.Login(ctx, "recovery", []byte(testAuthRecoveryPassword), uuid.NewString())
	if err != nil || identity.CredentialGeneration != 1 {
		t.Fatalf("first generation login: %v", err)
	}
	mount(2, "rotated")
	requireStartupError("not initialized or does not match")
	if applyErr := dispatchAuthRecoveryCommand(ctx, []string{"apply-generation"}, nil); applyErr != nil {
		t.Fatal(applyErr)
	}
	if _, staleErr := configured.recovery.Login(ctx, "recovery", []byte(testAuthRecoveryPassword), uuid.NewString()); !errors.Is(staleErr, service.ErrLocalRecoveryAuthentication) {
		t.Fatalf("running replica accepted old credentials: %v", staleErr)
	}
	configured, err = start()
	if err != nil || configured.recovery == nil {
		t.Fatalf("new descriptor did not start recovery: %v", err)
	}
	identity, err = configured.recovery.Login(ctx, "rotated", []byte(testAuthRecoveryPassword), uuid.NewString())
	if err != nil || identity.CredentialGeneration != 2 {
		t.Fatalf("new generation login: %v", err)
	}
	actor := domain.AuthProviderAdministrator{ID: identity.UserID, Generation: identity.AuthGeneration, RecoveryGeneration: identity.CredentialGeneration}
	targetID := uuid.NewString()
	now := time.Now()
	if _, createErr := postgres.NewUserRepository(db).Create(ctx, domain.User{ID: targetID, Email: "operator@example.test",
		GlobalRole: domain.GlobalRoleAdmin, CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	keyring := filepath.Join(t.TempDir(), "keyring.json")
	if writeErr := os.WriteFile(keyring, []byte(`{"version":1,"write_key_id":"new","keys":{"new":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_KEYRING_FILE", keyring)
	request := service.AuthProviderVerificationRequest{Kind: "repair_catalog",
		Providers:      []domain.AuthProviderSettings{{ID: "github", Label: "GitHub.com", Kind: "github", ClientID: "synthetic"}},
		Replacements:   map[string][]byte{"github": []byte("replacement")},
		RecoveryTarget: &domain.AuthProviderRecoveryTarget{ID: targetID, RegistrationID: "github", Issuer: "urn:coyote:identity:github.com", Subject: "42"}}
	if candidate, createErr := configured.providers.Create(domain.WithLocalRecoveryIdentity(ctx, identity), actor, request); createErr != nil || candidate.State != "pending" {
		t.Fatalf("production wiring did not stage a valid candidate: %v", createErr)
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "application")
	configured, err = start()
	if err != nil || configured.recovery != nil || configured.disableOrdinaryOIDC || configured.login == nil {
		t.Fatalf("application policy did not disable local recovery: %v", err)
	}
	if _, renameErr := db.ExecContext(ctx, `ALTER TABLE oidc_login_requests RENAME TO inaccessible_oidc_login_requests`); renameErr != nil {
		t.Fatal(renameErr)
	}
	requireStartupError("could not verify OIDC login request storage")
}

func TestAuthRecoveryCommandWritesProtectedHash(t *testing.T) {
	output := filepath.Join(t.TempDir(), "recovery.phc")
	var prompts []string
	password := []byte(testAuthRecoveryPassword)
	confirmation := []byte(testAuthRecoveryPassword)
	prompt := func() ([]byte, error) {
		return confirmAuthRecoveryPassword(func(prompt string) ([]byte, error) {
			prompts = append(prompts, prompt)
			if len(prompts) == 1 {
				return password, nil
			}
			return confirmation, nil
		})
	}
	if commandErr := runAuthRecoveryCommand([]string{"hash", "--output", output}, prompt); commandErr != nil {
		t.Fatal(commandErr)
	}
	if !slices.Equal(prompts, []string{"Recovery password: ", "Confirm recovery password: "}) {
		t.Fatal("expected two credential-free prompts")
	}
	if !bytes.Equal(password, make([]byte, len(password))) || !bytes.Equal(confirmation, make([]byte, len(confirmation))) {
		t.Fatal("password buffers were not cleared")
	}
	info, err := os.Stat(output)
	if err != nil || info.Mode().Perm()&0o077 != 0 || info.Mode().Perm()&0o600 != 0o600 {
		t.Fatal("expected an owner-only read/write output file")
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal("could not read protected test output")
	}
	hash, hasNewline := strings.CutSuffix(string(data), "\n")
	if matches, verifyErr := auth.VerifyRecoveryPassword([]byte(testAuthRecoveryPassword), hash); !hasNewline || verifyErr != nil || !matches {
		t.Fatal("output was not a canonical hash of the confirmed password")
	}
}

func TestAuthRecoveryCommandRejectsInvalidInvocation(t *testing.T) {
	for _, args := range [][]string{
		nil, {"initialize"}, {"hash"}, {"hash", "--output", ""}, {"hash", "--output", "-"},
		{"hash", "--output", "test.phc", testAuthRecoveryPassword},
	} {
		if commandErr := runAuthRecoveryCommand(args, func() ([]byte, error) {
			t.Fatal("invalid arguments must not prompt for a password")
			return nil, nil
		}); commandErr != errAuthRecoveryUsage {
			t.Fatal("invalid arguments must return sanitized usage")
		}
	}
}

func TestAuthRecoveryCommandRejectsInvalidPasswords(t *testing.T) {
	output := filepath.Join(t.TempDir(), "recovery.phc")
	for _, tc := range []struct {
		name   string
		first  string
		second string
		want   string
	}{
		{"mismatch", testAuthRecoveryPassword, "a different recovery passphrase", errAuthRecoveryMismatch.Error()},
		{"too short", "short", "short", "recovery password must be 15 to 1024 bytes"},
		{"too long", strings.Repeat("x", 1025), strings.Repeat("x", 1025), "recovery password must be 15 to 1024 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := func() ([]byte, error) {
				return confirmAuthRecoveryPassword(func(prompt string) ([]byte, error) {
					if prompt == "Recovery password: " {
						return []byte(tc.first), nil
					}
					return []byte(tc.second), nil
				})
			}
			if commandErr := runAuthRecoveryCommand([]string{"hash", "--output", output}, prompt); commandErr == nil || commandErr.Error() != tc.want {
				t.Fatal("expected a sanitized password validation error")
			}
			if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
				t.Fatal("invalid password must not create an output file")
			}
		})
	}
}

func TestAuthRecoveryCommandDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.phc")
	if writeErr := os.WriteFile(existing, []byte("unchanged"), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	link := filepath.Join(dir, "link.phc")
	if symlinkErr := os.Symlink(existing, link); symlinkErr != nil {
		t.Fatal(symlinkErr)
	}
	missing := filepath.Join(dir, "missing.phc")
	dangling := filepath.Join(dir, "dangling.phc")
	if symlinkErr := os.Symlink(missing, dangling); symlinkErr != nil {
		t.Fatal(symlinkErr)
	}
	for _, output := range []string{existing, link, dangling, dir} {
		if commandErr := runAuthRecoveryCommand([]string{"hash", "--output", output}, func() ([]byte, error) {
			return []byte(testAuthRecoveryPassword), nil
		}); commandErr != errAuthRecoveryOutput {
			t.Fatal("expected a sanitized error when the output name is taken")
		}
	}
	data, err := os.ReadFile(existing)
	if err != nil || string(data) != "unchanged" {
		t.Fatal("existing output was altered")
	}
	if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
		t.Fatal("dangling output symlink was followed")
	}
}

type failingAuthRecoveryOutput struct {
	size        int
	writeErr    error
	truncateErr error
	closeErr    error
	truncated   bool
	closed      bool
}

func (file *failingAuthRecoveryOutput) Write(data []byte) (int, error) {
	written := len(data)
	if file.truncated || file.closed {
		panic("write after truncate or close")
	}
	if file.closeErr == nil {
		written--
	}
	file.size = written
	return written, file.writeErr
}

func (file *failingAuthRecoveryOutput) Truncate(size int64) error {
	if file.closed || size != 0 {
		panic("expected truncate to zero before close")
	}
	file.truncated = true
	if file.truncateErr == nil {
		file.size = int(size)
	}
	return file.truncateErr
}

func (file *failingAuthRecoveryOutput) Close() error {
	file.closed = true
	return file.closeErr
}

func TestAuthRecoveryIncompleteOutput(t *testing.T) {
	const fakeHash = "sensitive test hash"
	underlying := errors.New("underlying I/O details: " + fakeHash)
	for _, tc := range []struct {
		name      string
		file      failingAuthRecoveryOutput
		truncated bool
		finalSize int
	}{
		{"failed write", failingAuthRecoveryOutput{writeErr: underlying}, true, 0},
		{"short write", failingAuthRecoveryOutput{}, true, 0},
		{"failed truncate", failingAuthRecoveryOutput{writeErr: underlying, truncateErr: underlying}, true, len(fakeHash)},
		{"failed close", failingAuthRecoveryOutput{closeErr: underlying}, false, len(fakeHash) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := tc.file
			if writeErr := writeAuthRecoveryHash(&file, fakeHash); writeErr != errAuthRecoveryIncompleteOutput {
				t.Fatal("expected only the sanitized incomplete-output warning")
			}
			if !file.closed || file.truncated != tc.truncated || file.size != tc.finalSize {
				t.Fatal("unexpected handling of incomplete output")
			}
		})
	}
}

func TestReadAuthRecoveryPasswordLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"return", "password\r", "password"},
		{"backspace", "password!\x7f\n", "password"},
		{"unicode backspace", "password\xc3\xa9\b\n", "password"},
		{"maximum", strings.Repeat("x", auth.MaxRecoveryPasswordBytes) + "\n", strings.Repeat("x", auth.MaxRecoveryPasswordBytes)},
		{"oversized", strings.Repeat("x", auth.MaxRecoveryPasswordBytes+1) + "\b\n", ""},
		{"invalid control", "secret\t\n", ""},
		{"interrupt", "secret\x03", ""},
		{"eof control", "secret\x04", ""},
		{"incomplete", "secret", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line, err := readAuthRecoveryPasswordLine(strings.NewReader(tc.input))
			if tc.want == "" {
				if line != nil || err != errAuthRecoveryInput {
					t.Fatal("expected only a sanitized input error")
				}
			} else if err != nil || string(line) != tc.want {
				t.Fatal("password input was not read correctly")
			}
		})
	}
}

func TestAuthRecoveryServerDispatch(t *testing.T) {
	if len(os.Args) > 3 && os.Args[2] == "--" && os.Args[3] == "auth-recovery-test-child" {
		os.Args = append(os.Args[:1:1], os.Args[4:]...)
		main()
		return
	}
	output := filepath.Join(t.TempDir(), "recovery.phc")
	const retiredValue = "synthetic-retired-config-value"
	for _, tc := range []struct {
		name string
		args []string
		want string
		env  []string
	}{
		{name: "offline usage", args: []string{"auth-recovery", "initialize", "bad-option"}, want: errAuthRecoveryUsage.Error()},
		{name: "offline terminal required", args: []string{"auth-recovery", "hash", "--output", output}, want: errAuthRecoveryTerminal.Error()},
		{name: "initialize requires descriptor", args: []string{"auth-recovery", "initialize"}, want: "invalid local authentication recovery descriptor"},
		{name: "retired upgrade option", args: []string{"auth-recovery", "initialize", "--upgrade"}, want: errAuthRecoveryUsage.Error()},
		{name: "generation requires descriptor", args: []string{"auth-recovery", "apply-generation"}, want: "invalid local authentication recovery descriptor"},
		{name: "ordinary startup", want: "failed to resolve database configuration", env: []string{"DATABASE_URL_FILE=/does/not/exist"}},
		{name: "unknown auth mode", want: "AUTH_MODE must be", env: []string{"AUTH_MODE=" + retiredValue}},
		{name: "retired auth configuration", want: "OIDC_CLIENT_SECRET is no longer supported", env: []string{"AUTH_MODE=oidc", "OIDC_CLIENT_SECRET=" + retiredValue}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			childArgs := append([]string{"-test.run=^TestAuthRecoveryServerDispatch$", "--", "auth-recovery-test-child"}, tc.args...)
			child := exec.CommandContext(ctx, os.Args[0], childArgs...)
			child.Env = append([]string{"AUTH_MODE=disabled", "COYOTE_EXECUTION_PROFILES_JSON={", "COYOTE_LOCAL_AUTH_RECOVERY_FILE="}, tc.env...)
			output, err := child.CombinedOutput()
			if strings.Contains(string(output), retiredValue) {
				t.Fatal("startup exposed the retired configuration value")
			}
			if err == nil || !strings.Contains(string(output), tc.want) {
				t.Fatalf("unexpected dispatch result: error=%v, output=%s", err, output)
			}
		})
	}
}

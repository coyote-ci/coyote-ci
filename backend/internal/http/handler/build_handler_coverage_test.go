package handler

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/logs"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	repositorymemory "github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
	buildsvc "github.com/coyote-ci/coyote-ci/backend/internal/service/build"
)

type nonFlushingResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

type failingGetByIDsJobRepo struct {
	*repositorymemory.JobRepository
	err error
}

func (r *failingGetByIDsJobRepo) GetByIDs(_ context.Context, _ []string) ([]domain.Job, error) {
	return nil, r.err
}

type stepLookupFailRepo struct {
	*fakeRepo
	stepsErr error
}

func (r *stepLookupFailRepo) GetStepsByBuildID(ctx context.Context, buildID string) ([]domain.BuildStep, error) {
	if r.stepsErr != nil {
		return nil, r.stepsErr
	}
	return r.fakeRepo.GetStepsByBuildID(ctx, buildID)
}

func (w *nonFlushingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *nonFlushingResponseWriter) Write(body []byte) (int, error) {
	return w.body.Write(body)
}

func (w *nonFlushingResponseWriter) WriteHeader(status int) {
	w.status = status
}

func withURLParam(req *http.Request, key string, value string) *http.Request {
	rctx := chi.RouteContext(req.Context())
	if rctx == nil {
		rctx = chi.NewRouteContext()
	}
	rctx.URLParams.Add(key, value)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func TestBuildHandlerWriteServiceErrorMappings(t *testing.T) {
	h := NewBuildHandler(buildsvc.NewBuildService(&fakeRepo{}, nil, nil))

	tests := []struct {
		name       string
		inputErr   error
		wantStatus int
		wantCode   string
	}{
		{name: "build not found", inputErr: buildsvc.ErrBuildNotFound, wantStatus: http.StatusNotFound, wantCode: "build_not_found"},
		{name: "execution job not found", inputErr: buildsvc.ErrExecutionJobNotFound, wantStatus: http.StatusNotFound, wantCode: "execution_job_not_found"},
		{name: "artifact not found", inputErr: buildsvc.ErrArtifactNotFound, wantStatus: http.StatusNotFound, wantCode: "artifact_not_found"},
		{name: "invalid transition", inputErr: buildsvc.ErrInvalidBuildStatusTransition, wantStatus: http.StatusConflict, wantCode: "invalid_transition"},
		{name: "job not retryable", inputErr: buildsvc.ErrExecutionJobNotRetryable, wantStatus: http.StatusConflict, wantCode: "job_not_retryable"},
		{name: "invalid rerun step", inputErr: buildsvc.ErrInvalidRerunStepIndex, wantStatus: http.StatusBadRequest, wantCode: "invalid_step_index"},
		{name: "rerun unavailable", inputErr: buildsvc.ErrBuildRerunUnavailable, wantStatus: http.StatusBadRequest, wantCode: "rerun_unavailable"},
		{name: "ambiguous replay", inputErr: errors.Join(buildsvc.ErrBuildRerunUnavailable, repository.ErrBuildReplaySourceUnknown), wantStatus: http.StatusBadRequest, wantCode: "rerun_unavailable"},
		{name: "SCM replay denied", inputErr: repository.ErrSCMProjectAccessDenied, wantStatus: http.StatusForbidden, wantCode: "scm_access_denied"},
		{name: "stale source", inputErr: repository.ErrSCMBindingChanged, wantStatus: http.StatusConflict, wantCode: "scm_binding_changed"},
		{name: "uncertain replay", inputErr: errors.Join(repository.ErrBuildReplayCommitUnknown, errors.New("driver error")), wantStatus: http.StatusInternalServerError, wantCode: "build_replay_commit_unknown"},
		{name: "repo not configured", inputErr: buildsvc.ErrExecutionJobRepoNotConfigured, wantStatus: http.StatusInternalServerError, wantCode: "internal_error"},
		{name: "custom steps required", inputErr: buildsvc.ErrCustomTemplateStepsRequired, wantStatus: http.StatusBadRequest, wantCode: "invalid_request"},
		{name: "custom command required", inputErr: buildsvc.ErrCustomTemplateStepCommandRequired, wantStatus: http.StatusBadRequest, wantCode: "invalid_request"},
		{name: "generic", inputErr: errors.New("boom"), wantStatus: http.StatusInternalServerError, wantCode: "internal_error"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := httptest.NewRecorder()
			h.writeServiceError(res, tc.inputErr)

			if res.Code != tc.wantStatus {
				t.Fatalf("expected status %d, got %d", tc.wantStatus, res.Code)
			}
			body := decodeBody(t, res)
			errorPayload, ok := body["error"].(map[string]any)
			if !ok {
				t.Fatalf("expected error payload, got %v", body)
			}
			if errorPayload["code"] != tc.wantCode {
				t.Fatalf("expected code %q, got %v", tc.wantCode, errorPayload["code"])
			}
		})
	}
}

func TestBuildHandlerStreamBuildStepLogs_ReplaysFromLastEventID(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	repo := &fakeRepo{build: domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusRunning, CreatedAt: now}}
	logSink := logs.NewMemorySink()
	if _, appendErr := logSink.AppendStepLogChunk(context.Background(), logs.StepLogChunk{BuildID: "build-1", StepID: "step-1", StepIndex: 0, StepName: "test", Stream: logs.StepLogStreamStdout, ChunkText: "line-1", CreatedAt: now}); appendErr != nil {
		t.Fatalf("append first chunk: %v", appendErr)
	}
	if _, appendErr := logSink.AppendStepLogChunk(context.Background(), logs.StepLogChunk{BuildID: "build-1", StepID: "step-1", StepIndex: 0, StepName: "test", Stream: logs.StepLogStreamStdout, ChunkText: "line-2", CreatedAt: now.Add(time.Second)}); appendErr != nil {
		t.Fatalf("append second chunk: %v", appendErr)
	}

	h := NewBuildHandler(buildsvc.NewBuildService(repo, nil, logSink))
	req := addStepIndexParam(addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1/steps/0/logs/stream?after=0", nil), "build-1"), "0")
	req.Header.Set("Last-Event-ID", "1")
	canceledCtx, cancel := context.WithCancel(req.Context())
	cancel()
	req = req.WithContext(canceledCtx)
	res := httptest.NewRecorder()

	h.StreamBuildStepLogs(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, res.Code)
	}
	if got := res.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("expected event-stream content type, got %q", got)
	}
	body := res.Body.String()
	if !strings.Contains(body, "line-2") {
		t.Fatalf("expected replayed second chunk, got %q", body)
	}
	if strings.Contains(body, "line-1") {
		t.Fatalf("expected Last-Event-ID cursor to skip first chunk, got %q", body)
	}
}

type streamTokenAuthenticator func(context.Context, string) (service.AuthenticatedAPIToken, error)

func (verify streamTokenAuthenticator) AuthenticateAPIToken(ctx context.Context, token string) (service.AuthenticatedAPIToken, error) {
	return verify(ctx, token)
}

func TestBuildHandlerStreamBuildStepLogs_RechecksPAT(t *testing.T) {
	for _, test := range []struct {
		name            string
		failure         error
		loseScope       bool
		loseRole        bool
		changeOwner     bool
		reconnectStatus int
	}{
		{name: "revoked", failure: errors.Join(service.ErrAPITokenInvalid, service.ErrAPITokenRevoked), reconnectStatus: http.StatusUnauthorized},
		{name: "expired", failure: errors.Join(service.ErrAPITokenInvalid, service.ErrAPITokenExpired), reconnectStatus: http.StatusUnauthorized},
		{name: "owner unavailable", failure: service.ErrAPITokenOwnerResolutionFailure, reconnectStatus: http.StatusServiceUnavailable},
		{name: "verifier unavailable", failure: errors.New("private verifier failure"), reconnectStatus: http.StatusServiceUnavailable},
		{name: "lost scope", loseScope: true, reconnectStatus: http.StatusForbidden},
		{name: "lost project access", loseRole: true, reconnectStatus: http.StatusForbidden},
		{name: "changed owner still has admin access", changeOwner: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &fakeRepo{build: domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusRunning}}
			h := NewBuildHandler(buildsvc.NewBuildService(repo, nil, logs.NewMemorySink()))
			h.SetAuthorization(auth.ModeHeader, &stubProjectRoleLookup{})
			h.patStreamRecheckInterval = time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			checks := 0
			verifier := streamTokenAuthenticator(func(context.Context, string) (service.AuthenticatedAPIToken, error) {
				checks++
				user := domain.User{ID: "operator", PrincipalID: "operator", PrincipalKind: domain.PrincipalKindHuman,
					PrincipalStatus: domain.PrincipalStatusActive, Email: "operator@example.test", GlobalRole: domain.GlobalRoleAdmin}
				token := domain.APIToken{ID: "token", UserID: user.ID, Scopes: []domain.APITokenScope{domain.APITokenScopeBuildLogs}}
				if checks > 1 {
					if test.loseRole {
						user.GlobalRole = domain.GlobalRoleUser
					}
					if test.loseScope {
						token.Scopes = nil
					}
					if test.changeOwner {
						user.ID, user.PrincipalID, token.UserID = "different-owner", "different-owner", "different-owner"
					}
					return service.AuthenticatedAPIToken{User: user, Token: token}, test.failure
				}
				return service.AuthenticatedAPIToken{User: user, Token: token}, nil
			})
			handler := auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeHeader, APITokens: verifier}, nil)(http.HandlerFunc(h.StreamBuildStepLogs))
			request := addStepIndexParam(addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1/steps/0/logs/stream", nil), "build-1"), "0")
			request.Header.Set("Authorization", "Bearer coyote_pat_fixture")
			response := httptest.NewRecorder()
			streamCtx := auth.WithNativeLifecycleResolver(context.WithValue(ctx, chi.RouteCtxKey, chi.RouteContext(request.Context())), func(context.Context) domain.NativeAuthLifecycle {
				t.Fatal("PAT stream consulted native lifecycle authority")
				return domain.NativeAuthLifecycle{}
			})
			handler.ServeHTTP(response, request.WithContext(streamCtx))
			if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || checks != 2 || ctx.Err() != nil {
				t.Fatalf("expected stream to open and close after recheck: status=%d checks=%d deadline=%v", response.Code, checks, ctx.Err())
			}
			if response.Body.String() != ": connected\n\n" {
				t.Fatal("expected silent stream closure after failed reauthorization")
			}
			if test.changeOwner {
				return
			}
			reconnect := httptest.NewRecorder()
			request.Header.Set("Last-Event-ID", "1")
			handler.ServeHTTP(reconnect, request)
			if reconnect.Code != test.reconnectStatus {
				t.Fatalf("reconnect status=%d, want %d", reconnect.Code, test.reconnectStatus)
			}
			if strings.Contains(reconnect.Body.String(), ": connected") {
				t.Fatal("reconnect opened a stream after authorization failed")
			}
		})
	}
}

type streamHumanResolver struct {
	initial domain.User
	lookup  func(context.Context, string) (domain.User, error)
}

func (resolver streamHumanResolver) ResolveHeaderUser(context.Context, string, *string) (domain.User, error) {
	return resolver.initial, nil
}

func (resolver streamHumanResolver) GetUser(ctx context.Context, id string) (domain.User, error) {
	return resolver.lookup(ctx, id)
}

func TestBuildHandlerStreamBuildStepLogs_RechecksInteractiveHuman(t *testing.T) {
	for _, mode := range []auth.Mode{auth.ModeOIDC, auth.ModeHeader} {
		failures := []string{"generation", "project access", "outage", "disconnect"}
		if mode == auth.ModeOIDC {
			failures = append(failures, "epoch", "intent", "blocked")
		}
		for _, failure := range failures {
			t.Run(string(mode)+"/"+failure, func(t *testing.T) {
				repo := &fakeRepo{build: domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusRunning}}
				handler := NewBuildHandler(buildsvc.NewBuildService(repo, nil, logs.NewMemorySink()))
				handler.SetAuthorization(mode, &stubProjectRoleLookup{})
				handler.patStreamRecheckInterval = time.Millisecond
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				human := domain.User{ID: "operator", PrincipalID: "operator", PrincipalKind: domain.PrincipalKindHuman,
					PrincipalStatus: domain.PrincipalStatusActive, Email: "operator@example.test", GlobalRole: domain.GlobalRoleAdmin, AuthGeneration: 1}
				checks := 0
				var validationCtx context.Context
				resolver := streamHumanResolver{initial: human, lookup: func(lookupCtx context.Context, id string) (domain.User, error) {
					if id != human.ID {
						t.Fatalf("unexpected identity %q", id)
					}
					checks++
					if _, bounded := lookupCtx.Deadline(); !bounded {
						t.Fatal("identity lookup has no deadline")
					}
					if checks == 1 {
						return human, nil
					}
					validationCtx = lookupCtx
					current := human
					switch failure {
					case "generation":
						current.AuthGeneration++
					case "project access":
						current.GlobalRole = domain.GlobalRoleUser
					case "outage":
						return domain.User{}, errors.New("private identity store outage")
					}
					return current, nil
				}}
				request := addStepIndexParam(addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1/steps/0/logs/stream", nil), "build-1"), "0")
				request = request.WithContext(context.WithValue(ctx, chi.RouteCtxKey, chi.RouteContext(request.Context())))
				config := auth.MiddlewareConfig{Mode: mode}
				lifecycleReads := 0
				if mode == auth.ModeOIDC {
					sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "fixture"})
					if err != nil {
						t.Fatal(err)
					}
					cookie := httptest.NewRecorder()
					if failure == "epoch" || failure == "intent" || failure == "blocked" {
						initial := domain.NativeAuthLifecycle{Policy: domain.InstallationLifecyclePolicy{
							Mode: domain.InstallationLifecycleManaged, Epoch: 7, Intent: domain.InstallationIntentNormal,
						}, State: domain.InstallationInitialized}
						streamCtx := auth.WithNativeLifecycleResolver(domain.WithNativeAuthLifecycle(request.Context(), initial), func(readCtx context.Context) domain.NativeAuthLifecycle {
							lifecycleReads++
							if lifecycleReads == 1 {
								return initial
							}
							validationCtx = readCtx
							current := initial
							switch failure {
							case "epoch":
								current.Policy.Epoch++
							case "intent":
								current.Policy.Intent, current.State = domain.InstallationIntentRecovery, domain.InstallationRecovering
							case "blocked":
								current.State = domain.InstallationBlocked
							}
							return current
						})
						request = request.WithContext(streamCtx)
					}
					if createErr := sessions.CreateOIDCSession(request.Context(), cookie, human.ID, human.AuthGeneration); createErr != nil {
						t.Fatal(createErr)
					}
					request.AddCookie(cookie.Result().Cookies()[0])
					config.Sessions = sessions
				} else {
					request.Header.Set("X-Coyote-User-Email", human.Email)
				}
				response := httptest.NewRecorder()
				var writer http.ResponseWriter = response
				if failure == "disconnect" {
					writer = cancelOnStreamFlush{ResponseRecorder: response, cancel: cancel}
				}
				serve := auth.Middleware(config, resolver)(http.HandlerFunc(handler.StreamBuildStepLogs))
				serve.ServeHTTP(writer, request)
				if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || response.Body.String() != ": connected\n\n" {
					t.Fatalf("unexpected stream response: %d %q", response.Code, response.Body.String())
				}
				if failure == "disconnect" {
					if ctx.Err() != context.Canceled || validationCtx != nil {
						t.Fatal("stream continued validating after disconnect")
					}
					return
				}
				if ctx.Err() != nil || validationCtx == nil || validationCtx.Err() != context.Canceled {
					t.Fatal("stream did not exit promptly and release the validation context")
				}
				if lifecycleReads != 0 && (lifecycleReads != 2 || checks != 2) {
					t.Fatalf("expected one accepted and one rejected lifecycle recheck: lifecycle reads=%d identity reads=%d", lifecycleReads, checks)
				}
				if mode == auth.ModeOIDC && failure == "generation" {
					reconnect := httptest.NewRecorder()
					serve.ServeHTTP(reconnect, request)
					if reconnect.Code != http.StatusUnauthorized {
						t.Fatalf("old cookie reconnected with status %d", reconnect.Code)
					}
				}
			})
		}
	}
}

type streamDirectoryRoles struct {
	stubProjectRoleLookup
	read func() bool
}

func (lookup *streamDirectoryRoles) DirectoryProjectRoles(_ context.Context, principalID string, generation int64, projects []string) (map[string]domain.ProjectMemberRole, error) {
	if principalID == "operator" && generation == 1 && len(projects) == 1 && lookup.read() {
		return map[string]domain.ProjectMemberRole{projects[0]: domain.ProjectMemberRoleViewer}, nil
	}
	return nil, nil
}

func TestBuildHandlerStreamBuildStepLogs_RechecksDirectoryEvidence(t *testing.T) {
	for _, loss := range []string{"removal", "expiry"} {
		t.Run(loss, func(t *testing.T) {
			repo := &fakeRepo{build: domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusRunning}}
			handler := NewBuildHandler(buildsvc.NewBuildService(repo, nil, logs.NewMemorySink()))
			handler.patStreamRecheckInterval = time.Millisecond
			human := domain.User{ID: "operator", PrincipalID: "operator", PrincipalKind: domain.PrincipalKindHuman,
				PrincipalStatus: domain.PrincipalStatusActive, Email: "operator@example.test", GlobalRole: domain.GlobalRoleUser, AuthGeneration: 1}
			now := time.Unix(10, 0)
			expires := now.Add(time.Second)
			present := true
			checks := 0
			resolver := streamHumanResolver{initial: human, lookup: func(context.Context, string) (domain.User, error) {
				checks++
				if checks == 2 {
					if loss == "expiry" {
						now = expires
					} else {
						present = false
					}
				}
				return human, nil
			}}
			handler.SetAuthorization(auth.ModeOIDC, &streamDirectoryRoles{read: func() bool { return present && now.Before(expires) }})
			sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			cookie := httptest.NewRecorder()
			if createErr := sessions.CreateSession(cookie, human.ID, human.AuthGeneration); createErr != nil {
				t.Fatal(createErr)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			request := addStepIndexParam(addBuildIDParam(httptest.NewRequestWithContext(ctx, http.MethodGet, "/builds/build-1/steps/0/logs/stream", nil), "build-1"), "0")
			request.AddCookie(cookie.Result().Cookies()[0])
			serve := auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions}, resolver)(http.HandlerFunc(handler.StreamBuildStepLogs))
			response := httptest.NewRecorder()
			serve.ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Body.String() != ": connected\n\n" || checks != 2 || ctx.Err() != nil {
				t.Fatalf("stream did not reauthorize: %d %q, checks=%d", response.Code, response.Body.String(), checks)
			}
			reconnect := httptest.NewRecorder()
			serve.ServeHTTP(reconnect, request)
			if reconnect.Code != http.StatusForbidden {
				t.Fatalf("reconnect after directory %s = %d", loss, reconnect.Code)
			}
		})
	}
}

func TestBuildHandlerStreamBuildStepLogs_ExpiresOriginalOIDCCookie(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := &fakeRepo{build: domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusRunning}}
		handler := NewBuildHandler(buildsvc.NewBuildService(repo, nil, logs.NewMemorySink()))
		handler.SetAuthorization(auth.ModeOIDC, &stubProjectRoleLookup{})
		handler.patStreamRecheckInterval = time.Second
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		offset := 2*time.Second - 24*time.Hour
		sessions, err := auth.NewCookieSessionManager(auth.CookieSessionConfig{Secret: "fixture", Now: func() time.Time { return time.Now().Add(offset) }})
		if err != nil {
			t.Fatal(err)
		}
		cookie := httptest.NewRecorder()
		if createErr := sessions.CreateSession(cookie, "operator", 1); createErr != nil {
			t.Fatal(createErr)
		}
		offset = 0
		request := addStepIndexParam(addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1/steps/0/logs/stream", nil), "build-1"), "0")
		request = request.WithContext(context.WithValue(ctx, chi.RouteCtxKey, chi.RouteContext(request.Context())))
		request.AddCookie(cookie.Result().Cookies()[0])
		checked := 0
		resolver := streamHumanResolver{lookup: func(context.Context, string) (domain.User, error) {
			checked++
			return domain.User{ID: "operator", PrincipalID: "operator", PrincipalKind: domain.PrincipalKindHuman,
				PrincipalStatus: domain.PrincipalStatusActive, GlobalRole: domain.GlobalRoleAdmin, AuthGeneration: 1}, nil
		}}
		response := httptest.NewRecorder()
		auth.Middleware(auth.MiddlewareConfig{Mode: auth.ModeOIDC, Sessions: sessions}, resolver)(http.HandlerFunc(handler.StreamBuildStepLogs)).ServeHTTP(response, request)
		if checked != 2 || time.Since(start) != 2*time.Second || response.Body.String() != ": connected\n\n" {
			t.Fatalf("stream did not retain the original cookie deadline: checks=%d elapsed=%s body=%q", checked, time.Since(start), response.Body.String())
		}
	})
}

type cancelOnStreamFlush struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (writer cancelOnStreamFlush) Flush() {
	writer.ResponseRecorder.Flush()
	writer.cancel()
}

func TestBuildHandlerStreamBuildStepLogs_PATClientCancellation(t *testing.T) {
	repo := &fakeRepo{build: domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusRunning}}
	sink := logs.NewMemorySink()
	if _, appendErr := sink.AppendStepLogChunk(context.Background(), logs.StepLogChunk{BuildID: "build-1", StepID: "step-1", StepIndex: 0, Stream: logs.StepLogStreamStdout, ChunkText: "must not replay"}); appendErr != nil {
		t.Fatal(appendErr)
	}
	handler := NewBuildHandler(buildsvc.NewBuildService(repo, nil, sink))
	request := addStepIndexParam(addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1/steps/0/logs/stream", nil), "build-1"), "0")
	request = withScopedAPIToken(request, domain.User{ID: "human"}, domain.APITokenScopeBuildLogs)
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	response := cancelOnStreamFlush{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	handler.StreamBuildStepLogs(response, request.WithContext(ctx))
	if response.Body.String() != ": connected\n\n" || ctx.Err() != context.Canceled {
		t.Fatalf("expected stream to exit without replay after disconnect: %s", response.Body.String())
	}
}

func TestBuildHandlerStreamBuildStepLogs_RequiresFlusher(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	repo := &fakeRepo{build: domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusRunning, CreatedAt: now}}
	h := NewBuildHandler(buildsvc.NewBuildService(repo, nil, logs.NewMemorySink()))
	req := addStepIndexParam(addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1/steps/0/logs/stream", nil), "build-1"), "0")
	res := &nonFlushingResponseWriter{}

	h.StreamBuildStepLogs(res, req)

	if res.status != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d", http.StatusInternalServerError, res.status)
	}
	if !strings.Contains(res.body.String(), "streaming not supported") {
		t.Fatalf("expected streaming unsupported error, got %q", res.body.String())
	}
}

func TestBuildHandlerExecutionEndpointValidationAndFailTransition(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	repo := &fakeRepo{build: domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusRunning, CreatedAt: now}}
	h := NewBuildHandler(buildsvc.NewBuildService(repo, nil, logs.NewNoopSink()))

	failReq := addBuildIDParam(httptest.NewRequest(http.MethodPost, "/builds/build-1/fail", nil), "build-1")
	failRes := httptest.NewRecorder()
	h.FailBuild(failRes, failReq)
	if failRes.Code != http.StatusOK {
		t.Fatalf("expected fail status %d, got %d", http.StatusOK, failRes.Code)
	}
	if data := decodeDataMap(t, failRes); data["status"] != string(domain.BuildStatusFailed) {
		t.Fatalf("expected failed build response, got %v", data["status"])
	}

	tests := []struct {
		name     string
		handle   func(http.ResponseWriter, *http.Request)
		request  *http.Request
		wantText string
	}{
		{name: "get logs missing build", handle: h.GetBuildLogs, request: httptest.NewRequest(http.MethodGet, "/builds//logs", nil), wantText: "build id is required"},
		{name: "retry missing job", handle: h.RetryJob, request: httptest.NewRequest(http.MethodPost, "/builds/jobs//retry", nil), wantText: "job id is required"},
		{name: "rerun missing build", handle: h.RerunBuild, request: httptest.NewRequest(http.MethodPost, "/builds//rerun", nil), wantText: "build id is required"},
		{name: "artifacts missing build", handle: h.GetBuildArtifacts, request: httptest.NewRequest(http.MethodGet, "/builds//artifacts", nil), wantText: "build id is required"},
		{name: "download missing build", handle: h.DownloadBuildArtifact, request: httptest.NewRequest(http.MethodGet, "/builds//artifacts/artifact-1/download", nil), wantText: "build id is required"},
		{name: "download missing artifact", handle: h.DownloadBuildArtifact, request: addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1/artifacts//download", nil), "build-1"), wantText: "artifact id is required"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := httptest.NewRecorder()
			tc.handle(res, tc.request)
			if res.Code != http.StatusBadRequest {
				t.Fatalf("expected status %d, got %d", http.StatusBadRequest, res.Code)
			}
			if got := decodeErrorMessage(t, res); got != tc.wantText {
				t.Fatalf("expected message %q, got %q", tc.wantText, got)
			}
		})
	}
}

func TestBuildHandlerRetryJobSuccess(t *testing.T) {
	buildRepo := repositorymemory.NewBuildRepository()
	execRepo := repositorymemory.NewExecutionJobRepository()
	outputRepo := repositorymemory.NewExecutionJobOutputRepository()
	svc := buildsvc.NewBuildService(buildRepo, nil, logs.NewNoopSink())
	svc.SetExecutionJobRepository(execRepo)
	svc.SetExecutionJobOutputRepository(outputRepo)
	h := NewBuildHandler(svc)

	now := time.Now().UTC().Truncate(time.Second)
	sourceBuild := domain.Build{ID: "build-1", ProjectID: "project-1", Status: domain.BuildStatusFailed, AttemptNumber: 1, CreatedAt: now}
	sourceStep := domain.BuildStep{ID: "step-1", BuildID: sourceBuild.ID, StepIndex: 0, Name: "test", Command: "sh", Args: []string{"-c", "go test ./..."}, Env: map[string]string{}, WorkingDir: ".", Status: domain.BuildStepStatusFailed}
	if _, createErr := buildRepo.CreateQueuedBuild(context.Background(), sourceBuild, []domain.BuildStep{sourceStep}); createErr != nil {
		t.Fatalf("seed source build: %v", createErr)
	}

	lineageRoot := "job-1"
	timeout := 120
	failedJob := domain.ExecutionJob{
		ID:               "job-1",
		BuildID:          sourceBuild.ID,
		StepID:           sourceStep.ID,
		Name:             "test",
		StepIndex:        0,
		AttemptNumber:    1,
		LineageRootJobID: &lineageRoot,
		Status:           domain.ExecutionJobStatusFailed,
		Image:            "golang:1.24",
		WorkingDir:       ".",
		Command:          []string{"sh", "-c", "go test ./..."},
		Environment:      map[string]string{},
		TimeoutSeconds:   &timeout,
		SpecVersion:      1,
		ResolvedSpecJSON: `{"version":1}`,
		CreatedAt:        now,
	}
	if _, createErr := execRepo.CreateJobsForBuild(context.Background(), []domain.ExecutionJob{failedJob}); createErr != nil {
		t.Fatalf("seed failed job: %v", createErr)
	}

	req := httptest.NewRequest(http.MethodPost, "/builds/jobs/job-1/retry", nil)
	req = withURLParam(req, "jobID", "job-1")
	res := httptest.NewRecorder()

	h.RetryJob(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d body=%s", http.StatusOK, res.Code, res.Body.String())
	}
	data := decodeDataMap(t, res)
	buildData, ok := data["build"].(map[string]any)
	if !ok {
		t.Fatalf("expected build response, got %T", data["build"])
	}
	jobData, ok := data["job"].(map[string]any)
	if !ok {
		t.Fatalf("expected job response, got %T", data["job"])
	}
	if buildData["id"] == sourceBuild.ID {
		t.Fatalf("expected retry to create a new build, got %v", buildData["id"])
	}
	if jobData["retry_of_job_id"] != failedJob.ID {
		t.Fatalf("expected retry_of_job_id %q, got %v", failedJob.ID, jobData["retry_of_job_id"])
	}
}

func TestBuildHandlerProjectFilterAndLookupErrors(t *testing.T) {
	h := NewBuildHandler(buildsvc.NewBuildService(&fakeRepo{}, nil, nil))
	missingServiceReq := httptest.NewRequest(http.MethodGet, "/builds?project_slug=platform", nil)
	missingServiceRes := httptest.NewRecorder()
	if _, ok := h.resolveProjectFilter(missingServiceRes, missingServiceReq); ok {
		t.Fatal("expected missing project service to fail")
	}
	if missingServiceRes.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d", http.StatusInternalServerError, missingServiceRes.Code)
	}

	jobRepo := repositorymemory.NewJobRepository()
	projectRepo := repositorymemory.NewProjectRepository(jobRepo)
	projectService := service.NewProjectService(projectRepo)
	h.SetProjectService(projectService)

	missingProjectReq := httptest.NewRequest(http.MethodGet, "/builds?project_slug=missing", nil)
	missingProjectRes := httptest.NewRecorder()
	if _, ok := h.resolveProjectFilter(missingProjectRes, missingProjectReq); ok {
		t.Fatal("expected missing project lookup to fail")
	}
	if missingProjectRes.Code != http.StatusNotFound {
		t.Fatalf("expected status %d, got %d", http.StatusNotFound, missingProjectRes.Code)
	}

	project, createErr := projectService.CreateProject(context.Background(), service.CreateProjectInput{Name: "Platform", Slug: "platform"})
	if createErr != nil {
		t.Fatalf("create project: %v", createErr)
	}
	mismatchReq := httptest.NewRequest(http.MethodGet, "/builds?project_id=other&project_slug=platform", nil)
	mismatchRes := httptest.NewRecorder()
	if _, ok := h.resolveProjectFilter(mismatchRes, mismatchReq); ok {
		t.Fatal("expected mismatched project filters to fail")
	}
	if mismatchRes.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, mismatchRes.Code)
	}

	matchReq := httptest.NewRequest(http.MethodGet, "/builds?project_id="+project.ID+"&project_slug=platform", nil)
	matchRes := httptest.NewRecorder()
	projectID, ok := h.resolveProjectFilter(matchRes, matchReq)
	if !ok || projectID != project.ID {
		t.Fatalf("expected project id %q, got %q ok=%v", project.ID, projectID, ok)
	}

	genericRes := httptest.NewRecorder()
	h.writeProjectLookupError(genericRes, errors.New("lookup failed"))
	if genericRes.Code != http.StatusInternalServerError {
		t.Fatalf("expected generic lookup status %d, got %d", http.StatusInternalServerError, genericRes.Code)
	}
}

func TestBuildHandlerProjectLookupSkipsBlankProjectIDs(t *testing.T) {
	jobRepo := repositorymemory.NewJobRepository()
	projectRepo := newTrackingProjectRepo(jobRepo)
	projectService := service.NewProjectService(projectRepo)
	h := NewBuildHandler(buildsvc.NewBuildService(&fakeRepo{}, nil, nil))
	h.SetProjectService(projectService)

	lookup, lookupErr := h.projectLookup(context.Background(), []domain.Build{{ID: "build-1"}})
	if lookupErr != nil {
		t.Fatalf("project lookup failed: %v", lookupErr)
	}
	if len(lookup) != 0 {
		t.Fatalf("expected empty lookup, got %+v", lookup)
	}
	if projectRepo.getByIDsCalls != 0 {
		t.Fatalf("expected no project batch fetch for blank project IDs, got %d", projectRepo.getByIDsCalls)
	}
}

func TestBuildHandlerJobLookupCurrentStepsAndJobIDHelpers(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	jobRepo := repositorymemory.NewJobRepository()
	if _, createErr := jobRepo.Create(context.Background(), domain.Job{ID: "job-1", ProjectID: "project-1", Name: "backend-ci", CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatalf("create named job: %v", createErr)
	}
	if _, createErr := jobRepo.Create(context.Background(), domain.Job{ID: "job-blank", ProjectID: "project-1", Name: "   ", CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatalf("create blank-name job: %v", createErr)
	}

	h := NewBuildHandler(buildsvc.NewBuildService(&fakeRepo{}, nil, nil))
	h.SetJobService(service.NewJobService(jobRepo, nil))
	jobID := "job-1"
	blankNameJobID := "job-blank"
	blankJobID := "   "
	lookup, lookupErr := h.jobLookup(context.Background(), []domain.Build{{ID: "build-1", JobID: &jobID}, {ID: "build-2", JobID: &blankNameJobID}, {ID: "build-3", JobID: &blankJobID}, {ID: "build-4"}})
	if lookupErr != nil {
		t.Fatalf("job lookup failed: %v", lookupErr)
	}
	if len(lookup) != 1 {
		t.Fatalf("expected only named jobs in lookup, got %+v", lookup)
	}
	name, ok := lookup[jobID]
	if !ok || name == nil || *name != "backend-ci" {
		t.Fatalf("expected backend-ci lookup entry, got %+v", lookup)
	}
	if _, ok := lookup[blankNameJobID]; ok {
		t.Fatalf("expected blank-name job to be omitted, got %+v", lookup)
	}

	emptyHandler := NewBuildHandler(buildsvc.NewBuildService(&fakeRepo{}, nil, nil))
	emptyLookup, emptyErr := emptyHandler.jobLookup(context.Background(), []domain.Build{{ID: "build-5", JobID: &jobID}})
	if emptyErr != nil {
		t.Fatalf("job lookup without service failed: %v", emptyErr)
	}
	if len(emptyLookup) != 0 {
		t.Fatalf("expected empty lookup without job service, got %+v", emptyLookup)
	}

	current := currentBuildSteps([]domain.BuildStep{{ID: "step-b", StepIndex: 2, Name: "test", Status: domain.BuildStepStatusRunning, StartedAt: &now}, {ID: "step-a", StepIndex: 2, Name: "lint", Status: domain.BuildStepStatusRunning, StartedAt: &now}, {ID: "step-0", StepIndex: 0, Name: "checkout", Status: domain.BuildStepStatusRunning, StartedAt: &now}, {ID: "step-done", StepIndex: 1, Name: "done", Status: domain.BuildStepStatusSuccess, StartedAt: &now, FinishedAt: &now}})
	if len(current) != 3 {
		t.Fatalf("expected three running steps, got %+v", current)
	}
	if current[0].ID != "step-0" || current[1].ID != "step-a" || current[2].ID != "step-b" {
		t.Fatalf("unexpected current step ordering: %+v", current)
	}
	if got := currentBuildSteps(nil); len(got) != 0 {
		t.Fatalf("expected empty current steps for nil input, got %+v", got)
	}
	if got := jobIDValue(nil); got != "" {
		t.Fatalf("expected blank job id for nil pointer, got %q", got)
	}
	trimmedJobID := "  job-1  "
	if got := jobIDValue(&trimmedJobID); got != "job-1" {
		t.Fatalf("expected trimmed job id, got %q", got)
	}
}

func TestBuildHandlerGetBuildHandlesJobAndStepLookupFailures(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	jobID := "job-1"
	build := domain.Build{ID: "build-1", ProjectID: "project-1", JobID: &jobID, Status: domain.BuildStatusRunning, CreatedAt: now}

	t.Run("job lookup failure returns internal error", func(t *testing.T) {
		h := NewBuildHandler(buildsvc.NewBuildService(&fakeRepo{build: build}, nil, nil))
		h.SetAuthorization(auth.ModeDisabled, nil)
		h.SetJobService(service.NewJobService(&failingGetByIDsJobRepo{JobRepository: repositorymemory.NewJobRepository(), err: errors.New("job lookup failed")}, nil))

		req := addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1", nil), "build-1")
		res := httptest.NewRecorder()
		h.GetBuild(res, req)

		if res.Code != http.StatusInternalServerError {
			t.Fatalf("expected status %d, got %d body=%s", http.StatusInternalServerError, res.Code, res.Body.String())
		}
		if got := decodeErrorMessage(t, res); got != "internal server error" {
			t.Fatalf("expected internal error message, got %q", got)
		}
	})

	t.Run("step lookup failure maps through service error handling", func(t *testing.T) {
		h := NewBuildHandler(buildsvc.NewBuildService(&stepLookupFailRepo{fakeRepo: &fakeRepo{build: build}, stepsErr: errors.New("step lookup failed")}, nil, nil))
		h.SetAuthorization(auth.ModeDisabled, nil)

		req := addBuildIDParam(httptest.NewRequest(http.MethodGet, "/builds/build-1", nil), "build-1")
		res := httptest.NewRecorder()
		h.GetBuild(res, req)

		if res.Code != http.StatusInternalServerError {
			t.Fatalf("expected status %d, got %d body=%s", http.StatusInternalServerError, res.Code, res.Body.String())
		}
		if got := decodeErrorMessage(t, res); got != "internal server error" {
			t.Fatalf("expected internal error message, got %q", got)
		}
	})
}

func TestBuildHandlerAuthorizeBuildHelpersMapServiceErrors(t *testing.T) {
	h := NewBuildHandler(buildsvc.NewBuildService(&fakeRepo{getErr: repository.ErrBuildNotFound}, nil, nil))
	req := httptest.NewRequest(http.MethodGet, "/builds/missing", nil)
	res := httptest.NewRecorder()

	if _, ok := h.authorizeBuildDownload(res, req, "missing"); ok {
		t.Fatal("expected download authorization to fail")
	}
	if res.Code != http.StatusNotFound {
		t.Fatalf("expected status %d, got %d", http.StatusNotFound, res.Code)
	}
}

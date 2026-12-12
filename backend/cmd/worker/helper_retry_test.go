package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func TestHelperRetryDiagnosticDistinguishesTerminalOutcomes(t *testing.T) {
	transient := &helperRequestError{transient: true}
	permanent := &helperRequestError{}
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "recovered"},
		{name: "permanent rejection", err: permanent},
		{name: "canceled", err: &helperRetryError{stop: "context ended", cause: context.Canceled, last: transient}},
		{name: "exhausted", err: &helperRetryError{stop: "attempt limit", last: transient}, want: true},
		{name: "retry after recovery budget", err: &helperRetryError{stop: "Retry-After exceeds ownership recovery budget", last: errLeaseTransition}, want: true},
		{name: "deadline before any retryable failure", err: &helperRetryError{stop: "operation deadline", cause: context.DeadlineExceeded}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := helperRetryExhausted(test.err); got != test.want {
				t.Fatalf("helperRetryExhausted = %t, want %t", got, test.want)
			}
		})
	}
}

type helperTestTransport func(*http.Request) (*http.Response, error)

func (transport helperTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func useHelperTransport(t *testing.T, transport helperTestTransport) {
	t.Helper()
	previous := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = previous })
	http.DefaultClient = &http.Client{Transport: transport}
}

func helperTestResponse(status int, content string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(content))}
}

func TestHelperRequestTimeoutsAndJitter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var caps []time.Duration
		policy := helperRetryPolicy{30 * time.Second, 5 * time.Second, func(delay time.Duration) time.Duration {
			caps = append(caps, delay)
			return delay / 2
		}}
		start := time.Now()
		var attempts []time.Duration
		_, err := retryHelperRequest(t.Context(), policy, "small request", helperRequestLimit{}, func(timeout time.Duration) (int, error) {
			attempts = append(attempts, time.Since(start))
			if timeout != 5*time.Second {
				t.Fatalf("attempt timeout = %s", timeout)
			}
			time.Sleep(timeout)
			return 0, helperTransportFailure(context.DeadlineExceeded)
		})
		var exhausted *helperRetryError
		if !errors.As(err, &exhausted) || exhausted.attempts != 5 || exhausted.stop != "attempt limit" || exhausted.elapsed != 26875*time.Millisecond || !strings.Contains(err.Error(), "transport timeout") {
			t.Fatalf("retry exhaustion = %v", err)
		}
		if !reflect.DeepEqual(caps, []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}) || attempts[0] != 0 || attempts[1] != 5125*time.Millisecond {
			t.Fatalf("backoff caps=%v starts=%v", caps, attempts)
		}
		for range 100 {
			if delay := helperJitter(time.Second); delay < 0 || delay > time.Second {
				t.Fatalf("jitter outside full range: %s", delay)
			}
		}
	})
}

func TestHelperCapabilityRetriesTimeoutAndConnectionFailure(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		start := time.Now()
		useHelperTransport(t, func(request *http.Request) (*http.Response, error) {
			attempts++
			switch attempts {
			case 1:
				if !time.Now().Equal(start) {
					t.Fatal("first attempt delayed")
				}
				<-request.Context().Done()
				if time.Since(start) != 5*time.Second {
					t.Fatalf("first timeout took %s", time.Since(start))
				}
				return nil, request.Context().Err()
			case 2:
				return nil, syscall.ECONNREFUSED
			default:
				return helperTestResponse(201, `{"data":{"capability":"issued","expires_at":"2026-12-10T18:00:00Z"}}`), nil
			}
		})
		ctx := context.WithValue(t.Context(), helperDiagnosticKey{}, &helperObservation{})
		capability, err := exchangeHelperCapability(ctx, "https://helper.test", "projected", "job", "pod", domain.WorkspaceHelperRolePrepare, helperRequestLimit{})
		if err != nil || capability.token != "issued" || capability.limit.reason != "capability expiration" || attempts != 3 {
			t.Fatalf("exchange attempts=%d err=%v", attempts, err)
		}
	})
	if logged := output.String(); strings.Count(logged, "event=helper_operation_finished") != 1 ||
		!strings.Contains(logged, "execution_job_id=job k8s_pod_uid=pod helper_role=prepare operation=capability_exchange outcome=recovered http_retries=2 ownership_retries=0") ||
		strings.Contains(logged, "projected") || strings.Contains(logged, "issued") || strings.Contains(logged, "https://") {
		t.Fatalf("unexpected helper retry records: %s", logged)
	}
}

func TestHelperRequestOverallAndCredentialBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, reason := range []string{"elapsed budget", "capability expiration", "operation deadline"} {
			policy := helperRetryPolicy{30 * time.Second, time.Minute, func(time.Duration) time.Duration { return 0 }}
			ctx := t.Context()
			var limit helperRequestLimit
			want := 30 * time.Second
			switch reason {
			case "capability expiration":
				want = time.Second
				limit = helperRequestLimit{time.Now().Add(want), reason}
			case "operation deadline":
				want = 2 * time.Second
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, want)
				defer cancel()
			}
			_, err := retryHelperRequest(ctx, policy, "bounded request", limit, func(timeout time.Duration) (int, error) {
				if timeout != want {
					t.Fatalf("%s: timeout=%s want=%s", reason, timeout, want)
				}
				time.Sleep(timeout)
				return 0, helperTransportFailure(context.DeadlineExceeded)
			})
			var exhausted *helperRetryError
			if !errors.As(err, &exhausted) || exhausted.attempts != 1 || exhausted.elapsed != want || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s: error=%v", reason, err)
			}
		}
	})
}

func TestHelperRequestCancellation(t *testing.T) {
	for _, duringBackoff := range []bool{false, true} {
		t.Run(fmt.Sprint(duringBackoff), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				time.AfterFunc(time.Millisecond, cancel)
				attempts := 0
				_, err := retrySmallHelperRequest(ctx, "cancel test", helperRequestLimit{}, func(attemptCtx context.Context) (int, error) {
					attempts++
					if duringBackoff {
						return 0, &helperRequestError{status: 429, transient: true, retryAfter: time.Now().Add(time.Second)}
					}
					<-attemptCtx.Done()
					return 0, helperTransportFailure(attemptCtx.Err())
				})
				if !errors.Is(err, context.Canceled) || attempts != 1 || !strings.Contains(err.Error(), "context ended") {
					t.Fatalf("attempts=%d err=%v", attempts, err)
				}
			})
		})
	}
}

func TestHelperRequestStatusPolicy(t *testing.T) {
	for _, test := range []struct {
		status   int
		code     string
		header   string
		wait     time.Duration
		attempts int
	}{
		{429, "", "3", 3 * time.Second, 2}, {503, "", "date", 4 * time.Second, 2},
		{504, "", "invalid", 0, 2}, {502, "", "", 0, 2}, {425, "resource_evidence_unavailable", "", 0, 2},
		{429, "", "120", 0, 1}, {429, "", "18446744073709551615", 0, 1},
		{429, "", "18446744073709551616", 0, 1},
		{425, "execution_claim_transition", "", 0, 1}, {425, "", "", 0, 1}, {401, "", "", 0, 1},
		{403, "", "", 0, 1}, {400, "", "", 0, 1}, {409, "invalid_publish_claim", "", 0, 1},
		{422, "resource_mismatch", "", 0, 1}, {500, "internal_error", "", 0, 1}, {503, "unavailable", "", 0, 1},
	} {
		t.Run(fmt.Sprintf("%d/%s/%s", test.status, test.code, test.header), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				attempts := 0
				policy := helperRetryPolicy{30 * time.Second, 5 * time.Second, func(time.Duration) time.Duration { return 0 }}
				_, err := retryHelperRequest(t.Context(), policy, "status test", helperRequestLimit{}, func(time.Duration) (int, error) {
					attempts++
					if attempts > 1 {
						return 1, nil
					}
					response := helperTestResponse(test.status, fmt.Sprintf(`{"error":{"code":%q,"message":"sensitive"}}`, test.code))
					header := test.header
					if header == "date" {
						header = start.Add(test.wait).UTC().Format(http.TimeFormat)
					}
					response.Header.Set("Retry-After", header)
					return 0, helperResponseFailure(response)
				})
				if attempts != test.attempts || time.Since(start) != test.wait || (err == nil) != (attempts == 2) || (err != nil && strings.Contains(err.Error(), "sensitive")) {
					t.Fatalf("attempts=%d elapsed=%s err=%v", attempts, time.Since(start), err)
				}
				if test.header == "120" && !strings.Contains(err.Error(), "Retry-After exceeds budget") {
					t.Fatalf("exhaustion=%v", err)
				}
			})
		})
	}
}

func TestHelperOwnershipRecoveryDoesNotResetDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "projected")
		if err := os.WriteFile(tokenPath, []byte("projected"), 0o600); err != nil {
			t.Fatal(err)
		}
		exchanges := 0
		useHelperTransport(t, func(request *http.Request) (*http.Response, error) {
			exchanges++
			if request.Header.Get("Authorization") != "Bearer projected" {
				t.Fatal("exchange did not use projected identity")
			}
			if exchanges == 2 {
				return helperTestResponse(425, `{"error":{"code":"execution_claim_transition"}}`), nil
			}
			return helperTestResponse(201, fmt.Sprintf(`{"data":{"capability":"capability-%d"}}`, exchanges)), nil
		})
		session := &helperSession{apiURL: "https://helper.test", tokenPath: tokenPath, executionJobID: "job", podUID: "pod", role: domain.WorkspaceHelperRolePrepare}
		operations := 0
		start := time.Now()
		err := runWithHelperCapability(t.Context(), session, "prepare", func(capability helperCapability) error {
			operations++
			if capability.token != fmt.Sprintf("capability-%d", exchanges) {
				t.Fatal("did not refresh capability")
			}
			if operations == 1 {
				return errLeaseTransition
			}
			if capability.limit.deadline != start.Add(90*time.Second) {
				t.Fatalf("ownership deadline moved: %v", capability.limit.deadline)
			}
			return &helperRequestError{status: 425, cause: errLeaseTransition, retryAfter: start.Add(91 * time.Second)}
		})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "ownership recovery budget") || exchanges != 3 || operations != 2 {
			t.Fatalf("exchanges=%d operations=%d err=%v", exchanges, operations, err)
		}
	})
}

func TestHelperArchiveHeadersAndBodyHaveSeparateLifetimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		var stream context.Context
		useHelperTransport(t, func(request *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				<-request.Context().Done()
				return nil, request.Context().Err()
			}
			stream = request.Context()
			return helperTestResponse(200, "archive"), nil
		})
		response, err := requestHelperArchive(t.Context(), "prepare", "https://helper.test/prepare", helperCapability{token: "token"}, nil, false)
		if err != nil || attempts != 2 {
			t.Fatalf("attempts=%d err=%v", attempts, err)
		}
		time.Sleep(4 * time.Minute)
		if stream.Err() != nil {
			t.Fatalf("headers timeout canceled successful body: %v", stream.Err())
		}
		body, readErr := io.ReadAll(response.Body)
		if readErr != nil || string(body) != "archive" {
			t.Fatalf("body=%q err=%v", body, readErr)
		}
		_ = response.Body.Close()
		if !errors.Is(stream.Err(), context.Canceled) {
			t.Fatalf("close did not release stream context: %v", stream.Err())
		}
	})
}

func TestHelperTransportClassification(t *testing.T) {
	for _, test := range []struct {
		err       error
		transient bool
	}{
		{context.Canceled, false}, {&net.DNSError{IsNotFound: true}, false}, {&net.DNSError{IsTemporary: true}, true},
		{syscall.EHOSTUNREACH, true}, {io.ErrUnexpectedEOF, true}, {errors.New("private host details"), false},
	} {
		failure := helperTransportFailure(test.err)
		if failure.transient != test.transient || strings.Contains(failure.Error(), "private") {
			t.Fatalf("failure=%v transient=%t", failure, failure.transient)
		}
	}
}

func TestHelperPodRetryAfterDoesNotStackClientRetries(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.URL.Path != "/api/v1/namespaces/ci/pods/build-pod" {
			t.Errorf("unexpected Pod request path: %s", request.URL.Path)
		}
		writer.Header().Set("Retry-After", time.Now().Add(time.Minute).UTC().Format(http.TimeFormat))
		writer.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	client, err := newHelperPodClient(&rest.Config{Host: server.URL}, "ci")
	if err != nil {
		t.Fatal(err)
	}
	if _, waitErr := waitForSuccessfulBuild(t.Context(), client, "build-pod", "expected"); waitErr == nil || !strings.Contains(waitErr.Error(), "Retry-After exceeds budget") || calls.Load() != 1 {
		t.Fatalf("Pod requests=%d error=%v", calls.Load(), waitErr)
	}
}

type helperTestPodClient func(context.Context, string) (*corev1.Pod, error)

func (client helperTestPodClient) Get(ctx context.Context, name string, _ metav1.GetOptions) (*corev1.Pod, error) {
	return client(ctx, name)
}

func TestHelperPodRetriesButRejectsReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client := helperTestPodClient(func(context.Context, string) (*corev1.Pod, error) {
			calls++
			if calls == 1 {
				return nil, syscall.ECONNRESET
			}
			return workspacePublishTestPod(0), nil
		})
		if _, err := waitForSuccessfulBuild(t.Context(), client, "pod", "replacement"); err == nil || !strings.Contains(err.Error(), "UID does not match") || calls != 2 {
			t.Fatalf("Pod requests=%d error=%v", calls, err)
		}
	})
}

func TestHelperRecoveryRunsCommandOnceAndDoesNotReplayPublication(t *testing.T) {
	archive, publication := workspacePrepareArchiveForTest(t, "original")
	tokenPath := filepath.Join(t.TempDir(), "projected")
	if err := os.WriteFile(tokenPath, []byte("projected"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspacePath := filepath.Join(t.TempDir(), "workspace")
	t.Setenv(workspaceHelperAPIURL, "https://helper.test")
	t.Setenv(workspaceHelperTokenPath, tokenPath)
	t.Setenv(workspaceHelperExecutionJobID, "execution-job")
	t.Setenv(workspaceHelperPodUID, "pod-uid")
	t.Setenv(workspaceHelperDestination, workspacePath)
	t.Setenv(workspaceHelperWorkspacePath, workspacePath)
	exchanges, prepares, publishes := 0, 0, 0
	useHelperTransport(t, func(request *http.Request) (*http.Response, error) {
		defer func() { _ = request.Body.Close() }()
		switch request.URL.Path {
		case "/api/internal/workspace-helper/capabilities":
			exchanges++
			if exchanges == 1 {
				return nil, syscall.ECONNREFUSED
			}
			return helperTestResponse(201, `{"data":{"capability":"issued"}}`), nil
		case "/api/internal/workspace-helper/prepare":
			prepares++
			if prepares == 1 {
				return helperTestResponse(503, ""), nil
			}
			response := helperTestResponse(200, string(archive))
			response.ContentLength = *publication.SizeBytes
			response.Header.Set("Content-Digest", publication.ContentDigest)
			return response, nil
		case "/api/internal/workspace-helper/publish":
			publishes++
			_, _ = io.Copy(io.Discard, request.Body)
			return nil, syscall.ECONNRESET
		default:
			t.Fatalf("unexpected helper route: %s", request.URL.Path)
			return nil, errors.New("unexpected helper route")
		}
	})
	if err := runWorkspacePrepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(workspacePath, "command-marker")
	if err := runCommandTimeout(t.Context(), []string{"timeout", "10", "sh", "-c", `echo ran >> "$1"`, "marker", marker}); err != nil {
		t.Fatal(err)
	}
	if err := runWorkspacePublish(t.Context()); err == nil || publishes != 1 || exchanges != 3 || prepares != 2 {
		t.Fatalf("publish=%d exchange=%d prepare=%d err=%v", publishes, exchanges, prepares, err)
	}
	if content, err := os.ReadFile(marker); err != nil || string(content) != "ran\n" {
		t.Fatalf("command marker=%q err=%v", content, err)
	}
}

func TestHelperArtifactPlanRetriesButUploadDoesNot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workspacePath := configureArtifactHelperForTest(t, "https://helper.test")
		if err := os.WriteFile(filepath.Join(workspacePath, "result.txt"), []byte("result"), 0o600); err != nil {
			t.Fatal(err)
		}
		plans, uploads := 0, 0
		useHelperTransport(t, func(request *http.Request) (*http.Response, error) {
			defer func() { _ = request.Body.Close() }()
			switch request.URL.Path {
			case "/api/internal/workspace-helper/capabilities":
				return helperTestResponse(201, `{"data":{"capability":"issued"}}`), nil
			case "/api/internal/workspace-helper/artifacts/plan":
				plans++
				if plans == 1 {
					return helperTestResponse(502, ""), nil
				}
				return helperTestResponse(200, `{"data":{"collect":true,"scopes":[{"step_id":"step","patterns":["*.txt"]}]}}`), nil
			case "/api/internal/workspace-helper/artifacts/upload":
				uploads++
				return helperTestResponse(503, ""), nil
			default:
				t.Fatalf("unexpected helper route: %s", request.URL.Path)
				return nil, errors.New("unexpected helper route")
			}
		})
		if err := collectPodArtifacts(t.Context(), true); err == nil || plans != 2 || uploads != 1 {
			t.Fatalf("plans=%d uploads=%d err=%v", plans, uploads, err)
		}
	})
}

func TestHelperCacheRestoreRetriesWithoutClearingCacheOnMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := configureCacheHelperForTest(t, "https://helper.test", domain.CachePolicyPull)
		marker := filepath.Join(root, "existing")
		if writeErr := os.WriteFile(marker, []byte("old cache"), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		restores := 0
		useHelperTransport(t, func(request *http.Request) (*http.Response, error) {
			defer func() { _ = request.Body.Close() }()
			switch request.URL.Path {
			case "/api/internal/workspace-helper/capabilities":
				return helperTestResponse(201, `{"data":{"capability":"issued"}}`), nil
			case "/api/internal/workspace-helper/cache/restore":
				restores++
				if content, readErr := os.ReadFile(marker); readErr != nil || string(content) != "old cache" {
					t.Fatalf("cache changed before response: %q, %v", content, readErr)
				}
				if restores == 1 {
					return nil, syscall.ECONNRESET
				}
				return helperTestResponse(204, ""), nil
			default:
				return nil, fmt.Errorf("unexpected helper route: %s", request.URL.Path)
			}
		})
		if err := runCacheRestore(t.Context()); err != nil || restores != 2 {
			t.Fatalf("restores=%d err=%v", restores, err)
		}
		if content, readErr := os.ReadFile(marker); readErr != nil || string(content) != "old cache" {
			t.Fatalf("cache changed on miss: %q, %v", content, readErr)
		}
	})
}

func TestHelperCacheDoesNotReplayAmbiguousWrites(t *testing.T) {
	for _, failClaim := range []bool{true, false} {
		t.Run(fmt.Sprintf("claim_failure=%t", failClaim), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				configureCacheHelperForTest(t, "https://helper.test", domain.CachePolicyPush)
				if err := runCacheRestore(t.Context()); err != nil {
					t.Fatal(err)
				}
				claims, uploads, releases := 0, 0, 0
				useHelperTransport(t, func(request *http.Request) (*http.Response, error) {
					defer func() { _ = request.Body.Close() }()
					switch request.URL.Path {
					case "/api/internal/workspace-helper/capabilities":
						return helperTestResponse(201, `{"data":{"capability":"issued"}}`), nil
					case "/api/internal/workspace-helper/cache/publish-claim":
						claims++
						if failClaim {
							return nil, syscall.ECONNRESET
						}
						return helperTestResponse(200, `{"data":{"outcome":"acquired","claim_token":"claim"}}`), nil
					case "/api/internal/workspace-helper/cache/save":
						uploads++
						return nil, syscall.ECONNRESET
					case "/api/internal/workspace-helper/cache/publish-claim/release":
						releases++
						requestCtx := request.Context()
						deadline, ok := requestCtx.Deadline()
						if !ok || time.Until(deadline) != 2*time.Second {
							t.Fatalf("unexpected release deadline: %v", deadline)
						}
						<-requestCtx.Done()
						return nil, requestCtx.Err()
					default:
						return nil, fmt.Errorf("unexpected helper route: %s", request.URL.Path)
					}
				})
				wantUploads := 1
				if failClaim {
					wantUploads = 0
				}
				if err := runCacheSave(t.Context()); err != nil || claims != 1 || uploads != wantUploads || releases != wantUploads {
					t.Fatalf("claims=%d uploads=%d releases=%d err=%v", claims, uploads, releases, err)
				}
			})
		})
	}
}

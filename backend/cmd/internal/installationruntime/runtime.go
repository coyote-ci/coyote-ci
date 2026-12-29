package installationruntime

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

var ErrPolicy = errors.New("armed installation requires native authentication and the accepted deployment mode and epoch")

type statusReader func(context.Context) (domain.InstallationLifecycle, error)

func Read(ctx context.Context, read statusReader) (domain.InstallationLifecycle, error) {
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return read(readCtx)
}

func Completion(ctx context.Context, read statusReader, state domain.InstallationLifecycle) *service.InstallationCompletion {
	if state.ArmedEpoch == nil {
		return nil
	}
	armedEpoch := *state.ArmedEpoch
	completion := service.NewInstallationCompletion(func(ctx context.Context) (*time.Time, error) {
		current, err := read(ctx)
		if err != nil {
			return nil, err
		}
		if current.ArmedEpoch == nil || *current.ArmedEpoch != armedEpoch {
			return nil, ErrPolicy
		}
		return current.CompletedAt, nil
	})
	completion.Check(ctx)
	return completion
}

func ServerPolicy(state domain.InstallationLifecycle, mode auth.Mode, configuredMode, configuredEpoch string) (domain.InstallationLifecyclePolicy, error) {
	if state.ArmedEpoch == nil {
		return domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleLegacy}, nil
	}
	configuration, err := config.ParseApplicationConfigurationPolicy(configuredMode, configuredEpoch)
	if err != nil {
		return domain.InstallationLifecyclePolicy{}, ErrPolicy
	}
	intent := domain.InstallationIntentNormal
	switch configuredMode {
	case "application":
	case "recovery":
		intent = domain.InstallationIntentRecovery
	default:
		return domain.InstallationLifecyclePolicy{}, ErrPolicy
	}
	policy := domain.InstallationLifecyclePolicy{Mode: domain.InstallationLifecycleManaged, Epoch: configuration.Epoch(), Intent: intent}
	if mode != auth.ModeOIDC || domain.ResolveInstallationLifecycle(policy, state, nil) == domain.InstallationBlocked {
		return domain.InstallationLifecyclePolicy{}, ErrPolicy
	}
	return policy, nil
}

func Wait(ctx context.Context, completion *service.InstallationCompletion, address string, ping func(context.Context) error, probes ...string) error {
	return WaitWithRoute(ctx, completion, address, ping, "", nil, probes...)
}

func WaitWithRoute(ctx context.Context, completion *service.InstallationCompletion, address string, ping func(context.Context) error,
	path string, route http.Handler, probes ...string) error {
	if completion == nil || completion.Confirmed() {
		return nil
	}
	if address == "" {
		return completion.Wait(ctx, time.Second)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	return waitWithProbes(ctx, completion, listener, startupHandler(ping, probes, path, route))
}

func waitWithProbes(ctx context.Context, completion *service.InstallationCompletion, listener net.Listener, handler http.Handler) error {
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, Handler: handler}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- server.Serve(listener)
		cancel()
	}()
	waitErr := completion.Wait(waitCtx, time.Second)
	_ = server.Close()
	if serveErr := <-served; !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return waitErr
}

func startupHandler(ping func(context.Context) error, probes []string, path string, route http.Handler) http.Handler {
	fallback := probeHandler(ping, probes)
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if route != nil && request.URL.Path == path && request.URL.RawPath == "" {
			route.ServeHTTP(response, request)
			return
		}
		fallback.ServeHTTP(response, request)
	})
}

func probeHandler(ping func(context.Context) error, probes []string) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Cache-Control", "no-store")
		if request.URL.RawPath == "" && (request.Method == http.MethodGet || request.Method == http.MethodHead) {
			for _, probe := range probes {
				if request.URL.Path != probe {
					continue
				}
				if probe == "/readyz" || probe == "/api/readyz" {
					ctx, cancel := context.WithTimeout(request.Context(), 2*time.Second)
					err := ping(ctx)
					cancel()
					if err != nil {
						break
					}
				}
				response.WriteHeader(http.StatusOK)
				return
			}
		}
		http.Error(response, "installation unavailable", http.StatusServiceUnavailable)
	})
}

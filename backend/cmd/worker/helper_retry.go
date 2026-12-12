package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type helperRetryPolicy struct {
	elapsed time.Duration
	attempt time.Duration
	jitter  func(time.Duration) time.Duration
}

var smallHelperRetry = helperRetryPolicy{30 * time.Second, 5 * time.Second, helperJitter}
var archiveHelperRetry = helperRetryPolicy{3 * time.Minute, time.Minute, helperJitter}

type helperRequestLimit struct {
	deadline time.Time
	reason   string
}

func (limit helperRequestLimit) earlier(deadline time.Time, reason string) helperRequestLimit {
	if !deadline.IsZero() && (limit.deadline.IsZero() || deadline.Before(limit.deadline)) {
		return helperRequestLimit{deadline, reason}
	}
	return limit
}

func (limit helperRequestLimit) context(ctx context.Context) (context.Context, context.CancelFunc) {
	if !limit.deadline.IsZero() {
		return context.WithDeadline(ctx, limit.deadline)
	}
	return ctx, func() {}
}

func helperJSONDecodeFailure(operation string, err error) error {
	if !errors.Is(err, io.EOF) {
		if failure := helperTransportFailure(err); failure.transient {
			return failure
		}
	}
	return fmt.Errorf("invalid %s response", operation)
}

func helperJitter(delay time.Duration) time.Duration {
	return time.Duration(rand.Int64N(int64(delay) + 1))
}

type helperRequestError struct {
	status     int
	category   string
	code       string
	retryAfter time.Time
	transient  bool
	cause      error
}

func (err *helperRequestError) Error() string {
	if err.status != 0 {
		return fmt.Sprintf("HTTP %d", err.status)
	}
	return err.category
}

func (err *helperRequestError) Unwrap() error { return err.cause }

func helperTransportFailure(err error) *helperRequestError {
	failure := &helperRequestError{category: "transport failure", cause: err}
	var networkError net.Error
	var dnsError *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		failure.category = "request canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
		failure.category, failure.transient = "transport timeout", true
	case errors.As(err, &dnsError) && dnsError.IsTemporary:
		failure.category, failure.transient = "temporary DNS failure", true
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH),
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		failure.category, failure.transient = "connection failure", true
	}
	return failure
}

func helperResponseFailure(response *http.Response) *helperRequestError {
	failure := &helperRequestError{status: response.StatusCode}
	switch response.StatusCode {
	case http.StatusTooEarly, http.StatusInternalServerError, http.StatusServiceUnavailable:
		const maxErrorBody = 1024
		var payload struct {
			Error struct{ Code string } `json:"error"`
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, maxErrorBody+1))
		if err == nil && len(body) <= maxErrorBody && json.Unmarshal(body, &payload) == nil {
			failure.code = payload.Error.Code
		}
	}
	switch response.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusGatewayTimeout:
		failure.transient = true
	case http.StatusServiceUnavailable:
		failure.transient = failure.code != "unavailable"
	case http.StatusTooEarly:
		switch failure.code {
		case "resource_evidence_unavailable":
			failure.transient = true
		case "execution_claim_transition":
			failure.cause = errLeaseTransition
		}
	}
	if failure.transient || errors.Is(failure, errLeaseTransition) {
		failure.retryAfter = helperRetryAfter(response.Header.Get("Retry-After"), time.Now())
	}
	return failure
}

func helperRetryAfter(value string, now time.Time) time.Time {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if seconds > uint64((1<<63-1)/time.Second) {
			return now.Add(time.Duration(1<<63 - 1))
		}
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if date, err := http.ParseTime(value); err == nil {
		return date
	}
	return time.Time{}
}

type helperRetryError struct {
	operation string
	attempts  int
	elapsed   time.Duration
	stop      string
	last      error
	cause     error
}

func (err *helperRetryError) Error() string {
	if err.last == nil {
		return fmt.Sprintf("%s: attempts=%d elapsed=%s stop=%s", err.operation, err.attempts, err.elapsed, err.stop)
	}
	return fmt.Sprintf("%s: attempts=%d elapsed=%s stop=%s last=%v", err.operation, err.attempts, err.elapsed, err.stop, err.last)
}

func (err *helperRetryError) Unwrap() error { return errors.Join(err.last, err.cause) }

func retryHelperRequest[Result any](ctx context.Context, policy helperRetryPolicy, operation string, limit helperRequestLimit, attempt func(time.Duration) (Result, error)) (Result, error) {
	started := time.Now()
	limit = limit.earlier(started.Add(policy.elapsed), "elapsed budget")
	if parentDeadline, ok := ctx.Deadline(); ok {
		limit = limit.earlier(parentDeadline, "operation deadline")
	}
	deadline, budgetStop := limit.deadline, limit.reason
	var result Result
	var last error
	attempts := 0
	stop := func(reason string, cause error) (Result, error) {
		return result, &helperRetryError{operation, attempts, time.Since(started).Round(time.Millisecond), reason, last, cause}
	}
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 4*time.Second) {
		if ctx.Err() != nil {
			return stop("context ended", ctx.Err())
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return stop(budgetStop, context.DeadlineExceeded)
		}
		attempts++
		if observation, ok := ctx.Value(helperDiagnosticKey{}).(*helperObservation); ok && attempts > 1 {
			observation.httpRetries++
		}
		value, err := attempt(min(policy.attempt, remaining))
		if err == nil {
			recordHelperRecovery(ctx, attempts)
			return value, nil
		}
		last = err
		if ctx.Err() != nil {
			return stop("context ended", ctx.Err())
		}
		var failure *helperRequestError
		if !errors.As(err, &failure) || !failure.transient {
			return stop("not retryable", nil)
		}
		if time.Until(deadline) <= 0 {
			return stop(budgetStop, context.DeadlineExceeded)
		}
		if attempts == 5 {
			return stop("attempt limit", nil)
		}
		wait := max(policy.jitter(delay), time.Until(failure.retryAfter))
		if wait >= time.Until(deadline) {
			if !failure.retryAfter.IsZero() && !failure.retryAfter.Before(deadline) {
				return stop("Retry-After exceeds budget", nil)
			}
			return stop(budgetStop, context.DeadlineExceeded)
		}
		if waitErr := waitForHelperRetry(ctx, wait); waitErr != nil {
			return stop("context ended", waitErr)
		}
	}
}

func retrySmallHelperRequest[Result any](ctx context.Context, operation string, limit helperRequestLimit, attempt func(context.Context) (Result, error)) (Result, error) {
	return retryHelperRequest(ctx, smallHelperRetry, operation, limit, func(timeout time.Duration) (Result, error) {
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		result, err := attempt(attemptCtx)
		var failure *helperRequestError
		if err != nil && !errors.As(err, &failure) && errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			return result, helperTransportFailure(attemptCtx.Err())
		}
		return result, err
	})
}

func postHelperJSON(ctx context.Context, url, token string, body io.Reader) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return nil, errors.New("invalid helper request")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	return doHelperRequest(request)
}

func doHelperRequest(request *http.Request) (*http.Response, error) {
	client := *http.DefaultClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return nil, helperTransportFailure(err)
	}
	return response, nil
}

func requestHelperArchive(ctx context.Context, operation, url string, capability helperCapability, body []byte, allowMiss bool) (*http.Response, error) {
	return retryHelperRequest(ctx, archiveHelperRetry, operation, capability.limit, func(timeout time.Duration) (*http.Response, error) {
		transferCtx, cancelTransfer := context.WithTimeout(ctx, 15*time.Minute)
		streamCtx, cancel := context.WithCancelCause(transferCtx)
		timer := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
		response, requestErr := postHelperJSON(streamCtx, url, capability.token, bytes.NewReader(body))
		if requestErr == nil && response.StatusCode != http.StatusOK && (!allowMiss || response.StatusCode != http.StatusNoContent) {
			requestErr = helperResponseFailure(response)
		}
		inTime := timer.Stop()
		if requestErr != nil || !inTime || ctx.Err() != nil {
			if response != nil {
				_ = response.Body.Close()
			}
			cause := context.Cause(streamCtx)
			cancel(nil)
			cancelTransfer()
			if !inTime && ctx.Err() == nil && (requestErr == nil || errors.Is(cause, context.DeadlineExceeded)) {
				return nil, helperTransportFailure(context.DeadlineExceeded)
			}
			if requestErr != nil {
				return nil, requestErr
			}
			return nil, helperTransportFailure(context.DeadlineExceeded)
		}
		response.Body = helperArchiveBody{response.Body, cancelTransfer}
		return response, nil
	})
}

type helperArchiveBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body helperArchiveBody) Close() error {
	body.cancel()
	return body.ReadCloser.Close()
}

func waitForHelperRetry(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

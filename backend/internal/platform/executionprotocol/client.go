package executionprotocol

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

const (
	ExchangePath          = "/api/internal/execution-evidence/capabilities"
	LaunchPath            = "/api/internal/execution-evidence/launch"
	ObservePath           = "/api/internal/execution-evidence/observations"
	MaxPayload            = 4096
	CapabilityExpiredCode = "execution_capability_expired"
)

type ExchangeRequest struct {
	ExecutionJobID   string                     `json:"execution_job_id"`
	PodUID           string                     `json:"pod_uid"`
	Role             domain.WorkspaceHelperRole `json:"role"`
	RenewObservation bool                       `json:"renew_observation,omitempty"`
}

type ExchangeResponse struct {
	Capability string `json:"capability"`
}

type LaunchRequest struct {
	RequestID string `json:"request_id"`
}

type StatusError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

func (err *StatusError) Error() string {
	if err.Code == "incompatible_workload" && err.Message != "" {
		return fmt.Sprintf("execution evidence request rejected (%d): %s", err.Status, err.Message)
	}
	return fmt.Sprintf("execution evidence request rejected (%d, %s)", err.Status, err.Code)
}

type Client struct {
	endpoint string
	client   *http.Client
}

func NewClient(endpoint string, caPEM []byte) (*Client, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		(parsed.EscapedPath() != "" && parsed.EscapedPath() != "/") {
		return nil, errors.New("execution evidence requires a trusted HTTPS origin without user info, path, query or fragment")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(caPEM) != 0 {
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("execution evidence CA bundle contains no certificates")
		}
	}
	return &Client{endpoint: "https://" + parsed.Host, client: &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: tlsConfig, MaxIdleConns: 1, MaxConnsPerHost: 1, IdleConnTimeout: 30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Client) Exchange(ctx context.Context, projectedToken string, request ExchangeRequest) (string, error) {
	var response ExchangeResponse
	err := c.post(ctx, ExchangePath, projectedToken, request, &response)
	if err == nil && response.Capability == "" {
		err = errors.New("execution evidence server returned no capability")
	}
	return response.Capability, err
}

func (c *Client) Launch(ctx context.Context, capability string, request LaunchRequest) (domain.ExecutionLaunchGrant, error) {
	var grant domain.ExecutionLaunchGrant
	err := c.post(ctx, LaunchPath, capability, request, &grant)
	if err == nil && (grant.RequestID != request.RequestID || grant.RuntimeInstanceID == "" || grant.AuthorizedAt.IsZero()) {
		err = errors.New("execution evidence server returned an invalid grant")
	}
	return grant, err
}

func (c *Client) Observe(ctx context.Context, capability string, fact domain.ExecutionEvidenceFact) error {
	return c.post(ctx, ObservePath, capability, fact, nil)
}

func (c *Client) post(ctx context.Context, path, token string, payload, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := c.client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	decoder := json.NewDecoder(io.LimitReader(response.Body, MaxPayload))
	if (result == nil && response.StatusCode == http.StatusNoContent) || (result != nil && response.StatusCode == http.StatusOK) {
		if result == nil {
			return nil
		}
		return decoder.Decode(result)
	}
	status := &StatusError{Status: response.StatusCode, Code: "request_rejected"}
	if response.StatusCode == http.StatusTooEarly || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusUnauthorized {
		_ = decoder.Decode(status)
	}
	return status
}

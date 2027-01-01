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
	OperationPath         = "/api/internal/execution-evidence/operations"
	WorkspacePreparePath  = "/api/internal/execution-evidence/workspace/prepare"
	WorkspacePublishPath  = "/api/internal/execution-evidence/workspace/publish"
	WorkspaceReceiptPath  = "/api/internal/execution-evidence/workspace/receipt"
	CacheRestorePath      = "/api/internal/execution-evidence/cache/restore"
	CacheSavePath         = "/api/internal/execution-evidence/cache/save"
	CacheReceiptPath      = "/api/internal/execution-evidence/cache/receipt"
	ArtifactPlanPath      = "/api/internal/execution-evidence/artifacts/plan"
	ArtifactScopePath     = "/api/internal/execution-evidence/artifacts/scope"
	ArtifactAdmitPath     = "/api/internal/execution-evidence/artifacts/admit"
	ArtifactUploadPath    = "/api/internal/execution-evidence/artifacts/upload"
	ArtifactAckPath       = "/api/internal/execution-evidence/artifacts/ack"
	ArtifactSealPath      = "/api/internal/execution-evidence/artifacts/seal"
	ArtifactFailPath      = "/api/internal/execution-evidence/artifacts/fail"
	ArtifactUploadHeader  = "Coyote-Artifact-Upload"
	MaxArtifactMetadata   = 32 * 1024
	MaxArtifactScope      = domain.MaxExecutionArtifactScopeBytes
	CacheRequestHeader    = "Coyote-Cache-Request"
	UploadDigestHeader    = "Coyote-Upload-Sha256"
	ArchiveMetadataHeader = "Coyote-Archive-Metadata"
	TransferLimit         = 10 * time.Minute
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

type CacheRequest struct {
	Component     string `json:"component"`
	Key           string `json:"key"`
	PublicationID string `json:"publication_id,omitempty"`
	Digest        string `json:"digest,omitempty"`
	Size          int64  `json:"size,omitempty"`
}

type CachePlan struct {
	Config     domain.StepCacheConfig `json:"config"`
	Image      string                 `json:"image"`
	WorkingDir string                 `json:"working_dir"`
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
			TLSClientConfig: tlsConfig, TLSHandshakeTimeout: 5 * time.Second, MaxIdleConns: 1, MaxConnsPerHost: 1, IdleConnTimeout: 30 * time.Second,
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

func (c *Client) ReportOperation(ctx context.Context, capability string, fact domain.ExecutionEvidenceFact) error {
	return c.post(ctx, OperationPath, capability, fact, nil)
}

func (c *Client) OpenWorkspacePreparation(ctx context.Context, capability string) (*http.Response, error) {
	return c.transfer(ctx, WorkspacePreparePath, capability, "", nil, nil)
}

func (c *Client) WorkspacePublication(ctx context.Context, capability, digest string, archive io.Reader) (domain.WorkspaceRevision, error) {
	path := WorkspaceReceiptPath
	if archive != nil {
		path = WorkspacePublishPath
	}
	response, err := c.transfer(ctx, path, capability, digest, archive, nil)
	if err != nil {
		return domain.WorkspaceRevision{}, err
	}
	defer func() { _ = response.Body.Close() }()
	var revision domain.WorkspaceRevision
	err = json.NewDecoder(io.LimitReader(response.Body, MaxPayload)).Decode(&revision)
	return revision, err
}

func (c *Client) OpenCacheRestore(ctx context.Context, capability string, payload CacheRequest) (*http.Response, error) {
	return c.transfer(ctx, CacheRestorePath, capability, "", nil, &payload)
}

func (c *Client) CachePublication(ctx context.Context, capability string, payload CacheRequest, archive io.Reader) (domain.ExecutionEvidenceFact, error) {
	path := CacheReceiptPath
	if archive != nil {
		path = CacheSavePath
	}
	var fact domain.ExecutionEvidenceFact
	response, err := c.transfer(ctx, path, capability, "", archive, &payload)
	if err != nil {
		return fact, err
	}
	defer func() { _ = response.Body.Close() }()
	err = json.NewDecoder(io.LimitReader(response.Body, MaxPayload)).Decode(&fact)
	if err == nil && (!fact.Valid() || fact.Operation != domain.EvidenceCacheSave || fact.Component != payload.Component || fact.CacheKey != payload.Key ||
		fact.InputDigest != payload.Digest || fact.CacheClaimDigest != domain.ExecutionJobClaimDigest(payload.PublicationID)) {
		err = errors.New("execution evidence returned an unrelated cache publication receipt")
	}
	return fact, err
}

func (c *Client) transfer(ctx context.Context, path, token, digest string, body io.Reader, cache *CacheRequest) (*http.Response, error) {
	if cache != nil {
		return c.transferWithMetadata(ctx, path, token, digest, body, CacheRequestHeader, cache, cache.Size)
	}
	return c.transferWithMetadata(ctx, path, token, digest, body, "", nil, 0)
}

func (c *Client) ArtifactPlan(ctx context.Context, token string) (domain.ExecutionArtifactPlan, error) {
	var plan domain.ExecutionArtifactPlan
	err := c.post(ctx, ArtifactPlanPath, token, struct{}{}, &plan)
	return plan, err
}

func (c *Client) ArtifactScope(ctx context.Context, token string, request domain.ExecutionArtifactScopeRequest) (domain.ExecutionArtifactScope, error) {
	var scope domain.ExecutionArtifactScope
	err := c.postJSON(ctx, ArtifactScopePath, token, request, &scope, MaxArtifactScope)
	return scope, err
}

func (c *Client) ArtifactAdmit(ctx context.Context, token string, upload domain.ExecutionArtifactUpload) error {
	return c.post(ctx, ArtifactAdmitPath, token, upload, nil)
}

func (c *Client) ArtifactAck(ctx context.Context, token string, upload domain.ExecutionArtifactUpload) (domain.ExecutionArtifactAck, error) {
	var ack domain.ExecutionArtifactAck
	err := c.postJSON(ctx, ArtifactAckPath, token, upload, &ack, MaxArtifactMetadata)
	return ack, err
}

func (c *Client) ArtifactUpload(ctx context.Context, token string, upload domain.ExecutionArtifactUpload, source io.Reader) (domain.ExecutionArtifactAck, error) {
	var ack domain.ExecutionArtifactAck
	if upload.Size == 0 {
		source = http.NoBody
	}
	response, err := c.transferWithMetadata(ctx, ArtifactUploadPath, token, "", source, ArtifactUploadHeader, upload, upload.Size)
	if err != nil {
		return ack, err
	}
	defer func() { _ = response.Body.Close() }()
	err = json.NewDecoder(io.LimitReader(response.Body, MaxArtifactMetadata)).Decode(&ack)
	return ack, err
}

func (c *Client) ArtifactSeal(ctx context.Context, token string, seal domain.ExecutionArtifactSeal) error {
	return c.post(ctx, ArtifactSealPath, token, seal, nil)
}

func (c *Client) ArtifactFail(ctx context.Context, token string, scope domain.ExecutionArtifactScopeRef) error {
	return c.post(ctx, ArtifactFailPath, token, scope, nil)
}

func (c *Client) transferWithMetadata(ctx context.Context, path, token, digest string, body io.Reader, header string, metadata any, size int64) (*http.Response, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("execution evidence transfer requires a deadline")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set(UploadDigestHeader, digest)
	request.Header.Set("Content-Type", "application/octet-stream")
	if header != "" {
		encoded, encodeErr := json.Marshal(metadata)
		if encodeErr != nil {
			return nil, encodeErr
		}
		request.Header.Set(header, string(encoded))
		if body != nil {
			request.ContentLength = size
		}
	}
	client := *c.client
	client.Timeout = 0
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusOK {
		return response, nil
	}
	defer func() { _ = response.Body.Close() }()
	return nil, readStatusError(response)
}

func (c *Client) post(ctx context.Context, path, token string, payload, result any) error {
	return c.postJSON(ctx, path, token, payload, result, MaxPayload)
}

func (c *Client) postJSON(ctx context.Context, path, token string, payload, result any, limit int64) error {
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
	if (result == nil && response.StatusCode == http.StatusNoContent) || (result != nil && response.StatusCode == http.StatusOK) {
		if result == nil {
			return nil
		}
		var body io.Reader = response.Body
		if limit > 0 {
			body = io.LimitReader(body, limit)
		}
		return json.NewDecoder(body).Decode(result)
	}
	return readStatusError(response)
}

func readStatusError(response *http.Response) error {
	status := &StatusError{Status: response.StatusCode, Code: "request_rejected"}
	_ = json.NewDecoder(io.LimitReader(response.Body, MaxPayload)).Decode(status)
	return status
}

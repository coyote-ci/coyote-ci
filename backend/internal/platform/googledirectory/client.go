package googledirectory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

const (
	Provider = "google_workspace"
	endpoint = "https://admin.googleapis.com/admin/directory/v1/"
	maxPages = 20
	maxBody  = 256 << 10
)

var immutableID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)

type Client struct {
	registration auth.OIDCRegistration
	scope        domain.DirectoryScope
	http         *http.Client
}

func New(registration auth.OIDCRegistration, client *http.Client) (*Client, error) {
	id, tenant := registration.DirectoryRegistration()
	if tenant == "" || client == nil {
		return nil, errors.New("directory access for Google Workspace requires a tenant-pinned OIDC registration and delegated HTTP client")
	}
	bounded := *client
	bounded.Timeout = 5 * time.Second
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{registration: registration, scope: domain.DirectoryScope{RegistrationID: id, Provider: Provider, TenantID: tenant}, http: &bounded}, nil
}

func (client *Client) Scope() domain.DirectoryScope { return client.scope }

func (client *Client) Observe(ctx context.Context, attempt domain.DirectoryAttempt) domain.DirectoryObservation {
	binding := auth.OIDCBinding{Issuer: attempt.Issuer, Subject: attempt.Subject}
	if attempt.Mapping.DirectoryScope != client.scope || !client.registration.AcceptsDirectoryBinding(binding) ||
		!immutableID.MatchString(binding.Subject) || !immutableID.MatchString(attempt.Mapping.GroupID) {
		return unknown(domain.DirectoryIdentityUnverified)
	}
	var user struct {
		ID         string `json:"id"`
		CustomerID string `json:"customerId"`
		Suspended  *bool  `json:"suspended"`
		Archived   *bool  `json:"archived"`
	}
	status, reason := client.get(ctx, "users/"+binding.Subject, url.Values{
		"viewType": {"admin_view"}, "fields": {"id,customerId,suspended,archived"},
	}, &user)
	if status == http.StatusNotFound {
		return client.observeDeleted(ctx, binding)
	}
	if reason != "" {
		return unknown(reason)
	}
	if user.ID != binding.Subject || user.CustomerID == "" {
		return unknown(domain.DirectoryIdentityUnverified)
	}
	if user.CustomerID != client.scope.TenantID {
		return absent(domain.DirectoryWrongTenant)
	}
	link := auth.VerifiedDirectoryLink{OIDC: binding, Directory: auth.DirectoryIdentity{
		RegistrationID: client.scope.RegistrationID, TenantID: user.CustomerID, Subject: user.ID,
	}}
	if _, linkErr := client.registration.AssociateDirectoryIdentity(binding, link); linkErr != nil {
		return unknown(domain.DirectoryIdentityUnverified)
	}
	if user.Suspended != nil && *user.Suspended {
		return absent(domain.DirectorySuspended)
	}
	if user.Archived != nil && *user.Archived {
		return absent(domain.DirectoryArchived)
	}
	if user.Suspended == nil || user.Archived == nil {
		return unknown(domain.DirectoryIncomplete)
	}

	group := attempt.Mapping.GroupID
	verified, reason := client.scan(ctx, "groups", "groups", url.Values{
		"customer": {client.scope.TenantID}, "fields": {"kind,etag,nextPageToken,groups(id)"},
	}, group, false, true)
	if reason != "" {
		return unknown(reason)
	}
	if !verified {
		return unknown(domain.DirectoryGroupUnverified)
	}
	present, reason := client.scan(ctx, "groups/"+group+"/members", "members", url.Values{
		"includeDerivedMembership": {"false"}, "fields": {"kind,etag,nextPageToken,members(id,type)"},
	}, user.ID, true, false)
	if reason != "" {
		return unknown(reason)
	}
	if present {
		return domain.DirectoryObservation{Verdict: domain.DirectoryPresent}
	}
	return absent("")
}

func (client *Client) observeDeleted(ctx context.Context, binding auth.OIDCBinding) domain.DirectoryObservation {
	found, reason := client.scan(ctx, "users", "users", url.Values{
		"customer": {client.scope.TenantID}, "showDeleted": {"true"}, "fields": {"kind,etag,nextPageToken,users(id)"},
	}, binding.Subject, false, true)
	if reason != "" {
		return unknown(reason)
	}
	if !found {
		return unknown(domain.DirectoryIdentityUnverified)
	}
	link := auth.VerifiedDirectoryLink{OIDC: binding, Directory: auth.DirectoryIdentity{
		RegistrationID: client.scope.RegistrationID, TenantID: client.scope.TenantID, Subject: binding.Subject,
	}}
	if _, linkErr := client.registration.AssociateDirectoryIdentity(binding, link); linkErr != nil {
		return unknown(domain.DirectoryIdentityUnverified)
	}
	return absent(domain.DirectoryDeleted)
}

func (client *Client) scan(ctx context.Context, path, collection string, query url.Values, id string, members, stopOnMatch bool) (bool, domain.DirectoryReason) {
	query.Set("maxResults", "200")
	seen := make(map[string]bool)
	found := false
	for range maxPages {
		var page map[string]json.RawMessage
		if _, reason := client.get(ctx, path, query, &page); reason != "" {
			return false, reason
		}
		var kind, etag, next string
		if json.Unmarshal(page["kind"], &kind) != nil || kind != "admin#directory#"+collection ||
			json.Unmarshal(page["etag"], &etag) != nil || etag == "" {
			return false, domain.DirectoryIncomplete
		}
		if token, ok := page["nextPageToken"]; ok && (bytes.Equal(token, []byte("null")) || json.Unmarshal(token, &next) != nil) {
			return false, domain.DirectoryIncomplete
		}
		var entries []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}
		if entriesJSON, ok := page[collection]; ok {
			if json.Unmarshal(entriesJSON, &entries) != nil || entries == nil || len(entries) > 200 {
				return false, domain.DirectoryIncomplete
			}
		} else if next != "" {
			return false, domain.DirectoryIncomplete
		}
		for _, entry := range entries {
			if !immutableID.MatchString(entry.ID) {
				return false, domain.DirectoryIncomplete
			}
			if members {
				switch entry.Type {
				case "USER":
				case "GROUP", "CUSTOMER":
					continue
				default:
					return false, domain.DirectoryIncomplete
				}
			}
			found = found || entry.ID == id
		}
		if next != "" && seen[next] {
			return false, domain.DirectoryIncomplete
		}
		if next == "" || (found && stopOnMatch) {
			return found, ""
		}
		seen[next] = true
		query.Set("pageToken", next)
	}
	return false, domain.DirectoryIncomplete
}

func (client *Client) get(ctx context.Context, path string, query url.Values, result any) (int, domain.DirectoryReason) {
	for attempt := range 2 {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+path+"?"+query.Encode(), nil)
		if err != nil {
			return 0, domain.DirectoryAPIFailure
		}
		response, requestErr := client.http.Do(request)
		if requestErr != nil {
			return 0, domain.DirectoryAPIFailure
		}
		status := response.StatusCode
		if status == http.StatusOK {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
			_ = response.Body.Close()
			if readErr != nil || len(body) > maxBody || json.Unmarshal(body, result) != nil {
				return status, domain.DirectoryIncomplete
			}
			return status, ""
		}
		_ = response.Body.Close()
		if attempt != 0 || response.Header.Get("Retry-After") != "" || (status != http.StatusTooManyRequests && status < 500) {
			return status, domain.DirectoryAPIFailure
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return status, domain.DirectoryAPIFailure
		case <-timer.C:
		}
	}
	return 0, domain.DirectoryAPIFailure
}

func unknown(reason domain.DirectoryReason) domain.DirectoryObservation {
	return domain.DirectoryObservation{Verdict: domain.DirectoryUnknown, Reason: reason}
}

func absent(reason domain.DirectoryReason) domain.DirectoryObservation {
	return domain.DirectoryObservation{Verdict: domain.DirectoryAbsent, Reason: reason}
}

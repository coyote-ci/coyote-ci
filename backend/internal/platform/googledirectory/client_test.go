package googledirectory

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (transport fixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestGoogleDirectoryObserve(t *testing.T) {
	const eligible = `{"id":"123456","customerId":"Ctenant","suspended":false,"archived":false}`
	const group = `{"kind":"admin#directory#groups","etag":"etag","groups":[{"id":"groupID"}]}`
	const empty = `{"kind":"admin#directory#members","etag":"etag"}`
	const direct = `{"kind":"admin#directory#members","etag":"etag","members":[{"type":"USER","id":"123456"}]}`
	const nested = `{"kind":"admin#directory#members","etag":"etag","members":[{"type":"GROUP","id":"123456"},{"type":"CUSTOMER","id":"Ctenant"}]}`
	const memberNext = `{"kind":"admin#directory#members","etag":"etag","members":[{"type":"USER","id":"different"}],"nextPageToken":"more"}`
	const groupNext = `{"kind":"admin#directory#groups","etag":"etag","groups":[{"id":"other"}],"nextPageToken":"more"}`
	const deleted = `{"kind":"admin#directory#users","etag":"etag","users":[{"id":"123456"}]}`
	type reply struct {
		path  string
		page  string
		body  string
		code  int
		retry string
	}
	user := reply{path: "users/123456", body: eligible}
	groups := reply{path: "groups", body: group}
	members := func(body string) reply { return reply{path: "groups/groupID/members", body: body} }
	userReply := func(body string) reply { return reply{path: "users/123456", body: body} }
	missing := reply{path: user.path, code: http.StatusNotFound}
	denied := reply{path: "groups/groupID/members", code: http.StatusForbidden}
	failed := reply{path: denied.path, page: "more", code: http.StatusServiceUnavailable}
	throttled := reply{path: denied.path, code: http.StatusTooManyRequests, retry: "3600"}
	for _, test := range []struct {
		name    string
		replies []reply
		verdict domain.DirectoryVerdict
		reason  domain.DirectoryReason
	}{
		{"immutable subject, tenant and direct user", []reply{user, groups, members(direct)}, domain.DirectoryPresent, ""},
		{"wrong immutable user", []reply{userReply(strings.Replace(eligible, "123456", "654321", 1))}, domain.DirectoryUnknown, domain.DirectoryIdentityUnverified},
		{"wrong user tenant", []reply{userReply(strings.Replace(eligible, "Ctenant", "Cother", 1))}, domain.DirectoryAbsent, domain.DirectoryWrongTenant},
		{"wrong group tenant or insufficient group visibility", []reply{user, {path: groups.path, body: strings.Replace(group, "groupID", "different", 1)}}, domain.DirectoryUnknown, domain.DirectoryGroupUnverified},
		{"suspended", []reply{userReply(strings.Replace(eligible, `"suspended":false`, `"suspended":true`, 1))}, domain.DirectoryAbsent, domain.DirectorySuspended},
		{"archived", []reply{userReply(strings.Replace(eligible, `"archived":false`, `"archived":true`, 1))}, domain.DirectoryAbsent, domain.DirectoryArchived},
		{"incomplete eligibility", []reply{userReply(strings.Replace(eligible, `,"archived":false`, "", 1))}, domain.DirectoryUnknown, domain.DirectoryIncomplete},
		{"verified deletion", []reply{missing, {path: "users", body: deleted}}, domain.DirectoryAbsent, domain.DirectoryDeleted},
		{"ambiguous not found", []reply{missing, {path: "users", body: strings.Replace(deleted, "123456", "654321", 1)}}, domain.DirectoryUnknown, domain.DirectoryIdentityUnverified},
		{"nested and customer entries ignored", []reply{user, groups, members(nested)}, domain.DirectoryAbsent, ""},
		{"complete empty", []reply{user, groups, members(empty)}, domain.DirectoryAbsent, ""},
		{"not a list", []reply{user, groups, members(`{}`)}, domain.DirectoryUnknown, domain.DirectoryIncomplete},
		{"explicit null membership", []reply{user, groups, members(`{"kind":"admin#directory#members","etag":"etag","members":null}`)}, domain.DirectoryUnknown, domain.DirectoryIncomplete},
		{"incomplete member ID", []reply{user, groups, members(`{"kind":"admin#directory#members","etag":"etag","members":[{"type":"USER","email":"person@example.test"}]}`)}, domain.DirectoryUnknown, domain.DirectoryIncomplete},
		{"insufficient membership visibility", []reply{user, groups, denied}, domain.DirectoryUnknown, domain.DirectoryAPIFailure},
		{"paginated group proof and membership", []reply{user, {path: groups.path, body: groupNext}, {path: groups.path, page: "more", body: group}, members(memberNext), {path: denied.path, page: "more", body: direct}}, domain.DirectoryPresent, ""},
		{"final page proves absence", []reply{user, groups, members(memberNext), {path: denied.path, page: "more", body: empty}}, domain.DirectoryAbsent, ""},
		{"incomplete after a hit", []reply{user, groups, members(strings.Replace(memberNext, "different", "123456", 1)), failed, failed}, domain.DirectoryUnknown, domain.DirectoryAPIFailure},
		{"repeated cursor", []reply{user, groups, members(memberNext), {path: denied.path, page: "more", body: memberNext}}, domain.DirectoryUnknown, domain.DirectoryIncomplete},
		{"retry after not followed inline", []reply{user, groups, throttled}, domain.DirectoryUnknown, domain.DirectoryAPIFailure},
		{"oversized body", []reply{user, groups, members(strings.Repeat(" ", maxBody) + empty)}, domain.DirectoryUnknown, domain.DirectoryIncomplete},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			client, attempt := googleDirectoryFixture(t, func(request *http.Request) (*http.Response, error) {
				if requests >= len(test.replies) {
					t.Fatalf("unexpected API request: %s", request.URL)
				}
				fixture := test.replies[requests]
				requests++
				path := strings.TrimPrefix(request.URL.Path, "/admin/directory/v1/")
				query := request.URL.Query()
				if request.Method != http.MethodGet || request.URL.Host != "admin.googleapis.com" || path != fixture.path || query.Get("pageToken") != fixture.page {
					t.Fatalf("request %s, expected %s page %q", request.URL, fixture.path, fixture.page)
				}
				switch path {
				case "groups", "users":
					if query.Get("customer") != "Ctenant" || query.Has("userKey") || query.Has("domain") || (path == "users" && query.Get("showDeleted") != "true") {
						t.Fatalf("missing exact customer or deletion filter: %s", request.URL)
					}
				case "groups/groupID/members":
					if query.Get("includeDerivedMembership") != "false" || query.Has("roles") || query.Get("maxResults") != "200" {
						t.Fatalf("invalid membership filters: %s", request.URL)
					}
				case "users/123456":
					if query.Get("viewType") != "admin_view" || strings.Contains(query.Get("fields"), "email") {
						t.Fatalf("invalid user projection: %s", request.URL)
					}
				}
				status := fixture.code
				if status == 0 {
					status = http.StatusOK
				}
				response := &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(fixture.body)), Header: make(http.Header)}
				if fixture.retry != "" {
					response.Header.Set("Retry-After", fixture.retry)
				}
				return response, nil
			})
			got := client.Observe(t.Context(), attempt)
			if got.Verdict != test.verdict || got.Reason != test.reason || requests != len(test.replies) {
				t.Fatalf("observation=%+v requests=%d, want %v/%s and %d requests", got, requests, test.verdict, test.reason, len(test.replies))
			}
		})
	}
}

func TestGoogleDirectoryBoundsAndUnboundIdentity(t *testing.T) {
	requests := 0
	client, attempt := googleDirectoryFixture(t, func(request *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
			`{"kind":"admin#directory#members","etag":"etag","members":[],"nextPageToken":"page%d"}`, requests)))}, nil
	})
	if _, reason := client.scan(t.Context(), "groups/groupID/members", "members", make(map[string][]string), "123456", true, false); reason != domain.DirectoryIncomplete || requests != maxPages {
		t.Fatalf("pagination bound: %s after %d requests", reason, requests)
	}
	for _, unbound := range []struct{ issuer, subject string }{{"https://other.example", "123456"}, {attempt.Issuer, "person@example.test"}, {attempt.Issuer, ""}} {
		attempt.Issuer, attempt.Subject = unbound.issuer, unbound.subject
		if result := client.Observe(t.Context(), attempt); result.Reason != domain.DirectoryIdentityUnverified || requests != maxPages {
			t.Fatalf("unverified binding produced an API call: %+v", result)
		}
	}
	client, attempt = googleDirectoryFixture(t, func(request *http.Request) (*http.Response, error) {
		<-request.Context().Done()
		return nil, request.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if result := client.Observe(ctx, attempt); result.Reason != domain.DirectoryAPIFailure {
		t.Fatalf("canceled request did not report unknown: %+v", result)
	}
}

func googleDirectoryFixture(t *testing.T, transport fixtureTransport) (*Client, domain.DirectoryAttempt) {
	t.Helper()
	registration, err := auth.NewOIDCRegistration(auth.OIDCRegistrationConfig{
		ID: "workspace", IssuerURL: "https://accounts.google.com", GoogleHostedDomain: "example.test", DirectoryTenantID: "Ctenant",
	})
	if err != nil {
		t.Fatal(err)
	}
	client, clientErr := New(registration, &http.Client{Transport: transport})
	if clientErr != nil {
		t.Fatal(clientErr)
	}
	return client, domain.DirectoryAttempt{
		Mapping: domain.DirectoryMapping{DirectoryScope: client.Scope(), GroupID: "groupID"},
		Issuer:  "accounts.google.com", Subject: "123456",
	}
}

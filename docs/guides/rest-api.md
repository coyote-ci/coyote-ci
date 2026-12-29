# Integrate with the Coyote CI REST API

Use the REST API to discover saved jobs, submit a build for committed source, inspect its execution, and retrieve artifacts and application release records. Use the [CLI reference](../reference/cli.md) or [exact-SHA agent workflow](agent-workflows.md) when you do not need to implement an HTTP client.

For an MCP-compatible coding agent investigating a known build or artifact, see the [read-only MCP integration guide](mcp.md). MCP does not replace REST discovery, build submission, live logs, or downloads.

## Discover an instance and its contract

Use the instance URL supplied by your operator, such as `https://ci.example.com`. It is the same public origin as the UI; omit the trailing slash. The API base path is `/api`, not `/api/v1`. Prefer HTTPS for authenticated requests. `GET /healthz` (also `/api/healthz`) is a liveness probe, not proof that your credential can use the API.

| Resource | Purpose |
| --- | --- |
| `GET /api/info` | Reports `data.version`, `data.api_version`, and, when available, `data.commit` and `data.build_date`. With authentication configured, use a valid identity. A human PAT needs no operation scope. |
| `GET /api/me` | Reports the caller's identity when identity routes are configured. A human PAT needs no operation scope; this is not a service-account introspection endpoint. |
| `GET /api/auth/config` | Public browser authentication configuration, when registered: `data.auth_mode`, `data.login_url`, and optional provider entries. Omit the bearer header. This does not describe workload permissions or deployment feature switches. |
| `/swagger/` | Interactive Swagger UI on the server. Use the same public origin (or ask your operator if the proxy does not expose it). |
| `/swagger/doc.json` | Machine-readable Swagger document served by the instance. |
| [swagger.json](../../backend/docs/swagger.json) and [swagger.yaml](../../backend/docs/swagger.yaml) | Checked-in copies for offline inspection, tooling, and release comparison. |

The contract uses [Swagger 2.0](https://swagger.io/specification/v2/), not OpenAPI 3. The current API version value is `0.1`; it is not the application release version. Use the installed instance's document first. For an offline copy, select the Coyote CI Git tag matching `data.version` (see [Coyote CI releases](../releases.md)), then open the two contract files at that tag. For a custom or development build, use the matching source commit if reported, or obtain the contract from the operator. Do not assume the default branch matches your server.

In Swagger UI, expand an operation to see its method, parameters, and response schemas. In the document, append each key under `paths` to `basePath`. Within a path, inspect the method's `parameters` (`path`, `query`, or `body`), `consumes`, `produces`, and `responses` by status. Follow local `$ref` values such as `#/definitions/api.BuildEnvelope` into `definitions` and then into nested schemas. For example, with a matching contract on disk:

```bash
jq '.paths["/builds"].post | {parameters, consumes, produces, responses}' swagger.json
jq '.definitions["api.BuildEnvelope"]' swagger.json
```

Swagger describes generated request and response shapes, not the complete registered route set or authorization policy. There is no bearer security definition, and authorization failures and some runtime response shapes are missing or incomplete. Do not treat absence from Swagger as proof that a route does not exist. Equally, a listed operation is not a grant. `/api/info` does not currently populate a machine-readable capability list; use the matching release docs, deployment configuration, and authorized read requests to confirm availability. Do not probe by sending mutations.

## Choose an identity

For deployment and credential setup, see [authentication configuration](authentication.md) and [identity administration](identity-administration.md#issue-rotate-and-revoke-credentials). Use the route and scope requirements below to choose the smallest grant that works.

- **Human OIDC session:** The browser follows `/auth/login` and the provider callback and then uses Coyote's signed, HTTP-only session cookie. This is not a password grant or support for sending an IdP access token to the API. The human must be provisioned, approved for first binding where required, and active. Use the UI for administrative workflows; protected browser mutations can require same-origin evidence.
- **Trusted authenticating proxy (`AUTH_MODE=header`):** The proxy authenticates a human, strips inbound identity headers, and sets `X-Coyote-User-Email` and `X-Coyote-User-Name` itself. The backend must not be directly reachable by untrusted clients. The mapped human must already be active. A client must not set these headers to impersonate a user. This is an interactive identity for supported workflows, but is not a substitute for OIDC-only service-account administration.
- **Human personal access token (PAT):** Send `Authorization: Bearer <token>` over HTTPS. Every request is limited by the operation's identity allowlist, the selected scopes, and the active owner's current global and project roles. Disabling the owner or revoking the token blocks access; an expired token is not valid. Even an administrator's PAT cannot use interactive-only routes. The raw token is only shown at creation. See [API tokens and scope grants](../../backend/docs/api-tokens.md).
- **Service-account credential:** Also uses a bearer header, but is not a human PAT. The instance must enable service-account credentials (`COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED`, off by default), the account must be active, and the credential must be valid, unexpired, and unrevoked. Each read requires the exact `viewer` grant on the authoritative project plus all required scopes. Disabling an account revokes its credentials; reactivation does not restore them. See [service-account credentials](../../backend/docs/service-account-credentials.md).
- **Local evaluation (`AUTH_MODE=disabled`):** With no bearer header, ordinary local workflows use a synthetic administrator. Use only on an isolated evaluation instance. This mode does not exercise production authorization, enable machine credentials, or satisfy endpoints that require a real human identity.

For deployment, session invalidation, and provisioning details, see [Identity, sessions and access](../../backend/README.md#identity-sessions-and-access). On authenticated resource routes, a human project `viewer` can read, a `maintainer` can also manage saved jobs and run or cancel builds, and an `owner` can also update the project and manage members. An active human global `admin` can bypass ordinary project grants, not PAT scope checks or identity-type restrictions. Public browsing, where configured, has a separate `/api/public` surface with deliberately limited responses; a public project does not grant access to its full authenticated API. Ask for the narrow role and scopes needed for the task, not a global administrator token.

### Permissions for common workflows

Paths below are relative to `/api`. The interactive column is the minimum human role in an authenticated deployment. A PAT needs that role **and** the listed scopes; machine reads instead use the exact viewer grant described above. `+` means both scopes are required. Detailed requirements for each response are also in the [PAT projections](../../backend/docs/api-tokens.md#response-projections) and [machine read policy](../../backend/docs/service-account-credentials.md#read-operations).

| Workflow and operations | Interactive identity | Human PAT scopes | Service-account credential |
| --- | --- | --- | --- |
| List projects and saved jobs; resolve a job by project and name; read project/job detail (`GET /projects`, `/projects/{id}/jobs`, `/jobs`, `/jobs/resolve`, `/projects/{id}`, `/jobs/{jobID}`) | Viewer; lists filter by access | `project:read` | Only known-ID project and job detail, `build:read`; no lists or resolve |
| Read authored job configuration (`GET /jobs/{jobID}`) | Viewer | No authored configuration; identity-only projection | No authored configuration; limited identity and source metadata |
| Inspect builds, job build history, steps, queue and artifact-trigger diagnostics (`GET /builds`, `/jobs/{jobID}/builds`, `/builds/{buildID}`, `/builds/{buildID}/steps`, `/queue`, `/builds/{buildID}/artifact-triggers`) | Viewer; lists filter by access | `build:read` | Only known-ID build detail, `build:read`; no steps, queue, lists or diagnostics |
| Submit a saved job or replay a terminal build (`POST /jobs/{jobID}/run`, `/builds/{buildID}/rerun`) | Maintainer | `build:run` | No |
| Cancel a build (`POST /builds/{buildID}/cancel`) | Maintainer | `build:cancel` | No |
| Read persisted build/step logs or stream step logs (`GET /builds/{buildID}/logs`, `/builds/{buildID}/steps/{stepIndex}/logs` and `/logs/stream` under the same step) | Viewer | `build:logs` | No |
| Browse, inspect, and download artifacts (`GET /artifacts`, `/artifacts/catalog`, `/artifacts/{artifactID}`, `/builds/{buildID}/artifacts` and `/builds/{buildID}/artifacts/{artifactID}/download`) | Viewer | `artifact:read` | Only known-ID detail and matching build/artifact download, `artifact:read` |
| Read version tags (`GET /artifacts/{artifactID}/version-tags`, `/jobs/{jobID}/version-tags`, `/managed-image-versions/{id}/version-tags`) | Viewer | `artifact:read` for artifact tags; `build:read` + `artifact:read` for job and managed-image tags | Only known-job version-tag read, `build:read` + `artifact:read`; immutable artifact bindings only. Artifact detail can include matching immutable tags |
| Assign versions or promote channels (`POST /jobs/{jobID}/version-tags`, `/application-releases/{releaseID}/channels/stable`) | Maintainer | `version:assign` for immutable assignment, `channel:promote` for channel assignment/movement or stable promotion; mixed effects require both | No |
| Inspect application releases (`GET /builds/{buildID}/application-release`, `/application-releases/{releaseID}`) | Viewer | `build:read` + `artifact:read` | No |
| Create/update a saved job (`POST /jobs`, `PUT /jobs/{jobID}`) | Maintainer | No | No |
| Discover project SCM connections and installation repositories (`GET /projects/{id}/scm/connections`, `GET /projects/{id}/scm/connections/{connectionID}/repositories`) | Maintainer; only explicitly granted connections | No | No |
| Administer SCM registrations, connections, or repositories (`/settings/scm/...`); create/delete projects | Global admin; project update is owner or global admin | No | No |
| Administer identity and credentials | Global admin for user and source credential administration; owner for project membership changes; human manages their own PATs. Service-account and machine credential administration specifically requires an active human OIDC global admin | No, including own PAT management | No |

PAT job responses omit repository and pipeline configuration, even when the owner is a maintainer. PAT build and step responses omit authored commands, environment and raw output; diagnostic objects and notices are sanitized. Artifact-trigger diagnostics show only minimal delivery information for readable consumer projects. Artifact metadata omits storage locators and detailed provenance; application release reads omit failure text and execution links. Read logs separately with `build:logs`, and treat log content as sensitive.

Machine responses are narrower still: they omit pipeline contents, execution internals and unrelated provenance. Job and build repository URLs are stripped of user info, query strings and fragments. Obtain allowed IDs from a trusted upstream workflow; a known ID never substitutes for the project grant. A download must name the artifact and the build that owns it. Do not enumerate IDs or assume `404` is the only response to inaccessible resources: collection results can be filtered, direct human reads can return `403`, and narrower projections can omit related data.

## Manage authentication providers

These operations use native browser sessions. Ordinary global administrators manage the eligible catalog in application mode; the dedicated local recovery administrator has only the [restricted setup and repair workflow](../../deploy/docs/native-authentication.md). Trusted headers, PATs, and service-account credentials are not accepted. Mutations require same-origin evidence. Responses are `no-store`. **Auth Providers** exposes the same lifecycle in the browser.

| Method and path (relative to `/api`) | Result |
| --- | --- |
| `GET /admin/auth/providers` | Ordered catalog, default provider, owner, mode, revision, safe settings, qualified callback URLs where available, and recovery and write status. Ordinary OAuth is not available in deployment or recovery. |
| `GET /admin/auth/providers/revisions` | Up to 20 historical application revisions with nonsecret settings. Optional `before` is an exclusive revision cursor. |
| `POST /admin/auth/providers/verifications` | Stage `activate_catalog` with `providers`, `upsert_provider` with `provider`, `restore_revision` with `historical_revision`, or local `repair_catalog`. Returns the operation ID, expiry, and per-provider verification status. |
| `POST /admin/auth/providers/verifications/{id}/providers/{provider_id}/authorize` | Set a temporary browser-binding cookie and return `authorization_url`. Navigate to it in the initiating browser; it is not an API bearer credential. |
| `GET /admin/auth/providers/verifications/{id}` | Read the initiating administrator's operation and proof status. No OAuth tokens or tested identity details are returned. |
| `PATCH /admin/auth/providers` | Submit `publish_verified` with `verification_id`, `reorder` with the exact `provider_ids` permutation, or `retire` with `provider_id`. The final provider cannot be retired. |

Stage and publish commands require `expected_revision`; use `0` for an application catalog that has never been published. To supply a secret, use the write-only `credentials` map, keyed by provider ID, with `{"action":"replace","client_secret":"..."}`. `keep` takes no secret. Deployment secrets are not imported, and activation requires explicitly supplied credentials. Restoration does not resurrect cleared credentials: provide a replacement wherever a required credential is no longer available. A stale revision or unusable proof yields `409`; reload the catalog and start another operation if needed. Follow the qualified callback in the initiating browser tab and use the operation status rather than inspecting or recording callback parameters.

Local recovery may stage only a complete `repair_catalog` replacement, including credentials for every provider and an exact proof of a separate eligible external administrator. It cannot reorder, retire, upsert, restore a historical revision, sign in the tested identity, or change the deployment mode. Publication can create the exact first-binding approval; only that administrator's subsequent ordinary OAuth login consumes it and binds the profile.

Each entry in `providers` reports credential verification independently: `pending`, `verified`, `failed`, or `expired`. Activation and reactivation require at least one successful test matching the initiating administrator's existing external identity. `admin_match_required` indicates when this applies; `admin_match_satisfied` is true if no match is required or a fresh successful test matched. A successful test with any other identity is still `verified`. If all providers verified but none matched when required, the operation stays `pending`, not `failed`.

`publication_eligible` reflects the current proof and catalog revision. It is false for stale and expired operations. Even when it is true, publish rechecks authorization, expiry, revision, and the tested provider endpoints, and rejects changes with `409` without consuming proof.

## Establish a first-run setup session

Only the armed, commissioned startup listener exposes `POST /api/setup/session` and `GET /api/setup/session`. Use the canonical HTTPS origin and do not send credentials in the URL. POST a JSON object with one `code` field and the exact same `Origin`. A successful response is `204` and sets the `__Host-coyote-setup` cookie. GET with that cookie returns `200` and `expires_at` for a currently valid session. The cookie does not authenticate any ordinary route, and ordinary login, recovery, PAT, and machine credentials do not authenticate these routes.

Invalid, expired, consumed, and replaced credentials get the same `401`. A trust check failure gets `403`; a throttled request gets `429` and `Retry-After`. The startup listener rejects requests if setup authority is unavailable; once normal runtime starts, these routes are not mounted. Do not record setup request bodies or cookie headers. See [operator code issuance and replacement](../../deploy/docs/native-authentication.md#obtain-or-replace-a-first-run-setup-code).

## HTTP conventions

Send `Content-Type: application/json` for JSON request bodies and `Accept: application/json` for JSON responses. Some operations accept no body, including cancel and replay. Successful JSON resource responses generally wrap the resource in `{"data": ...}`; collections can be nested, such as `.data.projects`, `.data.jobs`, and `.data.builds`. Check the status as well as the body: a saved-job run returns `201 Created`, reads and build replay/cancel return `200 OK`, and some administration operations return `204 No Content`. Health responses are not resource envelopes. Artifact downloads are bytes, not JSON, and live logs are `text/event-stream`.

Handled API errors generally use `{"error":{"code":"invalid_request","message":"invalid request body"}}`. Branch on HTTP status and `error.code`, not the human-facing message. These are representative results, not an exhaustive status list:

| Example | Status and `error.code` |
| --- | --- |
| Malformed JSON or blank `ref` on `POST /api/jobs/{jobID}/run` | `400`, `invalid_request` |
| Missing authentication in an authenticated deployment, or invalid/expired bearer on a protected operation | `401`, `unauthorized` |
| Valid PAT without `build:logs` requests step logs | `403`, `missing_token_scope` |
| PAT with `build:run` belongs to a viewer who tries to run an accessible saved job | `403`, `forbidden`; the scope does not grant maintainer access |
| Valid PAT requests job administration | `403`, `forbidden`; there is no scope for it |
| Missing build on `GET /api/builds/{buildID}` | `404`, `build_not_found` |
| Cancel requested for a terminal build | `409`, `invalid_transition` |
| Unhandled server-side failure | Usually `500`, `internal_error` when handled by the API |

Proxies, unknown routes, and intermediaries can return other statuses, empty bodies, HTML, or plain text. Handle DNS, TLS, connection failures and deadlines separately from an HTTP error response. Parse JSON only when the status and content are appropriate; ignore unknown JSON fields, tolerate absent optional or redacted fields, and reject a missing required field before acting on a response. Avoid forwarding or logging raw response bodies that may contain sensitive data. Not every `403` or `404` can be diagnosed remotely; ask the project operator to verify the identity and access.

Pagination and filtering are endpoint-specific. `GET /api/jobs` and `GET /api/builds` accept `limit` and `offset` (default 50, maximum 200); the build list also accepts `project_id` or `project_slug`. Project listing, project-specific job listing, and saved-job build history do not use that pagination contract. The artifact browse and catalog endpoints also accept `limit`, `offset`, `q`, and project and job filters; browse accepts `type`, while catalog accepts `build_id`. Do not assume a total count, continuation token, or global sort order. For build inventory, prefer a known readable project filter and bound the number of pages, since concurrent updates can shift offsets and an unfiltered page can be shortened by authorization. Log sequences are cursors, not collection offsets.

Set both a connect timeout and an overall request deadline. In a library, propagate cancellation to the HTTP request and close the response body or stream. Disconnecting or timing out stops the client's wait; it does not cancel a queued or running build. Treat unknown outcomes on mutations separately from ordinary read retries.

## Select a GitHub App repository for a saved job

Using an interactive project owner or maintainer identity, call `GET /api/projects/{id}/scm/connections` to find enabled GitHub App connections explicitly granted to the project. Then call `GET /api/projects/{id}/scm/connections/{connectionID}/repositories` to browse the installation's repositories. This is installation browsing, not global GitHub search. Both endpoints accept `page` (default `1`) and `per_page` (default `30`, maximum `100`). Follow `data.next_page` until it is `null`; an empty page has `data.items: []`.

In `POST /api/jobs`, select a discovered repository by including:

```json
{
	"scm_repository": {
		"connection_id": "0d318fa0-7de4-4039-a13f-910198b9c433",
		"provider_repository_id": "123456789"
	}
}
```

Use only one of `scm_repository`, `repository_id`, or `repository_url`. The project's grant and access to the exact GitHub repository are verified on each creation request. Coyote CI creates or reuses the canonical registration and does not accept clone URLs or other repository metadata in the selector. The other job creation fields and response are unchanged.

Invalid paging or selectors return `400`. Inaccessible SCM selections return `403` (`scm_access_denied`). Provider failures are reported without upstream response bodies: `429` (`scm_provider_rate_limited`), `503` (`scm_provider_unavailable`), or `502` (`scm_provider_invalid_response`).

## Run and inspect an exact revision

The following blocks use the same Bash session, `curl` 7.55.0 or later, and `jq`. Use a project-scoped human identity with the needed role and PAT scopes from the matrix. Use an existing credential supplied by an approved secret store, not a pasted command, prompt, or repository file. For a read-only task, leave out mutation scopes. Run only the mutations you intend and are authorized to perform.

### Connect and find the saved job

Disable tracing **before** making the secret available to the shell. The setup expects `COYOTE_TOKEN` already supplied securely. The helper unexports it, disables curl's default configuration and tracing, supplies the bearer header via stdin, verifies TLS normally, and never enables redirects. Use only a trusted instance URL supplied independently of the response data. HTTP is for a trusted loopback evaluation or test fixture only, not for sending a credential to a remote instance. Output is written to a private temporary directory; treat the contents as sensitive and remove it when finished according to your environment's retention policy.

```bash
set +x
set -o pipefail
: "${COYOTE_TOKEN:?provide an approved PAT through your secret store}"
export -n COYOTE_TOKEN
base=https://ci.example.com
api_base="${base%/}/api"
umask 077
run_dir=$(mktemp -d) || exit 1

coyote_curl() (
	set +x
	printf 'Authorization: Bearer %s\n' "$COYOTE_TOKEN" |
		curl --disable --silent --show-error --connect-timeout 5 --max-time 25 \
			--header @- "$@"
)

request() {
	local method=$1 path=$2 output=$3
	shift 3
	coyote_curl --request "$method" --output "$output" --write-out '%{http_code}' \
		"$@" "$api_base/$path"
}

json_response() {
	local expected=$1 method=$2 path=$3 output=$4 status
	shift 4
	status=$(request "$method" "$path" "$output" --header 'Accept: application/json' "$@") || return 1
	if [ "$status" != "$expected" ]; then
		printf '%s: HTTP %s (expected %s)\n' "$method" "$status" "$expected" >&2
		jq -r '.error.code // empty' "$output" >&2 2>/dev/null || true
		return 1
	fi
	jq -e 'type == "object" and has("data")' "$output" >/dev/null
}

curl --disable --silent --show-error --fail --connect-timeout 5 --max-time 25 \
	--header 'Accept: application/json' "$api_base/auth/config" |
	jq '.data | {auth_mode, login_url}' || exit 1
json_response 200 GET info "$run_dir/info.json" || exit 1
jq '.data | {version, api_version, commit, build_date}' "$run_dir/info.json"
json_response 200 GET me "$run_dir/me.json" || exit 1
jq '.data' "$run_dir/me.json"

project_slug=demo
job_name=Proof
json_response 200 GET projects "$run_dir/projects.json" || exit 1
project_id=$(jq -er --arg slug "$project_slug" \
	'[.data.projects[] | select(.slug == $slug)] | select(length == 1) | .[0].id | strings' \
	"$run_dir/projects.json") || exit 1
json_response 200 GET "projects/$project_id/jobs" "$run_dir/jobs.json" || exit 1
job_id=$(jq -er --arg name "$job_name" \
	'[.data.jobs[] | select(.name == $name and .enabled == true)] | select(length == 1) | .[0].id | strings' \
	"$run_dir/jobs.json") || exit 1
printf 'Project: %s\nSaved job: %s\n' "$project_id" "$job_id"
```

You can also resolve by exact project and job name with `GET /api/jobs/resolve?project=...&name=...`; URL-encode both values. With a PAT, confirm repository, pipeline path and trigger settings through the job owner or UI, not by guessing from the discovery projection.

### Submit once, then reconcile if necessary

Confirm the saved job uses the intended repository and that its source fetcher can retrieve the already-pushed commit. For a complete commit/push workflow and handoff, see [Exact-SHA agent workflows](agent-workflows.md#commit-push-and-submit). A local `HEAD` or a successful push to a different repository does not establish that the job can fetch that SHA. Jobs with inline saved pipelines still use the authored pipeline configuration, not a pipeline from the submitted commit.

```bash
sha=$(git rev-parse --verify 'HEAD^{commit}') || exit 1
printf '%s\n' "$sha" > "$run_dir/requested-sha"
printf '%s\n' "$job_id" > "$run_dir/job-id"
date -u '+%Y-%m-%dT%H:%M:%SZ' > "$run_dir/submitted-at"
payload=$(jq -cn --arg ref "$sha" '{ref: $ref}') || exit 1
if ! json_response 201 POST "jobs/$job_id/run" "$run_dir/submission.json" \
		--header 'Content-Type: application/json' --data-binary "$payload" ||
	 ! build=$(jq -er '.data.id | strings | select(length > 0)' "$run_dir/submission.json"); then
	printf 'No confirmed build ID. Reconcile before another submission: %s\n' "$run_dir" >&2
	exit 1
fi
printf '%s\n' "$build" > "$run_dir/build-id"
printf 'Build: %s\n' "$build"
```

This operation has no documented idempotency key. A timeout, proxy error, interrupted response, or unexpected successful response without an ID can hide a committed submission. Do not automatically retry. Read `GET /api/jobs/{jobID}/builds` with `build:read` and compare the project, job, recorded submission time, and source revision; for example, use the following in a fresh session with the helper and saved `run_dir` from above:

```bash
job_id=$(<"$run_dir/job-id")
sha=$(<"$run_dir/requested-sha")
json_response 200 GET "jobs/$job_id/builds" "$run_dir/candidates.json" || exit 1
jq --arg sha "$sha" '.data.builds[] | {id, job_id, project_id, created_at, status,
	revision: (.source_commit_sha // .source_sha), matching_sha: ((.source_commit_sha // .source_sha) == $sha)}' \
	"$run_dir/candidates.json"
```

For jobs with a long history, prefer project-filtered build history with `limit` and `offset`, or ask the operator to reconcile if the result is ambiguous. A candidate may not yet report a source revision, and concurrent runs may use the same SHA. Do not treat the newest build, or the absence of an immediate match, as proof. Recover the ID only when you can identify the submission, and retry only after confirming that is appropriate.

For example, read up to five project-filtered pages:

```bash
for ((offset=0; offset<250; offset+=50)); do
	json_response 200 GET "builds?project_id=$project_id&limit=50&offset=$offset" \
		"$run_dir/build-page.json" || exit 1
	jq -c '.data.builds[] | {id, job_id, created_at, source_commit_sha, source_sha}' \
		"$run_dir/build-page.json" || exit 1
	if jq -e '(.data.builds | length) < 50' "$run_dir/build-page.json" >/dev/null; then break; fi
done
```

### Verify the revision and poll for a terminal result

`source_commit_sha` is preferred when present; `source_sha` is the fallback source/trigger metadata. Neither a ref value nor an echoed request verifies the reported commit. Even a matching SHA is server metadata, not independent checkout attestation. Do not accept a missing or mismatched SHA as verification.

```bash
terminal=false
for ((attempt=1; attempt<=20; attempt++)); do
	json_response 200 GET "builds/$build" "$run_dir/build.json" || exit 1
	jq -e --arg build "$build" --arg job "$job_id" \
		'.data.id == $build and .data.job_id == $job' "$run_dir/build.json" >/dev/null || exit 1
	revision=$(jq -r '.data | [.source_commit_sha, .source_sha] |
		map(select(type == "string" and length > 0)) | first // empty' "$run_dir/build.json") || exit 1
	if [ -n "$revision" ] && [ "$revision" != "$sha" ]; then
		printf 'Source SHA mismatch for %s\n' "$build" >&2
		exit 1
	fi
	status=$(jq -er '.data.status | strings' "$run_dir/build.json") || exit 1
	case "$status" in
		success|failed|canceled) terminal=true; break ;;
	esac
	if [ "$attempt" -lt 20 ]; then sleep 15; fi
done
[ "$terminal" = true ] || { printf 'Polling deadline for %s\n' "$build" >&2; exit 1; }
[ "$revision" = "$sha" ] || { printf 'No verified source SHA for %s\n' "$build" >&2; exit 1; }
printf 'Build %s: %s at %s\n' "$build" "$status" "$revision"

json_response 200 GET "builds/$build/steps" "$run_dir/steps.json" || exit 1
jq '.data.steps[] | {step_index, name, status, exit_code, diagnostic: .job.diagnostic,
	notices: .job.notices}' "$run_dir/steps.json"
```

Use the diagnostic `code`, `category`, and `phase` when available to distinguish a checkout or setup error from a command failure or timeout. Missing diagnostic data is not proof of success. See [agent failure triage](agent-workflows.md#diagnose-and-submit-the-correction). Use the actual step index from this response in the log examples, not its position in the array.

### Read persisted logs and follow live logs

Both surfaces require `build:logs`. The build log endpoint returns `.data.logs` and `.data.truncated`. Use `step=N` for a specific step or `failed=true` for a build with exactly one failed step, not both. `tail` defaults to 500 and is capped at 5,000. For ordered chunks, use the specific step endpoint: `after` is an exclusive sequence number, `limit` defaults to 200, and `.data.next_sequence` is the next cursor (unchanged for an empty page). Neither an empty page nor a short page proves that an active step is finished.

```bash
step=0 # Replace with the selected step_index from the steps response.
json_response 200 GET "builds/$build/logs?step=$step&tail=100" "$run_dir/log-tail.json" || exit 1
jq -r '.data.logs[].line' "$run_dir/log-tail.json"

log_path="builds/$build/steps/$step/logs"
after=0
for ((page=0; page<5; page++)); do
	json_response 200 GET "$log_path?after=$after&limit=200" "$run_dir/log-page.json" || exit 1
	jq -e '.data.chunks | type == "array"' "$run_dir/log-page.json" >/dev/null || exit 1
	jq -j '.data.chunks[].chunk_text' "$run_dir/log-page.json" || exit 1
	next=$(jq -er '.data.next_sequence | numbers' "$run_dir/log-page.json") || exit 1
	if [ "$next" -le "$after" ]; then break; fi
	after=$next
done
```

To follow logs as a step runs, use the same build and step IDs. The SSE endpoint emits a `chunk` event with a sequence ID and a JSON chunk in `data`. The server uses the higher of `after` and a valid `Last-Event-ID`. The example starts from the persisted cursor, emits one JSON object per complete event, and leaves each chunk's `sequence_no` in the output. It handles Coyote's current one-line JSON frames; use an SSE parser for a general client, including multiline events and reconnects.

```bash
stream_rc=0
coyote_curl --fail --no-buffer --max-time 30 --header 'Accept: text/event-stream' \
	--header "Last-Event-ID: $after" "$api_base/$log_path/stream" |
	awk '{sub(/\r$/, "")}
			 /^event: / {kind=substr($0,8)}
			 /^data: / {data=substr($0,7)}
			 /^$/ {
				 if (kind ~ /^(chunk|timeout|error)$/ && data != "") {
					 printf "{\"event\":\"%s\",\"data\":%s}\n", kind, data; fflush()
				 }
				 kind=""; data=""
			 }' |
	jq --unbuffered -c . || stream_rc=$?
printf 'Log stream exit: %s\n' "$stream_rc" >&2
```

Ignore comment frames. `timeout` events and disconnects are stream outcomes, not build outcomes. Authorization is rechecked during authenticated streams; lost access can close the connection without a JSON error event. A curl exit code `28` is the example's client deadline. With a durable consumer, acknowledge each chunk only after processing it; reconnect with the last acknowledged sequence and deduplicate by build, step and sequence. Use persisted logs to catch up after interruption, and check build status independently. Do not render untrusted log output as HTML or send it to unapproved services.

### Replay or cancel intentionally

Replay creates a **new** build from a terminal source build and its persisted plan. A PAT can replay only saved-job builds. If the context is no longer available, the server can reject replay (`400`, `rerun_unavailable`). A corrected commit needs a fresh saved-job submission with the corrected SHA; replay does not pick it up. Run this only when you intend to create a new build:

```bash
json_response 200 POST "builds/$build/rerun" "$run_dir/replay.json" || exit 1
replay_id=$(jq -er '.data.id | strings | select(length > 0)' "$run_dir/replay.json") || exit 1
printf 'Replay build: %s\n' "$replay_id"
```

Cancel targets an existing `queued`, `preparing`, or `running` build. In a separate operation, set `target` to the build you intend to stop (for example, `target=$replay_id` for the replay just created). Refresh the status first; another actor may still finish it before the POST. On `409` or transport failure, re-read status before taking further action.

```bash
target=$replay_id
json_response 200 GET "builds/$target" "$run_dir/cancel-before.json" || exit 1
cancel_status=$(jq -er '.data.status | strings' "$run_dir/cancel-before.json") || exit 1
case "$cancel_status" in
	queued|preparing|running)
		json_response 200 POST "builds/$target/cancel" "$run_dir/cancel.json" || exit 1
		jq -e --arg target "$target" '.data | select(.id == $target and .status == "canceled")' \
			"$run_dir/cancel.json" || exit 1 ;;
	*) printf 'Not eligible to cancel: %s (%s)\n' "$target" "$cancel_status" >&2 ;;
esac
```

### Download and verify an artifact

List artifacts for the verified build, select exactly one logical path, and look up its metadata. Human PATs need `artifact:read`; a machine must start with the known build and artifact IDs and skip the list. Use the same instance and matching IDs to construct the download URL. Do not follow external redirects or incorporate a server-supplied filename into a local path. Save the response as a partial file and check the exact status before using the bytes. A download may return the artifact media type or a binary fallback, with `Content-Disposition: attachment`; it does not wrap bytes in JSON.

```bash
artifact_path=proof.txt
json_response 200 GET "builds/$build/artifacts" "$run_dir/artifacts.json" || exit 1
artifact_id=$(jq -er --arg path "$artifact_path" \
	'[.data.artifacts[] | select(.path == $path)] | select(length == 1) | .[0].id | strings' \
	"$run_dir/artifacts.json") || exit 1
json_response 200 GET "artifacts/$artifact_id" "$run_dir/artifact.json" || exit 1
jq -e --arg artifact "$artifact_id" --arg build "$build" \
	'.data.id == $artifact and .data.build_id == $build' "$run_dir/artifact.json" >/dev/null || exit 1
http=$(request GET "builds/$build/artifacts/$artifact_id/download" "$run_dir/artifact.partial" \
	--max-time 120) || exit 1
[ "$http" = 200 ] || { printf 'Download: HTTP %s\n' "$http" >&2; exit 1; }
checksum=$(jq -r '.data.checksum_sha256 // empty' "$run_dir/artifact.json") || exit 1
if [ -n "$checksum" ]; then
	[[ "$checksum" =~ ^[[:xdigit:]]{64}$ ]] || exit 1
	if command -v sha256sum >/dev/null; then
		hash_line=$(sha256sum "$run_dir/artifact.partial") || exit 1
	else
		hash_line=$(shasum -a 256 "$run_dir/artifact.partial") || exit 1
	fi
	actual=${hash_line%% *}
	expected=$(printf '%s' "$checksum" | tr '[:upper:]' '[:lower:]') || exit 1
	[ "$actual" = "$expected" ] || { printf 'Artifact SHA-256 mismatch\n' >&2; exit 1; }
else
	printf 'Server supplied no checksum; integrity not verified. File: %s\n' "$run_dir/artifact.partial" >&2
fi
```

A checksum ties the downloaded bytes to the recorded metadata; it is not a signature or proof that the content is safe. For consumers that require integrity verification, reject an absent checksum as well as a mismatch. Do not execute or unpack artifacts from untrusted builds without appropriate isolation.

### Find the application release for this build

An [application release](../../backend/docs/application-releases.md) records publication of a job's declared versioned outputs. This is not a release of Coyote CI itself. With `build:read` and `artifact:read`, look up the release from the build, verify the returned build ID, and then read it by release ID. A `404` lookup is not a failed release status: it can mean there is no record or release support is unavailable.

```bash
http=$(request GET "builds/$build/application-release" "$run_dir/release-lookup.json" \
	--header 'Accept: application/json') || exit 1
case "$http" in
	200)
		release_id=$(jq -er --arg build "$build" \
			'.data | select(.build_id == $build) | .id | strings | select(length > 0)' \
			"$run_dir/release-lookup.json") || exit 1
		json_response 200 GET "application-releases/$release_id" "$run_dir/release.json" || exit 1
		jq -e --arg id "$release_id" --arg build "$build" '.data |
			select(.id == $id and .build_id == $build) | {id, status, application_version, outputs}' \
			"$run_dir/release.json" || exit 1 ;;
	404) printf 'No application release returned for build %s\n' "$build" ;;
	*) printf 'Application release lookup: HTTP %s\n' "$http" >&2; exit 1 ;;
esac
```

A `success` build is not proof that its release is `complete`. Inspect `pending`, `complete`, or `failed` separately and check the output records. Bound any release polling and escalate unexpected missing, failed, or persistently pending releases instead of submitting another build or promoting the release automatically.

## Current capability boundaries

- There is no standalone pipeline-validation REST endpoint. Creating a saved job or submitting a build can validate inputs as part of that operation, but neither is a dry run. Consult the [pipeline reference](../reference/pipeline.md) and its schema before asking a maintainer to save or run a pipeline.
- Human PATs can run saved jobs and replay eligible saved-job builds, not create or edit jobs, submit ad hoc builds, or invoke worker lifecycle operations. Use a project maintainer's interactive identity for job setup. SCM registration, source credentials, and project creation can require a global administrator's setup handoff. An integration should not try to work around these restrictions by driving a browser or borrowing a session.
- Saved-job runs take source from a configured Git repository. This API has no supported upload of an uncommitted local worktree, patch, or bundle to run remotely. Push the exact commit to an approved reachable remote rather than sending local changes or secrets in a run request.
- Service-account credentials support known-ID reads and artifact verification, not general discovery, live or persisted logs, execution diagnostics, application release inspection, or mutations. Their deployment switch and project grants are intentional checks. Application release features also depend on an appropriately configured job and supported server deployment.

For a migration, use the [GitHub Actions migration guide](migrate-from-github-actions.md) for the human setup handoff. For known documentation defects rather than runtime behavior, see the [Swagger contract audit](../../backend/docs/swagger-known-gaps.md).
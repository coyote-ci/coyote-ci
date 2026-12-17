# API Tokens

API tokens provide programmatic access for scripts, automation and the [Coyote CLI](../../docs/guides/agent-workflows.md). Non-browser clients use scoped bearer tokens rather than scraping session cookies.

The standalone [MCP service](../../docs/guides/mcp.md#authenticate-with-a-human-pat) accepts human PATs for read-only tools. MCP does not accept service-account credentials or enroll clients through OAuth.

## Model

- API tokens belong to a local Coyote user.
- Tokens inherit the owning user's global role and project memberships.
- A token cannot grant more access than its owner already has.
- New tokens persist an explicit, deduplicated scope set. Existing stored grants are not expanded or rewritten.
- Session-authenticated browser requests keep their normal authorization behavior; API-token requests must satisfy both the owner's authorization and the token's required scope.
- Raw tokens are shown only once, immediately after creation.
- Coyote stores only a hash plus a short display prefix such as `coyote_pat_abc12345`.

## Routes

Interactive users can manage their own tokens. Personal and machine bearer credentials cannot manage tokens:

- `GET /api/me/tokens`: list token metadata
- `POST /api/me/tokens`: create a token
- `DELETE /api/me/tokens/{token_id}`: revoke a token

Signed-in users can also manage personal tokens from the web UI at `/settings/api-tokens`.

Create request:

```json
{
  "name": "fixture populator",
  "expires_at": "2026-06-12T00:00:00Z",
  "scopes": ["build:read", "build:logs"]
}
```

`expires_at` is optional. `scopes` must be nonempty. Scope names are exact and case-sensitive; wildcards, whitespace-padded names, and unknown names are rejected. The create response includes `token` once with `Cache-Control: no-store`; list responses never include raw tokens or token hashes.

## Scope Grants

| Grant | Operations |
| --- | --- |
| `project:read` | Discover projects and saved jobs. |
| `build:read` | Read build status, history, step metadata, queues, and permitted diagnostics. |
| `build:logs` | Read raw logs, replay log chunks, and stream step logs. |
| `build:run` | Start a saved job or replay a saved-job build. |
| `build:cancel` | Cancel a build. |
| `artifact:read` | Browse, list, inspect, and download artifacts. |
| `version:assign` | Assign an immutable version to an eligible artifact or managed-image version. |
| `channel:promote` | Assign or move a supported channel, including stable application-release promotion. |

Each grant is independent. A request must satisfy every required scope and the owner's current permissions. No scope permits administration, ad hoc build creation, worker lifecycle reporting, artifact-trigger retries, or release publication. See [service account credentials](service-account-credentials.md) for the independent machine policy.

From schema 68, PostgreSQL authenticates a PAT from one credential-and-owner snapshot. Both issuance paths lock the active human principal before inserting the credential; audited issuance commits the token and audit row together before returning plaintext. Existing grants and credentials are unchanged by the upgrade.

## Common Workflows

| Workflow | Minimum PAT scopes |
| --- | --- |
| CLI project and job discovery | `project:read` |
| CLI `job run`, including a direct ID lookup | `project:read` and `build:run` |
| CLI `build status` or status-only `build watch` | `build:read` |
| CLI `build watch` with live logs; MCP step-log investigation | `build:read` and `build:logs` |
| CLI `build logs` without status polling | `build:logs` |
| CLI `build retry` for saved-job replay | `build:run` |
| CLI build artifact list and download | `artifact:read` |
| Read-only product bridge: build metadata, application-release metadata, build artifacts, and download | `build:read` and `artifact:read` |

The bridge's object storage, OCI, and Kubernetes permissions come from separate credentials, not from the PAT.

## Version tags and channels

These routes independently check the token owner's role on the resource's project and the token's scopes. A global `admin` can bypass project membership, but not required token scopes.

| Route | Minimum project role | Required PAT scopes |
| --- | --- | --- |
| `GET /api/artifacts/{artifactID}/version-tags` | `viewer` | `artifact:read` |
| `GET /api/jobs/{jobID}/version-tags` | `viewer` | `artifact:read` and `build:read` |
| `GET /api/managed-image-versions/{managedImageVersionID}/version-tags` | `viewer` | `build:read` and `artifact:read` |
| Application-release reads | `viewer` | `build:read` and `artifact:read` |
| `POST /api/jobs/{jobID}/version-tags` | `maintainer` | `version:assign` for immutable assignment; `channel:promote` for channel assignment or movement |
| Stable application-release promotion | `maintainer` | `channel:promote` |

The server resolves explicit and inferred version-tag effects before authorizing writes. Every effect requires its own grant; read scopes never authorize a write.

## Response Projections

PAT responses are deliberately narrower than interactive responses:

| Surface | Fields available to PAT clients |
| --- | --- |
| Saved job discovery | `id`, `project_id`, `name`, `enabled`, `created_at`, `updated_at`. |
| Build metadata and saved execution results | `id`, `build_number`, `project_id`, `job_id`, `status`, `priority`, lifecycle timestamps, `current_step_index`, `attempt_number`, `application_version`, `source_ref`, `source_sha`, `source_commit_sha`. |
| Build steps | `id`, `build_id`, `step_index`, `group_name`, `name`, `status`, `started_at`, `finished_at`, `exit_code`, and optional `job.diagnostic` / `job.notices` with sanitized structured evidence. |
| Queue | Build, project, and saved-job identifiers and labels, `priority`, `status`, `created_at`, `queued_at`, and `started_at`. No worker or lease data. |
| Artifact-trigger diagnostics | Build and trigger status, delivery counts and `delivery_id` / `status` only for deliveries whose consumer project the token owner can read. |
| Artifact browse, catalog, and detail | Identity, logical path, type, owning build/project/job reference, project/job labels, size, media type, checksum, download path, creation time, and artifact-bound tags where supported. No storage locator, step data, source provenance, or linked execution payload. |
| Application release reads | Release/build/project/job identifiers, version, status, automatic channel, and output identity, kind, key, name, status, artifact ID, and applicable image references. Failure text and execution job links are omitted. PAT promotion returns the release summary with no output evidence. |

Authored pipeline content, commands, environment, and raw log data do not appear in metadata responses. Raw logs require `build:logs`. Machine responses follow their own policy.

## Calling the API

Send the token in the `Authorization` header. The [REST API guide's connection example](../../docs/guides/rest-api.md#connect-and-find-the-saved-job) uses `COYOTE_TOKEN` from a secret store and passes the header to curl on stdin so the token is not in process arguments. Keep tracing off and do not scrape browser cookies for scripts.

Valid tokens, including legacy tokens with no grants, can call `GET /api/me` and `GET /api/info` without a resource scope. Other PAT-eligible operations return `403 Forbidden` with code `missing_token_scope` when the token lacks a required grant. A token cannot be edited to add grants: issue a replacement with the exact required scopes, switch the consumer, then revoke the old token.

Revoked, expired, invalid, or malformed bearer tokens are rejected with `401 Unauthorized`.

PAT `last_used_at` records successful authentication on a best-effort, throttled basis, not successful resource authorization. It can advance when a valid PAT authenticates and its operation is later denied. Machine usage retains its independent authorized-operation semantics.

PAT log streams check access before replay and recheck periodically (15 seconds by default); reauthorization lookups have a two-second timeout. Failed reauthorization closes the stream without an error payload. A reconnect is a new authenticated request.

## Cutover

No schema migration or stored-grant backfill is needed. Inventory clients and their actual request chains before rollout. Drain or isolate older replicas from PAT traffic, or suspend PAT traffic until all serving replicas enforce the new policy. Mixed versions can make authorization inconsistent and must not serve PAT traffic during cutover. Resume traffic only after verifying diagnostics, required and denied scopes, and machine viewer behavior on the enforcing fleet. Prefer rolling forward; if reverting binaries is necessary, keep PAT traffic suspended or isolated from older enforcement until a verified enforcing version is restored.

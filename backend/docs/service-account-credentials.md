# Service account credentials

Service account credentials are expiring `coyote_sa_` bearer secrets for a small set of project reads. They are not human personal access tokens (PATs) and cannot be used for management, even by an account with a project grant.

See the [REST API integration guide](../../docs/guides/rest-api.md#choose-an-identity) to compare machine reads with human and interactive access.

## Manage credentials

Use an active human OIDC global-administrator session. Mutations require same-origin browser evidence. These endpoints are not available to PATs, service account credentials, or trusted-header identities.

| Method and path | Result |
| --- | --- |
| `POST /api/admin/service-accounts/{accountID}/credentials` | Supply `name`, `scopes` and optional RFC 3339 `expires_at`. Returns `201` with `data.credential` and the one-time `data.secret`, only after the credential and its audit event commit. |
| `GET /api/admin/service-accounts/{accountID}/credentials` | Returns `200` with `data.credentials`, including expired and revoked entries. The list contains display prefixes and timestamps, never secrets or hashes. |
| `DELETE /api/admin/service-accounts/{accountID}/credentials/{credentialID}` | Returns `204` on initial revocation or repetition. A nonexistent credential or a credential owned by another account returns `404`. |

Responses use `Cache-Control: no-store`. Store the one-time secret directly in the consuming system's secret store. The server stores a SHA-256 hash and shortened display prefix; audit events record the human actor, account, credential ID, correlation ID and bounded operation metadata, not the raw bearer or hash.

For manual rotation, issue a replacement while the old secret still works. Update and verify the consumer, then revoke the old credential. If issuance returns an uncertain result or a response is lost, list the account's credentials, identify the new entry by name/time, and revoke it before issuing another. The secret cannot be retrieved or regenerated from the list.

## Read operations

Use `Authorization: Bearer <secret>` in a GET request over HTTPS. A machine must have an **exact viewer** grant on the authoritative project of the requested resource and all listed scopes. Owner and maintainer roles are not substitutes. Other methods, endpoints, noncanonical paths and ambiguous reserved headers are denied without falling back to a human identity.

| Route | Scopes | Machine response |
| --- | --- | --- |
| `/api/projects/{id}` | `build:read` | Project identity and display metadata. |
| `/api/jobs/{jobID}` | `build:read` | Saved job identity, project, state, repository/ref and pipeline path; no pipeline contents, SCM setup or trigger configuration. |
| `/api/jobs/{jobID}/version-tags` | `build:read`, `artifact:read` | Immutable artifact version bindings for the authorized job; no channels or managed-image bindings. |
| `/api/artifacts/{artifactID}` | `artifact:read` | Artifact identity, producer, path, size, checksum and matching immutable bindings; no step details or lineage. |
| `/api/builds/{buildID}` | `build:read` | Build identity, job/project, status, timing, pipeline path, source ref and commit. No pipeline contents, step summaries, environment, actor data, errors, SCM internals, image execution details or upstream provenance. |
| `/api/builds/{buildID}/artifacts/{artifactID}/download` | `artifact:read` | Artifact bytes; the artifact must belong to this build. |

Job and build repository URLs omit user information, query parameters and fragments. These projections expose the identities, source commit and integrity metadata needed to verify a published artifact without exposing execution configuration or unrelated projects. Human responses are unchanged. Successful authorized reads may update last-used time at most once per five minutes. Telemetry errors do not grant or deny access.

## Instance policy

| Server setting | Default |
| --- | --- |
| `COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED` | `false` |
| `COYOTE_SERVICE_ACCOUNT_CREDENTIAL_DEFAULT_LIFETIME` | `2160h` (90 days) |
| `COYOTE_SERVICE_ACCOUNT_CREDENTIAL_MAX_LIFETIME` | `2160h` (90 days) |

The switch accepts only `true` or `false`. Lifetimes are Go durations of at least `1us`, and default cannot exceed maximum. Empty values are invalid. Expiration is mandatory; timestamps are stored to PostgreSQL microsecond precision, and issuance fails if an expiration is not in the future when the account lock is acquired. Policy edits apply only to newly issued credentials.

Turning off the instance switch stops issuance and authentication but leaves listing and revocation available. Turning it back on resumes otherwise-valid credentials. Disabling an account, in contrast, permanently revokes every unrevoked credential atomically; reactivation never restores them.

Apply schema 67 first and keep the switch off until every relevant API replica and identity writer runs the [last-active-human-administrator protocol](../README.md#administrator-protection-and-recovery). Drain old writers; schema 67 alone does not enforce that protection. Before activation, verify OIDC administration and recovery, principal/grant and audit behavior, and the consumer's secret storage and rotation. Deploy the same settings on all API replicas. Before rolling back to any older writer, disable machine credentials across all replicas and verify the switch is off everywhere. Do not rely on mixed-version or mixed-policy replicas to enforce the switch. See the [migration runbook](../../deploy/docs/database-migrations.md).
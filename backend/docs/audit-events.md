# Administrative and project audit events

Schema 69 extends the existing PostgreSQL `audit_events` ledger. The backend
provides authenticated REST reads. In the web UI, use **Settings > Audit Log**
or the **Audit Log** tab in a project. There is no public, CLI, or export surface.

## Write contract

- Actor kind identifies the principal; origin records how the operation was
  initiated. Interactive actors use `oidc` or `trusted_header`. An allowed
  operation authenticated by a verified human PAT records `human_pat` and the
  calling token's ID, never the token value. `bootstrap`, `auth_disabled`, and
  `system` have no principal or credential ID. A calling credential ID is
  separate from an affected credential ID.
- Each new event records action, outcome, occurrence time, server-generated
  request ID, typed target, and explicit audience. A membership target combines
  the project UUID and the member principal UUID. Identity, credential, and
  project IDs survive changes to and deletion of live records.
- Successful audited writes and their events commit together. An audit failure
  rolls back the mutation. No-ops do not add success events. The initial verified
  OIDC binding is a mutation; later sign-ins and OIDC profile syncs are not audit
  events.

| Mutation | Audience | Allowed details |
| --- | --- | --- |
| Human provision, profile change, promotion/demotion, disable/reactivate, first OIDC binding | System | Revoked PAT count for disable |
| OIDC registration pin, human first-binding approval and revocation | System | Registration ID; approval method for approval/revocation only |
| Human project membership grant, role change, removal | Project | Applicable before/after roles |
| Personal PAT issue/revoke | System | Canonical scopes and optional expiry for issuance |
| Service-account lifecycle and credential mutations | System | Operation-specific change flags, canonical scopes, expiry, or revoked count |
| Service-account viewer grant/removal | Project | No additional metadata |
| `project.create`, `project.update` (including initial owner grant on create) | Project | Update flags for name, slug, description, and visibility; membership roles on the separate grant |
| `project.delete` | System | No additional metadata; retains the deleted project ID |
| `source_credential.create`, `source_credential.update`, `source_credential.delete` | System | No additional metadata |
| `scm_app_registration.create`, `scm_connection.create`, `scm_connection.update`, `scm_repository.create`, `scm_repository.refresh` | System | No additional metadata; connection enablement and effective operator refresh only |
| `scm_project_connection_grant.grant`, `scm_project_connection_grant.revoke` | System | No additional metadata; target ID is the connection UUID, with the exact project UUID recorded separately. Idempotent requests make no additional audit entry. |
| `notification_target.create`, `notification_target.update`, `notification_target.delete`, `notification_defaults.update` | System | No additional metadata; shared targets and instance defaults |
| `slack_workspace_integration.connect`, `slack_workspace_integration.update`, `slack_workspace_integration.disconnect` | System | No additional metadata; connection or replacement, enablement, and disconnection |
| `notification_subscription.create`, `notification_subscription.update`, `notification_subscription.delete` | Project | No additional metadata; stored project or job scope |
| `job.create`, `job.update` | Project | No additional metadata; create includes any initial execution plan |
| `build.cancel`, `build.replay`, `execution_job.retry` | Project | No additional metadata; replay and retry refer to the source build or execution job |
| `artifact.assign_version`, `managed_image_version.assign_version`, `artifact.promote_channel`, `application_release.promote_stable` | Project | No additional metadata; explicit assignment, promotion, and channel re-pointing |

Startup bootstrap and existing authentication-disabled human mutations record
their actual origin. New metadata excludes profile values, OIDC subjects and
issuers, token material, descriptions, notification recipients, repository URLs,
and request bodies. Routine builds, worker callbacks, SCM background sync and
health checks, personal notification settings, delivery activity, automatic
artifact labels, and automatic `latest` movement are not operator audit events.
There is no operator job deletion or separate artifact override endpoint.

Last-active-administrator demotion/disable denials and verified OIDC binding
conflicts are system-only. They are recorded after the rejected transaction
rolls back, with a fixed reason code and no guessed actor for a binding conflict.
Persistence is best effort and time-bounded. A nonblocking transaction lock and a
one-minute window per operation limit duplicate writes across replicas; a busy
lock or recent event can suppress a row. Persistence errors log only the safe
operation, reason, and correlation ID, and leave the original denial unchanged.

Installation bootstrap records `installation.setup_code_issue`, `installation.setup_code_replace`, and `installation.setup_code_redeem` as system events targeting the singleton installation. Each successful event commits with its credential change and contains only the accepted epoch and normal intent as metadata. Denied attempts do not append durable audit events. Codes, session tokens, digests, and cookie headers never belong in audit records.

`installation.complete` records the successful first-run transition as a system event with only the accepted epoch and normal intent. It commits with provider publication and pinning, first administrator provisioning, and setup credential consumption. Callback parameters, provider credentials, external subjects, and profile email are not written to this audit event.

## REST reads

- `GET /api/admin/audit-events` reads the system ledger, including project
  events. It requires an active interactive global administrator.
- `GET /api/projects/{id}/audit-events` requires that same authority or current
  ownership of the requested project. It exposes only project-audience events
  for that live project. The response contains IDs, operation, timestamp, and
  typed membership roles or project change flags where applicable. It does not
  expose request IDs, credential IDs, actor origin, or raw metadata.

Authentication-disabled, unauthenticated, PAT, and machine callers are not
eligible. Both routes reauthorize every page. They accept `from` (inclusive)
and `until` (exclusive) in RFC 3339, `operation`, `outcome`, `actor_id`,
`target_id`, and `limit` (default 50, maximum 100). Pages sort by
`occurred_at DESC, id DESC`. Pass `data.next_cursor` as `cursor` with the same
filters. Signed cursors bind the position to the audience, project, caller,
and filters.

### Signing key

Set a private, stable random `SESSION_SECRET` or mount it with
`SESSION_SECRET_FILE` (the file takes precedence). All API replicas must use
the same value. The server derives a separate audit cursor key from it. Key
rotation invalidates outstanding cursors, so resume from the first page; in
OIDC mode it also invalidates existing Coyote session cookies.

In trusted-header mode, an absent, empty, or unreadable key does not block
startup or audit writes. Authorized audit reads return `503` until the key is
configured and servers are restarted. Unauthorized requests remain denied.
OIDC still requires session signing material to start.

## Historical coverage

Schema 69 preserves legacy rows and metadata. It does not infer legacy actor
kind or calling credential IDs, or backfill events for actions that were never
recorded. Only unambiguous successful legacy service-account viewer grants and
removals are visible to project readers. After project deletion, historical
events remain in the system ledger, not in the deleted project's feed.

Retention is indefinite. There is no deletion or cleanup operation. This is an
append-only application contract, not tamper-proof storage against privileged
database operators. See the [migration runbook](../../deploy/docs/database-migrations.md#migration-69-iam-audit-ledger-cutover)
for rollout requirements.
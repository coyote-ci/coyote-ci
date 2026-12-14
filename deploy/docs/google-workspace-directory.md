# Google Workspace directory reconciliation

Google Workspace directory integration is disabled by default. When enabled,
eligible directory evidence can grant project viewer or maintainer access to a
verified native OIDC session. It never writes a manual project membership or
changes a global role, project ownership, or human lifecycle.

## Prerequisites

1. Apply schema 71. Configure the existing Google OIDC login with
   `OIDC_ISSUER_URL=https://accounts.google.com`, an explicit stable
   `OIDC_REGISTRATION_ID`, `OIDC_GOOGLE_HOSTED_DOMAIN`, and the exact immutable
   Workspace `OIDC_DIRECTORY_TENANT_ID` (a `C...` customer ID, not a domain or
   `my_customer`). In Helm these are `auth.oidc` values. Do not reuse a
   registration ID for another customer; the database keeps the original pin
   even after every mapping is deleted. A new registration ID cannot pick up
   the old mappings. Apply identical settings on all server replicas. Follow
   the [OIDC admission cutover](../../backend/docs/oidc-provider-registration.md#schema-71-cutover).
2. Enable the Admin SDK Directory API and IAM Service Account Credentials API
   for the operator-managed Google setup. In the Workspace Admin console,
   authorize the domain-wide delegation service account's OAuth client ID for
   exactly these read-only scopes:
   - `https://www.googleapis.com/auth/admin.directory.user.readonly`
   - `https://www.googleapis.com/auth/admin.directory.group.readonly`

   The group scope is also accepted by `members.list`; no write or separate
   member scope is needed. Delegate to a dedicated Workspace admin identity
   with read visibility across all relevant users, deleted users, groups, and
   direct memberships. Do not substitute a group member or an admin restricted
   to a subset of users or groups. The delegated address is a credential
   subject, not a directory matching key for Coyote users.
3. Give the server workload's Application Default Credentials the
   `iam.serviceAccounts.signJwt` permission on that specific delegation service
   account. Prefer an attached workload identity or Workload Identity Federation;
   the server uses Google-managed signing and exchanges the signed assertion for
   a short-lived delegated Directory token. On GKE use the chart's existing
   server identity configuration. For Compose use ambient ADC or a server-only
   override mounting an operator-managed external-account configuration read-only
   and setting `GOOGLE_APPLICATION_CREDENTIALS` to its container path. Coyote
   does not create credentials, mount a service-account key, or distribute tokens.

## Server settings

| Compose environment | Helm `server.directory` | Default |
| --- | --- | --- |
| `COYOTE_DIRECTORY_ENABLED` | `enabled` | `false` |
| `COYOTE_DIRECTORY_GOOGLE_SERVICE_ACCOUNT` | `googleServiceAccount` | Required when enabled |
| `COYOTE_DIRECTORY_GOOGLE_DELEGATED_ADMIN` | `googleDelegatedAdmin` | Required when enabled |
| `COYOTE_DIRECTORY_REFRESH_INTERVAL` | `refreshInterval` | `5m` |
| `COYOTE_DIRECTORY_STALE_AFTER` | `staleAfter` | `15m` |
| `COYOTE_DIRECTORY_EXPIRE_AFTER` | `expireAfter` | `30m` |

Durations range from `30s` to `24h` and must be strictly increasing. The
refresh interval is a scheduling target, not a guarantee under backlog,
throttling, or provider failure. Each server runs at most four observations at
once. Each observation has an 18-second overall deadline, at most 20 pages per
list, and at most one inline retry per request with a retryable response that
does not specify `Retry-After`. Large tenants and groups may hit these limits;
monitor `incomplete` and `api_failure` warnings. No failure is converted to an
empty roster.

## Evidence and recovery

Coyote starts from an active, explicitly provisioned human with an existing
verified Google OIDC binding. Google's [ID token documentation](https://docs.cloud.google.com/docs/authentication/token-types#user-id-tokens)
equates the subject to the immutable [Directory user ID](https://developers.google.com/workspace/admin/directory/reference/rest/v1/users/get).
Coyote verifies the returned ID, customer, and user eligibility. A group must
appear by immutable ID in [`groups.list` for the pinned customer](https://developers.google.com/workspace/admin/directory/reference/rest/v1/groups/list).
Group visibility by itself is insufficient. The [`members.list`](https://developers.google.com/workspace/admin/directory/reference/rest/v1/members/list)
lookup excludes derived membership and matches direct `USER` records by ID,
not email. Nested groups and whole-customer entries do not count.

An authoritative absence retracts prior evidence when committed. This includes
a complete direct membership scan with no match, a verified suspended or
archived user, a user with a verified different customer, or a user 404
corroborated by an immutable ID in the pinned customer's deleted-user list.
A bare 404, a group missing from the tenant proof, a permissions failure, or
an incomplete response is unknown. Unknown observations neither create nor
extend evidence and leave last-good evidence intact until hard expiry. Failed
refreshes at or beyond the warning age log `stale_evidence=true`; scheduled
expiry clears expired evidence even if no refresh succeeds. The hard cutoff is
the persisted expiry time, not the time the cleanup loop writes its audit event.

If ADC, delegation, or Directory visibility breaks, check the API and delegated
admin setup, fix it, and allow a fresh observation to run. Reducing an expiry
setting does not extend or rewrite previously stored expiry timestamps.
Local disable/reactivate remains authoritative: prior-generation evidence is
obsolete even if its expiry has not elapsed, and an in-flight result cannot be
committed for a newer generation. Reconciliation never provisions, links,
disables, or reactivates a human.

## Effective access

The highest applicable project role wins. For example, a manual viewer with
eligible directory maintainer evidence is a maintainer in a native OIDC session
and remains a manual viewer after the evidence is removed. Multiple mappings
may contribute to one project. Owner and global administrator access still
require manual assignment. Trusted-header requests, PATs, machine credentials,
MCP, public access, and auth-disabled mode never use directory grants.

Every directory-backed decision checks the active pinned scope, the active
human's OIDC binding, current generation and mapping revision, and the persisted
hard expiry against the database clock. A mapping deletion or authoritative
removal takes effect once committed. A role change invalidates prior evidence
until reconciliation confirms the new revision. Open log streams observe loss
of access at their next reauthorization check. Expiry does not require a
running reconciler or a successful cleanup.

Set `COYOTE_DIRECTORY_ENABLED=false` (Helm: `server.directory.enabled=false`)
and roll the setting out to every server replica. The first request on each
disabled replica ignores directory evidence, even if it has not expired;
manual permissions continue to work. Drain or replace enabled replicas when
immediate fleet-wide revocation is needed. Disabling also stops refresh and
cleanup, but does not reset registration pins or purge evidence. Re-enabling
the same pinned registration can reuse evidence that still meets every check.

## Administration API

All routes under `/api/admin/directory` require an active native OIDC session
for a manually assigned global administrator. Mutations also require the same
origin as the registered OIDC redirect URL. There is no directory roster API.

| Operation | Contract |
| --- | --- |
| `GET /mappings` | Active registration only; up to 100 items, paginated with `after` from `next_after`. Disabled returns an empty page with `enabled: false`. |
| `POST /mappings` | Takes `group_id` (immutable Directory ID, not an email), `project_id`, and `role` (`viewer` or `maintainer`). Scope is taken from server configuration. Duplicate mappings return `409`. |
| `PATCH /mappings/{id}` | Takes `role` and expected `revision`. A changed role advances the revision; an unchanged role is a no-op. |
| `DELETE /mappings/{id}?revision=…` | Removes the mapping and retracts its evidence. Update and deletion return `409` when the revision or scope no longer matches. Mutations are unavailable while disabled. |
| `GET /mappings/{id}/status?principal_id=…` | One mapping/principal pair; reports bounded freshness, last observation and expiry if present, next attempt and whether a lease is active. It does not expose provider errors or distinguish the reasons a pair has no confirmed evidence. |
| `GET /provenance?project_id=…&principal_id=…` | Returns the manual project role and highest eligible directory role separately. Missing grants are omitted. It excludes public visibility and the global administrator bypass. |

## Audit events

These events are system-audience ledger records committed with the mutation.
Targets include mapping and project IDs and, for evidence, the local principal
ID. No provider roster, email, token, or raw provider response is written.

| Event | Emitted when |
| --- | --- |
| `directory_mapping.create` | A mapping is created; metadata includes the new role. |
| `directory_mapping.update` | A mapping role changes and the revision advances; metadata includes both roles. |
| `directory_mapping.delete` | A mapping is deleted, including audited project deletion; metadata includes the removed role. |
| `directory_evidence.confirm` | New evidence is recorded, or presence returns after expiry, removal, or a generation change. |
| `directory_evidence.remove` | Still-unexpired evidence is retracted on authoritative absence, mapping revision change, or deletion. |
| `directory_evidence.expire` | Hard-expired evidence is cleared or replaced. |

Unchanged successful refreshes update timestamps without emitting another
confirmation. Unknown results and absent results without evidence do not write
audit events. Human lifecycle changes keep their existing human audit events.
Directory events do not appear in project audit views. Evidence events describe
observations, not effective permission changes: a manual grant or another
mapping may still confer access, and feature disablement and expiry can revoke
access without an evidence mutation. Mapping audit metadata contains no group,
registration, or customer ID.
# Coyote CI Domain Model

This file is a navigational summary of the main domain relationships. Use it to choose the right backend and frontend files before editing. Source code, migrations, and tests remain authoritative.

## Core workflow

- Projects are the top-level grouping for jobs, memberships, and project-scoped visibility.
- Jobs define repeatable pipeline/workflow configuration within a project.
- Builds are executions of a job. They carry trigger/source metadata, lifecycle state, and links to steps, logs, artifacts, and queue history.
- Build steps are the individual execution units within a build. Step state rolls up into build state.
- Logs belong to build steps and explain execution outcomes.

## Queue and execution

- Queue items represent scheduled or claimable execution work for builds/jobs.
- Job priority influences queue ordering and should be checked alongside queue-item and worker behavior.
- Workers claim queue work and report execution progress/results back into persisted build and step state.
- A command step may select an operator-defined resource profile. Admission checks the build project's grant and stores the exact allocation in the execution job spec. Replay reauthorizes that allocation; Kubernetes verifies admitted Pod requests and limits, not resource usage. See [Kubernetes execution](../../backend/docs/kubernetes-execution.md).
- Execution support code prepares workspaces, source materialization, caches, and runner context around a build.

## Artifacts, versions, and releases

- Artifact instances are the concrete outputs produced by one build.
- A trigger delivery identifies one artifact/consumer pair. For deliveries created under schema 60's atomic protocol, its queued link, consumer build number, build, steps, execution jobs, dependencies, and declared outputs commit together. Build reruns copy provenance but do not acquire or replace that link.
- Worker collection and Kubernetes helper uploads freeze matching consumer membership in the artifact metadata transaction. Server recovery scans only pending atomic deliveries with terminal producers; see `backend/docs/artifact-model.md` for rollout and retry semantics.
- Cut over server and worker writers together. Existing unlinked deliveries lack proof that no build committed: leave them untouched for manual inspection. Publication-to-delivery intent and automatic pending-delivery recovery are separate from build creation.
- Logical artifacts or packages are the stable browse/release identity for those outputs, usually grouped by job plus logical artifact path.
- Artifact versions are immutable version assignments for one logical artifact and point at one concrete artifact instance.
- Channels or labels are mutable aliases such as `latest`, `stable`, or `prod`; artifact-backed version/channel data is surfaced through the compatibility `VersionTag` read model.
- Artifact provenance or lineage ties artifact/package views back to the producing build, project/job context, and source metadata.
- Source links on artifact lineage expose the producing git ref and commit SHA when that build source metadata exists.
- Automatic version generation comes from artifact declaration config and applies generated version and optional channel labels after artifact collection.

## Provenance and source relationships

- Source refs describe repository URL, branch/ref, commit SHA, and related trigger context for a build.
- Provenance/source linking lets the system answer which source and which build produced an artifact or release view.
- Source credentials and repo writeback settings support fetching sources and writing CI results back to repositories when configured.

## Identity and authorization

- Principals own global roles and active/inactive status. Human profiles share their principal UUID; PostgreSQL enforces the pairing, and user responses project the principal role.
- Schema 68 adds a human authentication generation and an optional verified OIDC issuer/subject pair. Bound humans resolve by that pair; ordinary profile updates cannot change the provisioning email. Signed Coyote cookies and interactive log streams recheck their original generation against the active human.
- At schema 76, only the eligible application-owned OAuth catalog serves ordinary native login. Registration pins and one-use first-binding approvals preserve the exact issuer and tenant. Durable browser attempts bind registration, callback and revision. Google Workspace directory evidence remains scoped to the selected Google registration and customer. See [provider registration](../../backend/docs/oidc-provider-registration.md).
- A protected local recovery principal is separate from every ordinary OAuth administrator. Only deployment/recovery mode permits its restricted cookie; PostgreSQL fences the accepted descriptor generation across replicas. Candidate proof and verified publication never create an ordinary binding or session. See [native authentication operations](../../deploy/docs/native-authentication.md).
- Human disable retains identity, binding, grants and attribution; it advances the authentication generation and revokes every unrevoked personal PAT. Reactivation preserves the generation and does not restore credentials. PostgreSQL serializes administrator creation, human role changes, disable and reactivation under one READ COMMITTED transaction advisory lock. Authenticated administrative mutations use the shared transactional audit writer. See [human lifecycle administration](../../backend/README.md#human-lifecycle-administration).
- Service accounts have distinct profiles paired to the same principal UUID. PostgreSQL enforces the pair and prohibits a service account from having the global `admin` role. The immutable API slug identifies the account for administration, not authentication. Creator attribution survives human deletion.
- Project memberships apply project-scoped roles to principals (`owner`, `maintainer`, or `viewer`); human administration still uses `user_id` and lists human profiles only. Session-authenticated OIDC administrators manage service-account viewer grants and credentials at `/api/admin/service-accounts`. Mutations require same-origin browser evidence. Disabling an account retains its identity and grants but atomically revokes its credentials. Reactivation never restores them.
- Service-account credentials belong to one service-account profile and have a separate token namespace, a stored hash, canonical read scopes and mandatory expiration. When enabled, they can authenticate only to [six project read operations](../../backend/docs/service-account-credentials.md#read-operations) requiring an exact viewer grant. Instance-level disabling stops issuance and authentication without revoking credentials.
- Schema 69 extends the shared [audit ledger](../../backend/docs/audit-events.md) with explicit origins, typed targets, and audience. Successful audited IAM, administrative, and project mutations commit with their events; no-ops do not write events. Historical IDs are not cascading references. Authenticated REST project reads select only project-visible records and safe fields; the system ledger retains history after project deletion. Retention is indefinite, and privileged SQL is outside the append-only application contract.
- API tokens are user-scoped credentials used to call the API without an interactive session.
- Human PATs carry eight independent [operation scopes](../../backend/docs/api-tokens.md#scope-grants), intersected with the owner's current permissions. Issuance requires a nonempty exact scope set; existing grants are preserved verbatim. The PAT repository owns the token and owner snapshot: PostgreSQL joins them in one statement, and the memory adapter holds its token read lock while consulting its configured owner reader. Issuance locks the principal before inserting; audited issuance and revocation append events in the same transaction. Machine credentials are unchanged.
- CLI contexts are local client-side records that bind a human-chosen name to one server URL plus an optional credential reference and default output mode.
- Human REST access and authenticated MCP resolve an active human principal from storage. MCP always rejects the service-account credential namespace. Human PATs, Slack identities, and notification preferences remain profile-specific. No ordinary application operation deletes a human. Adding or changing human grants requires an active target; removing retained grants does not.

## Notification and Slack concepts

- `slack_webhook` notification targets are shared delivery destinations used by build notifications today.
- Slack workspace integration is instance-level infrastructure that stores the connected Slack workspace and bot credentials.
- User Slack identity is a self-scoped mapping between one Coyote user and one stable Slack member ID in the connected workspace.
- A personal Slack identity is not a notification target; personal Slack DM delivery uses the stored workspace integration plus stable Slack member ID without creating a shared target or subscription.
- User notification preferences now store independent commit-author email and Slack enablement for failed and successful builds. Saved preference and current delivery availability remain separate concepts.
- Private email and Slack DM planning and claims serialize their eligibility checks against human disable. The disable transaction terminally suppresses pending, retrying, and claimed private ledger rows while preserving shared targets and recipient settings. The final dispatch check does not hold a lock across the external send.
- Notification deliveries are now logical transport-aware records keyed by build, event type, transport, and stable opaque destination key; source attribution is intentionally outside the dedupe identity.
- Shared email and Slack webhook deliveries key off stable target ids, personal email deliveries key off owned personal email target ids, and personal Slack DM deliveries key off workspace integration id plus stable Slack member id.
- Notification deliveries now behave as a claimable bounded-retry ledger: non-terminal rows can move through `pending`, `sending`, and `retry_waiting`, claim ownership is used to prevent stale writers from overwriting newer attempts, retry scheduling metadata is persisted with the row, and terminal outcomes distinguish permanent from exhausted failure.
- Periodic recovery draining of due retries/stale claims and recovery of terminal builds that never reached notification planning both remain deferred follow-up slices.
- Future shared Slack channel destinations, if added, should remain separate from personal user identities.

## Practical edit routing

- If the change is about lifecycle or state transitions, inspect build, build step, queue, and worker types together with their service and repository helpers.
- If the change is about browsing outputs, inspect artifacts, artifact packages/versions/channels, provenance/source types, and the pages that expose them.
- If the change is about access control, inspect user, membership, and token types together with auth helpers and the relevant handler/service slice.
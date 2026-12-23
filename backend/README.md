# Coyote CI — Backend

Go backend for Coyote CI providing the control-plane API server and build-step worker.

## Architecture

```
cmd/
  server/       HTTP API server (port 8080)
  worker/       Build-step execution worker (polls for work)

internal/
  api/          HTTP request/response DTOs
  artifact/     Artifact storage (filesystem, GCS)
  domain/       Core business types (Build, BuildStep, Job, …)
  http/         Router and handler layer (chi)
  logs/         Log sinks (postgres, memory, noop)
  observability/Metrics collection
  pipeline/     Pipeline YAML parsing and validation
  platform/     Configuration and database setup
  repository/   Persistence (memory + postgres implementations)
  runner/       Step execution backends (docker, inprocess)
  service/      Business logic and orchestration
  source/       Git source integration
  webhook/      Webhook ingestion (GitHub)
  workspace/    Build workspace management
```

See [docs/state-machine.md](docs/state-machine.md) for build/step lifecycle details.

## Local development

See the [local development guide](../docs/contributing/local-development.md) for Compose and host prerequisites, startup, worker execution, and test commands.

## Make targets

```
make swagger           # regenerate Swagger docs
make check-go-version  # verify Go version consistency
make db-migrate-status # goose migration status
make db-migrate-up     # apply pending migrations
make db-migrate-down-one # rollback one migration
make db-migrate-create name=<migration_name> # create new numbered SQL migration
```

Migrations live in `backend/db/migrations` and are managed with Goose.
Applied migrations are immutable; add new numbered migrations for schema changes.
See [../deploy/docs/database-migrations.md](../deploy/docs/database-migrations.md) for rollout and operator workflow.

## Testing

```bash
cd backend
go test ./...
```

Tests use in-memory repository implementations by default. Integration tests
that require Postgres are gated behind `DB_HOST` being set.

## Persistence support

The server reconciles GitHub commit statuses from registered-repository builds at startup and periodically. It scans terminal builds finished within the last seven days, including builds with no prior delivery. Older builds are not automatically reconciled. Recovery of already recorded deliveries uses its own retry and lease rules, independently of that window.

- Durable runtime persistence is PostgreSQL only.
- In-memory repositories are for tests/non-durable scenarios.
- Managed Postgres provider selection is deployment-specific and stays outside core runtime logic.

## Artifact persistence support

- Artifact metadata is stored in PostgreSQL.
- Artifact blob bytes are stored in the configured artifact store.
- `filesystem` is the default artifact store for local/simple installs.
- `gcs` is supported for production object storage deployments.

## API documentation

With the server running, visit http://localhost:8080/swagger/ for the Swagger UI.
See the [REST API integration guide](../docs/guides/rest-api.md) for instance and
contract discovery, identity selection, and scoped HTTP workflows.

For programmatic access, use user-owned API tokens with `Authorization: Bearer <token>`.
Personal tokens must satisfy both explicitly selected operation scopes and the owner's
current RBAC permissions. Tokens are hashed, and the raw value is shown only once at
creation. See the [authorization matrix and cutover guide](docs/api-tokens.md).

## Identity, sessions and access

For operator procedures, start with [authentication configuration](../docs/guides/authentication.md) and [identity administration](../docs/guides/identity-administration.md). The sections below describe the current backend contract.

`AUTH_MODE=disabled` provides a synthetic admin for local evaluation only. `header` accepts identity from a trusted authenticating proxy; it must strip incoming identity headers and set `X-Coyote-User-Email` and `X-Coyote-User-Name` itself. `oidc` uses `/auth/login`, qualified `/auth/callback/<id>` paths and a signed HTTP-only session in application mode. The dedicated local password is usable only in deployment or recovery mode; Coyote does not provide general password login. See the [authentication guide](../docs/guides/authentication.md) for proxy boundaries, secrets and callbacks.

Native startup requires the schema matching the selected release, canonical HTTPS, a shared signing secret and an accepted recovery descriptor. Only the eligible application-managed catalog can serve ordinary native OAuth. Push and GitHub webhook ingress use their own secret/signature checks, not a browser session.

See [OIDC provider registration](docs/oidc-provider-registration.md) for optional Workspace first-binding restrictions and the directory identity boundary.

OIDC first binding requires a pending approval for the configured registration and tenant, backed by trustworthy verified-email or an independently verified exact issuer/subject. Bound users resolve only by their existing issuer/subject, even if email is missing or changes. Login does not provision or reactivate users; profile synchronization only updates the display name. The provisioning email remains the trusted-header identifier and cannot be changed by `PATCH /api/users/{id}`. A verified address-change or binding-recovery workflow is not yet available.

Schema 68 adds a per-human authentication generation. The OIDC callback signs the generation captured by the committed identity lookup; each request checks it against the current active human. Log streams periodically recheck the original OIDC expiry and generation, or the original trusted-header human generation, along with project access. This does not cancel already-authorized requests instantly. Existing Coyote cookies require a new sign-in after upgrade; this does not terminate the provider's own SSO session, which may authorize a new Coyote session. See the [schema 68 cutover](../deploy/docs/database-migrations.md#migration-68-durable-human-authentication-cutover).

Global administrators manage users, credentials and projects. Within a project, viewers inspect builds and download artifacts; maintainers can also manage jobs and trigger/cancel builds; owners can also update the project and manage membership. Project visibility matters when granting access. [API tokens](docs/api-tokens.md) cannot extend the owner's access.

### Administrator protection and recovery

Ordinary user administration cannot demote or disable the last active human global administrator. An eligible administrator has an active human principal, the `admin` role, and a paired user profile. One administrator is sufficient; inactive users, service accounts, and the synthetic local admin do not count. Self-demotion and self-disable are allowed when another eligible administrator remains; otherwise the API returns `409 Conflict`.

For native authentication, follow the [schema-76 operator runbook](../deploy/docs/native-authentication.md). Initialize the dedicated recovery administrator before starting the listener. It is protected from ordinary user administration and is usable only in deployment or recovery mode. It is not an ordinary OAuth identity and cannot substitute for a direct external administrator. Only trusted-header mode uses `BOOTSTRAP_ADMIN_EMAILS`; it can create missing users or promote active users but never reactivates inactive users. The last-admin safeguard does not check IdP availability or whether an administrator can currently sign in.

PostgreSQL serializes eligible-set writes with the two-integer transaction advisory lock `(0x434f5954, 1)` at `READ COMMITTED`. Administrator creation, role-bearing updates, disable, and reactivation acquire it before principal row locks. Role edits to inactive humans are allowed; an inactive administrator does not count until explicitly reactivated. This protocol does not constrain privileged direct SQL or older API writers.

### Human lifecycle administration

`GET /api/users` includes active and inactive humans and accepts `status=active` or `status=inactive`. `GET /api/users/{id}` also returns status. `POST /api/users` provisions an active human. `PATCH /api/users/{id}` edits supplied display-name and role fields; provisioning email remains immutable. `GET /api/users/{id}/memberships` lists retained grants. There is no ordinary user DELETE endpoint.

`POST /api/users/{id}/disable` and `POST /api/users/{id}/reactivate` accept no body and return the current human with HTTP 200 on transition or no-op. These operations and retained membership inspection require an eligible active human administrator authenticated by OIDC or a trusted proxy. PATs, machine credentials and authentication-disabled requests cannot use them. Browser mutations require same-origin evidence with OIDC; trusted-header non-browser clients may omit browser headers but supplied cross-origin evidence is rejected. Configure the public URL for reverse-proxy deployments.

Disable preserves the principal ID, profile, verified OIDC binding, provisioning email, global role, project grants, history and notification settings. The transaction changes status, increments the authentication generation once, revokes all unrevoked personal PAT rows (including expired ones), terminally suppresses pending private deliveries, and writes an audit event. Reactivation preserves the generation and never restores old PATs, cookies or canceled deliveries. A fresh login may use the provider's existing SSO. Already-authorized finite requests are not rolled back; existing streams close at their next failed reauthorization.

Inactive humans' project grants can be inspected or removed but cannot be added or updated. `GET /api/projects/{id}/members` includes each human's current status without requiring access to the global directory; PUT and PATCH return `409 conflict` for an inactive target. Planning and retry workers exclude inactive private recipients; a final claim and eligibility check authorizes dispatch. A send already authorized by that check or in progress can still complete; no external message can be recalled. Shared targets are unaffected by the status of their creators.

Schema 69 records IAM, administrative configuration, and explicit project and execution operations in the shared [audit ledger](docs/audit-events.md). Global administrators can read `GET /api/admin/audit-events`; they and current project owners can read the restricted `GET /api/projects/{id}/audit-events`. Readers require interactive authentication and a stable `SESSION_SECRET` or `SESSION_SECRET_FILE` shared by API replicas. Trusted-header servers without the key still record events, but authorized reads return `503`. See the [schema 69 cutover runbook](../deploy/docs/database-migrations.md#migration-69-iam-audit-ledger-cutover) before upgrading a durable installation.

## Worker status

Set `WORKER_STATUS_ADDR` (for example `127.0.0.1:9091`) to enable the worker's internal status listener; empty disables it. `GET /healthz` is process health. `GET /internal/status/worker` reports `timestamp_utc` and counters for claims, reclaims, renewals, stale renewals, rejected stale completions and reclaim misses. This is not a public backend API or proof that Docker can run steps. See [persisted lifecycle rules](docs/state-machine.md) for what a claim means.

## Configuration

All configuration is via environment variables. See `../.env.example` for the
full list with defaults and descriptions.

Database configuration supports:

- `DATABASE_URL` (preferred for external/managed Postgres)
- or split fields: `DB_HOST`, `DB_PORT`, `DB_USER`, `DB_PASSWORD`, `DB_NAME`, `DB_SSLMODE`

Optional connection pool settings:

- `DB_MAX_OPEN_CONNS`
- `DB_MAX_IDLE_CONNS`
- `DB_CONN_MAX_LIFETIME` (Go duration, e.g. `30m`)
- `DB_CONN_MAX_IDLE_TIME` (Go duration, e.g. `5m`)

Notification configuration:

- `EMAIL_NOTIFICATIONS_ENABLED`
- `EMAIL_NOTIFICATION_RECIPIENTS` (fallback email recipients when no durable subscription matches)
- `SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `SMTP_FROM_ADDRESS`
- `COYOTE_PUBLIC_URL` (optional externally reachable UI base URL used in Slack/email build detail links)
- `APP_BASE_URL` (legacy-compatible fallback for `COYOTE_PUBLIC_URL`)

Artifact storage configuration:

- `ARTIFACT_STORAGE_PROVIDER` (`filesystem` or `gcs`)
- `ARTIFACT_STORAGE_ROOT` (required for filesystem)
- `ARTIFACT_STORAGE_STRICT` (fail startup on gcs config/init errors when true)
- `ARTIFACT_GCS_BUCKET` (required when provider is `gcs`)
- `ARTIFACT_GCS_PREFIX` (optional)

Worker cache configuration:

- `WORKER_CACHE_STORAGE_ROOT` (local cache snapshot root; defaults to `$TMPDIR/coyote-cache`)
- `CACHE_MAX_SIZE_MB` (local cache retention limit; oldest entries are evicted when exceeded)
- `COYOTE_CACHE_PATH_BYTES_MODE` (optional cache path byte measurement mode: `off`/unset, `sample`, `always`; default is `off`)
- `COYOTE_CACHE_PATH_BYTES_SAMPLE_PERCENT` (optional sampling percentage for `sample` mode, `0-100`; default `10`)
- `COYOTE_CACHE_STORE_SIZE_MODE` (optional cache store total-size measurement mode: `off`/unset, `sample`, `always`; default is `off`)
- `COYOTE_CACHE_STORE_SIZE_SAMPLE_PERCENT` (optional sampling percentage for `sample` mode, `0-100`; default `10`)

Recommended production defaults:

- Keep `COYOTE_CACHE_PATH_BYTES_MODE` unset (or set to `off`) to avoid full cache-directory walks on every step restore/save.
- Use `COYOTE_CACHE_PATH_BYTES_MODE=sample` with a low `COYOTE_CACHE_PATH_BYTES_SAMPLE_PERCENT` (for example `1` to `5`) when you need periodic byte-size observability with lower overhead.
- Use `COYOTE_CACHE_PATH_BYTES_MODE=always` only for short debugging windows.
- Keep `COYOTE_CACHE_STORE_SIZE_MODE` unset (or set to `off`) to avoid expensive total-size scans on every cache save.
- Use `COYOTE_CACHE_STORE_SIZE_MODE=sample` with a low `COYOTE_CACHE_STORE_SIZE_SAMPLE_PERCENT` (for example `1` to `5`) for occasional capacity signals with limited overhead.
- Use `COYOTE_CACHE_STORE_SIZE_MODE=always` only for short debugging windows.

## Pipeline Step Cache DSL

See [Cache declarations](../docs/reference/pipeline.md#cache-declarations).

## Pipeline Parallel Groups

See [Groups and dependencies](../docs/reference/pipeline.md#groups-and-dependencies).

## Explicit Step Dependencies

See [Groups and dependencies](../docs/reference/pipeline.md#groups-and-dependencies) for explicit roots and named predecessors.

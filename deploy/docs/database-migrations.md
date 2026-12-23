# Database Migration Reference

This repository uses Goose for PostgreSQL schema migrations.

## Location and rules

- Migrations live in `backend/db/migrations`.
- Applied migrations are immutable.
- Add new numbered migration files for schema changes.
- Do not edit old applied migration files.
- Prefer deterministic DDL in tracked migrations. Avoid `IF NOT EXISTS` / `IF EXISTS` on schema objects when the migration is asserting expected state; let durable deployments fail loudly on drift or partial manual changes instead of masking them.

## Core commands

Migration 64 introduced `build_jobs.diagnostic_json`; previous binaries ignore the nullable column and old workers may omit typed diagnostics. Its down migration drops stored diagnostics.

From repository root:

```bash
make db-migrate-create name=add_example_column
make db-migrate-status
make db-migrate-up
make db-migrate-down-one
```

Use a custom database DSN when needed:

```bash
make db-migrate-up MIGRATE_DSN='postgres://user:pass@localhost:5432/coyote_ci?sslmode=disable'
```

Compose one-shot migration runner:

```bash
docker compose run --rm migrate
```

## Immutable migration image

The `migrate-runtime` target in [backend/Dockerfile](../../backend/Dockerfile)
contains the Coyote runner using Goose `v3.24.1` and the tracked migration directory. It
accepts `DATABASE_URL` or `DATABASE_URL_FILE`; the file value takes precedence,
matching the application database configuration.

Build it directly when preparing a release image:

```bash
docker build --target migrate-runtime -t coyote-migrate:local ./backend
```

The image runs `migrate up` by default. Running it against an already-current
database exits successfully. `up`, `down`, and `status` use the same PostgreSQL
session advisory lock, including version-table initialization. Make and Compose
use this runner too. Raw Goose CLI/database writers are not supported concurrent
writers. Migration SQL and `goose_db_version` use the `public` schema regardless
of a DSN search-path override.

Read the bundled target without database access:

```bash
docker run --rm "$COYOTE_MIGRATE_IMAGE" target
```

Set `MIGRATION_SCHEMA_TARGET` (or `-target`) to verify an expected image target.
The Helm hook always requires it. A mismatch fails before database writes.
Applied versions absent from the image, including a database ahead of the image,
are rejected. This is version/history verification, not SQL checksum verification;
publishers must verify the exact digest's target and never change applied SQL.
The V3 manifest format and publication immutability contract are unchanged.

## Canonical rollout rule (persistent environments)

- Run migrations before app rollout.
- Do not depend on app startup auto-migration.
- Avoid concurrent first-start migration races.

Schema 67 is forward-only and historically required maintenance on an existing database, including when starting from schema 65. Helm uses `migration.maintenanceAcknowledged`; Compose uses `MIGRATION_MAINTENANCE_ACKNOWLEDGED`. Online approval alone does not permit a maintenance-only change. Fresh installs do not require acknowledgment. See [deployment-examples](https://github.com/coyote-ci/deployment-examples) and your site procedures for release-specific maintenance and coordinated restoration.

## Recommended sequences

### Local development

1. Start database.
2. Run `make db-migrate-up` (or `docker compose run --rm migrate`).
3. Start backend and worker.

### CI

1. Provision ephemeral Postgres.
2. Run `make db-migrate-up` against CI DSN.
3. Run tests after migration step succeeds.

### Production / persistent deployment

Product workloads do not apply migrations on startup. They require the selected release's schema; the site owner coordinates quiescence, migration and rollout.

### Kubernetes deployment contract

The Job uses the digest-pinned `migrate-runtime` image and mounts only the database
DSN as `DATABASE_URL_FILE`. Native Secrets must already exist. Optional GKE CSI
requires the installed CSI driver, secret versions, Workload Identity and IAM.
Optional Cloud SQL uses a native init sidecar with a startup probe; Kubernetes
1.29+ with native sidecars enabled is required. Its identity needs Cloud SQL Client
and database-secret access. Database/network/image access are external prerequisites.

### Automatic Helm lifecycle

The chart's blocking `pre-install,pre-upgrade` hooks create the migrator ServiceAccount,
optional SecretProviderClass, then Job. Deployments remain ordinary resources.
There is no second worker release, manual migration phase, or application startup
migrator. Never bypass hooks with `--no-hooks`.

Goose state is authoritative. A missing application-version annotation does not
mean an empty database. Fresh databases and already-current retries can proceed;
pending changes on an existing database need either known source and target
versions with `migration.onlineUpgradeApproved: true`, or
`migration.maintenanceAcknowledged: true` after quiescing consumers. If needed,
assert a verified legacy source via `migration.sourceVersion`; do not guess it.
Partially completed first installs also require explicit maintenance acknowledgment
when they leave applied migrations but no application history.

Online approval requires release-specific backward-compatibility testing. A
forward version change does not certify the SQL. For breaking
changes, drain work and stop every database consumer before invoking Helm; zero
replicas in the same upgrade take effect only after its pre-upgrade hook. V3
`compatibility.maintenance` describes support lifecycle, not downtime permission.

### Migration 70: Directory reconciliation evidence

Migration 70 adds directory registration pins, mapping rules, and per-human
reconciliation evidence. Existing identities, tokens, manual grants, and audit
rows are not rewritten. The ledger constraint change takes a short exclusive
table lock but does not scan or backfill existing audit rows. Follow the
deployment's normal upgrade approval; an upgrade starting below 69 still has to
meet the earlier maintenance requirements. Migration 70 is forward-only. See
[Google Workspace directory reconciliation](google-workspace-directory.md) for
enabling the background server process after migration.

### Migration 69: IAM audit ledger cutover

Migration 69 adds actor origin, caller credential, typed target and audience to
the existing ledger, backfills historical rows, and builds system and project
pagination indexes. Original ledger values are preserved. The backfill does not
infer legacy actor kind or calling credentials, and defaults legacy rows to
system-only unless the recorded operation is an unambiguous successful
service-account viewer grant or removal.

Migration 69 is irreversible and maintenance-only on an existing database; older audit writers cannot supply the new required fields. For audit reads, all API replicas need the same `SESSION_SECRET` or `SESSION_SECRET_FILE`. Trusted-header auth can operate without it, but authorized audit reads return `503`. See the [audit event catalog](../../backend/docs/audit-events.md) for historical limits and key rotation behavior.

### Migration 68: durable human authentication cutover

Migration 68 initializes a positive `users.auth_generation` to 1 and adds an initially empty, unique OIDC issuer/subject pair. It does not rewrite principal IDs, roles, memberships, or PATs and cannot infer bindings from email. New binaries require schema 68. Older binaries can ignore the binding, accept generation-less cookies, or change provisioning emails even after the additive DDL; they must not serve or write concurrently with the new binaries.

Human lifecycle administration uses schema 68 without additional DDL, but still requires a coordinated application cutover. Drain authenticated requests and streams and stop older API/MCP and notification planning and dispatch processes before enabling lifecycle operations. Older code can hard-delete humans, write grants for an inactive target, or bypass delivery cancellation and eligibility checks. Do not mix application versions or use the backend checkpoint as a standalone release; ship the matching frontend. After an offboarding, do not roll back to those binaries merely because they can open schema 68. Prefer a forward fix; a separately approved consistent restore would lose later writes and can restore credentials, sessions and private delivery eligibility that were intentionally removed. Reconcile offboarding state before reopening access after a restore.

Private email and Slack plans carry the recipient's authentication generation until commit. PostgreSQL locks the recipient principal and persists only deliveries for an active human with the same generation. Disable terminally cancels existing pending, retrying, and claimed private rows in the same transaction. Private claims cannot create a row, and legacy private rows without a persisted human recipient fail permanently on acquisition without matching an email address or Slack member to a new identity. Shared targets do not use this fence, including organizational email that happens to match a user's address.

Immediately before calling the external provider, dispatch checks that the persisted human is active and the exact claim is still sending and unexpired. This check is an authorization snapshot, not an external cancellation guarantee: a send authorized before disable commits may start or complete afterward. No database lock is held during the provider call. Late results cannot change a suppressed row, and recovery cannot claim it again.

Online approval alone does not permit this cutover. The provider's SSO session is independent of a Coyote cookie. Restoring pre-upgrade data without rotating Coyote signing material can give old cookies authority again.

### Migration 65: shared principal maintenance cutover

Migration 65 removes `users.global_role` and renames `project_memberships.user_id`.
Old server, MCP, and worker binaries are incompatible with schema 65; new
binaries must not serve against an earlier schema. Use a maintenance window,
not `migration.onlineUpgradeApproved`.

The transactional migration preserves identity IDs, roles, membership, PATs and attribution. A failure rolls back migration 65, not prior successful migrations. `Down` is intentionally unsupported.

### Migration 66: service accounts and administrative audit

Schema 66 extends the principal kind constraint, adds a stored generated key
and paired service-account profile, and creates the administrative audit table.
It does not backfill or change human identities, roles, memberships, PATs, or
historical attribution. Adding the generated key can rewrite and exclusively
lock `principals`; schedule maintenance. On an existing database the guarded
Helm migrator requires `migration.maintenanceAcknowledged: true` to apply 66,
even if online approval is set. Fresh installs do not require that approval.
The release declares `schema_target: "66"`; `maintenance: active` still refers
to release support, not migration approval.

Goose applies 66 in one transaction; its `Down` is intentionally unsupported. Schema 66 introduced service-account administration, not machine authentication.

### Failure and retry

Failed Jobs are retained without automatic retry, and a Helm timeout does not
cancel the Job. The chart refuses to replace hook identities while a previous
Job is nonterminal. A same-revision retry may replace its terminal Job; newer
revisions retain older Jobs. Goose skips successful migrations and rolls back
only the failed transaction, not earlier migrations or nontransactional SQL.
Use the site's recovery procedure without exposing the DSN.

`migration.activeDeadlineSeconds` defaults to 600, minimum 60. The runner deadline
is 30 seconds shorter, including bounded lock acquisition (about 120 seconds).
Set Helm's timeout above the Job deadline plus workload startup time; increase
both deliberately for reviewed long migrations. Avoid `--atomic` and
`--cleanup-on-fail`; a failed Helm operation does not imply database rollback.

Helm uninstall does not clean up hook resources. The advisory lock protects SQL,
not rollout ordering across separate Helm releases sharing a database.

### Rollback

There is no automatic database rollback. Helm rollback restores application
resources only; use it only for binaries certified compatible with the current
schema. Otherwise prefer a forward fix or a separately planned consistent restore.
Manual `make db-migrate-down-one` is an explicit operator action, never a deployment
recovery default. Back up database and artifact state together.

The supported Helm lifecycle is the unified chart's automatic hook. Historical
deployment recovery evidence and chart packages are archived outside Git.

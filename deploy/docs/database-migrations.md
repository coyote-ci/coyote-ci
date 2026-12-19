# Database Migrations Runbook

This repository uses Goose for PostgreSQL schema migrations.

## Location and rules

- Migrations live in `backend/db/migrations`.
- Applied migrations are immutable.
- Add new numbered migration files for schema changes.
- Do not edit old applied migration files.
- Prefer deterministic DDL in tracked migrations. Avoid `IF NOT EXISTS` / `IF EXISTS` on schema objects when the migration is asserting expected state; let durable deployments fail loudly on drift or partial manual changes instead of masking them.

## Core commands

For migration 64, apply the schema update before rolling out the new server and worker. The new binaries query `build_jobs.diagnostic_json`; the previous binaries use explicit column lists and can continue running against schema 64, ignoring the nullable column. Attempts completed by an old worker during the rollout can lack typed diagnostics, and that worker still uses its previous timeout classification. When rolling back application binaries, leave migration 64 applied; its down migration drops stored diagnostics. Use the migration image that includes version 64 against the upgraded database.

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

Schema 67 is forward-only. On an existing database, schedule downtime and drain and stop old writers before applying it, including when starting from schema 65 (which also needs migration 66). Take and verify a coordinated backup of PostgreSQL and authoritative blob stores before acknowledging maintenance. Helm uses `migration.maintenanceAcknowledged=true`; the Compose migrator uses `MIGRATION_MAINTENANCE_ACKNOWLEDGED=true`. Online-upgrade approval alone is not sufficient. Fresh installs do not require acknowledgment. On failure keep writers stopped, inspect the migration logs and Goose history, and retry only after correcting the cause. Recover an incompatible upgrade by restoring the coordinated backup to a stopped installation with the matching release, not by trying to reverse migration 67 or deleting ledger rows.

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

1. Run migrations once in a controlled deploy step.
2. Verify migration status.
3. Roll out backend and worker instances.

### Kubernetes deployment contract

The Job uses the digest-pinned `migrate-runtime` image and mounts only the database
DSN as `DATABASE_URL_FILE`. Native Secrets must already exist. Optional GKE CSI
requires the installed CSI driver, secret versions, Workload Identity and IAM.
Optional Cloud SQL uses a native init sidecar with a startup probe; Kubernetes
1.29+ with native sidecars enabled is required. Its identity needs Cloud SQL Client
and database-secret access. Database/network/image access are external prerequisites.

### Automatic Helm lifecycle

Use `helm upgrade --install ... --wait --timeout 15m` as shown in the
[Helm guide](../helm/README.md#migrate-and-install). For first native install or
schema-76 cutover, hold runtime replicas at zero until the hook succeeds and
the [recovery operator initializes the descriptor](native-authentication.md#kubernetes-and-helm).
Initialized installations can use the desired replica counts directly.
Blocking `pre-install,pre-upgrade` hooks create the migrator ServiceAccount,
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

On existing installations, schedule maintenance, drain traffic and stop old
database consumers, and verify the coordinated database and blob-store backup
before applying the pinned schema-69 migrator. Use
`migration.maintenanceAcknowledged=true` in Helm or
`MIGRATION_MAINTENANCE_ACKNOWLEDGED=true` in Compose; online approval alone is
insufficient. Fresh databases do not need acknowledgment. New writers require
schema 69, and older audit writers cannot supply its required fields. Confirm
Goose recorded version 69 before starting only matching API and worker
binaries. Do not mix versions. Use a forward fix on failure; migration 69 is
not reversible. Restoring a verified pre-upgrade backup requires stopping the
installation and restoring the matching binaries and blob data together.

Before reopening ingress, configure the same `SESSION_SECRET` or
`SESSION_SECRET_FILE` value on every API replica that serves audit reads. Check
that an interactive administrator can read the system ledger and that a project
owner's feed is scoped to that project. Trusted-header mode can operate without
the key, but authorized audit reads return `503` until it is configured. See the
[audit event catalog](../../backend/docs/audit-events.md) for historical limits
and the effect of key rotation.

### Migration 68: durable human authentication cutover

Migration 68 initializes a positive `users.auth_generation` to 1 and adds an initially empty, unique OIDC issuer/subject pair. It does not rewrite principal IDs, roles, memberships, or PATs and cannot infer bindings from email. New binaries require schema 68. Older binaries can ignore the binding, accept generation-less cookies, or change provisioning emails even after the additive DDL; they must not serve or write concurrently with the new binaries.

Human lifecycle administration uses schema 68 without additional DDL, but still requires a coordinated application cutover. Drain authenticated requests and streams and stop older API/MCP and notification planning and dispatch processes before enabling lifecycle operations. Older code can hard-delete humans, write grants for an inactive target, or bypass delivery cancellation and eligibility checks. Do not mix application versions or use the backend checkpoint as a standalone release; ship the matching frontend. After an offboarding, do not roll back to those binaries merely because they can open schema 68. Prefer a forward fix; a separately approved consistent restore would lose later writes and can restore credentials, sessions and private delivery eligibility that were intentionally removed. Reconcile offboarding state before reopening access after a restore.

Private email and Slack plans carry the recipient's authentication generation until commit. PostgreSQL locks the recipient principal and persists only deliveries for an active human with the same generation. Disable terminally cancels existing pending, retrying, and claimed private rows in the same transaction. Private claims cannot create a row, and legacy private rows without a persisted human recipient fail permanently on acquisition without matching an email address or Slack member to a new identity. Shared targets do not use this fence, including organizational email that happens to match a user's address.

Immediately before calling the external provider, dispatch checks that the persisted human is active and the exact claim is still sending and unexpired. This check is an authorization snapshot, not an external cancellation guarantee: a send authorized before disable commits may start or complete afterward. No database lock is held during the provider call. Late results cannot change a suppressed row, and recovery cannot claim it again.

On existing installations, schedule maintenance, drain authenticated traffic including open log streams, and stop old API/MCP processes and any other identity writers. Verify a coordinated backup, then acknowledge maintenance and run the pinned schema-68 migrator. Online approval alone does not permit this cutover. Start only schema-68-aware replicas. Require users to sign in again; the provider may reuse its own SSO session. Before reopening normal access, verify expected administrator identities and their verified provider accounts against preauthorized emails, then have the intended administrators complete and verify their first login. Test a trusted-header installation through its trusted proxy and confirm existing PAT and machine consumers still work.

Do not roll back merely by restarting older readers or writers. Prefer a forward fix. If recovery requires restoring the pre-upgrade database and matching binaries, stop the installation first and account for discarded bindings and writes; rotate the Coyote session signing secret before serving OIDC traffic so old cookies cannot regain authority. A provider's SSO session is independent of the Coyote cookie.

### Migration 65: shared principal maintenance cutover

Migration 65 removes `users.global_role` and renames `project_memberships.user_id`.
Old server, MCP, and worker binaries are incompatible with schema 65; new
binaries must not serve against an earlier schema. Use a maintenance window,
not `migration.onlineUpgradeApproved`.

1. Block external ingress and new triggers. Stop new claims and drain in-flight
   builds, execution workloads, workspace helpers, and background tasks. Keep
   internal completion paths available until the drain is done.
2. Stop every old server, MCP, worker, and external consumer of the database,
   including workers in the Helm execution namespace. Pause autoscalers and
   reconcilers that could restart them. Confirm consumers have exited before
   migrating. Scaling down in the same Helm upgrade is too late: the blocking
   pre-upgrade hook runs first.
3. Check actual Goose migration history; do not assume version 64 is applied.
   Secure a verified, restorable database backup and matching artifact/workspace
   storage snapshot. Retain the session signing configuration and exact old
   application images. Record the pre-cutover user IDs, roles, memberships,
   timestamps, and attribution for comparison without exposing credentials.
4. Apply the pinned migration image targeting 65. For Helm, set
   `migration.maintenanceAcknowledged: true`. To inspect migrated data before
   starting new consumers, keep their desired replicas at zero during this
   upgrade, then use an already-current upgrade to restore replica counts. For
   Compose, run the one-shot migrator while consumers are stopped.
5. Verify Goose history, one active human principal per existing user with
   unchanged ID, role and timestamps, complete membership parity, validated
   foreign keys, and unchanged token and attribution rows. Keep ingress closed.
6. Start only the new server, MCP, and compatible workers. Smoke-test existing
   sessions and PATs, admin/viewer and cross-project authorization, artifact
   reads, and an execution through completion. Reopen ingress, resume triggers,
   and restore autoscaling and reconciliation once checks pass.

Goose applies 65 transactionally; failure rolls back that migration, not
earlier successful migrations in the same run. Verify actual schema history
before choosing recovery. `Down` is intentionally unsupported. After commit,
use a forward fix or restore the verified database and matching storage backup
with compatible binaries. Helm rollback alone does not restore the schema.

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

1. Block external ingress, new triggers and claims. Drain active workloads and
   background tasks, keeping internal completion paths available until drained.
2. Stop every database consumer and confirm it has exited. Pause autoscalers
   and reconcilers that could restart consumers. Scaling down in the same Helm
   upgrade is too late: the blocking pre-upgrade hook runs first.
3. Check Goose history and record the schema-65 baseline and pinned images.
   With writers quiesced, take the final verified, restorable database backup
   and matching artifact/workspace storage snapshot. Retain the session signing
   configuration.
4. Apply the pinned migrator targeting 66 with maintenance acknowledged.
   For Helm, keep desired replicas at zero to inspect migrated data before
   restarting consumers. For Compose, use the one-shot migrator while stopped.
   Verify Goose history, validated human and service-account pairing and role
   constraints, and exact human principal, membership, PAT, and attribution
   parity without disclosing secrets. Verify the new tables are initially empty.
5. Start the compatible consumers and retire older API and admin writers
   before provisioning service accounts. Verify existing session and PAT reads
   (including artifact retrieval) and session-only administration before
   reopening ingress and restoring triggers and reconciliation. There is no
   machine authentication in this release.

Goose applies 66 in one transaction. A failure rolls back this migration; check
the actual history before retrying. `Down` is intentionally unsupported. After
commit, use a forward fix or restore the verified database and matching storage
backup with compatible images;
Helm rollback alone does not restore schema or recover subsequent writes.

### Failure and retry

1. Inspect the failed release and retained Job before changing anything:

   ```bash
   helm status coyote-ci -n "$COYOTE_NAMESPACE"
   kubectl -n "$COYOTE_NAMESPACE" get jobs -l app.kubernetes.io/instance=coyote-ci,app.kubernetes.io/name=coyote-migrate
   kubectl -n "$COYOTE_NAMESPACE" describe job "$MIGRATION_JOB"
   kubectl -n "$COYOTE_NAMESPACE" logs job/"$MIGRATION_JOB" -c migrate
   ```

2. Resolve missing Secret/IAM/network/image prerequisites, lock contention, or SQL
   failure. Do not expose the DSN in diagnostic output. Capture Job status/logs
   before deletion. Failed Jobs are retained and have no automatic retry.
3. Wait until the old Job has a terminal Complete/Failed condition and no migration
   process remains. A Helm timeout does not cancel its Job. The chart refuses to
   replace hook identities while an earlier release Job is nonterminal. If Helm
   metadata remains pending after an interrupted operation, resolve it through the
   documented Helm recovery process before retrying; do not delete release metadata
   or hook identities while work may still be running.
4. Repeat the same Helm command with the same immutable release/image. Goose skips
   successful migrations; an individual transactional failure rolls back that
   migration, not earlier successes. Nontransactional SQL requires separate recovery.
   A same-revision retry may replace its old terminal Job; new revisions retain old
   Jobs. Archive and prune evidence deliberately.

`migration.activeDeadlineSeconds` defaults to 600, minimum 60. The runner deadline
is 30 seconds shorter, including bounded lock acquisition (about 120 seconds).
Set Helm's timeout above the Job deadline plus workload startup time; increase
both deliberately for reviewed long migrations. Avoid `--atomic` and
`--cleanup-on-fail`; a failed Helm operation does not imply database rollback.

Helm uninstall does not clean up hook resources. Preserve audit evidence, then
remove obsolete Jobs and unused migration identities only when no attempt runs.
Serialize deploy operations even across separate Helm releases sharing a database;
the advisory lock protects SQL, not application rollout ordering.

### Rollback

There is no automatic database rollback. Helm rollback restores application
resources only; use it only for binaries certified compatible with the current
schema. Otherwise prefer a forward fix or a separately planned consistent restore.
Manual `make db-migrate-down-one` is an explicit operator action, never a deployment
recovery default. Back up database and artifact state together.

The supported Helm lifecycle is the unified chart's automatic hook. Historical
deployment recovery evidence and chart packages are archived outside Git.

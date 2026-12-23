# Coyote CI on GCP Cloud SQL (PostgreSQL)

This reference describes the product's connection contract for Cloud SQL. The [public GKE deployment example](https://github.com/coyote-ci/deployment-examples/tree/main/kubernetes/gke) owns platform setup.

Coyote runtime requirements stay the same across providers:

- Backend and worker require PostgreSQL for durable state.
- In-memory repositories are not durable and are intended for tests/non-production scenarios.
- Managed database provider choice is a deployment concern.

## Required runtime environment

Set these environment variables for both backend and worker:

- `DATABASE_URL` (recommended for direct environment injection) or `DATABASE_URL_FILE` (recommended for mounted secret files)
- `GITHUB_WEBHOOK_SECRET`

Example:

```bash
DATABASE_URL='postgres://coyote_app:${DB_PASSWORD}@127.0.0.1:5432/coyote_ci?sslmode=disable'
DB_MAX_OPEN_CONNS=20
DB_MAX_IDLE_CONNS=10
DB_CONN_MAX_LIFETIME=30m
DB_CONN_MAX_IDLE_TIME=5m
GITHUB_WEBHOOK_SECRET='replace-me'
```

`DATABASE_URL_FILE` reads a file containing the URL, trims surrounding whitespace, and takes precedence over `DATABASE_URL`. For example, a GKE Secret Manager CSI mount can use:

```bash
DATABASE_URL_FILE=/var/run/secrets/coyote/database-url
```

Notes:

- Use `DATABASE_URL` or `DATABASE_URL_FILE` for external Postgres. Split `DB_*` fields are still supported, but an explicit URL source is clearer for managed deployments.
- Tune pool values to your Cloud SQL instance size and expected concurrency.

## Recommended connection approach: Cloud SQL Auth Proxy

When using the optional Helm `cloudSql` sidecar, `DATABASE_URL` targets its local proxy host and port. The chart has no Cloud SQL dependency when that option is off. IAM, network access and the proxy's upstream connection are site prerequisites; Coyote itself uses ordinary PostgreSQL transport.

## Alternative: private IP direct connection

If your deployment runs in the same VPC and network policy allows it, you can connect to Cloud SQL private IP directly.

- Set `DATABASE_URL` host to the private IP / DNS endpoint.
- Prefer `sslmode=verify-full` with a trusted CA and the database certificate's DNS name.
- Keep credentials in secret storage, not committed files.

## Secrets handling expectations

- Do not commit DB credentials or webhook secrets.
- Inject secrets via your deploy platform (Secret Manager, CI/CD secret variables, or runtime secret mounts).
- Rotate database credentials and webhook secret on a regular schedule.

## Migrations and startup

- Run Goose migrations from `backend/db/migrations` before starting backend/worker.
- Migration history is tracked by Goose in the target database.

The chart's blocking hook owns migrations for Helm installations; it requires DB access independently of the runtime consumers. Do not run a second manual migrator. See the [migration contract](database-migrations.md).

## Operations notes

- Backups, point-in-time recovery, and HA are managed at the Postgres provider layer (Cloud SQL in this profile).
- Coyote expects durable PostgreSQL semantics and does not provide its own database durability layer.
- Monitor connection counts and saturation (`max_connections`) and adjust pool sizing/env vars as needed.

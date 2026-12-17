# Single-host Docker Compose installation

Use a dedicated trusted Docker host (Linux amd64 or arm64), Compose 2.24.4+ with Buildx, POSIX shell, curl, jq and OpenSSL. Allow registry, source and release HTTPS access. No source checkout, compiler or Coyote CLI is needed. This is not the [contributor stack](../../docs/contributing/local-development.md).

## First installation

Choose [local evaluation or an authenticated deployment](../../docs/deployment.md) before installing. The commands below use the historical **0.0.35** release (schema **63**), accepted on a clean Linux ARM64 Docker host. AMD64 images are published, but that acceptance did not run on AMD64. These pins do not describe the current source checkout.

Start in a private path without spaces, with port 3000 free and no existing Compose project named `coyote`. Allow HTTPS to the release store, GitHub and image registries. The proof also needs Bash, Git 2.28+ and `cmp`, and pulls `alpine:3.20`. On Docker Desktop use a file-shared host path. For a different release, use its [published manifest and installer commit](../../docs/deployment.md#select-a-release), not these checksums, a branch, or a guessed tag. Fetch the installer as a file; do not pipe it into a shell.

```sh
set -eu
VERSION=0.0.35
INSTALLER_COMMIT=a188bb5d0896d4771114f3985c330c660f43b8e1
umask 077
mkdir coyote-install
cd coyote-install
curl -fSLo install-assets.sh "https://raw.githubusercontent.com/coyote-ci/coyote-ci/$INSTALLER_COMMIT/deploy/compose/install-assets.sh"
sha256() { openssl dgst -sha256 -r "$1" | awk '{print $1}'; }
test "$(sha256 install-assets.sh)" = 2b50ab639da957a177c858853d5f368b5cd836c4d05c0a53b92d5fb58083b52d
sh install-assets.sh "$VERSION"
R="$PWD/releases/$VERSION"
test "$(sha256 "$R/manifest.json")" = 8ff8219974a663679298c380e872a35d5cf313aceb810bfc5803f68dbc3bd590
sh "$R/install-assets.sh" init
```

Run the install blocks in order in a fresh shell on the Docker host. The installer checks the five registry indexes for both architectures and stores the original manifest, coordinated `release.env`, and commit-matched assets under `releases/VERSION`. `init` creates `site/site.env`, site secrets, and a private workspace. Neither operation replaces existing files. Keep absolute paths free of whitespace and shell metacharacters, and keep the site and secrets directories mode 0700. The database URL file must be readable by the non-root MCP container; its parent directory protects it on the host. Do not source env files or export site or component image overrides.

### Start local evaluation

Use the bundled PostgreSQL 17 overlay and the explicit disabled-identity overlay **only for isolated local evaluation**. The UI supplies a synthetic administrator without login. Do not expose it through a proxy, tunnel, ingress, or non-loopback bind. Use a unique `-p` and set `WEB_PORT` in `site.env` if other instances exist; keep the project name and port consistent for follow-up commands. For a shared site, follow **Authenticated deployment** below instead.

```sh
SITE="$PWD/site"
dc() (
  unset COYOTE_SERVER_IMAGE COYOTE_WORKER_IMAGE COYOTE_FRONTEND_IMAGE COYOTE_MIGRATE_IMAGE COYOTE_MCP_IMAGE MIGRATION_SCHEMA_TARGET
  docker compose -p coyote --env-file "$SITE/site.env" --env-file "$R/release.env" -f "$R/docker-compose.prod.yml" -f "$R/postgres.yml" -f "$R/evaluation.yml" "$@"
)
dc config --quiet
dc pull
dc up -d --wait
dc ps -a
dc logs migrate
test "$(dc port frontend 3000)" = 127.0.0.1:3000
curl -fsS http://127.0.0.1:3000/api/readyz
curl -fsS http://127.0.0.1:3000/api/me | jq -e '.data.auth_mode == "disabled" and .data.user.id == "disabled-mode-user"'
dc exec -T worker docker version
```

Expect `migrate` to exit **0**, the API readiness call to succeed, and Docker to report both client and daemon information. In `dc ps -a`, the frontend should be the only published host port, bound to loopback. If you changed `WEB_PORT`, use that port in the checks and URLs below. Visit `http://127.0.0.1:3000` and check **Workers** for a fresh persisted heartbeat. Worker process health and a successful `docker version` are not proof that a job runs.

### Run a proof build

The release's smoke script creates a disposable project and saved job with a fixed inline pipeline. It checks for a real Alpine Docker step without a step-mounted Docker socket, looks for the persisted `coyote-compose-ok` log marker, and compares the downloaded `proof.txt` byte for byte. Even inline jobs need Git source. Use an empty, test-owned repository with one local commit and copy the same bundle into both containers. This needs no remote repository, Git credentials, GitHub App, or other integration.

```sh
FIXTURE=$(mktemp -d "$PWD/coyote-fixture.XXXXXXXX")
ORIGIN="/tmp/$(basename "$FIXTURE").git"
git init -q -b main "$FIXTURE/source"
git -C "$FIXTURE/source" -c user.name='Coyote proof' -c user.email=proof@localhost \
  -c commit.gpgsign=false -c core.hooksPath=/dev/null commit -q --allow-empty -m 'Local proof fixture'
git -C "$FIXTURE/source" bundle create "$FIXTURE/origin.bundle" main
for service in server worker; do
  dc cp "$FIXTURE/origin.bundle" "$service:$ORIGIN.bundle"
  dc exec -T "$service" git clone -q --bare "$ORIGIN.bundle" "$ORIGIN"
done
```

```sh
WEB=http://127.0.0.1:3000 \
  SMOKE_REPOSITORY="file://$ORIGIN" \
  SMOKE_REF=main bash "$R/prod-smoke.sh"
```

Expect `Verified persisted log and exact artifact`. Record the reported build and artifact IDs. In **Activity > Builds**, open that build and inspect the `verify` step log. The script leaves the records in place. For a manual run, use `file://$ORIGIN` (substitute its actual value) in [Your first Coyote build](../../docs/getting-started.md#save-a-job). If a check fails, see [installation acceptance](../../docs/deployment.md#installation-acceptance).

### Check persistence and stop

From the same installation directory, run `dc down` followed by `dc up -d --wait`. This recreates containers while retaining the named volumes. Check `/api/readyz` and the worker heartbeat again. Reopen the **same build**, confirm the step log still contains `coyote-compose-ok`, and set `BUILD_ID` and `ARTIFACT_ID` to the values from the smoke output to verify the **same artifact**:

```sh
: "${BUILD_ID:?set the recorded build ID}" "${ARTIFACT_ID:?set the recorded artifact ID}"
curl -fsS "http://127.0.0.1:3000/api/builds/$BUILD_ID/artifacts/$ARTIFACT_ID/download" -o proof-after-restart.txt
printf 'coyote-compose-ok\n' | cmp - proof-after-restart.txt
```

`cmp` exits zero with no output when the bytes match. The container-local Git origins do not survive recreation; repeat the bundle copy and clone before rerunning a job that uses them. When done, `dc stop` leaves containers and volumes, and `dc down` removes containers and the project network but preserves named volumes. Only use `dc down -v` to deliberately discard **this evaluation project's** database, artifact, workspace revision and cache volumes. It does not remove host files, site secrets or the downloaded release. Never use `-v` for a restart or upgrade.

## Authenticated deployment

- **OIDC:** omit `-f "$R/evaluation.yml"` from `dc`. Set `COYOTE_PUBLIC_URL` to the public HTTPS URL (no trailing slash), and set the issuer and client ID in `site/site.env` using `site.env.example`. For a new install or recovery, configure the bootstrap email, registration ID, tenant and, when required, independently verified subject using the [OIDC cutover and recovery guide](../../backend/docs/oidc-provider-registration.md#schema-71-cutover). Existing installations with a bound recovery admin can omit bootstrap settings. Store the provider secret in `site/secrets/oidc_client`; preserve `site/secrets/session`. Terminate TLS at a trusted host proxy to the loopback frontend; replace incoming forwarded headers with the real Host and HTTPS scheme. Register `/auth/callback` at the public URL. Verify unauthenticated `/api/me` is denied, use `/auth/login`, verify the administrator, then log out (POST `/auth/logout` clears the local cookie, not the IdP session). For interactive acceptance the smoke script accepts a protected test cookie jar (`SMOKE_COOKIE_JAR`) for the authenticated ingress.
- **Push events:** In every Compose mode, send the site-owned `site/secrets/push_event` value in `X-Coyote-Secret` over a trusted connection. `init` generates this credential independently of the session secret. For an existing site, create the missing file before upgrading with `(umask 077; set -C; openssl rand -hex 32 > site/secrets/push_event)`. To rotate, replace the secret, recreate the server, and update trusted senders. Do not put the value in `site.env`.
- **External PostgreSQL:** omit `-f "$R/postgres.yml"`. Supply a complete `postgres://...` URL in `site/secrets/database_url` instead. Use a reachable hostname, URL-escaped credentials, `sslmode=verify-full` and a trusted CA. For a private CA mount its PEM read-only at the same `sslrootcert` path in migrate/server/worker/MCP via a site overlay. Use an owned application database/schema and sufficient DDL rights for Goose and DML/sequence rights for runtime; cluster superuser is not required. Never point a candidate install at production. See [database configuration](gcp-cloud-sql-postgres.md).
- **Trusted header:** replace evaluation overlay with `header.yml`. Set `BOOTSTRAP_ADMIN_EMAILS` and `TRUSTED_PROXY_NETWORK` to a dedicated external Docker network. Attach only the authenticating proxy and frontend there; do not attach users/workloads to either service network. No frontend or API host ports are published. Proxy to `frontend:3000`, deny anonymous access on all routes, **discard** incoming `X-Coyote-User-Email` and `X-Coyote-User-Name`, set them exclusively from verified identity, overwrite forwarded scheme/host, and implement login/logout at the proxy. This overlay does not authenticate a user by itself. Verify anonymous denial even when identity headers are supplied and verify the actual authenticated identity is unchanged by those headers. Host/network administrators are trusted.
- **MCP:** use `dc --profile mcp up -d --wait`. No host port; never route it through a generic unauthenticated gateway. Follow the [MCP integration guide](../../docs/guides/mcp.md) for trusted origins, scoped bearer tokens, and client configuration. `/readyz` is not an auth test. Test the MCP endpoint with missing, invalid and valid tokens.

### Multiple OIDC Providers

Replace `-f "$R/evaluation.yml"` in `dc` with `-f "$R/oidc-registry.yml"`, after the base Compose file. Keep this overlay for all operations on the registry deployment, including upgrades. It removes the legacy `oidc_client` mount; no placeholder file is needed. Leave the overlay out for a legacy single-provider deployment, which continues to read `site/secrets/oidc_client`.

Set `OIDC_PROVIDERS` as a single JSON value in `site.env` using the [provider registry examples](../../backend/docs/oidc-provider-registration.md#provider-registry). For `client_secret_env` entries, put the named variables in the server-only `${SITE_DIR}/secrets/oidc-providers.env` file (or set `OIDC_PROVIDER_ENV_FILE` to an absolute path). For `client_secret_file` entries, use a site overlay to mount each real secret read-only on the server at the path specified in the registry. Restrict the secret files and avoid printing fully resolved `docker compose config` output with real credentials.

To opt into [GitHub.com human sign-in alongside Google](../../backend/docs/oidc-provider-registration.md#githubcom-and-google-together), add a `kind: github` entry with the dedicated OAuth App's client ID, its exact named callback URL, and one secret reference. Do not copy `issuer`, `scopes`, or Google directory fields into the GitHub entry. Existing entries without `kind` remain OIDC.

Development Compose uses the same variables and defaults the optional server env file to the Git-ignored `.env.oidc.local` at the repository root. If you override `OIDC_PROVIDER_ENV_FILE`, keep the secret file outside the checkout.

Forward `/auth` and all subpaths to Coyote without rewriting paths. Coyote's application access log records callback route patterns without queries; the bundled Nginx disables access and error logging for `/auth/callback` and its subpaths, even for failed requests. Configure any external proxy or log collector separately to omit callback queries. Apply schema 72 and follow the [coordinated rollout requirements](../../backend/docs/oidc-provider-registration.md#login-requests-and-rollouts). Set `COYOTE_DIRECTORY_REGISTRATION_ID` when using Google directory reconciliation with the registry.

## Storage and trust

Service account credentials are disabled by default. The instance switch and lifetimes are optional server-only settings in `site/site.env`; recreate the server after changing them. Leave them disabled for the evaluation overlay. See [service account credential management and activation](../../backend/docs/service-account-credentials.md) before enabling them on an authenticated installation.

PostgreSQL owns metadata, leases and logs. Named volumes hold authoritative artifact bytes and workspace revisions shared by server and worker. Worker cache snapshots persist but are regenerable. Execution worktrees and runtime cache binds are disposable: the worker and the host daemon **must see the same absolute workspace directory**. Do not reuse another installation's workspace. GCS remains opt-in: configure matching provider/bucket/prefix settings and scoped application-default credentials on each consumer via a site overlay; retain old provider access while rows reference it. See [GCS artifacts](gcp-gcs-artifacts.md) and [workspace revisions](../../backend/docs/workspace-revisions.md).

Only the worker gets the host Docker socket. This gives it root-equivalent host authority; a shared daemon is not strong multi-tenant isolation. `WORKER_MOUNT_DOCKER_SOCKET=true` passes the socket into **every step on this worker**, not just one trusted job. Leave it false for normal work. Heartbeat and lease reclaim can repeat side effects. Immutable managed-image references work without a server-side Docker client; refreshing a tag through the local managed-image publisher requires one and is not supported here. Do not grant the API server the socket. Provider-backed Kubernetes workflows are unchanged.

## Maintenance and recovery

For authenticated smoke validation, `SMOKE_NETRC` may name a mode-0600 netrc for a test proxy. Never use a caller-supplied identity header as proof of authentication. Track registry-native managed-image tag resolution and fail-closed handling for unknown global auth modes separately; the supplied overlays use literal supported modes only.

`dc logs -f server worker frontend` inspects services. `dc --profile mcp down` stops the project without deleting data. Restart using the same project, site, workspace and volumes. **`down -v` deletes named volumes**, not external DBs, GCS objects or host binds; never use it for an upgrade.

Record `jq -r .release "$R/manifest.json"`. Download the new release into a separate directory with `sh install-assets.sh "$NEW_VERSION"`; do **not** run `init` again. Drain work and quiesce ingress, then stop all old writers including MCP. Keep DB running for a consistent dump; back up database, both authoritative blob stores, secrets and site config together. Verify the backup can be restored. For bundled DB use `dc exec -T db pg_dump -U coyote -Fc coyote_ci > database.dump` into protected backup storage. Review the [migration runbook](database-migrations.md).

```sh
dc --profile mcp stop frontend worker mcp server
R="$PWD/releases/$NEW_VERSION"
dc config --quiet && dc --profile mcp pull &&
  MIGRATION_MAINTENANCE_ACKNOWLEDGED=true dc up --force-recreate --no-deps --exit-code-from migrate migrate &&
  dc up -d --wait
```

Run the last command with `--profile mcp` if previously enabled. A failed migration must leave writers stopped; diagnose before retrying. Do not use `start` or `--no-deps` on application services to bypass the gate. Recheck `/api/readyz`, an old artifact by ID, worker heartbeat and a new proof job. No zero-downtime guarantee: an old image may not understand a migrated schema. Recover incompatible upgrades by restoring the coordinated backup to a stopped installation with its previous release, not by repointing a tag or automatically running `down` migrations.

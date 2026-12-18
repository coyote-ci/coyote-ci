# Single-host Docker Compose installation

Use a dedicated trusted Docker host (Linux amd64 or arm64), Compose 2.24.4+ with Buildx, POSIX shell, curl, jq and OpenSSL. Allow registry, source and release HTTPS access. No source checkout, compiler or Coyote CLI is needed. This is not the [contributor stack](../../docs/contributing/local-development.md).

## First installation

Choose [local evaluation or an authenticated deployment](../../docs/deployment.md) before installing. The commands below use the historical **0.0.35** release (schema **63**), accepted on a clean Linux ARM64 Docker host. AMD64 images are published, but that acceptance did not run on AMD64. These pins do not describe the current source checkout.

Start in a private parent path without spaces. The evaluation example uses the `coyote-install` directory, Compose project `coyote` and loopback port 3000; choose unused values if any are already in use. For an authenticated install, follow the directory and project selection under **Authenticated deployment** before running this block. Allow HTTPS to the release store, GitHub and image registries. The proof also needs Bash, Git 2.28+ and `cmp`, and pulls `alpine:3.20`. On Docker Desktop use a file-shared host path. For a different release, use its [published manifest and installer commit](../../docs/deployment.md#select-a-release), not these checksums, a branch, or a guessed tag. Fetch the installer as a file; do not pipe it into a shell.

```sh
set -eu
VERSION=0.0.35
INSTALLER_COMMIT=a188bb5d0896d4771114f3985c330c660f43b8e1
umask 077
INSTALL_DIR=${INSTALL_DIR:-coyote-install}
mkdir "$INSTALL_DIR"
cd "$INSTALL_DIR"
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

Use the bundled PostgreSQL 17 overlay and the explicit disabled-identity overlay **only for isolated local evaluation**. The UI supplies a synthetic administrator without login. Do not expose it through a proxy, tunnel, ingress, or non-loopback bind. Set `COYOTE_COMPOSE_PROJECT` to a unique name and `WEB_PORT` in `site/site.env` to a free port if other instances exist; keep the project name and port consistent for follow-up commands. For a shared site, follow **Authenticated deployment** below instead.

```sh
COYOTE_COMPOSE_PROJECT=${COYOTE_COMPOSE_PROJECT:-coyote}
SITE="$(pwd -P)/site"
dc() (
  unset SITE_DIR WORKSPACE_ROOT WEB_PORT COYOTE_SERVER_IMAGE COYOTE_WORKER_IMAGE COYOTE_FRONTEND_IMAGE COYOTE_MIGRATE_IMAGE COYOTE_MCP_IMAGE MIGRATION_SCHEMA_TARGET
  docker compose -p "$COYOTE_COMPOSE_PROJECT" --env-file "$SITE/site.env" --env-file "$R/release.env" -f "$R/docker-compose.prod.yml" -f "$R/postgres.yml" -f "$R/evaluation.yml" "$@"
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

### Preflight

- Use a dedicated Linux Docker host and the prerequisites above. Keep the Docker daemon private. Allocate persistent disk for the database (if bundled), artifacts, workspace revisions and the worker workspace. Keep the worker's absolute `WORKSPACE_ROOT` identical on the host and in the container; leave step Docker-socket mounting off.
- Select an [exact release](../../docs/deployment.md#select-a-release). From the private **parent** directory in a fresh shell, set `INSTALL_DIR=coyote-auth-install` and `COYOTE_COMPOSE_PROJECT=coyote-auth` before running the asset download and `init` block under **First installation**. Use other unused names if needed. Do not run that block inside the evaluation directory, copy its `site/`, or point the authenticated project at evaluation data. The new directory gives `init` a fresh `site/site.env`, secrets and workspace; the distinct project name gives Compose separate database (when bundled), artifact, workspace revision and cache volumes. For external PostgreSQL or GCS, explicitly use a separate database or bucket/prefix, respectively; changing the project name does not isolate external state. If OIDC and evaluation run on the same host, set `WEB_PORT` in the new `site/site.env` to an unused loopback port (for example `3001`) and point the HTTPS proxy to it, never to the evaluation port.
- Use the selected release's installer, Compose files, `release.env`, image digests and schema target together. The pinned **0.0.35 / schema 63** Compose runtime evidence is for evaluation, not acceptance of this authenticated installation. For another release, verify its own assets; do not copy the historical checksums.
- Choose bundled PostgreSQL 17 (`postgres.yml`) or a dedicated external database. For external PostgreSQL omit that overlay and replace the initialized `site/secrets/database_url` with the full URL. Use a reachable hostname, URL-escaped credentials, `sslmode=verify-full` and a trusted CA. Mount a private CA read-only at the same `sslrootcert` path for migrator, server, worker and optional MCP. Give Goose DDL rights and runtime consumers the required data/sequence access, not cluster superuser. See [database configuration](gcp-cloud-sql-postgres.md).
- Choose a canonical public HTTPS origin, DNS, a certificate and a trusted reverse proxy. Arrange access to a bootstrap identity and a separate recovery identity before exposing the service. Keep the private site config and secrets out of Git and backups of secrets access-controlled. Do not print the resolved Compose config or enable shell tracing.

### Configure identity and ingress

Set `COYOTE_PUBLIC_URL` to the exact browser origin, without a path or trailing slash, in `site/site.env`. Use the selected release's `site.env.example` and the [authentication guide](../../docs/guides/authentication.md) for callback, cookie and forwarded-header requirements.

- **Native OIDC:** Use the base Compose file with no auth overlay for the legacy single-provider configuration. Register exactly `https://<your-host>/auth/callback` with the provider. Set `OIDC_ISSUER_URL` and `OIDC_CLIENT_ID`, put the client secret into `site/secrets/oidc_client`, and preserve the generated `site/secrets/session`. Have the HTTPS proxy route to the loopback frontend, preserving paths and replacing forwarded headers. For a supported newer release using a registry, add `oidc-registry.yml` as described below.
- **Trusted authenticating proxy:** Add `header.yml`. Set `TRUSTED_PROXY_NETWORK` to the name of a dedicated, precreated external Docker network. Attach only the authenticating proxy and frontend to it; this overlay removes frontend host ports. Route to `frontend:3000`. Protect browser and application routes at the proxy, replace both Coyote identity headers from the authenticated identity, and exclude all direct backend routes from client access. Configure proxy login/logout and an explicit policy for any machine or webhook routes you permit. Do not synthesize human identity for unauthenticated requests.

For schema 63, use `BOOTSTRAP_ADMIN_EMAILS` and that release's single-provider or trusted-header instructions. Do not use the newer registration-scoped bootstrap settings on that release. For schema 71+ native login, follow [scoped bootstrap](../../backend/docs/oidc-provider-registration.md#schema-71-cutover); for current trusted-header login, use the exact email asserted by the proxy. Follow [administrator setup and recovery](../../docs/guides/identity-administration.md#establish-and-verify-administrators) before removing bootstrap settings. Recreate the server after changing startup settings or its secrets; retain the session key unless intentionally replacing it.

### Start privately and verify

From the new authenticated install directory, use the variables below before running `dc`. Keep `DB_OVERLAY` empty for external PostgreSQL. Set `AUTH_OVERLAY` to `$R/header.yml` for trusted-header mode or `$R/oidc-registry.yml` for a supported registry deployment. Do not include `evaluation.yml` in any authenticated project. Add any reviewed local CA or storage overlay after the release files. Keep the same project name, site directory and overlay set for later operations; changing the project name can select a different set of volumes.

```sh
COYOTE_COMPOSE_PROJECT=${COYOTE_COMPOSE_PROJECT:-coyote-auth}
SITE="$(pwd -P)/site"
DB_OVERLAY="$R/postgres.yml"
AUTH_OVERLAY=
dc() (
  unset SITE_DIR WORKSPACE_ROOT WEB_PORT COYOTE_SERVER_IMAGE COYOTE_WORKER_IMAGE COYOTE_FRONTEND_IMAGE COYOTE_MIGRATE_IMAGE COYOTE_MCP_IMAGE MIGRATION_SCHEMA_TARGET
  if [ -n "$AUTH_OVERLAY" ]; then set -- -f "$AUTH_OVERLAY" "$@"; fi
  if [ -n "$DB_OVERLAY" ]; then set -- -f "$DB_OVERLAY" "$@"; fi
  docker compose -p "$COYOTE_COMPOSE_PROJECT" --env-file "$SITE/site.env" --env-file "$R/release.env" \
    -f "$R/docker-compose.prod.yml" "$@"
)
dc config --quiet
dc pull
dc up -d --wait
dc ps -a
dc logs migrate
dc exec -T server printenv AUTH_MODE
dc exec -T worker docker version
```

Require migration exit zero at the manifest target and only the intended frontend exposure. `printenv AUTH_MODE` checks the **configured container value** (exactly `oidc` or `header`); it does not prove that the running service enforces authentication or that the proxy routes to the right stack. Before opening the site, use a clean client without cookies or a bearer token to verify denial on `/api/me` through the intended HTTPS ingress. Coyote returns `401` on an unauthenticated request that reaches it; a trusted authenticating proxy may deny or redirect before forwarding. Then verify `/api/me` reports the intended signed-in identity, test independent recovery access, and complete [authenticated installation acceptance](../../docs/deployment.md#authenticated-checks). A successful `/api/readyz` is not an authentication check.

The packaged Docker worker uses the same database and registers itself; there is no separate enrollment token. Check **Workers** for a fresh persisted heartbeat, then run a disposable saved job as an authorized user and verify persisted logs and exact artifact bytes.

- **MCP (optional):** Use `dc --profile mcp up -d --wait`. It has no host port. Use controlled private routing and [scoped human PAT authentication](../../docs/guides/mcp.md#deploy-and-connect); verify absent/invalid bearer denial and an allowed read, not just readiness.
- **Push events (optional):** Use the site-owned `site/secrets/push_event` value in `X-Coyote-Secret` over HTTPS. Store it separately from the session key. Rotate by replacing the file, recreating the server and updating trusted senders; do not put it in `site.env`. [GitHub App webhooks](../../docs/guides/github-app-integration.md) use a separate signing secret.

### Multiple OIDC Providers

For a release that ships the provider registry and schema 72, set `AUTH_OVERLAY="$R/oidc-registry.yml"`. Keep this overlay for all operations on the registry deployment, including upgrades. It removes the legacy `oidc_client` mount; no placeholder file is needed. Leave the overlay out for a legacy single-provider deployment, which continues to read `site/secrets/oidc_client`.

Set `OIDC_PROVIDERS` as a single JSON value in `site.env` using the [provider registry examples](../../backend/docs/oidc-provider-registration.md#provider-registry). For `client_secret_env` entries, put the named variables in the server-only `${SITE_DIR}/secrets/oidc-providers.env` file (or set `OIDC_PROVIDER_ENV_FILE` to an absolute path). For `client_secret_file` entries, use a site overlay to mount each real secret read-only on the server at the path specified in the registry. Restrict the secret files and avoid printing fully resolved `docker compose config` output with real credentials.

To opt into [GitHub.com human sign-in alongside Google](../../backend/docs/oidc-provider-registration.md#githubcom-and-google-together), add a `kind: github` entry with the dedicated OAuth App's client ID, its exact named callback URL, and one secret reference. Do not copy `issuer`, `scopes`, or Google directory fields into the GitHub entry. Existing entries without `kind` remain OIDC.

Development Compose uses the same variables and defaults the optional server env file to the Git-ignored `.env.oidc.local` at the repository root. If you override `OIDC_PROVIDER_ENV_FILE`, keep the secret file outside the checkout.

Forward `/auth` and all subpaths to Coyote without rewriting paths. Coyote's application access log records callback route patterns without queries; the bundled Nginx disables access and error logging for `/auth/callback` and its subpaths, even for failed requests. Configure any external proxy or log collector separately to omit callback queries. Apply schema 72 and follow the [coordinated rollout requirements](../../backend/docs/oidc-provider-registration.md#login-requests-and-rollouts). Set `COYOTE_DIRECTORY_REGISTRATION_ID` when using Google directory reconciliation with the registry.

## Storage and trust

Service account credentials are disabled by default. The instance switch and lifetimes are optional server-only settings in `site/site.env`; recreate the server after changing them. Leave them disabled for the evaluation overlay. See [service account credential management and activation](../../backend/docs/service-account-credentials.md) before enabling them on an authenticated installation.

PostgreSQL owns metadata, leases and logs. Named volumes hold authoritative artifact bytes and workspace revisions shared by server and worker. Worker cache snapshots persist but are regenerable. Execution worktrees and runtime cache binds are disposable: the worker and the host daemon **must see the same absolute workspace directory**. Do not reuse another installation's workspace. GCS remains opt-in: configure matching provider/bucket/prefix settings and scoped application-default credentials on each consumer via a site overlay; retain old provider access while rows reference it. See [GCS artifacts](gcp-gcs-artifacts.md) and [workspace revisions](../../backend/docs/workspace-revisions.md).

Only the worker gets the host Docker socket. This gives it root-equivalent host authority; a shared daemon is not strong multi-tenant isolation. `WORKER_MOUNT_DOCKER_SOCKET=true` passes the socket into **every step on this worker**, not just one trusted job. Leave it false for normal work. Heartbeat and lease reclaim can repeat side effects. Immutable managed-image references work without a server-side Docker client; refreshing a tag through the local managed-image publisher requires one and is not supported here. Do not grant the API server the socket. Provider-backed Kubernetes workflows are unchanged.

## Maintenance and recovery

Where supported by the selected release, the smoke script can use a protected `SMOKE_COOKIE_JAR` for an OIDC test session or a mode-0600 `SMOKE_NETRC` for an authenticating test proxy. Treat those files as credentials, do not log their contents, and retire them after the test. Never use a caller-supplied identity header as proof of authentication. See [installation diagnostics](../../deploy/docs/operations.md#diagnose-the-installation) if a check fails; do not disable auth or mount the daemon socket on the server to resolve a failure.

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

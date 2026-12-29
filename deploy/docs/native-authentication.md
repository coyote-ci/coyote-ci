# Native authentication configuration and recovery commands

## Mode and file contract

Native mode (`AUTH_MODE=oidc`) requires the matched schema, a canonical HTTPS `COYOTE_PUBLIC_URL`, a shared browser signing secret (`SESSION_SECRET_FILE` preferred), and an initialized descriptor at `COYOTE_LOCAL_AUTH_RECOVERY_FILE`. Mount the descriptor read-only on servers and authorized one-off operator workloads only.

| `COYOTE_APPLICATION_CONFIG_MODE` | Browser authentication |
| --- | --- |
| `deployment` | Restricted local recovery, no ordinary OAuth. A positive epoch is required to publish a catalog. |
| `recovery` | Restricted local recovery at an advanced positive epoch, no ordinary OAuth. |
| `application` | Eligible published application catalog at the configured positive epoch; no local password or session fallback. |

`COYOTE_APPLICATION_CONFIG_EPOCH` is a canonical positive decimal `int64` when required. `COYOTE_APPLICATION_CONFIG_KEYRING_FILE` is an independent read-only [keyring](application-configuration.md#mounted-keyring) used for catalog verification, publication and application login. Local recovery works without a keyring or IdP. `header` and `disabled` auth do not use the native descriptor; disabled auth is isolated evaluation only. See [auth configuration and trusted ingress](../../docs/guides/authentication.md).

## Prepare the descriptor offline

`server auth-recovery hash --output PATH` prompts twice in an interactive terminal, writes an Argon2id PHC hash to a protected file, and refuses to overwrite an existing output. It does not need PostgreSQL, a descriptor, a keyring or signing material. Do not pass passwords in flags, environment, pipes, or recordings. The strict descriptor has four fields: `administrator_id` (dedicated UUID, not an external identity), `username` (`[a-z][a-z0-9_-]{0,63}`), `password_hash` (PHC), and `generation` (initially `1`). Treat it as sensitive and never log it.

## Run the operator commands

`server auth-recovery initialize` and `server auth-recovery apply-generation` use the descriptor and PostgreSQL configuration (`DATABASE_URL_FILE` preferred) after migration. They do not start a listener, apply migrations, or use the session secret, keyring or IdP. Initialize before the first listener starts; initialization refuses databases with human history unless the descriptor was already initialized and matches exactly. An exact repeat is idempotent; another identity, generation rollback, or different contents at the same generation are rejected. Local recovery is for restricted administration, not builds or general password login.

### Kubernetes and Helm

Use a site-owned one-off workload with the selected release's digest-pinned
server image and `/app/server auth-recovery initialize` (or `apply-generation`
for rotation). Mount the database URL and recovery descriptor read-only and set
`DATABASE_URL_FILE` and `COYOTE_LOCAL_AUTH_RECOVERY_FILE` to those paths. Preserve
the database network and TLS trust requirements. Do not mount the keyring or
session secret or expose a port. Confirm successful exit before starting the
native listener. See the [chart reference](../helm/README.md#native-authentication-secrets)
for runtime Secret mounts.

### Single-host Compose

Use the [Compose procedure](https://github.com/coyote-ci/deployment-examples/blob/main/compose/single-host-compose.md#start-privately-and-verify) for site setup, migration and verification. The distribution expects `SITE/secrets/local-auth-recovery.yaml` and `SITE/secrets/session` on the server; the optional keyring overlay mounts `SITE/secrets/application-keyring.yaml`. With a migrated database, a prepared descriptor, and the digest-pinned server image already present, the database-only fresh-initialization invocation is:

```sh
docker run --rm --pull=never --network "${COYOTE_COMPOSE_PROJECT}_default" \
	--mount "type=bind,src=$SITE/secrets/database_url,dst=/operator/database-url,readonly" \
	--mount "type=bind,src=$SITE/secrets/local-auth-recovery.yaml,dst=/operator/recovery.yaml,readonly" \
	-e DATABASE_URL_FILE=/operator/database-url \
	-e COYOTE_LOCAL_AUTH_RECOVERY_FILE=/operator/recovery.yaml \
	--entrypoint /app/server "$SERVER_IMAGE" auth-recovery initialize
```

An external PostgreSQL connection must retain the approved network and any trusted CA mount. The command needs neither host ports nor browser signing material. For other native operations see [the command contract](#run-the-operator-commands).

## Fresh installation

The migrator must reach the release target and a descriptor must be initialized before the native listener starts. Publishing a catalog does not switch modes. All serving replicas must use the same policy and publication epoch before ordinary OAuth is exposed.

## Record installation lifecycle state

`server installation status` reports the durable classification, accepted intent and epoch, completion time when present, and whether enforcement is armed. A missing record is `unclassified`, not proof that the database is fresh. An unarmed classification does not change the behavior of deployed binaries.

On a deliberately fresh, migrated database with the accepted native recovery descriptor, `server installation commission --epoch N` requires explicit `COYOTE_APPLICATION_CONFIG_MODE=deployment` and the matching `COYOTE_APPLICATION_CONFIG_EPOCH`. Besides the unchanged default project and native recovery initialization, rotation, and login records for that descriptor's principal, ordinary identities, audit history, jobs, builds, project changes, and provider catalog or registration history disqualify commissioning. Read-only historical traffic without durable evidence cannot be detected; the operator must attest freshness. Quiesce legacy writers before classifying a database.

For an existing native installation, `server installation adopt --epoch N` requires `application` mode at that epoch, the accepted descriptor, and a current application-owned catalog with an active, bound ordinary administrator associated with one of its pinned registrations. Bindings store issuer and subject, not a registration ID; ambiguous same-issuer pin history disqualifies that registration as adoption evidence. Publication alone is not sufficient. No IdP call is made.

`server installation accept-recovery --epoch N` records `recovery` intent for a completed installation at a strictly newer, explicitly configured recovery epoch. It preserves completion and any arming marker. On an armed database it fences stale native browser authority; servers configured for the new recovery epoch expose restricted local recovery. Existing independently authorized traffic and workers do not require a change of epoch. An exact completed command may be retried safely. These commands do not migrate the database, issue bootstrap codes, or change credentials.

## Arm lifecycle enforcement

Arming is an explicit offline operation, not a Helm value, a migration side effect, or a startup default. With the matched release and migrations, use `server installation arm --epoch N --expect commissioned` for a fresh classified database, `--expect initialized` for an adopted installation, or `--expect recovering` for a database with recorded recovery intent. Run with native `AUTH_MODE=oidc`, the accepted descriptor, and the same epoch and explicit mode the server will use (`application` for commissioned or initialized, `recovery` for recorded recovery). Adoption arming also needs the canonical `COYOTE_PUBLIC_URL` used for catalog validation. The command never contacts the IdP, opens a listener, or migrates PostgreSQL.

1. Stop admission and drain in-flight requests, streams, and workers before stopping all connected server, worker and MCP processes, including background writers. Prevent old and pre-arm instances from restarting or accepting traffic during cutover. Back up the database according to site policy and verify that every component uses the same writable PostgreSQL database and an arming-aware release.
2. With the site quiesced, verify the classification and arm it. Arming rechecks durable prerequisites and commits the marker and one audit event together. Retry the same still-current command after an uncertain result, or inspect `status`. A changed epoch or classification is a conflict, not a reason to run a different arming command blindly.
3. Start only matched binaries, with explicit server intent and epoch, then verify availability before reopening ingress. Workers and MCP read completion from PostgreSQL; they do not need the browser descriptor, keyring, mode or epoch. Armed MCP requires authentication. The server rejects a startup mode or epoch that disagrees with durable intent.

Armed, commissioned servers and workers start with health probes but do not serve product requests or start work. Before serving probes, the server verifies the accepted mounted recovery descriptor, canonical HTTPS `COYOTE_PUBLIC_URL`, and browser signing material (`SESSION_SECRET` or `SESSION_SECRET_FILE`). Startup readiness checks PostgreSQL, not installation completion; MCP also keeps its process probes available. Only the server exposes the setup API while waiting; workers and MCP stay probe-only. On completion, workers and MCP observe the durable marker and the server activates its normal handler on the same listener, without a change of epoch, `application` mode, or Helm values.

PostgreSQL serializes arming with fenced identity writes and refuses legacy authority on those paths after arming. This is not fleet coordination: it cannot detect every process connected to a different database, fence old binaries, revoke already-authorized external side effects, or make a running legacy composition safe to keep online. Do not mix versions or hot-arm a running legacy deployment. After arming, use a forward fix or the supported recovery procedure; neither changing environment values nor a Goose downgrade disarms the database. A privileged database restore can erase the marker and other fences and must be treated as disaster recovery, not routine rollback.

## Obtain or replace a first-run setup code

After commissioning and arming, run `server installation issue-setup-code --epoch N` using the matched server image and its database connection configuration. Use `AUTH_MODE=oidc`, `COYOTE_APPLICATION_CONFIG_MODE=application`, and the matching `COYOTE_APPLICATION_CONFIG_EPOCH`. This is an operator command, not a public API. It never uses the recovery password and opens no listener.

Run it in a private interactive terminal, for example with an authorized exec into the Helm server pod or Compose server container. A one-off operator process can also run it if its stdout goes directly to the operator over a protected channel. Do not use a Helm hook, Kubernetes Job log, CI step, terminal recorder, or command substitution that captures or republishes stdout. For Terraform-managed deployments, run the command separately after provisioning; never feed the code through a Terraform variable, output, resource, or provisioner. Keep it out of command arguments, environment variables, URLs, and deployment logs. Proxies and observability tooling must not record setup request bodies or cookie headers.

The command prints the code once after committing it. There is no retrieval command. Redeem it once within 30 minutes on the canonical HTTPS origin. The resulting setup-only cookie has a one-hour absolute lifetime. An unexpired code or session is not overwritten by a normal issue. If delivery was lost, the code was exposed, or a browser session needs to be revoked, rerun `server installation issue-setup-code --epoch N --replace` using the same protected output. Replacement revokes any previous code or session. If a credential has already expired, a normal issue can create a new one. Neither operation resets the installation or changes saved application configuration. This release exposes the backend setup API and callback relay; there is no product setup UI.

For the setup API, preserve the public Host and Origin when proxying TLS traffic to the startup listener. Setup limits apply per listener and per direct peer; clients behind the same ingress can share a budget. Forwarded identity headers do not expand it. Wait for `Retry-After` on `429` and use ingress-side controls for edge traffic management if needed.

## Wizard configuration and verification contract

Drafts belong to the armed epoch; replacing or expiring a setup session preserves the encrypted draft and storage validation but invalidates its browser attempts and proof. A resumed browser must verify again. A new provider draft or authorization supersedes the previous proof.

Register the normal provider callback at `https://<canonical-host>/auth/callback/<registration-id>`. The startup route serves the provider's cross-site GET only as a relay; it does not exchange the code or issue a cookie. The relay removes callback query parameters from browser history and posts the original registration ID and callback query to `POST /api/setup/provider/finalize`. The server derives the draft ID from state and constructs the callback URI from the canonical origin. Finalization requires the exact canonical Host and Origin and exactly one existing `Secure`, `HttpOnly`, `SameSite=Strict` setup cookie. Scrub callback query strings from ingress access logs. Finalization does not disclose the verified identity or credentials.

| Request | Successful result |
| --- | --- |
| `POST /api/setup/session` | `204` with a setup cookie after redeeming the one-time `code`. |
| `GET /api/setup/session` | `200` with the authenticated setup session's `expires_at`. |
| `GET /api/setup/progress` | `200` with the draft revision, nonsecret provider settings, artifact validation, and proof expiry. |
| `POST /api/setup/storage/validate` | `204` after probing the deployment-configured artifact store. |
| `PUT /api/setup/provider` | `200` with the new revision. Send the expected `revision`, `provider`, and `credential`. |
| `POST /api/setup/provider/authorize` | `200` with the external `authorization_url`. Send the current `revision`. |
| `POST /api/setup/provider/finalize` | `204` after the browser relay establishes proof. |
| `POST /api/setup/complete` | `204` after durable completion; the setup cookie is cleared. Send the current `revision`, `email`, and optional `display_name`. |
| `GET /api/setup/status` | `200` with `setup_required`, `starting`, or `ready`. No cookie is required. |

Writes require the exact canonical `Origin`. Invalid input returns `400`, absent or expired setup authorization returns `401`, and a wrong host or origin returns `403`. On `409`, reload progress and revalidate or verify again as needed. `503` indicates startup, a failed deployment preflight, or unavailable setup. Once this replica activates, only the public status route remains available in the setup namespace; other setup routes return `404`. After a lost completion response, read status instead of replaying the POST. `starting` means completion committed but this replica has not activated; a runtime composition failure is retried without reopening setup.

Storage and SMTP remain deployment-owned; browser-managed settings are deferred. Completion uses normal server-side configuration validation, including runtime storage and helper constructors when enabled. The setup storage check separately probes artifacts and any writable workspace revision and cache targets used by enabled server helpers. Changing those targets requires storage revalidation before completion. Neither check proves a separate worker's access or SMTP delivery:

| Dependency | Server validation boundary | Deployment prerequisite |
| --- | --- | --- |
| Artifacts | Validate the effective filesystem mount or GCS bucket/prefix and the server identity's required access. | Worker and helper upload, read, and mount access under their own identities. Preserve access to any separately configured artifact read stores. |
| Workspace revisions | Probe the writable default when the server brokers revision archives. An enabled workspace helper requires a configured target. | Secondary read targets, worker publication and restore, helper archive upload/download, and shared volume or bucket consistency. |
| Worker cache | Validate the cache target as the server only when server-side helper services broker cache objects. A disabled cache is not a required store. | Worker or helper cache access, including restore and save under the selected execution mode. |
| Workspace and execution-local storage | The server cannot attest worker-local scratch paths, execution volumes, or pod mounts. | Provision and smoke-test writable scratch, shared mounts, and workload identity in the actual worker or helper environment. |

Use probes under the existing roots or prefixes, never create volumes or buckets. The write/read probe requires create, read, and delete on one reserved `.coyote-installation-probe` key; only use it where those capabilities are intended. A read-only target needs a deployment-supplied read check, not extra write rights. Successful write probes remove the file or the exact GCS generation even if reading fails. A cleanup failure is a validation failure. Create-only retries never generate new names: after an interrupted probe, operators can inspect and remove the reserved file or object before retrying. GCS retention, soft delete, or object lifecycle policies remain deployment concerns. The probe cannot certify another process's runtime identity or filesystem view.

Notification testing is optional and not a completion prerequisite. There is no setup email-send endpoint.

## Onboard an exact external administrator

First-run completion atomically publishes the provider, pins its registration, creates a new ordinary administrator bound to the exact verified issuer and subject, consumes setup state, and records completion. The supplied email is unverified profile metadata, not proof of identity or approval to adopt a matching account. Neither provider verification nor completion signs in the administrator. Use the normal login flow once the server is ready.

The recovery principal cannot be bound to an external identity. The separate recovery publication flow still creates a first-binding approval when needed rather than binding a principal directly. See [provider registration](../../backend/docs/oidc-provider-registration.md).

## Recover, rotate, and restore

Advancing the durable generation rejects stale descriptors, passwords and recovery cookies for that database. Restoring an older PostgreSQL database can roll back its fencing, credentials, catalog state and audit history. Recovery safety requires fresh credentials, a generation and epoch above restored and previously issued values, rotated browser signing material and exclusion of stale workloads before reopening ingress. If historical keyring keys are lost, recovery can publish a full verified replacement without decrypting old provider credentials. Use the site owner's recovery procedure.

### Recovery limits

Each Argon2id verification uses about 64 MiB with at most two concurrent verifications per server. PostgreSQL enforces six reserved attempts per 20-second window across replicas; reservation failure denies access. Local sessions are short-lived and nonrefreshable. Generation fencing does not replace coordinated mode and epoch policy across replicas.
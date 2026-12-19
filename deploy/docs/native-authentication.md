# Native authentication operations

These procedures apply to schema **76** and its matched server, migration image, Helm chart and Compose assets. Use the digests and assets from one release manifest. Do not use a pre-cutover image with schema 76. Local recovery is a restricted identity-administration capability, not a CI account or a general password sign-in system.

## Mode and file contract

| `AUTH_MODE` | `COYOTE_APPLICATION_CONFIG_MODE` | Browser authentication |
| --- | --- | --- |
| `oidc` | `deployment` | Restricted local recovery; no ordinary OAuth. Set a positive epoch if publishing a catalog. |
| `oidc` | `recovery` | Restricted local recovery; no ordinary OAuth. A positive advanced epoch is required. |
| `oidc` | `application` | Only the eligible application-managed OAuth catalog at the configured positive epoch. Local passwords and local cookies are rejected, with no fallback. |
| `header` | Independent | Trusted authenticating proxy; `BOOTSTRAP_ADMIN_EMAILS` may bootstrap header identities. No native recovery descriptor required. |
| `disabled` | Independent | Isolated evaluation only. No native recovery descriptor or signing Secret required. |

Native server replicas require PostgreSQL at schema 76, a canonical HTTPS `COYOTE_PUBLIC_URL` (origin only), a shared browser signing secret (`SESSION_SECRET_FILE` preferred, or `SESSION_SECRET`), and an initialized descriptor at `COYOTE_LOCAL_AUTH_RECOVERY_FILE`. The server validates the descriptor at startup in all native modes; application mode does not expose local login. The descriptor is not a keyring or an external identity credential. Mount it read-only on servers and authorized one-off operator workloads only, never on workers, frontend, MCP or migration containers. Limit Secret read and workload creation permissions accordingly.

`COYOTE_APPLICATION_CONFIG_EPOCH` is a canonical positive decimal `int64` when required. `COYOTE_APPLICATION_CONFIG_KEYRING_FILE` is an independent read-only [keyring](application-configuration.md#mounted-keyring) mount. Serving a usable application catalog and verifying or publishing a candidate requires the appropriate usable keyring. Local recovery login and unrelated identity repair do not need a keyring or an IdP. In recovery, use the available new write key for full replacement if historical keys are lost. Generic application configuration follows its own [policy](application-configuration.md#policy-and-recovery).

Terminate TLS at a trusted proxy; preserve the original Host (including a non-default port), scheme at the client, Origin, Referer, cookies, Set-Cookie and auth paths. Never rewrite the origin or trust arbitrary client forwarded headers as evidence. Do not cache or log authentication request targets with queries, headers, bodies, or cookie data, including rejected requests. Keep Coyote's `Referrer-Policy: strict-origin`, `Cache-Control: no-store`, and Secure, HttpOnly and Strict relay cookies intact. In deployment and recovery modes, restrict the entire site to a management network or suitably limited ingress and allow the permitted operator's browser to return from the IdP. Do not expose the backend listener directly.

## Prepare the descriptor offline

Use an authorized workstation with the intended server image already pulled by digest. Set `SERVER_IMAGE` to the exact manifest's server digest. Use a fresh protected directory and a real interactive terminal. The command prompts twice without echo; enter a new, independently generated 15-1024 byte password and store it in the authorized recovery vault. Do not use command arguments, an environment variable, a pipe, session recording, or a transcript to supply it.

```sh
umask 077
RECOVERY_DIR=$(mktemp -d)
docker run --rm -it --pull=never --network none --user "$(id -u):$(id -g)" \
  --mount "type=bind,src=$RECOVERY_DIR,dst=/operator" \
  --entrypoint /app/server "$SERVER_IMAGE" auth-recovery hash --output /operator/password.phc
```

`hash` is offline and needs neither database nor mounted descriptor, signing secret or keyring. It refuses to overwrite the output and writes a protected Argon2id PHC file. Choose a new UUID (`uuidgen | tr '[:upper:]' '[:lower:]'`), not the UUID of any external administrator. Choose an ASCII username matching `[a-z][a-z0-9_-]{0,63}` and generation `1` for first initialization. For rotation, retain the UUID and username and choose a generation above the accepted one. Set the non-secret shell variables `ADMINISTRATOR_ID`, `RECOVERY_USERNAME`, and `RECOVERY_GENERATION`, then construct the descriptor without copying the hash into shell arguments, variables or stdout:

```sh
test -s "$RECOVERY_DIR/password.phc"
(
  set -euC
  printf "administrator_id: '%s'\nusername: '%s'\n" "$ADMINISTRATOR_ID" "$RECOVERY_USERNAME"
  awk '{printf "password_hash: '\''%s'\''\n", $0}' "$RECOVERY_DIR/password.phc"
  printf 'generation: %s\n' "$RECOVERY_GENERATION"
) > "$RECOVERY_DIR/recovery.yaml"
```

Never log or put this strict four-field YAML in a ConfigMap, environment variable, Git, or a ticket. Back up the descriptor in a protected vault and track the non-secret UUID, username, accepted generation, and policy epoch separately. Dispose of temporary copies according to the site's credential handling policy. Avoid modifications to a mounted file at the same generation; only an exact repeat is idempotent.

## Run the operator commands

After migrating the database, run exactly one of `server auth-recovery initialize`, `server auth-recovery initialize --upgrade`, or `server auth-recovery apply-generation`. Each uses `COYOTE_LOCAL_AUTH_RECOVERY_FILE` and the normal PostgreSQL configuration, preferably `DATABASE_URL_FILE`. None starts a listener or depends on `AUTH_MODE`, the session secret, the keyring, or external authentication. Require exit zero before starting workloads; a mismatch or failed database operation is not permission to change principals or the database manually.

### Kubernetes and Helm

Create the descriptor Secret in the control-plane namespace (`NS`) using file input. Use a private API connection, restrict Kubernetes audit capture of Secret bodies, and do not print the Secret serialization. For rotation, use the same command with the replacement file.

```sh
kubectl -n "$NS" create secret generic coyote-local-recovery \
  --from-file=recovery.yaml="$RECOVERY_DIR/recovery.yaml" --dry-run=client -o yaml |
  kubectl -n "$NS" apply --server-side -f -
```

Use `auth.localRecoverySecret: {name: coyote-local-recovery, key: recovery.yaml}`, `auth.publicURL`, `applicationConfiguration.mode: deployment`, and `applicationConfiguration.epoch: "1"` in the initial native values. For a new signing Secret, generate high-entropy signing material in a protected file and create the Secret with `kubectl -n "$NS" create secret generic coyote-browser-signing --from-file=session=/protected/path/session`. Reference it with `secrets.existingSecrets.session: {name: coyote-browser-signing, key: session}`. Preserve existing signing material on routine upgrades. Configure the database and helper Secret references separately; use `applicationConfiguration.keyringSecret` only when you have a usable keyring. The descriptor and keyring may be supplied as Kubernetes Secrets even when the database and signing Secret use CSI.

Set the pinned release's `compatibility.schema_target` and initially install or upgrade with `server.replicas=0` and `frontend.replicas=0`, keeping any external server autoscaler disabled. For a cutover, stop incompatible workers/MCP too, and leave their desired replicas at zero until the migration is verified. The existing migration hook must complete; there is no recovery initialization hook.

The following one-off Pod assumes a PostgreSQL connection reachable from the control-plane namespace and a Secret named `coyote-database` with a `url` key. Adapt that Secret reference and mount the same approved private CA if required. For Cloud SQL private connectivity, supply the DB-only projection and the approved proxy/Workload Identity setup used by the migration workload; a localhost DSN will not work in an operator Pod without its own proxy. Do not mount signing, keyring, or worker secrets here. Set `RECOVERY_OPERATION` to `initialize` or `apply-generation`; set `RECOVERY_FLAG=--upgrade` only for existing-installation initialization (otherwise leave it empty).

```sh
if [ -n "${RECOVERY_FLAG:-}" ]; then
  set -- "$RECOVERY_OPERATION" "$RECOVERY_FLAG"
else
  set -- "$RECOVERY_OPERATION"
fi
OPERATOR_ARGS=$(jq -cn --args '$ARGS.positional' -- auth-recovery "$@")
OPERATOR_POD="coyote-auth-operator-$(date +%s)"
kubectl -n "$NS" create -f - <<EOF
apiVersion: v1
kind: Pod
metadata: {name: $OPERATOR_POD}
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: operator
      image: $SERVER_IMAGE
      command: ["/app/server"]
      args: $OPERATOR_ARGS
      env:
        - {name: DATABASE_URL_FILE, value: /operator/database-url}
        - {name: COYOTE_LOCAL_AUTH_RECOVERY_FILE, value: /operator/recovery.yaml}
      volumeMounts: [{name: files, mountPath: /operator, readOnly: true}]
  volumes:
    - name: files
      projected:
        sources:
          - secret: {name: coyote-database, items: [{key: url, path: database-url}]}
          - secret: {name: coyote-local-recovery, items: [{key: recovery.yaml, path: recovery.yaml}]}
EOF
kubectl -n "$NS" wait "pod/$OPERATOR_POD" --for=jsonpath='{.status.phase}'=Succeeded --timeout=120s
```

If the wait fails, check the Pod's exit status, sanitized logs and events; keep the listener stopped. Delete the completed Pod after recording the outcome. Apply the intended replica counts only after initialization, leaving management ingress restricted until acceptance.

### Single-host Compose

Use the pinned [Compose installation](single-host-compose.md#start-privately-and-verify) wrapper `dc`. The production base has server-only read-only secrets from `SITE/secrets/local-auth-recovery.yaml` and `SITE/secrets/session`. Copy the prepared descriptor into the protected directory using `install -m 600 "$RECOVERY_DIR/recovery.yaml" "$SITE/secrets/local-auth-recovery.yaml"`. Leave the keyring overlay out while running recovery commands. Add `keyring.yml` for catalog operations, mounting `SITE/secrets/application-keyring.yaml` read-only on the server. Use `header.yml` or `evaluation.yml` separately; neither needs the native files.

Start only bundled PostgreSQL (`dc up -d --wait db`) if using it, then run the migration service and confirm its exit status and schema. Use the pinned, locally pulled `SERVER_IMAGE` and the Compose project's default network. That network can resolve `db` when using bundled PostgreSQL; for an external database retain the approved connectivity and private CA mount, if any. Run the applicable single command, not all three:

```sh
auth_operator() {
  docker run --rm --pull=never --network "${COYOTE_COMPOSE_PROJECT}_default" \
    --mount "type=bind,src=$SITE/secrets/database_url,dst=/operator/database-url,readonly" \
    --mount "type=bind,src=$SITE/secrets/local-auth-recovery.yaml,dst=/operator/recovery.yaml,readonly" \
    -e DATABASE_URL_FILE=/operator/database-url \
    -e COYOTE_LOCAL_AUTH_RECOVERY_FILE=/operator/recovery.yaml \
    --entrypoint /app/server "$SERVER_IMAGE" auth-recovery "$@"
}
auth_operator initialize
auth_operator initialize --upgrade
auth_operator apply-generation
```

The one-off container publishes no ports and does not mount the keyring, browser signing or push-event secret. It does not apply migrations. For native contributor Compose, add `deploy/compose/native-development.yml` and, separately if needed, `deploy/compose/keyring.yml`; set an absolute `SITE_DIR`, supply the same files, and use a private canonical HTTPS origin. Use the immutable release server image for operator commands; the dev `air` container is not the operator image.

## Fresh installation

1. Provision PostgreSQL, persistent artifact/workspace storage and the other expected infrastructure. Keep browser ingress closed except for the management path. Run and verify migrations through schema 76.
2. Establish canonical HTTPS and shared browser signing. Generate a password hash, securely mount the descriptor at generation 1, and run `initialize` before any native listener starts.
3. Start all native servers in `deployment` mode at the chosen positive epoch (for example `1`). Check readiness and sign in at `/auth/recovery/login` on the canonical HTTPS origin. Confirm the session permits only the documented recovery operations. Do not use it to run builds or issue credentials.
4. Mount a usable keyring and complete [external administrator onboarding](#onboard-an-exact-external-administrator). Publish the complete verified initial catalog.
5. Publication does **not** change mode. Close or drain management ingress, stop all old-policy replicas and in-flight auth operations, and start every replica in `application` mode at the **same epoch the catalog was published for**. Check the old fleet cannot serve traffic, recovery login is unavailable, and a fresh browser completes ordinary OAuth as the intended external administrator. Reopen ordinary ingress only after acceptance.

## Upgrade a pre-cutover installation

1. Inventory the deployed server, chart/Compose, PostgreSQL schema and migration history, current provider registrations and the intended external administrator's exact binding. Take a PostgreSQL backup and a coordinated backup of durable blobs, configuration and mounted secrets; rehearse restoration to a disposable target.
2. Quiesce ingress, drain builds, and stop incompatible replicas and database writers. With the matched migration image, inspect status and validate the planned schema 76 migration and maintenance approval. Apply it and confirm the target and successful completion before starting new workloads. The previous server **must not** operate against schema 76.
3. Allocate a new, dedicated UUID. Prepare and mount its descriptor and explicitly run `initialize --upgrade`. This does not adopt, convert, or rebind an existing user. Existing external identities and historical attribution are retained.
4. Remove the old provider registries, provider client-secret mounts, native bootstrap settings and external recovery configuration from the deployment. Use matching schema-76 server, chart or Compose assets; do not reuse the pre-cutover Helm values. Start privately in `deployment` mode at a positive epoch greater than any previously used authentication policy epoch. Sign in locally and verify, configure, or fully replace the eligible catalog as needed. Use the existing external administrator's exact binding.
5. Publish explicitly, then coordinate the fleet switch to `application` at that publication epoch. Accept ordinary external admin sign-in, existing identities, and representative CI reads and writes before exposing the site.

An application deployment rollback is not a schema rollback. Do not roll back only the container or run automatic down migrations after schema 76. Returning to a pre-cutover release requires an explicitly coordinated database and durable-state restoration to its compatible version, with ingress closed and incompatible workloads stopped. Treat the restored system as a separate operational incident and follow that release's credential invalidation procedure.

## Onboard an exact external administrator

In **Settings > Users**, select or create a separate active human profile and assign a direct global administrator role. In **Auth Providers**, stage the entire ordered catalog, including every required OAuth credential. Register `${COYOTE_PUBLIC_URL}/auth/callback/<registration-id>` with each provider. Select the target profile and registration; prove the exact tenant, issuer, and subject. For an already-bound administrator match the stored binding exactly; for a new one use the intended exact external identity. GitHub.com uses the canonical numeric account ID, never a login name or email. For Google, retain the pinned hosted-domain and directory scope when applicable. Do not use email-domain approval as proof.

Complete the candidate OAuth checks in the initiating browser tab and explicitly publish before the proof expires. The callback proves identity but does not bind or sign in the external profile. Publication atomically checks current state and creates an exact first-binding approval if needed. A new identity binds only on its first successful ordinary OAuth sign-in in application mode. Never bind the recovery principal to an external identity. See [provider registration](../../backend/docs/oidc-provider-registration.md) for supported settings.

## Recover, rotate, and restore

- **Forgotten or compromised password:** Restrict ingress and stop or drain the fleet. Generate a new password and hash offline. Keep the dedicated UUID (and normally the username), advance the generation, mount the new descriptor, and run `apply-generation`. PostgreSQL accepts only a higher generation or an exact repeat. It rejects rollback, another administrator, and changes at the same generation. Old processes reaching the same PostgreSQL database reject stale passwords and recovery cookies once the new generation is durable. Recreate all server replicas with the accepted file before accepting traffic; do not rely on Secret updates being reloaded. Verify new login and absence of old-session access. Browser signing rotation is also appropriate when signing material may have been exposed.
- **Lost descriptor:** Recover a verified exact copy from restricted backup or reconstruct it with the recorded UUID and username, a new password, and a generation greater than the durable accepted one. Apply the new generation; do not rerun initialization or create another local admin. If the UUID or accepted generation is unknown, use controlled read-only investigation of the target database and protected records, not guesses or database updates.
- **Missing keyring, unreadable provider credentials or IdP outage:** Close ordinary ingress, stop or drain stale replicas, select an epoch strictly greater than the previous epoch, and start the entire fleet in `recovery` with the accepted descriptor and signing infrastructure. Local login and identity repair still work without a keyring or an IdP. Install a usable write keyring to stage a full verified replacement with fresh credentials for every provider; historical ciphertext does not have to decrypt. If metadata or PostgreSQL is unavailable, do not assume an empty catalog. External outages prevent new external proof until the relevant provider is available; local login is not a substitute for that proof. Explicitly publish at the recovery epoch, stop the recovery fleet, and return to `application` at that same epoch. Verify ordinary admin login before reopening ingress.
- **PostgreSQL restoration:** Restoring a backup **can roll back durable credential generations, authentication state, and audit history**. Close ingress and stop all stale replicas and writers before restoring. Verify the restored schema and match the server release. Before any native server is reachable, create a **new** password and hash for the restored administrator, apply a generation greater than the restored generation and any known previously issued generation, rotate the browser signing secret, and set a recovery policy epoch higher than both restored activations and previously used epochs. Do not allow the old fleet or old signing secret to resume. Use restricted management ingress to prove and publish the catalog at the advanced epoch; then perform the coordinated application rollout and ordinary admin acceptance. If restoring a pre-76 backup for a new cutover, first repeat the upgrade procedure, using a new dedicated UUID and new credential. Generation fencing in the old database is not protection from restoring an older database.

### Recovery limits

Each Argon2id verification uses about 64 MiB and each server permits at most two concurrent verifications. Budget roughly 128 MiB of additional hashing memory per active server on top of ordinary resource use and measure peak memory and latency before setting production limits. PostgreSQL enforces six reserved attempts per 20-second window across all replicas, not per proxy address or username. The service fails closed if it cannot reserve an attempt; there is no permanent lockout. Use management ingress restrictions to prevent unrelated clients from exhausting the shared budget. Local sessions are short-lived and nonrefreshable, and password generation fencing does not replace a coordinated mode or epoch rollout.
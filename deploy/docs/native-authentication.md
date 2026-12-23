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

`server auth-recovery initialize`, `server auth-recovery initialize --upgrade`, and `server auth-recovery apply-generation` use the descriptor and PostgreSQL configuration (`DATABASE_URL_FILE` preferred) after migration. They do not start a listener, apply migrations, or use the session secret, keyring or IdP. `--upgrade` applies only to explicit initialization on an existing installation with human history. An exact repeat is idempotent; another identity, generation rollback, or different contents at the same generation are rejected. Local recovery is for restricted administration, not builds or general password login.

### Kubernetes and Helm

The [chart reference](../helm/README.md#native-authentication-secrets) describes the Secret mounts and operator template. For an installed release, follow its matching operator procedure; do not combine a different release's chart and server image or start the native listener before initialization.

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

## Upgrade a pre-cutover installation

For schema-76 cutover history, use the [release-specific reference](coordinated-maintenance.md#example-schema-76-authentication-cutover). Explicit upgrade initialization preserves existing external identities and history; the new recovery principal must use a separate UUID. An image rollback is not a schema rollback.

## Onboard an exact external administrator

The recovery principal cannot be bound to an external identity. Candidate proof verifies the exact provider, issuer and subject but does not bind or sign in the human. Publication creates first-binding approval when needed; an approved new binding is created at the first successful ordinary sign-in in application mode. See [provider registration](../../backend/docs/oidc-provider-registration.md).

## Recover, rotate, and restore

Advancing the durable generation rejects stale descriptors, passwords and recovery cookies for that database. Restoring an older PostgreSQL database can roll back its fencing, credentials, catalog state and audit history. Recovery safety requires fresh credentials, a generation and epoch above restored and previously issued values, rotated browser signing material and exclusion of stale workloads before reopening ingress. If historical keyring keys are lost, recovery can publish a full verified replacement without decrypting old provider credentials. Use the site owner's recovery procedure.

### Recovery limits

Each Argon2id verification uses about 64 MiB with at most two concurrent verifications per server. PostgreSQL enforces six reserved attempts per 20-second window across replicas; reservation failure denies access. Local sessions are short-lived and nonrefreshable. Generation fencing does not replace coordinated mode and epoch policy across replicas.
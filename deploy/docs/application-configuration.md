# Application configuration operations

Existing installations remain deployment-managed and do not need a keyring unless they opt in. Schema 73 introduces the internal typed lifecycle, schema 74 adds an opt-in authentication consumer, and schema 75 adds the administrative API and candidate proof storage. Existing Slack, SCM, OIDC and notification configuration is not migrated.

## Policy and recovery

`COYOTE_APPLICATION_CONFIG_MODE` defaults to `deployment`. Set `COYOTE_APPLICATION_CONFIG_EPOCH` to a positive decimal `int64` in either `application` or `recovery` mode. Distribute policy consistently to every replica using the adopting consumer:

| Mode | Effective configuration |
| --- | --- |
| `deployment` or unset | Use the whole deployment group without reading stored configuration or the keyring. |
| `application` | Use the whole application group only when its active revision names application ownership at the current epoch. A missing group, deployment-owned revision, or older activation uses the whole deployment group. A future activation is a policy mismatch and fails the operation. |
| `recovery` | Use the whole deployment group without reading stored configuration or the keyring. Application mutations are unavailable here and in `deployment` mode. |

The same typed validator checks application and deployment values. An invalid deployment baseline fails resolution and prevents an explicit switch to deployment ownership. Validators must treat settings and credential buffers as read-only, must not retain credential references, and must never log or serialize credential-bearing values.

An eligible application group with invalid settings, an unreadable credential, or a database failure fails the affected operation. There is no per-field fallback, cached credential fallback, or use of the last known good application state. Restoring settings creates a new revision and uses current or explicitly replaced credentials, not retired historical ones.

1. Prepare and independently validate the complete deployment configuration. Choose an epoch strictly greater than the previous one and distribute it with `recovery` mode. Drain stale-policy replicas and their in-flight operations during the rollout; do not assume recovery has taken effect everywhere while these replicas can still serve traffic or publish changes.
2. Resolve the incident using deployment configuration. Recovery bypasses only application configuration access; normal database, authentication, and startup dependencies still apply.
3. Re-enable `application` mode at the **same advanced epoch** on all replicas. Do not roll back or reuse epochs. Old activations remain ineligible. Explicitly validate and reactivate each adopted group at the current epoch using its typed consumer and expected revision. An ordinary update or restore does not reactivate it.

Epoch advancement and coordinated rollout are deployment responsibilities. PostgreSQL compares revisions and credential generations; it does not fence replicas by deployment policy or keyring version.

## Authentication catalog and recovery

Apply migration 75 before rolling out the updated server. Upgrade all replicas before using candidate verification so callbacks on any replica are routed to the verification flow. Use `AUTH_MODE=oidc`, a canonical HTTPS `COYOTE_PUBLIC_URL`, a positive `COYOTE_APPLICATION_CONFIG_EPOCH`, and a read-only JSON file mounted at the path in `COYOTE_AUTH_PROVIDER_RECOVERY_FILE`. Set this path consistently on every replica. The file selects a single recovery registration and an existing, bound, active direct global administrator. Keep the provider client secret in its own mounted file, not in this JSON or in the application configuration keyring. In `application` mode, use the [administrative API](../../docs/guides/rest-api.md#manage-authentication-providers) to verify and activate the catalog. In forced `recovery` mode the catalog is read-only.

```json
{
  "provider": {
    "id": "google",
    "label": "Recovery",
    "kind": "oidc",
    "issuer": "https://accounts.google.com",
    "client_id": "recovery-oauth-client"
  },
  "administrator_id": "00000000-0000-4000-8000-000000000074",
  "generation": "recovery-1",
  "client_secret_file": "/run/secrets/auth-recovery-client-secret"
}
```

Use the existing pinned registration ID, issuer, and tenant attributes. For a tenant-pinned Google registration, include its `google_hosted_domain` and `directory_tenant_id`. For GitHub.com use `kind: github` and omit `issuer`, `scopes`, and the Google fields. Register `https://<public-origin>/auth/callback/<id>` with the provider. OIDC `scopes`, if set, is an array and must include `openid`. Optional `allowed_origins` lists exact HTTPS origins for additional OIDC endpoints. The Google discovery endpoints have built-in exceptions. DNS must resolve to public addresses; this mode is not suitable for a private-network issuer.

If Google Workspace directory integration is enabled, carry forward `COYOTE_DIRECTORY_REGISTRATION_ID`. When it was unset in legacy mode, catalog startup reuses the stored Google Workspace directory scope only if there is exactly one and its ID and tenant match the OIDC pin. Otherwise, set `COYOTE_DIRECTORY_REGISTRATION_ID` to the intended pinned Google registration before cutover. This preserves the directory scope; grants still require the matching Google registration to be effective in the catalog.

Before switching production traffic, verify a fresh browser sign-in in `COYOTE_APPLICATION_CONFIG_MODE=recovery` using the recovery client and callback. Drain replicas still using the legacy runtime before serving traffic with the catalog enabled; they do not participate in catalog callback fencing. The database protects the exact issuer and subject binding and direct admin state against deletion, disabling, demotion, and rebinding. It cannot guarantee upstream account availability, valid credentials, or continued tenant eligibility. Recovery sign-in must match the pinned authority and pass its provider identity checks. For Google this includes the signed hosted-domain claim when configured; a Workspace customer ID is an immutable directory scope, not a claim in the OIDC token. A replacement OIDC client must return the same subject; verify this with a fresh sign-in because some providers issue client-specific subjects.

To recover from an unusable application catalog, move all replicas to `recovery` at a strictly higher epoch and drain old replicas and in-flight callbacks before serving with the new policy. Use only the designated account. Recovery bypasses application catalog reads and decryption but still requires the database and upstream provider. When changing the mounted OAuth client, secret, or endpoint policy, advance `generation` and restart or replace all replicas; do not reuse an old generation. Keep the same protected authority and identity. If the administrator loses access, use the external provider's account recovery process and verify the same issuer, subject, and tenant eligibility again. If that is impossible, stop the cutover or escalate the outage: there is no supported way in this release to sign in through recovery as another user, transfer designation, or bootstrap a replacement administrator. To resume application mode, reuse the advanced epoch and explicitly reactivate the application catalog through its typed lifecycle. Without an eligible revision, only the recovery registration is effective. See [OIDC provider registration](../../backend/docs/oidc-provider-registration.md#opt-in-authentication-catalog) for callback and session behavior.

## Mounted keyring

Mount a read-only secret file readable only by the intended processes. Set `COYOTE_APPLICATION_CONFIG_KEYRING_FILE` to that file's path, not its contents. Kubernetes Secret mount symlinks are supported when they resolve to a regular file. Do not pass keys or plaintext credentials via command arguments, environment values, logs, database settings, or audit metadata.

```json
{
  "version": 1,
  "write_key_id": "config-2026-02",
  "keys": {
    "config-2026-01": "<standard-base64 encoding of the existing 32-byte key>",
    "config-2026-02": "<standard-base64 encoding of a new random 32-byte key>"
  }
}
```

Replace the placeholders before deploying. Key IDs are case-sensitive, 1 to 64 ASCII characters, starting with a letter or digit and followed by letters, digits, `.`, `_`, or `-`. The file is capped at 64 KiB. It must contain only the three fields shown; duplicate fields and IDs, unsupported versions, malformed or noncanonical base64, and missing write keys are rejected. Generate independent random 32-byte keys. **Never reuse a key ID for different material.** New envelopes use AES-256-GCM with random 12-byte nonces. Plan rotation well before the per-key random-nonce usage bound of 2^32 encryptions across all writers.

## Rotate and retire a key

Use a trusted operator environment with access to the database and mounted keyring. The maintenance process starts no HTTP listener and does not initialize application authentication. Limit execution and database access to authorized operators. Do not run overlapping rotation windows.

1. Distribute a keyring containing the new read key and the existing write key to **every** credential consumer. Confirm rollout completion before any process starts writing with the new key.
2. Drain old-key writers and their in-flight work. Deploy the changed `write_key_id` while retaining the old read keys. Use the same write key in the maintenance process.
3. Run `server application-config rotate`. It scans every stored credential, including those belonging to deployment-owned or inactive configurations, and changes only the envelope and storage generation. Concurrent replacement or clearing wins over stale rotation work. On interruption, conflicts that exceed the retry limit, or incomplete verification, the command exits nonzero. After fixing the cause, rerun with the same write key; previous commits are kept and current-key rows are skipped.
4. Run `server application-config rotate --verify-only` immediately before removing any retired key from runtime keyrings. It checks stored key IDs in a fresh query. It does not decrypt, validate ciphertext integrity, rewrite envelopes, or append audit events. The result is point-in-time: it cannot prove that a stale writer will not insert another old-key envelope later.
5. Candidate verification credentials are temporary and are not rewritten or checked by `rotate --verify-only`. After draining old-key writers, retain the old read keys for at least 15 minutes so any pending operation can complete or expire. Remove the old runtime read keys only after this window, verification, and confirmation that no old-key writer can resume. Retain the old keys separately under restricted backup procedures for as long as any retained backup can contain those envelopes. A restored database may need the matching historical keyring, followed by a new rotation and verification before retirement.

A rotation invocation prints a request UUID. Successful rewrites audit that UUID with system attribution and the group ID and active revision, not the operator's personal identity or any secret. Correlate the UUID with deployment or access logs for accountable operator attribution. Associated data prevents authenticated ciphertext substitution between groups or credential slots. It does not protect against privileged replay of an older envelope into the same slot or against database rollback.
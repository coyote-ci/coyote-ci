# Application configuration operations

Existing installations remain deployment-managed and do not need a keyring. The typed lifecycle is available internally on schema 73; no production consumer has been migrated. These variables do not move existing Slack, SCM, OIDC, or notification configuration into the database. There is no administrative endpoint or operator command for activation in this slice. An adopting consumer must explicitly wire its typed settings, validator, credential slots, and deployment resolver.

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
5. Remove the old runtime read keys only after verification and after confirming no old-key writers can resume. Retain the old keys separately under restricted backup procedures for as long as any retained backup can contain those envelopes. A restored database may need the matching historical keyring, followed by a new rotation and verification before retirement.

A rotation invocation prints a request UUID. Successful rewrites audit that UUID with system attribution and the group ID and active revision, not the operator's personal identity or any secret. Correlate the UUID with deployment or access logs for accountable operator attribution. Associated data prevents authenticated ciphertext substitution between groups or credential slots. It does not protect against privileged replay of an older envelope into the same slot or against database rollback.
# Production operations

Start with the [architecture and failure matrix](production-architecture.md), then use the installation-specific [Helm](../helm/README.md) or [Compose](single-host-compose.md) runbook. Keep release versions, schema target, operator values and the recovery point together.

## Protect access

For first installation, follow [authentication configuration](../../docs/guides/authentication.md) and [authenticated acceptance](../../docs/deployment.md#authenticated-checks). Use [identity administration](../../docs/guides/identity-administration.md) for administrator recovery, offboarding and credential rotation.

See [Google Workspace directory reconciliation](google-workspace-directory.md)
for the optional, evidence-only Workspace integration.

Terminate TLS at a controlled ingress. Keep DB, internal services, worker diagnostics and MCP private. Use OIDC for Helm. A trusted-header Compose site requires a proxy that authenticates all requests, discards incoming identity headers, supplies verified identity and is the only route to the frontend. Disabled auth is for isolated loopback evaluation only. Enforce project membership and least-privilege roles; use expiring [scoped API tokens](../../backend/docs/api-tokens.md) for automation and MCP. Restrict MCP origins and verify missing, invalid and valid bearer tokens. See [identity, sessions and access](../../backend/README.md#identity-sessions-and-access).

**Push-event authentication** is separate from user login. Generic senders posting to `/api/events/push` must send the exact site-owned `PUSH_EVENT_SECRET` in the `X-Coyote-Secret` header over TLS. If the setting is unset, empty or whitespace-only, the server starts normally but rejects every generic push with HTTP 401 before processing the payload. Previously unauthenticated senders must now be configured on both ends or their pushes will no longer trigger builds. Keep the existing Compose-generated push secret. Native GitHub App deliveries to `/api/webhooks/github/apps/{registrationID}` use the webhook signature for that registration, not `PUSH_EVENT_SECRET`; disabling generic push does not disable the App.

Verify unauthenticated requests are rejected before opening ingress. Store secrets outside Git and Helm values, limit read access, rotate at the issuer and consumers, restart processes that read on startup, and test again. Rotating a session key invalidates existing cookies. Track TLS/IdP certificate expiry and registry pull credentials, including images referenced by saved jobs.

Use verified DB TLS, scoped runtime permissions and sufficient migration DDL rights, not a cluster superuser. Restrict egress and lateral access with operator-owned network policy: namespaces alone do not isolate traffic. Only the trusted worker needs the Docker socket; it grants host-equivalent power. Do not mount it into arbitrary build steps or grant it to the API for managed-image refresh. Kubernetes controllers can create Jobs; isolate their namespace and use the [trusted helper identities](../../docs/workspace-helper-capabilities.md), never controller or storage credentials inside builds.

## Diagnose the installation

| Symptom | First check |
| --- | --- |
| Web UI responds but operations fail | `/healthz` is process liveness; `/api/readyz` checks DB connectivity and schema, not the registry, IdP or blob store. Test login, an authenticated API read and download a known artifact by ID. |
| Queue is growing | Inspect authenticated `/api/queue`, `/api/workers`, Workers view and fresh persisted heartbeats. Distinguish unmet dependencies and queue priority from exhausted controller slots, resource quota or unschedulable Pods. |
| Build is stuck | Correlate build/step ID, execution Job, Pod events, terminal logs and controller logs. Check image pulls, node resources, lease expiry and claim owner before retrying. Do not clear claims manually. |
| Cache is slow or missing | Inspect restore/save messages and hit/miss behavior on a repeat build. Check permissions, prefix and capacity. Cache is rebuildable; a successful step does not verify a successful cache save. Never purge artifact or workspace prefixes as cache. |
| Startup or upgrade fails | Inspect migration Job status/logs first, then Secret keys, DB URL/TLS, schema target, PVC binding and UID/GID `10001` write access. For OIDC check issuer discovery, callback URL, TLS chain and forwarded scheme. |

```sh
kubectl -n "$COYOTE_NAMESPACE" get deployments,pods,jobs,pvc
kubectl -n "$COYOTE_NAMESPACE" logs deployment/coyote-server
kubectl -n "$EXECUTION_NAMESPACE" logs deployment/coyote-kubernetes-worker
kubectl -n "$EXECUTION_NAMESPACE" get jobs,pods -o wide
kubectl -n "$EXECUTION_NAMESPACE" get events --sort-by=.metadata.creationTimestamp
```

Compose operators can use `dc logs -f server worker frontend` as defined in the single-host guide. Where the private worker status listener is enabled, `/internal/status/worker` reports process-local lease/recovery counters; its `/healthz` is not a persisted heartbeat. Forward logs and monitor queue age, DB connections, disk/PVC usage and object-store failures with your own tooling. These checks are not a bundled monitoring stack.

### GitHub App webhook troubleshooting

An HTTP `200` in GitHub does not mean Coyote queued a build. Get the delivery UUID from the App's recent deliveries and search server logs for `github_webhook_outcome` and `delivery_id=<uuid>`. Each handled attempt has its own `correlation_id`. The delivery UUID is a lookup hint, not proof of authenticity; GitHub signs the body, not the delivery or event headers. Non-UUID delivery IDs are omitted from this log without changing request processing.

```text
WARN github_webhook_outcome provider=github event_type=push outcome=installation_connection_not_found stage=installation http_status=200 duration_ms=2 correlation_id=25a0598d-4fac-46d4-b875-accf003fdea5 delivery_id=3f339bc3-934c-4c89-97d9-168c45366d58 registration_id=reg-1 installation_id=1234
INFO github_webhook_outcome provider=github event_type=push outcome=ref_filtered stage=job_matching http_status=200 duration_ms=4 correlation_id=3d90f78c-5537-4abf-b010-67960de2e903 delivery_id=41bdc5bb-b1f1-46c1-8c83-7dd4694dcbb0 registration_id=reg-1 installation_id=1234 connection_id=conn-1 provider_repository_id=5678 registered_repository_id=repo-1 eligible_jobs=1 matched_jobs=0 created_builds=0 filter_filtered_branch=1
```

| Outcome | Meaning / operator check |
| --- | --- |
| `registration_not_found`, `registration_lookup_failed`, `webhook_secret_unavailable`, `ingress_unconfigured` | Confirm the registration in the webhook endpoint. A valid route may still have an unavailable secret, dependency or data store. Check configuration and storage without exposing secret values. |
| `missing_headers`, `body_read_failed`, `invalid_signature`, `invalid_installation_envelope`, `invalid_event_payload` | Check the sender, registration-specific secret configuration and delivery envelope in GitHub. An invalid installation envelope does not establish a missing connection. |
| `installation_connection_not_found`, `installation_connection_disabled` | Check the exact registration/installation pair. No delivery was claimed. A scoped miss does not imply the installation is absent elsewhere. |
| `installation_lookup_failed`, `installation_connection_incompatible` | Check SCM connection storage and the configured connection's provider, registration and installation identity. |
| `duplicate_delivery` | The delivery was already claimed. This attempt did not trigger a build; find the earlier attempt to learn its outcome. |
| `delivery_claim_failed`, `duplicate_lookup_failed`, `delivery_state_failed` | Check delivery storage and `stage` for the failed operation. A failed stage after triggering can leave builds persisted. |
| `unsupported_event`, `unsupported_pr_action`, `unsupported_pr_head_repository` | Only pushes and same-repository PRs with `opened`, `reopened` or `synchronize` actions trigger builds. The PR head repository can be missing or different. |
| `repository_association_not_found`, `repository_disabled` | Check the repository registration under the logged connection. A scoped miss does not imply that GitHub has no such repository. |
| `no_eligible_jobs`, `ref_filtered`, `no_matching_job` | Check that jobs are bound to the registered repository and enabled for the event. An empty eligible set does not establish why jobs were excluded. `ref_filtered` means eligible jobs were evaluated and rejected; `filter_*` counts identify their rejection rules. `no_matching_job` is the fallback when no more specific reason is available. |
| `builds_queued` | The request completed with queued builds; counts describe this attempt, not execution success. |
| `repository_resolution_failed`, `job_lookup_failed`, `trigger_input_invalid`, `build_creation_failed`, `trigger_failed` | Inspect the indicated stage, configuration and build history before retrying. `trigger_failed` means no more specific cause was established. |
| `processing_interrupted` | The handler did not reach a normal terminal decision. Correlate with server recovery and access logs. |

IDs and counts appear only when known or measured. A missing count is not zero. With `partial=true`, counts describe only the jobs observed and builds confirmed before failure; a failing build attempt may have persisted additional state. `ledger_update_failed=true` with `ledger_update_stage` means a best-effort update failed without changing the primary outcome or HTTP response. The terminal record does not include raw errors, payloads, refs, URLs, credentials or job/build ID lists.

## Back up and restore

**Controller recovery (published 0.0.35, schema 63).** Check the durable execution ID, old and new claim owners and lease times, then compare the Job UID, Pod UID, build-container ID, start time and restart count. A reused name is not proof of adoption. A registered helper can receive HTTP `425` during transfer of ownership; confirm subsequent capability issuance, published revision, terminal build status, persisted logs and artifact checksum. A `401` is not a request to retry. Before first registration, an unbound Pod cannot establish trust from an expired claim.

Drain in-flight builds before a mixed-version upgrade. Apply migration 63 before enabling the matching server, controller and trusted helper images together; the server must know the execution namespace (`WORKER_KUBERNETES_NAMESPACE`). Old servers do not register workloads and old helpers do not retry `425`. Do not backfill bindings from names or labels. Back up bindings with execution metadata; restoring a database alone does not recreate a live Kubernetes identity.

1. Define the site's **RPO** (how much recent work may be lost) and **RTO** (time to restore usable service). Choose backup intervals and measure a rehearsal against those objectives; neither is a product guarantee.
2. Record the exact release, manifest, chart or Compose assets, schema/Goose history, namespace/site configuration, storage providers, bucket/claim names and prefixes. Securely back up application/DB credentials, signing keys, TLS/IdP configuration and external access needed to recover. Protect backups at least as strictly as production.
3. Pause submissions and external triggers, drain jobs, then stop writers including workers, API background work and MCP **before** the recovery point. Use the [Compose procedure](single-host-compose.md#maintenance-and-recovery) for its DB dump and volumes. On Kubernetes coordinate an external DB backup with PVC snapshots or versioned copies of objects. Include every still-referenced provider/prefix. PostgreSQL has metadata, logs, ownership and references; it does not contain artifact bytes or published workspace archives. Independent snapshots taken across a publish can restore dangling references. Cache snapshots are optional; worktrees are disposable.
4. Restore to a new isolated target with submissions, webhooks, notifications and workers held. Recreate identities, network and storage, restore DB and essential bytes from the same point, and validate keys, lengths and representative hashes. Use the **matching release**, check Goose history and bring up the migration gate before enabling consumers. A kept PVC is not a backup; changing provider settings does not move bytes.
5. Verify readiness, login/authorization, historical builds and exact artifact bytes. Re-enable one worker, verify a published predecessor handoff and a new build, then admit traffic. Record the recovery point, elapsed time and missing data. A prior database restore rehearsal, object checksum reconciliation and a verified workspace handoff are useful evidence, **not** a complete application disaster-recovery rehearsal.

For upgrades, follow the [migration runbook](database-migrations.md): take a coordinated backup, quiesce consumers *before* a maintenance upgrade, and review explicit compatibility approval before permitting online changes. A pre-upgrade hook runs before new replica settings take effect. On migration failure hold writers stopped. Helm rollback or selecting an older image cannot undo SQL; restore an incompatible upgrade into an isolated stopped installation using its original release and coordinated recovery point. Do not delete volumes or run down migrations as an automatic rollback.

## Personal API token cutover

The [personal API token policy](../../backend/docs/api-tokens.md#cutover) changes authorization at schema 67 without a migration or grant rewrite. Treat REST and MCP as one bearer-traffic cutover even when they are deployed separately.

1. Inventory each PAT consumer's actual request chain and its grants. Plan explicit replacement tokens for consumers that need new scopes; existing grants cannot be edited or expanded. Leave machine credentials on their existing policy.
2. Pause PAT clients or isolate PAT traffic at ingress before replacing serving replicas. Include long-lived REST streams and MCP connections when draining. Do not strip bearer headers and send those requests through as anonymous or session-authenticated traffic.
3. Verify that only enforcing replicas can serve PAT requests. From that fleet, check scope-free identity and info, representative allowed and denied operations, cross-project denial, and the unchanged machine artifact reader. Switch consumers to verified replacement tokens where needed, revoke superseded tokens, and resume PAT traffic.
4. Prefer rolling forward. If binaries must be rolled back, keep PAT traffic suspended or routed exclusively to verified enforcing replicas, and drain connections to any older replicas before reopening traffic. Do not roll back schema 67 or widen stored grants to restore compatibility.

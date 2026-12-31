# Workspace Helper Capabilities

Kubernetes workspace helpers exchange a projected ServiceAccount token for a short-lived capability bound to the execution attempt, Pod UID and operation. TokenReview verifies the role-specific audience; the server checks the namespace, helper ServiceAccount, bound Pod, execution label and controlling Job. Initial registration requires the live launch claim. A name or label alone never establishes trust.

The capability is HMAC-signed, not an execution claim token or controller credential. Prepare and publish use different roles and audiences. Only trusted helpers receive their projected identities; the build container receives neither the token nor the capability. After lease expiry and controller adoption, only the registered workload can exchange again. HTTP `425` with `execution_claim_transition` calls for a fresh exchange for that workload; `425` with `resource_evidence_unavailable` permits retrying a read-like request without rotating credentials. A `401` is not a refresh signal.

The server enables this exchange only when `COYOTE_WORKSPACE_HELPER_ENABLED=true`, and then requires `COYOTE_WORKSPACE_HELPER_CAPABILITY_SECRET` (at least 32 bytes). `COYOTE_WORKSPACE_HELPER_KUBECONFIG` is the optional server-side Kubernetes identity-verification configuration; in-cluster configuration remains supported. This is independent of `WORKER_EXECUTION_BACKEND` because server and worker processes may be deployed separately.

Configure the server's authoritative revision store for predecessor reads and publication. Filesystem storage needs `COYOTE_WORKSPACE_REVISION_STORAGE_ROOT`; GCS uses its provider configuration. Neither gives the workload direct access to stored archives.

Current Kubernetes workload identity verification assumes the Coyote server can verify identities against the relevant Kubernetes cluster. Multi-cluster identity routing is a future concern and is not part of this slice.

For a server outside the execution cluster, see the [external verifier guide](https://github.com/coyote-ci/deployment-examples/blob/main/kubernetes/external-workspace-verifier.md). Verifier credentials belong to the server, not the build container.

## Retry and Failure Boundaries

Capability exchange, Pod status lookup, and artifact planning allow up to five attempts, with five seconds per attempt and a 30-second elapsed budget. Workspace prepare and cache restore allow up to five attempts to obtain a response, with up to one minute per attempt and three minutes total. Once the server accepts a download, the header timer stops and the body can stream for up to 15 minutes from that attempt's start, subject to execution cancellation and any earlier parent deadline. Restore and extraction run once; an interrupted or invalid archive does not trigger a replay.

The first attempt is immediate. Later delays use full jitter over an exponentially increasing window from 250 milliseconds to four seconds. Transient connection failures, HTTP `429`, and temporary gateway/service statuses `502`, `503`, and `504` can trigger retries; a known configuration failure, generic `500`, or permanent identity/authorization error does not. A valid `Retry-After` is a minimum delay; the helper stops when it cannot honor it within the budget. Each helper session has one 90-second ownership recovery window, starting at its first explicit ownership transition. Fresh exchanges do not reset that window. Retrying a request does not extend the capability lifetime or execution lease.

An ambiguous workspace publish, artifact upload, cache claim, or cache save failure is not replayed. A typed ownership transition can recover only the affected operation; it does not rerun build commands, earlier artifact uploads, or earlier cache components. Cache restore and save remain best effort, and release of a failed cache claim has a short independent cleanup timeout. Helper error logs report the operation, attempts, elapsed time, stop reason, and last sanitized status or transport failure; the workspace prepare termination message keeps its existing diagnostic code. Inspect helper logs and verify control-plane connectivity, workload identity, and Kubernetes RBAC before retrying a build manually.

## Prepare Transport

Terminal diagnostic facts and cache notices are stored with the attempt's claim-fenced completion. Successful helper recovery is recorded as a sanitized system log, not a failure or warning. Retry exhaustion means a retryable failure reached a retry bound; it does not mean permanent rejection, cancellation, or eventual success. Detailed attempts and stop reasons remain in helper logs. Older attempts may only have legacy failure classifications, which cannot establish command start or exit attribution.

`coyote-worker workspace prepare` exchanges its projected identity for the `prepare` capability, then calls the internal prepare endpoint with only its execution-job ID and Pod UID. The server resolves the workspace input from the durable execution-job plan: it prepares an exact pinned source checkout with server-owned SCM credentials, or opens the authoritative predecessor revision archive. The helper never receives repository URLs, SCM credentials, storage keys, database configuration, or Kubernetes client configuration.

The endpoint returns a gzip archive with its SHA-256 `Content-Digest` and byte length. The helper verifies both values and safely extracts into a staging directory before atomically promoting the requested local workspace destination. Unsafe archive entries, corrupt streams, integrity failures, and existing destinations fail without promoting a workspace.

The controller wires the prepare helper before the build and the publish helper after it. Workspace preparation is not a merge of mutable fan-in worktrees. See [Kubernetes execution](../backend/docs/kubernetes-execution.md) for supported inputs and the separate cache and artifact gates.

## Publish Transport

`coyote-worker workspace publish` exchanges its projected identity for a separate `publish` capability, creates the same canonical archive used by workspace revisions, and uploads only archive bytes with its execution-job ID and Pod UID. The server derives the revision ID, build, node, and attempt from the authoritative execution job. It validates the upload by safely restoring it into server staging, writes the canonical archive through the immutable revision store, then calls `MarkPublishedIfClaimed`.

`COYOTE_WORKSPACE_HELPER_MAX_UPLOAD_SIZE_MB` bounds a workspace publication archive to 1024 MiB by default. The upload uses this dedicated limit rather than the ordinary JSON request-body limit.

The helper does not receive database, revision-store, or SCM credentials and does not finalize the execution. A stale upload can leave unreferenced immutable bytes; a successful upload is not authoritative publication or proof of cleanup. Workspace finalization checks execution ownership. Cache saves have a separate cache-publish claim; do not infer identical fencing or exactly-once effects from workspace recovery.

## Inactive Execution Evidence Transport

The detached [Kubernetes execution evidence implementation](../backend/docs/kubernetes-execution.md#durable-execution-evidence-inactive) uses separate launch and observation audiences and a distinct signed capability issuer. Only the trusted companion has these tokens and the configured HTTPS trust material. The build receives the read-only launcher and local control mounts, not the projected identities, signed capabilities, or a Kubernetes API credential. The server derives claim and workload authority; the client cannot assert either.

The internal capabilities, launch, and observation endpoints accept bounded JSON over server-authenticated HTTPS only. The client verifies the hostname and certificate against system trust or a deployment-managed CA bundle, does not redirect bearer requests, and has no plaintext or insecure verification fallback. The detached handler requires TLS on the request connection, not a forwarding header. A private endpoint is sufficient; public exposure is not required. Endpoint and certificate delivery are activation work, and existing workspace helper traffic is unchanged.

The server acknowledges launch only after committing its single-use grant and acknowledges observations only after durable persistence. Exact retries use the original launch request ID or observation payload; a conflict is not retried. The companion allows up to six attempts within 30 seconds per delivery and shares a 30-second budget for launch and observation authorization before releasing the launcher. It obtains the observation capability after the durable grant commits and retains it for that command. An explicit ownership transition or an authenticated `execution_capability_expired` rejection requires fresh TokenReview for the same bound runtime; other `401` responses do not trigger renewal. The one-shot local handoff does not reconnect or replay a command, even when a grant or fact was committed but its acknowledgement was lost. Later receipts must use the same authenticated transport.

A terminating Job or Pod cannot authorize launch. While both objects and the original container identity remain verifiable, a valid observation capability can report during termination, even if Kubernetes no longer accepts the projected token for a new exchange. Reports still require a current claim and an active execution at commit. If the Pod or Job disappears, the companion stops, or a required renewal cannot pass TokenReview, evidence may remain incomplete.

# Kubernetes execution backend

## Execution resource profiles

The catalog defaults to `{}`. Set `COYOTE_EXECUTION_PROFILES_JSON` on every server and worker, or use these Helm values (example only):

```yaml coyote-example=execution-profile-values coyote-kind=non-pipeline
execution:
	profiles:
		compute-large:
			cpu_millis: 4000
			memory_mib: 8192
			project_ids: ["688f295a-7656-4dee-b432-11920f2698ce"]
```

The environment value is the JSON representation of the `profiles` object, not the surrounding Helm keys. CPU is an integer from 100 to 128000 millicores; memory is an integer from 128 to 1048576 binary MiB. Grants are explicit canonical project UUIDs. An empty list grants nobody. Invalid catalogs fail startup. Everyone able to submit a pipeline to a granted project, including through untrusted contributions, may request that allocation. Review admission rights and quotas before granting it. Standalone Kubernetes installations must also set `WORKER_EXECUTION_BACKEND=kubernetes` consistently; passing a catalog through standard Docker Compose does not enable Kubernetes enforcement.

**Upgrade:** roll out compatible server, worker/controller and helper images with the catalog empty. Verify all instances and their startup backend and catalog digest before enabling any selection. Change the startup configuration and restart all readers consistently. No old-reader negotiation or hot reload is implied. A scheduling delay, quota refusal or OOM is not a profile grant denial: a grant defines permitted settings, not available or consumed resources.

**Removal and downgrade:** remove grants or empty the catalog and restart the admitting instances to stop new profiled admissions. Leave compatible controllers and helpers running until admitted work drains. Do not hand pending or running profiled jobs to older workers. Older admission or replay code cannot be relied on to interpret historical snapshots: keep profile-aware readers while those executions can be retried or replayed. A catalog rollback alone does not make an older binary compatible.

**What is verified:** only the named build container's CPU and memory requests and limits are changed. Helpers and ephemeral-storage settings keep their defaults. The execution details distinguish the requested allocation from the last verified settings on the admitted, owned Pod. They are not usage metrics. Trusted helper capabilities, publication and successful completion require matching evidence; unavailable evidence denies protected operations and a confirmed mismatch fails the attempt. Checks are observations, not continuous enforcement between reads and metadata commits. A command might already have run or caused external side effects. An unreferenced blob is not a published artifact, ready cache entry or published workspace revision.

After a resource-verification failure commits, the controller retries foreground deletion of the identified Job, including after a helper records the failure or the controller restarts. Cleanup matches the execution labels and launch-claim digest and uses a Job UID delete precondition. An active controller retains its slot while that Job is terminating. If ownership cannot be proven, cleanup does not delete by name; inspect the workload before removing it manually.

## Recovery and publication

For the published 0.0.35 concurrency and controller-replacement evidence, see [production architecture](../../deploy/docs/production-architecture.md#what-survives-a-failure). The contract below describes authorization and execution, not a node-loss or disaster-recovery guarantee.

**Recovery contract (schema 63).** The first authenticated helper exchange pins the execution attempt to its namespace, controlling Job UID and token-bound Pod UID while the launch claim is live. A replacement controller rotates the lease; only the same registered workload may exchange for a fresh operation-scoped capability. Old signed capabilities cannot authorize new work. Loss of the controller before registration, replacement Pods or Jobs, and retries of a different attempt do not inherit this trust.

The helper retries only an explicit HTTP `425` transition response. Backoff starts at 250 ms, doubles to a four-second cap, and stops after 90 seconds from the first transition or on cancellation. This accommodates the chart's 45-second lease and ten-second polling interval but does not guarantee recovery for longer site-specific outages. Each retry re-reads the projected token and repeats exchange. The signed capability format and ten-minute lifetime are unchanged.

**Publication after claim rotation.** Once a replacement execution claim commits, the old claim cannot mark a workspace revision as published or create artifact metadata. Cache publication checks its cache-key claim at completion. Profiled cache saves additionally check the live execution claim inside that transaction. Claim rotation is distinct from wall-clock lease expiry. It has not been verified that expiry alone prevents a write when a publication transaction is waiting for a lock.

A rejected metadata write can leave previously streamed blob bytes unreferenced. Upload failure alone is not grounds to delete a blob; check for references before cleanup.

The `kubernetes` worker backend implements the existing asynchronous `execution.Controller` contract. It creates one deterministic Kubernetes Job named `coyote-exec-<execution-job-id>` per durable execution job and keeps the Coyote database claim and lease authoritative.

The controller renews the execution and step lease while the Job is pending or running. A restarted controller can reclaim the execution, derive the same Job name, and resume observing it. Kubernetes Job metadata has Coyote execution/build/node/attempt labels, but never claim tokens or credentials. Jobs use `backoffLimit: 0`; Coyote owns retry decisions.

When trusted workspace helpers are configured (helper image, internal API URL, and helper ServiceAccount), each execution Pod uses one shared `emptyDir` mounted at `/workspace` with this lifecycle: `workspace-prepare` init helper, `build`, then `workspace-publish`. The helpers reuse the worker image and the existing internal workspace prepare/publish transports. The prepare helper materializes source-backed workspaces and restores predecessor revisions before the build starts. The publish helper waits for the Kubernetes API to report that its own Pod UID matches and that the `build` container terminated with exit code `0`; only then does it obtain its publish capability and publish the revision. A nonzero build exit skips publication. Therefore Job success means preparation, build, and trusted publication all succeeded before the controller finalizes the Coyote execution.

The Pod has `automountServiceAccountToken: false`. The build container receives only the workspace mount and its repository command environment: it has no projected helper token, helper capability, Kubernetes API token, database credentials, SCM credentials, workspace-store credentials, or controller kubeconfig. The prepare helper mounts only its prepare-audience token. The publish helper mounts only its publish-audience token plus a separate Kubernetes API-audience token, CA bundle, and namespace identity to `get` its own Pod status. The helper ServiceAccount requires only namespace-scoped `get` on Pods.

Source, predecessor, and isolated writable descendant (fan-out) workspace plans are supported by the helper lifecycle. Workspace support alone does not enable cache restore/save or artifact collection; each requires its own trusted helper configuration. See [workspace helper capabilities](../../docs/workspace-helper-capabilities.md). Cancellation remains DB-first: the controller deletes canceled Jobs and the existing capability/claim checks prevent stale helper publication from becoming authoritative. If a helper publication has already reached the authoritative revision state when a controller restarts, the deterministic Job is simply observed to completion and the controller finalizes without republishing. Prepare or publish helper failures are reported as workspace failures; build exits remain execution failures, and Kubernetes deadline expiry remains a timeout.

Terminal build-container logs are collected through the Pod logs API and appended to the existing Coyote log sink before lifecycle completion. Within a controller process, terminal log content is persisted at most once per execution job, so a completion retry cannot duplicate it; a log read/write failure defers completion and is retried. There is intentionally no restart-safe log cursor yet, so exact-once log persistence across controller restarts remains deferred. Exit `0` finalizes through the existing token-guarded build/step/job completion path; non-zero exits use the existing execution failure classification, and a true Kubernetes `JobFailed` condition with reason `DeadlineExceeded` uses timeout classification. Cancellation remains DB-first: the controller sweeps Coyote-managed Jobs at a bounded periodic interval and idempotently deletes ones whose durable execution is canceled, including after controller restart and while other work is active.

The controller service account needs namespace-scoped `get`, `list`, `watch`, `create`, and `delete` on Jobs; `get`, `list`, and `watch` on Pods; and `get` on `pods/log`. Build Pods must not use the controller service account and must not receive Coyote database, Kubernetes-controller, workspace-store, or kubeconfig credentials. This is an initial control-plane slice, not a production-ready workspace transport.

# Coyote CI Helm chart

The [unified chart](coyote-ci) packages the control plane, blocking migration hooks, optional workers, and optional MCP. The default does not install PostgreSQL, ingress, or cloud infrastructure.

## Install a published release

Use the [public Kubernetes installation guide](https://github.com/coyote-ci/deployment-examples/tree/main/kubernetes), including its [GKE example](https://github.com/coyote-ci/deployment-examples/tree/main/kubernetes/gke) when applicable.

### Get the release without a checkout

Use the exact OCI chart digest and release values resolved from the [immutable manifest](../../docs/deployment.md#select-a-release). Apply the digest-pinned release overlay last, after site values. See the public guide for the procedure.

### Migrate and install

See [private installation and acceptance](https://github.com/coyote-ci/deployment-examples/blob/main/kubernetes/README.md#private-install-and-acceptance) and the [migration contract](../docs/database-migrations.md#automatic-helm-lifecycle).

### GKE operations

See the [public GKE example](https://github.com/coyote-ci/deployment-examples/tree/main/kubernetes/gke) for platform-specific guidance. Hosted operations are managed separately.

## Portable configuration reference

The neutral [unified](examples/generic-values.yaml) and [control-plane-only](examples/generic-control-plane-values.yaml) values use placeholder digests and Secret references, not credentials. The [defaults](coyote-ci/values.yaml) and [schema](coyote-ci/values.schema.json) define the supported values.

`namespace: ""` inherits the Helm release namespace; an override must match it. `executionNamespace` must already exist when enabling workers. The chart never manages Namespace resources. Services are private ClusterIP endpoints by default. `auth.mode: oidc` requires a canonical HTTPS origin, a local recovery Secret, browser signing material and explicit `applicationConfiguration.mode`. `header` requires a trusted authenticating proxy and is the only mode that accepts `auth.bootstrapAdminEmails`. `disabled` is for isolated evaluation only.

### Worker configuration and isolation

`worker.enabled` defaults to false. Configure controller replicas, resources, `maxInFlightJobs`, node selector, affinity and tolerations separately from build Pods. `worker.replicasManagedExternally` defaults to false. The controller and helper have separate service accounts; `serviceAccounts.worker` supports identity annotations, and `serviceAccounts.workspaceHelperName` must match across server and worker. The helper uses `images.worker` and a projected token that build containers do not receive. Separate namespaces limit RBAC scope but do not by themselves provide network isolation. Server verification uses Pod get in the execution namespace and cluster-scoped TokenReview create. `worker.internalAPIURL` overrides the derived service URL when needed.

### Kubernetes execution evidence

When workers are installed, the chart also installs a private evidence Service, generates its TLS Secret in the control namespace, and distributes only its CA to the execution namespace. The chart reuses that Secret across ordinary Helm upgrades. Do not replace it, rename the endpoint, or change the helper identity or capability signing Secret while evidence-backed attempts are draining. The existing `worker.internalAPIURL` setting still controls legacy transport only.

`worker.evidenceAdmission` defaults to `false`. First install or upgrade with admission off. Verify that **all** servers and workers eligible for the queue run a compatible release, have rolled out, and have the private evidence transport ready before setting it to `true` in the site's normal values. Keep that value through subsequent version-only compatible upgrades. Do not mix evidence-capable workers with older workers that do not enforce the evidence claim predicate.

For rollback, set `worker.evidenceAdmission: false` and keep the evidence-capable server and workers, storage, and TLS identity available while unfinished attempts drain. Do not turn off `worker.enabled`, uninstall, rotate trust, or roll back to an incompatible binary while those attempts exist. See [execution evidence](../../backend/docs/kubernetes-execution.md#durable-execution-evidence) for the persisted and runtime boundaries.

### PostgreSQL and Secrets

The server, worker, MCP and migrator accept `DATABASE_URL_FILE`. With native Secrets, configure control-plane references under `secrets.existingSecrets` and a namespace-local `worker.secrets.existingSecrets.databaseUrl` for workers. GKE CSI and native Secret references must not be mixed for the same credential. The optional [Cloud SQL configuration](../docs/gcp-cloud-sql-postgres.md) covers both runtime and migration database access. Use verified TLS and a trusted CA for external PostgreSQL when the connection is not protected by a local proxy.

MCP and migrations receive the database key, not browser-session or workspace-helper signing credentials. `server.extraEnvSecrets` and `worker.extraEnvSecrets` map environment variable names to `{name, key}` references and may not override chart-managed settings. Missing objects or keys prevent startup. Keep credential values out of values, ConfigMaps and image overlays.

### Filesystem persistence

`storage.provider: filesystem` uses the `coyote-data` PVC at `/var/lib/coyote` for artifacts, cache and workspace revisions. `storage.filesystem` configures size, storage class, access modes and an optional `existingClaim`. A supplied claim must be writable by UID/GID `10001`; the chart does not repair ownership or delete operator-owned claims. Chart-created claims use the Helm `keep` policy, which is not a backup and does not protect against namespace or manual PVC deletion.

Filesystem mode supports a single Helm-managed server replica (or zero during maintenance) and uses `Recreate` to avoid concurrent writers. Workers and execution pods do not mount the server PVC. The migration hook does not mount it either, so delayed volume binding does not block migrations. Changing claim or storage provider does not migrate stored bytes.

### Cloud integrations

Kubernetes execution does not require Google Cloud. Optional `cloudBuild.enabled` requires GCS artifact storage; the chart rejects Cloud Build with server-local storage. `cloudBuild.machineType` selects the allocation for new provider submissions, not Kubernetes pods. Supported values include `E2_MEDIUM`, `E2_STANDARD_2`, `E2_HIGHCPU_8`, `E2_HIGHCPU_32`, `N1_HIGHCPU_8`, and `N1_HIGHCPU_32`; an empty value uses the provider default. An already-submitted build keeps its original allocation during recovery. The optional GKE gateway, CSI and Cloud SQL settings are distribution interfaces, not requirements or site defaults.

### Install and validate

The migration hook must succeed before ordinary resources are created or updated. See [migration behavior](../docs/database-migrations.md) for compatibility gates. Run `make helm-package-validate` for local static schema, chart packaging and integrity checks, or `make helm-schema-test` for a narrower check. Neither needs a cluster. Live acceptance belongs to the [public Kind harness](https://github.com/coyote-ci/deployment-examples/tree/main/kind).

### Native authentication Secrets

`auth.localRecoverySecret` and `applicationConfiguration.keyringSecret` are distinct native Kubernetes Secret references mounted only on the server. A usable keyring is required for application login, not local recovery. Credentials belong in the [application catalog](../../backend/docs/oidc-provider-registration.md), not Helm values. See [native authentication](../docs/native-authentication.md) for modes and the operator interface.

For DB-only recovery operations, use the selected release's server image and
follow the [native command contract](../docs/native-authentication.md#run-the-operator-commands).

## Optional MCP deployment

The optional private MCP service uses the same migrated database and a digest-pinned MCP image. See the [MCP configuration and access contract](../../docs/guides/mcp.md#deploy-and-connect).
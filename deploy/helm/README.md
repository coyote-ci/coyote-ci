# Coyote CI Helm chart

The public `coyote-ci` chart supports external PostgreSQL and native Kubernetes Secrets without
cloud-provider dependencies. GKE integrations are explicit opt-ins. They do not
provision a database, identity provider, cloud infrastructure, or credentials.

- `coyote-ci` owns the control plane, optional MCP, automatic migration hooks,
  and optional Kubernetes worker in one release. Worker resources live in
  `executionNamespace`; release metadata stays in the control-plane namespace.
- GKE uses the same chart and one `coyote-ci` release. The maintained environment
  settings are in [`gke-values.yaml`](gke-values.yaml); images come from a resolved
  release overlay. Recovery evidence and historical packages are archived outside Git.

## Install a published release

Use the [deployment chooser](../../docs/deployment.md) if you are deciding between Helm and a single Docker host. Use its [acceptance checklist](../../docs/deployment.md#installation-acceptance) to record results for the release you install.

Use a private working directory and a POSIX-compatible shell on macOS or Linux with `curl`, `jq`, `openssl`, `tar`, Helm with OCI support and `kubectl` pointed at the intended cluster. Confirm `kubectl config current-context` first. The chart does not declare a universal Helm/Kubernetes compatibility range. The optional GKE Cloud SQL native sidecar specifically requires Kubernetes 1.29+ with native sidecars enabled.

**Preflight:** Reserve separate control-plane and execution namespaces and confirm installer RBAC in both, plus permission to install the chart's narrow TokenReview binding. Confirm registry access, a dedicated external PostgreSQL database, Secret provisioning, writable persistent storage, HTTPS ingress with DNS/TLS, a dedicated local recovery credential and a separate intended external administrator. GKE Gateway, Cloud SQL, Workload Identity Federation, Secret Manager CSI and Cloud Build are not portable prerequisites; configure them only for the [GKE topology](#gke-first-installation).

### Get the release without a checkout

Run the blocks in order in the same shell. Set `VERSION` from the selected [schema-76 release manifest](../../docs/deployment.md#select-a-release). Download and verify the native CLI and pull the chart by its manifest digest. Use the released guide for older versions; historical acceptance is not acceptance of schema 76. The archive, OCI chart and component images have different digests.

```sh
set -eu
umask 077
: "${VERSION:?set the selected release version}"
mkdir "coyote-k8s-$VERSION" && cd "coyote-k8s-$VERSION"
BASE=https://storage.googleapis.com/bryanchoate-coyote-ci-releases/releases
mkdir -p store/releases bin
M=store/releases/$VERSION.json
curl -fsS "$BASE/$VERSION.json" -o "$M"
sha256() { openssl dgst -sha256 -r "$1" | awk '{print $1}'; }
jq -e --arg version "$VERSION" '.release == $version and .compatibility.schema_target == "76"' "$M"
case "$(uname -s)" in Darwin) os=darwin;; Linux) os=linux;; *) exit 1;; esac
case "$(uname -m)" in arm64|aarch64) arch=arm64;; x86_64) arch=amd64;; *) exit 1;; esac
entry() { jq -er --arg p "$os-$arch" --arg k "$1" '.cli_artifacts[$p][$k]' "$M"; }
archive=$(entry filename)
test "$archive" = "coyote_${os}_${arch}.tar.gz"
curl -fsS "$(entry url)" -o "$archive"
test "$(wc -c < "$archive" | tr -d ' ')" = "$(entry size)"
test "$(sha256 "$archive")" = "$(entry sha256)"
tar -xzf "$archive" -C bin coyote
./bin/coyote release resolve --release "$VERSION" --release-source "$PWD/store" --output release-overlay.yaml
commit=$(jq -er '.assembly.source.commit' "$M")
curl -fsSL "https://raw.githubusercontent.com/coyote-ci/coyote-ci/$commit/deploy/helm/examples/generic-values.yaml" -o generic-values.yaml
CHART=$(jq -er '.helm.repository' "$M")
test "$(jq -er '.helm.version' "$M")" = "$VERSION"
digest=$(jq -er '.helm.digest' "$M")
mkdir chart
helm pull "$CHART@$digest" --destination chart
set -- ./chart/*.tgz
test "$#" -eq 1
PACKAGE=$1
test -s "$PACKAGE"
```

### Prepare the site

The recipe uses the default StorageClass and one filesystem server. Confirm capacity and writable ownership before installing; set `storage.filesystem.existingClaim` for an operator-owned PVC. The server persists artifacts and workspace revisions; execution Pods do not mount its PVC. For optional [GCS storage](../docs/gcp-gcs-artifacts.md), give only the consuming workload identities the required bucket/prefix access and retain access to old bytes until migrated. See [filesystem persistence](#filesystem-persistence) and [PostgreSQL and Secrets](#postgresql-and-secrets).

Set `CI_HOST` and `INGRESS_CLASS` to site values. Prepare a protected `database-url` file (full URL with `sslmode=verify-full` and a trusted CA) and follow the [offline descriptor procedure](../docs/native-authentication.md#prepare-the-descriptor-offline) using the resolved server digest. Use a private CA mount where required. Keep generated keys outside Git and backed up; **do not regenerate on upgrade**. Use fresh namespaces or confirm ownership before using existing ones. Do not source secret files, put values on the command line, or enable shell tracing.

```sh
: "${CI_HOST:?}" "${INGRESS_CLASS:?}" "${RECOVERY_DIR:?}"
COYOTE_NAMESPACE=coyote-control
EXECUTION_NAMESPACE=coyote-execution
kubectl create namespace "$COYOTE_NAMESPACE"
kubectl create namespace "$EXECUTION_NAMESPACE"
for ns in "$COYOTE_NAMESPACE" "$EXECUTION_NAMESPACE"; do
  kubectl -n "$ns" create secret generic coyote-database --from-file=url=database-url
done
for key in session helper push; do openssl rand -hex 32 | tr -d '\n' > "$key"; done
kubectl -n "$COYOTE_NAMESPACE" create secret generic coyote-runtime --from-file=session --from-file=helper --from-file=push
kubectl -n "$COYOTE_NAMESPACE" create secret generic coyote-local-recovery --from-file=recovery.yaml="$RECOVERY_DIR/recovery.yaml"
jq -n --arg ns "$EXECUTION_NAMESPACE" --arg host "$CI_HOST" \
  '{executionNamespace:$ns,
  auth:{mode:"oidc",publicURL:("https://"+$host),localRecoverySecret:{name:"coyote-local-recovery",key:"recovery.yaml"}},
  applicationConfiguration:{mode:"deployment",epoch:"1"},
  server:{extraEnvSecrets:{PUSH_EVENT_SECRET:{name:"coyote-runtime",key:"push"}}},
  worker:{enabled:true,replicas:1,maxInFlightJobs:1}}' > site.json
```

### Install privately first

Workers use a separate controller service account, not the execution Pod's helper account. Neither requires a cloud identity for generic Kubernetes execution. Keep the resolved release overlay last among the values files so it supplies the matching images and target `76`. First migrate with all workloads stopped; disable external scaling for this operation.

```sh
helm template coyote-ci "$PACKAGE" -n "$COYOTE_NAMESPACE" \
  -f generic-values.yaml -f site.json -f release-overlay.yaml > rendered.yaml
helm upgrade --install coyote-ci "$PACKAGE" -n "$COYOTE_NAMESPACE" \
  -f generic-values.yaml -f site.json -f release-overlay.yaml \
  --set server.replicas=0,frontend.replicas=0,worker.replicas=0 --wait --timeout 15m
```

After checking the migration Job, run the [one-off operator Pod](../docs/native-authentication.md#kubernetes-and-helm), setting `NS=$COYOTE_NAMESPACE`, `SERVER_IMAGE` to the resolved server digest and `RECOVERY_OPERATION=initialize` (`RECOVERY_FLAG=--upgrade` only on cutover). Check Pod success before applying the intended replicas:

```sh
helm upgrade coyote-ci "$PACKAGE" -n "$COYOTE_NAMESPACE" \
  -f generic-values.yaml -f site.json -f release-overlay.yaml --wait --timeout 15m
kubectl -n "$COYOTE_NAMESPACE" get jobs,pods,pvc
kubectl -n "$EXECUTION_NAMESPACE" rollout status deployment/coyote-kubernetes-worker
```

The blocking migration hook validates the target and Goose history before application rollout. Do not disable hooks or assume rollback reverses a migration. Check the [migration runbook](../docs/database-migrations.md) before upgrading an existing database.

For releases that ship service-account credentials (schema 67 or later), leave `auth.serviceAccountCredentials.enabled: false` until the [activation prerequisites](../../backend/docs/service-account-credentials.md#instance-policy) are met. A settings change rolls the API pods; the settings are not passed to workers or MCP. Verify the same settings across all API replicas before permitting machine traffic.

In a second terminal run `kubectl -n coyote-control port-forward svc/coyote-frontend 13000:3000`. Test the private service **before** creating ingress. Verify both OIDC and [push-event authentication](../docs/operations.md#protect-access): the anonymous generic push below must return 401 whether or not generic ingress is enabled. A parsing error is not proof of authentication.

```sh
curl -fsS http://127.0.0.1:13000/api/readyz
test "$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:13000/api/me)" = 401
test "$(curl -sS -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' \
  --data '{}' http://127.0.0.1:13000/api/events/push)" = 401
```

Install the certificate/key for `CI_HOST` as a TLS Secret named `coyote-tls` in the control namespace using your certificate manager. Point DNS at the controller, require HTTPS and have it [replace forwarded headers](../../docs/guides/authentication.md#register-a-native-provider) and omit callback queries from logs. The frontend proxies `/api/` and `/auth/`; do not expose the API backend, worker diagnostics, MCP or database services through this Ingress. For a standard Kubernetes Ingress:

```sh
kubectl -n "$COYOTE_NAMESPACE" create ingress coyote-web --class="$INGRESS_CLASS" \
  --rule="$CI_HOST/*=coyote-frontend:3000,tls=coyote-tls"
curl -fsS "https://$CI_HOST/api/readyz"
```

Verify anonymous API and push denial again through restricted HTTPS ingress. Confirm `oidc` and deployment mode on each server. Sign in at `/auth/recovery/login`, mount the keyring and [verify and publish the complete initial catalog](../docs/native-authentication.md#onboard-an-exact-external-administrator). Stop the old-policy replicas, set `applicationConfiguration.mode: application` at the publication epoch, and verify the external administrator signs in via `/auth/login` and local recovery is denied.

Check **Workers** for a persisted heartbeat. [Run your first build](../../docs/getting-started.md), inspect logs, and verify the artifact bytes. Complete [authenticated acceptance](../../docs/deployment.md#authenticated-checks) before broadening ingress. Use [installation diagnostics](../docs/operations.md#diagnose-the-installation) for failures. Keep [optional MCP](#optional-mcp-deployment) private and verify its bearer authentication separately.

## Portable configuration reference

Start with `examples/generic-values.yaml`. It contains placeholder image digests
and Secret references, never credentials. Supply digest-pinned images and a
canonical HTTPS origin. `auth.mode: oidc` requires a local recovery Secret,
browser signing material and explicit `applicationConfiguration.mode`.
`header` uses a trusted authenticating proxy and is the only mode that accepts
`auth.bootstrapAdminEmails`. `disabled` is for isolated evaluation only.

Select the control-plane namespace using `helm --namespace`. Leave `namespace: ""`
to use the release namespace; a nonempty override must match it. Set
`executionNamespace` explicitly and provision it before enabling workers.
The chart never creates or deletes Namespace resources; `--create-namespace`
only handles the release namespace. Native Secrets must preexist in each
consumer namespace. Namespace sharing remains an explicit legacy exception.

### Worker configuration and isolation

Set `worker.enabled: true` to include execution resources (the chart default is
false; the generic example enables it). Configure `worker.replicas`, `resources`,
`maxInFlightJobs`, `nodeSelector`, `affinity`, and `tolerations` independently.
Scheduling applies to the controller Deployment, not build Pods. Fresh installs
should leave `worker.replicasManagedExternally: false`.

`serviceAccounts.worker` configures the controller account name and optional
identity annotations. `serviceAccounts.workspaceHelperName` configures the
separate helper account consistently on server and worker. The helper has no
cloud identity. Helper containers use projected tokens; build containers do not
receive those mounts. Execution accounts receive no RBAC in the control-plane
namespace when execution uses its own namespace. The server receives Pod get in
the execution namespace and cluster-scoped TokenReview create for verification.

The installer needs resource-management and RoleBinding permissions in both
namespaces and authority to install the narrow cluster RBAC. The worker needs
neither namespace-management nor cluster-wide permissions. Job-create permission
makes the controller trusted within its namespace; namespace separation is not
network isolation.

The worker/helper image is `images.worker`; no independent helper image is
accepted. The internal API URL is derived from the release namespace, with
`worker.internalAPIURL` available for routing overrides. Storage, Cloud SQL, and
GKE settings are shared. Cloud Build uses the optional `cloudBuild` settings.

### PostgreSQL and Secrets

Create Secrets out of band in each workload's namespace. For example, create
the database Secret from a local credential file, not Helm values:

```sh
kubectl -n "$COYOTE_NAMESPACE" create secret generic coyote-database \
  --from-file=url=/secure/path/database-url
```

The file contains a full PostgreSQL URL, including host, port, database, user,
password and TLS parameters. Prefer `sslmode=verify-full` with a trusted CA and
the certificate's DNS name for external PostgreSQL. Mount any private CA in
each consumer, including the migration hook. Use a dedicated database with
Goose DDL and runtime data access rather than a cluster superuser. The server,
worker, MCP and migration image all support `DATABASE_URL_FILE`. The optional
GKE Cloud SQL proxy has a separate [transport and identity configuration](#gke-first-installation).

Set `secrets.existingSecrets.<credential>.name` and `.key` for `databaseUrl`,
`workspaceHelperCapability` and `session` in
the control-plane values. Set `worker.secrets.existingSecrets.databaseUrl.name`
and `.key` for the worker's namespace-local database Secret. For GKE CSI instead,
use `worker.secrets.project` and `worker.secrets.databaseUrl`. Do not configure
both native and CSI references. Volumes expose only selected keys. MCP and migrations
receive only the database key, not session or helper signing credentials.
Missing references fail rendering; missing Secret objects/keys prevent startup.
Secret value changes generally require a workload restart to reload configuration.

For other supported runtime credentials, `server.extraEnvSecrets` and
`worker.extraEnvSecrets` map environment variable names to `{name, key}` Secret
references. For example, use `GITHUB_STATUS_TOKEN` or `SMTP_PASSWORD`. These
cannot override chart-managed database, auth, storage or execution settings.
Do not put credential values in Helm values, ConfigMaps or image overlays.

### Filesystem persistence

The default `storage.provider: filesystem` creates the `coyote-data` PVC and
mounts it at `/var/lib/coyote`. Artifacts, cache and workspace revisions use
separate directories on this volume. Set `storage.filesystem.size` (default
`10Gi`), `storageClassName` (null uses the cluster default; `""` selects no
class), and `accessModes` (`ReadWriteOnce`, or `ReadWriteOncePod` with a
supporting CSI driver). A suitable provisioner or prebound volume is required.

Set `storage.filesystem.existingClaim` to use an operator-owned claim in the
control-plane namespace instead. No PVC is then created or owned by this chart.
The default filesystem pod UID/GID and fsGroup are `10001`; an existing volume
must be writable by that identity. The storage driver must honor fsGroup, or
the operator must provision compatible ownership. Existing artifact files may
be owner-readable only; changing UID on an existing volume requires deliberate
ownership migration. No privileged ownership-repair container is introduced.

Filesystem operation supports one Helm-managed server replica (zero during
maintenance). It uses `Recreate` to avoid overlapping writers and attachment
conflicts, with brief upgrade downtime. External replica management and more
than one server replica are rejected. This is not an HA topology. GCS retains
the existing rolling strategy and replica-management behavior.

Chart-created PVCs carry `helm.sh/resource-policy: keep`: Helm uninstall or
switching away from filesystem does not intentionally delete the claim. For a
subsequent install, explicitly select the retained claim with `existingClaim`.
The chart never deletes an operator-owned claim. Namespace deletion or manual
PVC deletion can still destroy data according to the PV reclaim policy. Back
up the database and volume together before deleting either; Helm retention is
not a backup. Changing a claim name or provider does not migrate stored bytes.

Kubernetes execution helpers transfer artifacts, cache and workspace revisions
through the server API. Workers and build containers do not mount the server
PVC. Generic Kubernetes execution does not require Cloud Build. The optional
managed-image Cloud Build integration requires `cloudBuild.enabled: true` and
GCS artifact storage; the chart rejects Cloud Build with server-local artifacts.

For an enabled Cloud Build worker, set `cloudBuild.machineType: E2_HIGHCPU_8`
(or `CLOUD_BUILD_MACHINE_TYPE=E2_HIGHCPU_8` outside Helm) to select the machine
for each independent image build. Leave it empty to omit `options.machineType`
and let Google select its default. Other accepted values are `E2_MEDIUM`,
`E2_STANDARD_2`, `E2_HIGHCPU_32`, `N1_HIGHCPU_8`, and `N1_HIGHCPU_32`.
Values are case-sensitive; `UNSPECIFIED` is not accepted. This setting does not
enable the adapter and is not a pipeline or Kubernetes pod resource setting.

After a worker rollout, each fresh Google Create uses the submitting worker's
configuration, including previously queued Coyote jobs, retries and reruns.
Recovery adopts an existing Google build by execution-job tag or polls its
saved handle; even builds still queued at Google keep their original allocation.
Changing or clearing the setting does not replace, duplicate or resize them.
To roll back, clear the value and roll the worker again. Allow for regional CPU
quota: with 32 available CPUs, at most four eight-CPU image builds can run at
once, irrespective of the worker's six execution slots.

### Install and validate

Use the staged Helm procedure for first native install or cutover. For an
initialized deployment, use the usual Helm operation with the desired replicas.
The blocking migration hook completes before ordinary application resources
are created or updated. The Job does not mount the artifact PVC, so
`WaitForFirstConsumer` storage does not block migrations. In generic mode it
uses a native database Secret without a Cloud SQL proxy or service-account token.

Services are private ClusterIP endpoints. Supply your own ingress/TLS setup;
the existing `gateway` integration is GKE-specific and remains disabled by
default. Optional MCP needs a digest-pinned image, not a Google identity in
generic mode. Arbitrary service-account annotations can be configured through
`serviceAccounts.<name>.annotations` without assigning Kubernetes permissions.

Run `make helm-package-validate` for the consolidated structural checks and
package-integrity self-tests, including source/package equivalence and rejection
of secret-like archive paths. Helm, Ruby, and Go are required for these local checks;
the schema tests parse rendered YAML and validate the provider JSON with the Go configuration loader. Use
`make helm-schema-test` for a focused structural check.

### Native authentication Secrets

Use `auth.localRecoverySecret: {name: coyote-local-recovery, key: recovery.yaml}` and, separately, `applicationConfiguration.keyringSecret: {name: coyote-application-keyring, key: keyring.yaml}` when enabling catalog verification or application mode. The pre-existing Kubernetes Secrets mount read-only only on the server, including when other credentials use GKE CSI. A usable keyring is required for application login, not local recovery. No OAuth clients or credentials belong in chart values. Add providers through the [catalog](../../backend/docs/oidc-provider-registration.md); configure `server.directory.registrationID` for any pinned Google Workspace integration. Disable auth-path logging and caching along the full proxy chain. Follow the [native runbook](../docs/native-authentication.md) for rollout, restore and rotation.
`bash scripts/kind-helm-smoke.sh` creates a
disposable Kind cluster, builds local OCI test images without pushing them,
installs PostgreSQL/native Secrets, initializes and rotates a disposable local descriptor using one-off Pods, and checks
automatic installation, no-op upgrade, failed migration/retry, rollout ordering, worker
enable/disable, scoped RBAC, authenticated artifact downloads across a server
restart, and Secret/PVC/namespace retention after uninstall. It seeds one artifact and metadata
instead of duplicating the execution suite. This is not live OAuth acceptance. PostgreSQL
uses plaintext transport only inside this isolated test cluster.

The smoke script deletes its cluster by default and keeps logs and short-lived
test credentials in its reported `/tmp/coyote-helm-smoke.*` directory. Delete
that directory after inspecting results. Set `KIND_HELM_KEEP_CLUSTER=true` only
for diagnosis; delete the reported cluster afterward. Existing RBAC and build
token-isolation suites remain the execution-security coverage.

## GKE rendering examples

Use the checked-in non-secret example values only for rendering and validation:

```sh
helm lint --strict deploy/helm/coyote-ci \
  --namespace coyote-ci \
  --values deploy/helm/examples/gke-staging-control-plane-values.yaml \
  --values deploy/helm/examples/gke-staging-unified-worker-values.yaml
helm lint --strict deploy/helm/coyote-ci \
  --namespace coyote-ci \
  --values deploy/helm/examples/gke-production-control-plane-values.yaml \
  --values deploy/helm/examples/gke-production-unified-worker-values.yaml
make helm-package-validate
```

The examples cover isolated and shared execution namespaces. They are render
fixtures, not the current installation's values. New installations should use
isolated execution namespaces and Helm-managed replicas.

## GKE first installation

For GKE integrations, provision external Cloud SQL, Secret Manager secrets,
Workload Identity and IAM bindings, GCS buckets, native authentication, and optional Gateway
address, certificate, and DNS resources. See the [Cloud SQL](../docs/gcp-cloud-sql-postgres.md)
and [GCS](../docs/gcp-gcs-artifacts.md) guides for prerequisites. The migration
ServiceAccount needs Cloud SQL Client plus read access only to the database URL
secret. The migration Job mounts that secret through `coyote-migrate-secrets`
and reaches Cloud SQL through its local Cloud SQL Auth Proxy sidecar.

Resolve an approved Coyote release to its immutable image overlay before
installing:

```sh
coyote release resolve \
  --release "$COYOTE_RELEASE_VERSION" \
  --release-source "$COYOTE_RELEASE_SOURCE" \
  --output coyote-release-images.yaml
```

Use the generated overlay as the final values file. It supplies the
digest-pinned server, frontend, worker, migration, and MCP images for V3 releases.

Use Helm-managed replicas for a fresh installation. For example,
`customer-values.yaml` can contain (filesystem storage requires server replicas 1):

```yaml coyote-example=helm-replica-values coyote-kind=non-pipeline
server:
  replicasManagedExternally: false
  replicas: 1

frontend:
  replicasManagedExternally: false
  replicas: 1

worker:
  enabled: true
  replicasManagedExternally: false
  replicas: 1
```

For an optional MCP installation, configure its desired replica count the same
way:

```yaml coyote-example=helm-mcp-values coyote-kind=non-pipeline
mcp:
  enabled: true
  replicasManagedExternally: false
  replicas: 1
  auth:
    allowedOrigins:
      - https://mcp.example.invalid
```

The MCP image remains required; a GSA is required only with GKE Workload Identity.
Use Helm-managed replicas unless an external controller manages scaling. External replica management is
reserved for workflows that explicitly manage the Deployment scale
subresource.

Independent Coyote installations must use separate Kubernetes namespaces. The
TokenReview name helper prevents collisions for its cluster-scoped RBAC
objects, but the chart does not make every namespaced resource safe for
multiple Helm releases in one namespace.

### Migrate and install

Provision the external PostgreSQL database, namespace-local Secrets, image-pull
access, and network access before installing. With GKE CSI, provision the CSI
driver, secret versions, Workload Identity bindings and IAM first. Cloud SQL uses
a restartable init sidecar and requires Kubernetes 1.29+ with native sidecars
enabled. The chart does not provision these external prerequisites.

The image overlay must supply `compatibility.schema_target`, matching the exact
migration image. V3 release resolution supplies it; no source range is required.
For other overlays, supply the target explicitly. For first native install or
cutover, stop incompatible existing workloads and disable external scaling,
then add `--set server.replicas=0,frontend.replicas=0,worker.replicas=0,mcp.replicas=0`
to the command below. Complete [explicit initialization](../docs/native-authentication.md#kubernetes-and-helm)
with the matching DB connectivity and server image before rerunning at intended
replica counts. Use desired counts directly only for initialized deployments.

```sh
helm upgrade --install coyote-ci deploy/helm/coyote-ci \
  --namespace "$COYOTE_NAMESPACE" \
  --create-namespace \
  --values customer-values.yaml \
  --values coyote-release-images.yaml \
  --wait \
  --timeout 15m
```

Helm waits for the `pre-install,pre-upgrade` Job even without `--wait-for-jobs`.
Its ServiceAccount (weight -30) and optional SecretProviderClass (-20) are earlier
hooks; the Job is weight -10. Deployments remain ordinary resources. The runner
validates the image target and Goose history, and serializes database writers
with a PostgreSQL session advisory lock. Fresh databases migrate; current ones
succeed without rerunning SQL. Existing databases with pending changes require
the upgrade approvals below. The supported Make/Compose/image entry points use
the same runner; a raw Goose CLI or other SQL writer does not participate.

`migration.activeDeadlineSeconds` defaults to 600 (minimum 60). The runner stops
30 seconds earlier; lock acquisition is bounded to approximately 120 seconds
and by the runner deadline. Use a Helm timeout longer than the Job deadline and
application startup; 15 minutes is the default recommendation. Avoid `--atomic`,
`--cleanup-on-fail`, and `--no-hooks` in this workflow. None can undo database changes.

Hooks retain success and failure evidence without a TTL. Job names include the
release revision; retries with the same revision can replace that Job only after
it is terminal. Earlier hook identities are replaced on the next operation, not
deleted immediately after success. Helm uninstall does not manage hook cleanup;
archive and remove old Jobs and unused hook identities deliberately. See the
[recovery runbook](../docs/database-migrations.md#failure-and-retry) before retrying.
The installer needs ConfigMap get and Job list permissions for preflight checks.
Serialize Helm operations: the active-Job check is a guard, not a distributed
deployment lock. Offline `helm template` cannot establish live source history.

### Worker lifecycle

No second Helm release is needed. Set `worker.enabled` in the complete desired
values and upgrade `coyote-ci`. Before disabling workers or uninstalling, stop new
execution and drain active Jobs. Disabling the worker removes its Deployment,
accounts and RBAC; it does not delete runtime-created Jobs or their namespace.
Changing `executionNamespace` or resource names changes identities and requires
a deliberate drain/reconfiguration, not an ordinary upgrade.

### Upgrades

Every install/upgrade runs the hook, including same-schema upgrades. Goose state
is authoritative; application history comes from the control-plane ConfigMap's
release annotations, or the operator's verified `migration.sourceVersion` when
those annotations are missing. Conflicting source assertions, application
downgrades, and changed manifest digests for a recorded release version fail.
Fresh databases and current-schema retries do not require application history.

For pending changes on an existing database, choose one of these explicitly:

- **Online:** release notes/tests must certify backward compatibility with all
  running consumers. Set `migration.onlineUpgradeApproved: true`. A known source
  version and a target `release.version` are required. A forward upgrade alone
  is not evidence that DDL is online-safe.
- **Maintenance:** stop new work, drain active builds, back up, and quiesce all
  database consumers out of band before setting
  `migration.maintenanceAcknowledged: true`. A pre-upgrade hook runs before
  desired zero replicas are applied; setting replicas to zero in that same Helm
  command does not quiesce existing workloads. Restore only compatible consumers
  after migration succeeds. Maintenance can acknowledge unknown/unsupported
  application history, but cannot bypass schema-ahead or image-target checks.

Historical migrations include breaking changes and are not universally online-safe.
V3 `compatibility.maintenance` is a support-lifecycle label, not a downtime flag.
Helm rollback changes application resources only: it never runs Goose `down`.
Only roll back binaries certified compatible with the resulting schema; otherwise
use a forward fix or a separately planned database-and-artifact restore.

### GKE operations

The [0.0.44 hostname change](../docs/production-hostname-migration.md) is historical.
For current installs and upgrades, provision the local descriptor Secret,
retain any exact provider and directory pins, and follow the [schema-76 native
cutover](../docs/native-authentication.md#upgrade-a-pre-cutover-installation)
before starting application replicas. The maintained GKE overlay starts in
deployment mode; supply the correct epoch and verified catalog when moving to
application mode.

For an existing GKE installation, the [deployment wrapper](../../scripts/deploy-coyote.sh)
can preview an already-published release with a complete replacement site file:

```sh
./scripts/deploy-coyote.sh --version 0.0.86 --values /protected/site-values.yaml --dry-run
```

### Run a headless administrative operation

Use the published `coyote` CLI, Bash, Helm, `kubectl`, `jq` and OpenSSL. Distribute `scripts/operate-coyote.sh` together with `scripts/lib/coyote-deploy.sh`, preserving their relative paths. Running from an application checkout is not required. Authenticate to the release store, OCI registry and cluster beforehand; the wrapper does not log in to GKE or use a Coyote API or token.

```sh
bash scripts/operate-coyote.sh --version "$VERSION" --release-source "$RELEASE_STORE" \
  --values /protected/site-values.yaml --kube-context "$CONTEXT" --namespace "$NS" \
  --operation initialize --upgrade --diagnostics-dir /protected/operator-failure
```

Accepts `initialize`, `initialize --upgrade`, or `apply-generation` via `--operation` and the optional `--upgrade`. Use the same approved site values that deployed this installation; leave `images.server` and `images.cloudSqlProxy` out of that file. Keep credentials in their existing Secrets, not in values. A direct PostgreSQL connection needing a private trust root may reference `operator.databaseCASecret: {name: postgres-ca, key: ca.crt}`. The CA is mounted at `/operator/db-ca/ca.crt` and exposed as `PGSSLROOTCERT`; confirm the DSN uses the intended TLS settings and does not override the CA path.

Renderer v1 is a product chart contract, not a Helm hook. It requires schema target 76, the exact V3 release overlay, client-side `helm template` with API capability `operator-render.coyote-ci.com/v1`, and the reserved typed `operatorInvocation` inputs from the wrapper. Only `templates/operator-pod.yaml` is submitted (as a standalone Pod); ordinary Helm renders do not create it. The chart and server are selected by their release digests, and the proxy uses the packaged chart's default pin. A new product release must package the renderer and migration evidence marker together; earlier charts do not acquire this capability retroactively.

Check Goose status against the intended database after deploying the matched release. The wrapper requires a matching installation version and manifest digest, no active migration hook Job, and a retained successful hook Job with the same digest, target, migrator image, database volume reference, proxy settings and migration service account. These checks do **not** prove the current DB schema, that Secret versions or CSI contents are unchanged, full site configuration equivalence, or that concurrent maintenance will not change the target. Do not delete the migration evidence before running the operator. Coordinate operator invocations, Secret changes and Helm maintenance externally; stop incompatible DB consumers before invoking a pre-upgrade hook.

The operator mounts only the database file, the local recovery descriptor and optional database CA. Use the existing migration KSA and DB-only CSI class on GKE. Verify the KSA/GSA binding and site IAM before live use: Cloud SQL Client where needed and access to the single database Secret Manager secret, not production application credential bundles. The caller needs namespace Pod create/get/delete, optional Pod logs, the release marker read and migration Job list. Pod creation is privileged; the script is not an admission policy. No IAM or RBAC is installed by the runner.

The wrapper creates one named Pod and reports its context, namespace, name and observed UID. It waits for the named command's terminal status, then attempts UID-preconditioned graceful deletion. Only the native proxy may restart; it binds to loopback and terminates with the Pod. Results are `0` success, `1` command failure, `2` not started, `3` unknown, and `4` confirmed success with cleanup unconfirmed. Create ambiguity, lost status, timeout and `INT`/`TERM` never cause a replacement Pod. Cancellation does not establish database rollback. The optional new diagnostics directory is `0700`; its `0600` file contains bounded, allowlisted status and recognized command messages, not manifests, values, raw logs or Secret data.

#### Reconcile an orphaned invocation

A killed client can leave a Pod, including a Pod still waiting to schedule. Use the recorded context, namespace and name; inspect only status, labels and UID. If submission was ambiguous and no UID was recorded, confirm the expected operator label, manifest digest, operation and run identity before adopting the observed UID. Do not delete an object whose identity you cannot establish.

```sh
kubectl --context "$CONTEXT" -n "$NS" --request-timeout=8s get pod "$POD" -o json |
  jq '{uid:.metadata.uid, labels:.metadata.labels, annotations:(.metadata.annotations |
       with_entries(select(.key | startswith("coyote-ci/")))), phase:.status.phase,
       operator:[.status.containerStatuses[]? | select(.name == "operator") |
       {restartCount, exitCode:.state.terminated.exitCode, reason:.state.terminated.reason}]}'
```

After saving appropriate evidence and verifying the UID, cancel or remove that exact Pod:

```sh
jq -n --arg uid "$POD_UID" '{apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid}}' |
  kubectl --context "$CONTEXT" -n "$NS" --request-timeout=8s delete \
    --raw "/api/v1/namespaces/$NS/pods/$POD" -f - >/dev/null
```

Confirm the UID is gone and reconcile the durable accepted recovery generation and audit evidence through an authorized process before rerunning. The recovery commands accept an exact repeat of the already accepted descriptor; a different descriptor at the same generation is not a repeat. There is no general at-most-once guarantee.

### Replacement values and maintenance

`--values FILE` skips fetching live Helm values. The wrapper snapshots the file
privately and uses it for both the server-side dry run and the upgrade. Values
apply in this order: target chart defaults, replacement site file, immutable
release overlay, and invocation-specific migration approvals (both default to
false). Keep credentials out of values files; use Secret references. Without
`--values`, the wrapper continues to use the current computed Helm values.
`--version` reads the release store and does not require the Coyote API or a
Coyote token. `--build` publishes and requires both, even with `--dry-run`.

To inspect an underlying Helm dry-run or upgrade failure, pass
`--diagnostics-dir /protected/new-directory`. The path must not exist, and its
parent must already exist, be owned by the operator, and not be writable by
group or others. Only on failure, the wrapper creates the directory (`0700`),
saves the failed command's output (`0600`), and reports the file path without
printing its contents. **Diagnostics may contain sensitive material**, even
when Helm hides Kubernetes Secrets. Inspect them in a protected session and
dispose of them according to your credential handling policy. The wrapper still
removes the temporary values and release workspace on exit; successful runs
and runs without the option do not retain diagnostic files.

For a breaking cutover, use separate complete site files for the zero-replica
maintenance stage, post-initialization startup, and the coordinated policy
switch. Each stage can use the same release version and manifest digest. The
migration hook runs on each upgrade; an already-current database passes without
pending-migration approval. Quiesce existing workloads before the maintenance
upgrade, acknowledge maintenance explicitly, and follow the native runbook
before starting servers or changing policy mode.

Use the maintained environment values and the resolved immutable image overlay:

```sh
helm lint --strict deploy/helm/coyote-ci --namespace coyote-ci \
  --values deploy/helm/gke-values.yaml --values coyote-release-images.yaml
helm template coyote-ci deploy/helm/coyote-ci --namespace coyote-ci \
  --values deploy/helm/gke-values.yaml --values coyote-release-images.yaml
helm upgrade --install coyote-ci deploy/helm/coyote-ci --namespace coyote-ci \
  --values deploy/helm/gke-values.yaml --values coyote-release-images.yaml \
  --wait --timeout 15m
helm status coyote-ci --namespace coyote-ci
helm history coyote-ci --namespace coyote-ci
```

Review migration compatibility and approvals as described above before an upgrade.
Use complete desired values, not `--reuse-values`. GKE prerequisites are managed
outside Helm; disabling an integration does not migrate its data or cloud resources.
The checked-in resource names, including the TokenReview override and execution
namespace, are current identities and must not be casually renamed.

## Optional MCP deployment

The MCP Deployment is disabled by default and has no Gateway or public ingress
route. For a published release, set `mcp.enabled: true` and use `images.mcp`
from the final release overlay. On portable Kubernetes it uses the control-plane
database Secret and needs no workload cloud identity. Use a private route and
the [MCP deployment and bearer checks](../../docs/guides/mcp.md#deploy-and-connect).

For maintainers building a GKE candidate rather than installing a published
release, build the dedicated image first:

```sh
make gke-control-plane-image-build
# Export the emitted digest-pinned COYOTE_MCP_IMAGE value.
```

For GKE with Cloud SQL and Workload Identity Federation, set a dedicated
`serviceAccounts.mcp.gsaEmail` in the environment-specific values. Use the
digest-pinned `images.mcp` from the release (or candidate output) and keep replicas
Helm-managed. The MCP GSA needs Cloud SQL Client and read access only to the
database-url secret. It does not need worker, artifact-storage, or Kubernetes
API permissions. Its service-account token is mounted only because the Cloud
SQL Auth Proxy requires it for GKE Workload Identity; the MCP KSA receives no
Kubernetes RBAC. The chart mounts only that database secret and runs a local
Cloud SQL Auth Proxy sidecar. It currently reuses the control-plane database
account for compatibility; a future dedicated restricted database role can be
introduced through a separate MCP database-url secret.

MCP remains ClusterIP-only; add an authenticated TLS gateway integration only
after selecting a suitable private ingress policy and explicit allowed origins.
See the [MCP integration guide](../../docs/guides/mcp.md) for endpoint, PAT, and client configuration.

The automatic migration hook is included in ordinary chart renders:

```sh
helm template coyote-ci deploy/helm/coyote-ci \
  --namespace coyote-ci \
  --values deploy/helm/examples/gke-staging-control-plane-values.yaml \
  --show-only templates/migration-job.yaml
```
See the [migration runbook](../docs/database-migrations.md) for failure and retry handling.

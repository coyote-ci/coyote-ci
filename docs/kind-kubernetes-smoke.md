# kind Kubernetes Smoke Test

This repository-owned kind environment verifies the initial Kubernetes execution backend against a real API server, scheduler, Job controller, and Pod lifecycle. kind is development/test infrastructure, not a Coyote runtime dependency. Kubernetes execution is not production-ready.

Prerequisites: Docker Desktop, `kind`, `kubectl`, `jq`, and `curl`.

```sh
make kind-up
make kind-load
make kind-smoke
make kind-workspace-smoke
make kind-reliability-smoke
make kind-down
```

Execution helpers use `imagePullPolicy: Always`. If the execution Jobs report `ImagePullBackOff` for a local-only helper tag, push the locally built image to a registry reachable from the Kind nodes and set `WORKER_KUBERNETES_HELPER_IMAGE` on the Kind worker deployment to that tag. Loading the image into Kind is enough for the worker deployment itself, but does not make the tag pullable by the execution Jobs.

For retry validation in an isolated cluster, interrupt only the first capability exchange from a workspace-prepare helper, then allow subsequent requests to reach the control plane. Verify the prepare helper and build succeed and an append-only marker written by the user command has exactly one entry. A normal workspace smoke run verifies the helper lifecycle but does not inject this fault.

The `coyote-ci` kind cluster has one control-plane and two worker nodes. `kind-up` starts the existing Compose Postgres/server dependencies and applies the namespace-scoped worker service account, Role, RoleBinding, and deployment. The worker runs in kind with in-cluster Kubernetes configuration; it reaches the Compose Postgres instance through Docker Desktop's `host.docker.internal` bridge. The server receives a generated kubeconfig from the harness-owned `/tmp/coyote-ci-kind/kubeconfig` path; no kubeconfig or workspace-revision storage is mounted into the worker.

`kind-load` performs a normal local ARM64 Docker build and loads `coyote-ci-worker:kind` into kind. The worker image pull policy is `Never`, so no registry is required.

`kind-down` deletes the cluster and stops the Compose database, migration, and server services started for the harness. It preserves the normal Compose volume for subsequent local development.

`kind-smoke` keeps the checkout-free, single-step baseline. `kind-workspace-smoke` submits a normal two-step pipeline through the Coyote API: `generate` publishes its workspace revision on one kind worker node, and `consume` restores that revision on the other node before checking its generated file. The local-only worker configuration pins the first two step indices to the two kind worker nodes; public pipeline syntax does not expose Kubernetes node selection. It verifies the deterministic Coyote Jobs, helper lifecycle, independent `emptyDir` workspaces, distinct Pod nodes, persisted build/step state, persisted terminal logs, Coyote labels, no claim tokens in metadata, and `automountServiceAccountToken: false`. It also verifies the controller identity has only the declared namespace-scoped permissions and cannot read secrets.

`kind-reliability-smoke` validates DB-first cancellation and controller restart/lease reclaim. It cancels a running Coyote-submitted Job through the API and verifies durable canceled build/step state, Job/Pod cleanup, and no terminal overwrite after another reconciliation window. It also scales the controller deployment to zero while a build Job continues, reads the harness-only 30-second lease from the deployed worker, waits for it to expire, restarts the controller, and verifies it adopts the same deterministic Job without rerunning the build before persisting success and terminal logs.

This harness does not add Helm, cloud Kubernetes deployment, cache, artifacts, or production controller concurrency changes.
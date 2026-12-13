#!/usr/bin/env bash
set -euo pipefail
umask 077

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work_dir="$(mktemp -d /tmp/coyote-helm-smoke.XXXXXX)"
cluster="coyote-helm-$(date +%s)-$$"
namespace=portable-control
created=false
export KUBECONFIG="$work_dir/kubeconfig"

fixture_diagnostics() {
  local pod="$1"
  kubectl -n "$namespace" logs "$pod" --all-containers --tail=80 >"$work_dir/$pod.log" 2>&1 || true
  kubectl -n "$namespace" get pod "$pod" -o json | jq '{phase: .status.phase, containers: [.status.containerStatuses[]? | {name, state, lastState}]}' \
    >"$work_dir/$pod-status.json" || true
  kubectl -n "$namespace" get events --field-selector "involvedObject.kind=Pod,involvedObject.name=$pod" \
    >"$work_dir/$pod-events.log" 2>&1 || true
  tail -80 "$work_dir/$pod.log" >&2
  cat "$work_dir/$pod-status.json" >&2
}

wait_for_fixture() {
  local pod="$1" timeout="$2" phase
  while IFS= read -r phase; do
    case "$phase" in
      Succeeded) return 0 ;;
      Failed) break ;;
    esac
  done < <(kubectl -n "$namespace" get pod "$pod" --watch --request-timeout="$timeout" -o 'jsonpath={.status.phase}{"\n"}')
  echo "Fixture $pod did not succeed (phase: ${phase:-unknown})" >&2
  fixture_diagnostics "$pod"
  return 1
}

cleanup() {
  local result=$?
  if [[ "$created" == true ]]; then
    if [[ "$result" != 0 ]]; then
      kubectl -n "$namespace" get pods,pvc,jobs >&2 || true
      kubectl -n "$namespace" get jobs -l app.kubernetes.io/name=coyote-migrate -o name | while read -r job; do
        kubectl -n "$namespace" logs "$job" -c migrate --tail=80 >&2 || true
      done || true
      kubectl -n portable-execution get pods >&2 || true
      kubectl -n portable-execution logs deployment/coyote-kubernetes-worker --tail=40 >&2 || true
      kubectl -n "$namespace" logs deployment/coyote-server --tail=40 >&2 || true
    fi
    if [[ "${KIND_HELM_KEEP_CLUSTER:-false}" != true ]]; then
      kind delete cluster --name "$cluster"
    fi
  fi
  echo "Smoke evidence: $work_dir (contains disposable test credentials; delete when finished)"
}
trap cleanup EXIT
for command in docker kind kubectl helm jq openssl tar shasum; do
  command -v "$command" >/dev/null || { echo "$command is required" >&2; exit 1; }
done
kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --wait 120s
created=true
architecture="$(kubectl get nodes -o jsonpath='{.items[0].status.nodeInfo.architecture}')"

load_image() {
  local name="$1" context="$2" target="$3"
  shift 3
  local image="docker.io/library/coyote-helm-$name" archive="$work_dir/$name.tar"
  local build_args=(--platform "linux/$architecture" --provenance=false --tag "$image:smoke" --output "type=oci,dest=$archive")
  build_args+=("$@")
  [[ -z "$target" ]] || build_args+=(--target "$target")
  docker buildx build "${build_args[@]}" "$context" >&2 || return 1
  docker exec -i "$cluster-control-plane" ctr --namespace k8s.io images import --digests - <"$archive" >&2 || return 1
  local digest
  digest="$(tar -xOf "$archive" index.json | jq -er '.manifests[0].digest')" || return 1
  docker exec "$cluster-control-plane" ctr --namespace k8s.io images tag "$image:smoke" "$image@$digest" >&2 || return 1
  printf '%s@%s' "$image" "$digest"
}
migrate_image="$(load_image migrate "$repo_root/backend" migrate-runtime)"
frontend_image="$(load_image frontend "$repo_root/frontend" '')"
schema_target="$(cd "$repo_root/backend" && go run ./cmd/migrate -dir db/migrations target)"

kubectl create namespace "$namespace"
kubectl create namespace portable-execution
control_namespace_uid="$(kubectl get namespace "$namespace" -o jsonpath='{.metadata.uid}')"
execution_namespace_uid="$(kubectl get namespace portable-execution -o jsonpath='{.metadata.uid}')"
openssl rand -hex 32 >"$work_dir/password"
printf 'postgres://coyote:%s@postgres.portable-control.svc.cluster.local:5432/coyote?sslmode=disable' "$(cat "$work_dir/password")" >"$work_dir/url"
openssl rand -hex 32 >"$work_dir/helper"
openssl rand -hex 32 >"$work_dir/session"
openssl rand -hex 32 >"$work_dir/client-secret"
printf 'coyote_pat_%s' "$(openssl rand -hex 32)" >"$work_dir/token"
printf 'Authorization: Bearer %s' "$(cat "$work_dir/token")" >"$work_dir/header"
kubectl -n "$namespace" create secret generic postgres --from-file=password="$work_dir/password"
for target_namespace in "$namespace" portable-execution; do
  kubectl -n "$target_namespace" create secret generic coyote-database --from-file=url="$work_dir/url"
done
control_secret_uid="$(kubectl -n "$namespace" get secret coyote-database -o jsonpath='{.metadata.uid}')"
worker_secret_uid="$(kubectl -n portable-execution get secret coyote-database -o jsonpath='{.metadata.uid}')"
kubectl -n "$namespace" create secret generic coyote-runtime --from-file=helper="$work_dir/helper" --from-file=session="$work_dir/session" --from-file=header="$work_dir/header"
kubectl -n "$namespace" create secret generic coyote-oidc --from-file=client-secret="$work_dir/client-secret"

issuer="https://oidc.$namespace.svc.cluster.local"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=oidc \
  -addext "subjectAltName=DNS:oidc.$namespace.svc.cluster.local" \
  -keyout "$work_dir/tls.key" -out "$work_dir/tls.crt" >"$work_dir/openssl.log" 2>&1
cat "$repo_root/backend/Dockerfile" >"$work_dir/Dockerfile.smoke"
cat >>"$work_dir/Dockerfile.smoke" <<'EOF'

FROM certificates AS smoke-certificates
COPY --from=fixture tls.crt /usr/local/share/ca-certificates/test-oidc.crt
RUN update-ca-certificates
FROM source-runtime AS smoke-runtime
COPY --from=smoke-certificates /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
FROM migrate-runtime AS smoke-migrate
COPY --from=fixture pending.sql /migrations/
EOF
server_image="$(load_image server "$repo_root/backend" smoke-runtime --file "$work_dir/Dockerfile.smoke" --build-context "fixture=$work_dir")"
kubectl -n "$namespace" create secret tls test-oidc-tls --cert="$work_dir/tls.crt" --key="$work_dir/tls.key"
jq -n --arg issuer "$issuer" '{issuer: $issuer, authorization_endpoint: ($issuer + "/auth"), token_endpoint: ($issuer + "/token"), jwks_uri: ($issuer + "/keys"), id_token_signing_alg_values_supported: ["RS256"]}' >"$work_dir/discovery.json"
cat >"$work_dir/default.conf" <<'EOF'
server {
  listen 443 ssl;
  ssl_certificate /tls/tls.crt;
  ssl_certificate_key /tls/tls.key;
  location = /.well-known/openid-configuration {
    default_type application/json;
    alias /fixture/discovery.json;
  }
}
EOF
kubectl -n "$namespace" create configmap test-oidc --from-file="$work_dir/default.conf" --from-file="$work_dir/discovery.json"
kubectl -n "$namespace" apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata: {name: postgres, labels: {app: postgres}}
spec:
  automountServiceAccountToken: false
  containers:
    - name: postgres
      image: postgres:17-alpine
      env:
        - {name: POSTGRES_USER, value: coyote}
        - {name: POSTGRES_DB, value: coyote}
        - {name: POSTGRES_PASSWORD, valueFrom: {secretKeyRef: {name: postgres, key: password}}}
      readinessProbe: {exec: {command: [pg_isready, -h, 127.0.0.1, -U, coyote, -d, coyote]}, periodSeconds: 2}
---
apiVersion: v1
kind: Service
metadata: {name: postgres}
spec: {selector: {app: postgres}, ports: [{port: 5432}]}
---
apiVersion: v1
kind: Pod
metadata: {name: oidc, labels: {app: oidc}}
spec:
  automountServiceAccountToken: false
  containers:
    - name: oidc
      image: nginx:alpine
      volumeMounts:
        - {name: config, mountPath: /etc/nginx/conf.d, readOnly: true}
        - {name: fixture, mountPath: /fixture, readOnly: true}
        - {name: tls, mountPath: /tls, readOnly: true}
      readinessProbe: {tcpSocket: {port: 443}, periodSeconds: 2}
  volumes:
    - {name: config, configMap: {name: test-oidc, items: [{key: default.conf, path: default.conf}]}}
    - {name: fixture, configMap: {name: test-oidc, items: [{key: discovery.json, path: discovery.json}]}}
    - {name: tls, secret: {secretName: test-oidc-tls}}
---
apiVersion: v1
kind: Service
metadata: {name: oidc}
spec: {selector: {app: oidc}, ports: [{port: 443}]}
EOF
kubectl -n "$namespace" wait --for=condition=Ready pod/postgres pod/oidc --timeout=180s
jq -n --arg server "$server_image" --arg frontend "$frontend_image" --arg migrate "$migrate_image" --arg issuer "$issuer" --arg target "$schema_target" \
  '{images: {server: $server, worker: $server, frontend: $frontend, migrate: $migrate}, auth: {oidc: {issuerURL: $issuer}}, release: {version: "1.0.0"}, compatibility: {schema_target: $target, upgrade_from: ">=1.0.0 <2.0.0"}}' >"$work_dir/images.json"
control_args=(portable "$repo_root/deploy/helm/coyote-ci" --namespace "$namespace" --values "$repo_root/deploy/helm/examples/generic-values.yaml" --values "$work_dir/images.json")

printf 'portable Helm artifact persistence\n' >"$work_dir/expected"
checksum="$(shasum -a 256 "$work_dir/expected" | cut -d ' ' -f 1)"
token_hash="$(shasum -a 256 "$work_dir/token" | cut -d ' ' -f 1)"
seed_human_artifact() {
  kubectl -n "$namespace" exec -i postgres -- psql -U coyote -d coyote -v ON_ERROR_STOP=1 >"$work_dir/seed.log" <<EOF
BEGIN;
INSERT INTO principals (id,kind,global_role,status,created_at,updated_at) VALUES ('00000000-0000-0000-0000-000000000010','human','user','active',now(),now());
INSERT INTO users (id,email,created_at,updated_at) VALUES ('00000000-0000-0000-0000-000000000010','smoke@example.invalid',now(),now());
INSERT INTO project_memberships (project_id,principal_id,role,created_at,updated_at) VALUES ('00000000-0000-0000-0000-000000000001','00000000-0000-0000-0000-000000000010','viewer',now(),now());
INSERT INTO api_tokens (id,user_id,name,token_hash,token_prefix,scopes,expires_at,created_at,updated_at) VALUES ('00000000-0000-0000-0000-000000000011','00000000-0000-0000-0000-000000000010','smoke','$token_hash','coyote_pat_','["artifact:read"]',now()+interval '1 hour',now(),now());
INSERT INTO builds (id,project_id,status,build_number,created_at) VALUES ('00000000-0000-0000-0000-000000000012','00000000-0000-0000-0000-000000000001','success',1,now());
INSERT INTO artifact_packages (id,project_id,scope_build_id,logical_path) VALUES ('00000000-0000-0000-0000-000000000013','00000000-0000-0000-0000-000000000001','00000000-0000-0000-0000-000000000012','smoke.txt');
INSERT INTO build_artifacts (id,build_id,package_id,logical_path,storage_key,storage_provider,size_bytes,checksum_sha256) VALUES ('00000000-0000-0000-0000-000000000014','00000000-0000-0000-0000-000000000012','00000000-0000-0000-0000-000000000013','smoke.txt','smoke/smoke.txt','filesystem',$(wc -c <"$work_dir/expected"),'$checksum');
COMMIT;
EOF
}

if [[ "$schema_target" == 67 || "$schema_target" == 68 ]]; then
  kubectl -n "$namespace" apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata: {name: schema-66-fixture}
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: seed
      image: $migrate_image
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh", "-ec"]
      args:
        - mkdir /tmp/schema66; cp /migrations/*.sql /tmp/schema66/;
          rm /tmp/schema66/00067_service_account_credentials.sql;
          rm -f /tmp/schema66/00068_durable_human_authentication.sql;
          exec /usr/local/bin/migrate -dir /tmp/schema66 -target 66 -connect-wait 30s up
      env:
        - name: DATABASE_URL
          valueFrom: {secretKeyRef: {name: coyote-database, key: url}}
        - {name: MIGRATION_GUARD_UPGRADE, value: "true"}
EOF
  wait_for_fixture schema-66-fixture 180s
  [[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT max(version_id) FROM goose_db_version WHERE is_applied')" == 66 ]]
  echo "Fresh schema 66 initialized without maintenance acknowledgment"
  seed_human_artifact
  kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT row_to_json(history) FROM goose_db_version history ORDER BY id' >"$work_dir/schema-66-history.jsonl"
  if helm upgrade --install "${control_args[@]}" --set-string migration.sourceVersion=1.0.0 \
    --set migration.onlineUpgradeApproved=true,migration.maintenanceAcknowledged=false --wait --timeout 15m \
    >"$work_dir/schema-67-refused.log" 2>&1; then
    echo "Expected migration 67 to reject online-only approval" >&2
    exit 1
  fi
  refused_revision="$(helm history portable -n "$namespace" -o json | jq -r 'last.revision')"
  kubectl -n "$namespace" logs "job/coyote-migrate-portable-$refused_revision" -c migrate | grep -q 'migration 67 requires an acknowledged maintenance window'
  kubectl -n "$namespace" get job "coyote-migrate-portable-$refused_revision" -o json | jq -e '
    any(.status.conditions[]; .type == "Failed" and .status == "True") and
    ([.spec.template.spec.containers[] | select(.name == "migrate") | .env[] | {key: .name, value: .value}] | from_entries |
    .MIGRATION_ONLINE_APPROVED == "true" and .MIGRATION_MAINTENANCE_ACKNOWLEDGED == "false")' >/dev/null
  [[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT max(version_id) FROM goose_db_version WHERE is_applied')" == 66 ]]
  kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT row_to_json(history) FROM goose_db_version history ORDER BY id' >"$work_dir/schema-67-refused-history.jsonl"
  cmp "$work_dir/schema-66-history.jsonl" "$work_dir/schema-67-refused-history.jsonl"
  [[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc "SELECT to_regclass('service_account_credentials') IS NULL")" == t ]]
  [[ "$(kubectl -n "$namespace" get deployment coyote-server --ignore-not-found -o name)" == "" ]]
  echo "Schema 67 hook refused online-only approval and left schema 66 untouched"
fi

initial_args=("${control_args[@]}")
initial_args+=(--set-string release.version= --set-string compatibility.upgrade_from=)
initial_args+=(--set migration.maintenanceAcknowledged=true --set server.replicas=0,frontend.replicas=0,mcp.replicas=0,worker.replicas=0)
kubectl -n "$namespace" apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata: {name: storage-bind-fixture}
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: bind
      image: busybox:1.37
      command: ["true"]
      volumeMounts: [{name: data, mountPath: /data}]
  volumes:
    - name: data
      persistentVolumeClaim: {claimName: coyote-data}
EOF
helm upgrade --install "${initial_args[@]}" --wait --timeout 15m
kubectl -n "$namespace" delete pod storage-bind-fixture --ignore-not-found
initial_revision="$(helm history portable -n "$namespace" -o json | jq -r 'last.revision')"
kubectl -n "$namespace" get job "coyote-migrate-portable-$initial_revision" -o json >"$work_dir/initial-migration.json"
kubectl -n "$namespace" get deployment coyote-server -o json >"$work_dir/initial-server.json"
kubectl -n "$namespace" get serviceaccount coyote-migrate -o json | jq -e '.metadata.annotations["helm.sh/hook"] == "pre-install,pre-upgrade"' >/dev/null
jq -e -s '.[0].status.completionTime <= .[1].metadata.creationTimestamp' "$work_dir/initial-migration.json" "$work_dir/initial-server.json" >/dev/null
ledger_count="$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT count(*) FROM goose_db_version')"
kubectl -n "$namespace" get deployments -o json | jq -e '.items | length == 2 and all(.[]; .spec.replicas == 0)' >/dev/null
[[ "$(kubectl -n portable-execution get deployment coyote-kubernetes-worker -o jsonpath='{.spec.replicas}')" == 0 ]]
kubectl -n "$namespace" get configmap coyote-control-plane -o json | jq -e '(.metadata.annotations["coyote-ci/release-version"] // "") == ""' >/dev/null
[[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT max(version_id) FROM goose_db_version WHERE is_applied')" == "$schema_target" ]]
if [[ "$schema_target" == 67 || "$schema_target" == 68 ]]; then
  jq -e 'any(.status.conditions[]; .type == "Complete" and .status == "True") and
    any(.spec.template.spec.containers[].env[]; .name == "MIGRATION_MAINTENANCE_ACKNOWLEDGED" and .value == "true")' \
    "$work_dir/initial-migration.json" >/dev/null
  echo "Schema 66 to 67 hook completed with maintenance acknowledged"
fi
kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT row_to_json(history) FROM goose_db_version history ORDER BY id' >"$work_dir/bootstrap-history-before.jsonl"
helm upgrade "${control_args[@]}" --set-string release.version= --set-string compatibility.upgrade_from= --wait --timeout 15m
bootstrap_revision="$(helm history portable -n "$namespace" -o json | jq -r 'last.revision')"
kubectl -n "$namespace" get job "coyote-migrate-portable-$bootstrap_revision" -o json >"$work_dir/bootstrap-migration.json"
jq -e 'any(.status.conditions[]; .type == "Complete" and .status == "True") and
  ([.spec.template.spec.containers[] | select(.name == "migrate") | .env[] | {key: .name, value: .value}] | from_entries |
  .MIGRATION_GUARD_UPGRADE == "true" and .MIGRATION_ONLINE_APPROVED == "false" and .MIGRATION_MAINTENANCE_ACKNOWLEDGED == "false")' "$work_dir/bootstrap-migration.json" >/dev/null
kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT row_to_json(history) FROM goose_db_version history ORDER BY id' >"$work_dir/bootstrap-history-after.jsonl"
cmp "$work_dir/bootstrap-history-before.jsonl" "$work_dir/bootstrap-history-after.jsonl"
kubectl -n "$namespace" get deployments -o json | jq -e '.items | length == 2 and all(.[]; .spec.replicas == 1 and .status.readyReplicas == 1)' >/dev/null
[[ "$(kubectl -n portable-execution get deployment coyote-kubernetes-worker -o jsonpath='{.spec.replicas}:{.status.readyReplicas}')" == 1:1 ]]
echo "Bootstrap zero-to-normal replicas passed: no release metadata or compatibility range, approvals false, unchanged Goose history"
kubectl -n "$namespace" annotate configmap coyote-control-plane coyote-ci/release-version-
helm upgrade "${control_args[@]}" --wait --timeout 15m
kubectl -n "$namespace" get serviceaccount coyote-migrate -o json | jq -e '.metadata.annotations["helm.sh/hook"] == "pre-install,pre-upgrade"' >/dev/null
[[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT count(*) FROM goose_db_version')" == "$ledger_count" ]]
kubectl -n "$namespace" apply -f - <<'EOF'
apiVersion: batch/v1
kind: Job
metadata:
  name: migration-busy-fixture
  labels: {app.kubernetes.io/name: coyote-migrate, app.kubernetes.io/instance: portable}
spec:
  suspend: true
  template:
    spec:
      restartPolicy: Never
      containers: [{name: fixture, image: busybox:1.37, command: ["true"]}]
EOF
if helm upgrade "${control_args[@]}" --dry-run=server >"$work_dir/busy-job.log" 2>&1; then
  echo "Expected active migration Job rejection" >&2
  exit 1
fi
grep -q 'earlier migration Job is not terminal' "$work_dir/busy-job.log"
kubectl -n "$namespace" delete job migration-busy-fixture
if helm upgrade "${control_args[@]}" --set-string compatibility.schema_target=99999 --wait --timeout 15m >"$work_dir/target-mismatch.log" 2>&1; then
  echo "Expected image/target mismatch rejection" >&2
  exit 1
fi
[[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT count(*) FROM goose_db_version')" == "$ledger_count" ]]
helm upgrade "${control_args[@]}" --wait --timeout 15m
kubectl -n "$namespace" rollout status deployment/coyote-server --timeout=180s
kubectl -n "$namespace" rollout status deployment/coyote-frontend --timeout=180s
kubectl -n portable-execution rollout status deployment/coyote-kubernetes-worker --timeout=180s
[[ "$(helm list --all-namespaces --output json | jq length)" == 1 ]]
[[ "$(kubectl -n portable-execution get deployment coyote-kubernetes-worker -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-namespace}')" == "$namespace" ]]
worker_uid="$(kubectl -n portable-execution get deployment coyote-kubernetes-worker -o jsonpath='{.metadata.uid}')"
[[ "$(kubectl auth can-i create jobs.batch -n portable-execution --as=system:serviceaccount:portable-execution:coyote-kubernetes-worker)" == yes ]]
[[ "$(kubectl auth can-i create jobs.batch -n "$namespace" --as=system:serviceaccount:portable-execution:coyote-kubernetes-worker)" == no ]]
[[ "$(kubectl auth can-i get secrets -n portable-execution --as=system:serviceaccount:portable-execution:coyote-kubernetes-worker)" == no ]]
[[ "$(kubectl auth can-i get pods -n portable-execution --as=system:serviceaccount:portable-execution:coyote-workspace-helper)" == yes ]]
[[ "$(kubectl auth can-i get pods -n "$namespace" --as=system:serviceaccount:portable-execution:coyote-workspace-helper)" == no ]]
[[ "$(kubectl auth can-i get pods -n portable-execution --as="system:serviceaccount:$namespace:coyote-server")" == yes ]]

if [[ "$schema_target" != 67 && "$schema_target" != 68 ]]; then
  seed_human_artifact
fi
kubectl -n "$namespace" exec -i deployment/coyote-server -c server -- sh -ec \
  'test "$(id -u)" = 10001; umask 077; mkdir -p "$ARTIFACT_STORAGE_ROOT/smoke"; cat >"$ARTIFACT_STORAGE_ROOT/smoke/smoke.txt"' <"$work_dir/expected"
claim_uid="$(kubectl -n "$namespace" get pvc coyote-data -o jsonpath='{.metadata.uid}')"
pod_uid="$(kubectl -n "$namespace" get pod -l app.kubernetes.io/name=coyote-server -o jsonpath='{.items[0].metadata.uid}')"
download_with_human_pat() {
  local phase="$1"
  if [[ "$phase" == after ]]; then
    next_target="$((schema_target + 1))"
    printf '%s\n' '-- +goose Up' 'CREATE TABLE helm_migration_evidence (id integer);' 'SELECT 1 / count(*) FROM helm_retry_gate;' >"$work_dir/pending.sql"
    sed "s|COPY --from=fixture pending.sql /migrations/|COPY --from=fixture pending.sql /migrations/$(printf '%05d' "$next_target")_helm_smoke.sql|" "$work_dir/Dockerfile.smoke" >"$work_dir/Dockerfile.upgrade"
    upgrade_image="$(load_image migrate-upgrade "$repo_root/backend" smoke-migrate --file "$work_dir/Dockerfile.upgrade" --build-context "fixture=$work_dir")"
    jq -n --arg image "$upgrade_image" --arg target "$next_target" '{images: {migrate: $image}, release: {version: "1.1.0"}, compatibility: {schema_target: $target}, migration: {onlineUpgradeApproved: true}}' >"$work_dir/upgrade.json"
    control_args+=(--values "$work_dir/upgrade.json")
    kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -c 'CREATE TABLE helm_retry_gate (id integer)'
    generation="$(kubectl -n "$namespace" get deployment coyote-server -o jsonpath='{.metadata.generation}')"
    if helm upgrade "${control_args[@]}" --set migration.onlineUpgradeApproved=false --wait --timeout 15m >"$work_dir/pending-guard.log" 2>&1; then
      echo "Expected unapproved pending migration rejection" >&2
      exit 1
    fi
    guard_revision="$(helm history portable -n "$namespace" -o json | jq -r 'last.revision')"
    kubectl -n "$namespace" logs "job/coyote-migrate-portable-$guard_revision" -c migrate | grep -q 'pending migrations on an existing database require'
    [[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT count(*) FROM goose_db_version')" == "$ledger_count" ]]
    if helm upgrade "${control_args[@]}" --set worker.replicas=2 --wait --timeout 15m; then
      echo "Expected transactional migration failure" >&2
      exit 1
    fi
    [[ "$(kubectl -n "$namespace" get deployment coyote-server -o jsonpath='{.metadata.generation}')" == "$generation" ]]
    [[ "$(kubectl -n portable-execution get deployment coyote-kubernetes-worker -o jsonpath='{.spec.replicas}')" == 1 ]]
    kubectl -n "$namespace" get jobs -l app.kubernetes.io/name=coyote-migrate -o json | jq -e 'any(.items[]; any(.status.conditions[]?; .type == "Failed" and .status == "True"))' >/dev/null
    [[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc "SELECT to_regclass('helm_migration_evidence') IS NULL")" == t ]]
    kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -c 'INSERT INTO helm_retry_gate VALUES (1)'
    helm upgrade "${control_args[@]}" --set worker.replicas=2 --wait --timeout 15m
    [[ "$(kubectl -n "$namespace" exec postgres -- psql -U coyote -d coyote -Atc 'SELECT max(version_id) FROM goose_db_version WHERE is_applied')" == "$next_target" ]]
    [[ "$(kubectl -n portable-execution get deployment coyote-kubernetes-worker -o jsonpath='{.metadata.uid}')" == "$worker_uid" ]]
    [[ "$(kubectl -n portable-execution get deployment coyote-kubernetes-worker -o jsonpath='{.spec.replicas}')" == 2 ]]
    kubectl -n "$namespace" rollout restart deployment/coyote-server
    kubectl -n "$namespace" rollout status deployment/coyote-server --timeout=180s
    [[ "$(kubectl -n "$namespace" get pod -l app.kubernetes.io/name=coyote-server -o jsonpath='{.items[0].metadata.uid}')" != "$pod_uid" ]]
    [[ "$(kubectl -n "$namespace" get pvc coyote-data -o jsonpath='{.metadata.uid}')" == "$claim_uid" ]]
  fi
  kubectl -n "$namespace" run "download-$phase" --image=curlimages/curl:8.12.1 --restart=Never --overrides \
    '{"spec":{"automountServiceAccountToken":false,"volumes":[{"name":"auth","secret":{"secretName":"coyote-runtime","items":[{"key":"header","path":"header"}]}}],"containers":[{"name":"download","image":"curlimages/curl:8.12.1","args":["--fail","--silent","--show-error","--header","@/auth/header","http://coyote-server:8080/api/builds/00000000-0000-0000-0000-000000000012/artifacts/00000000-0000-0000-0000-000000000014/download"],"volumeMounts":[{"name":"auth","mountPath":"/auth","readOnly":true}]}]}}'
  wait_for_fixture "download-$phase" 120s
  kubectl -n "$namespace" logs "download-$phase" >"$work_dir/download-$phase"
  [[ "$(shasum -a 256 "$work_dir/download-$phase" | cut -d ' ' -f 1)" == "$checksum" ]]
  echo "Human PAT artifact checksum verified ($phase synthetic upgrade)"
}
download_with_human_pat before

machine_token="coyote_sa_$(openssl rand -base64 32 | tr '/+' '_-' | tr -d '=\n')"
machine_hash="$(printf '%s' "$machine_token" | shasum -a 256 | cut -d ' ' -f 1)"
kubectl -n "$namespace" exec -i postgres -- psql -U coyote -d coyote -v ON_ERROR_STOP=1 >"$work_dir/seed-machine.log" <<EOF
BEGIN;
INSERT INTO principals (id,kind,global_role,status,created_at,updated_at) VALUES ('00000000-0000-0000-0000-000000000020','service_account','user','active',now(),now());
INSERT INTO service_accounts (id,slug,display_name,created_by_principal_id,created_at,updated_at) VALUES ('00000000-0000-0000-0000-000000000020','smoke-machine','Smoke Machine','00000000-0000-0000-0000-000000000010',now(),now());
INSERT INTO project_memberships (project_id,principal_id,role,created_at,updated_at) VALUES ('00000000-0000-0000-0000-000000000001','00000000-0000-0000-0000-000000000020','viewer',now(),now());
INSERT INTO service_account_credentials (id,service_account_id,name,display_prefix,scopes,issued_by_principal_id,created_at,expires_at,secret_hash) VALUES ('00000000-0000-0000-0000-000000000021','00000000-0000-0000-0000-000000000020','smoke','${machine_token:0:18}','{artifact:read}','00000000-0000-0000-0000-000000000010',now(),now()+interval '1 hour','$machine_hash');
COMMIT;
EOF
machine_download=/api/builds/00000000-0000-0000-0000-000000000012/artifacts/00000000-0000-0000-0000-000000000014/download
machine_probe() {
  local probe="$1" path="$2" status="$3"
  kubectl -n "$namespace" run "$probe" --image=curlimages/curl:8.12.1 --restart=Never --command -- sh -ec \
    'actual=$(curl --silent --show-error --output /tmp/response --write-out "%{http_code}" --header "Authorization: Bearer $1" "http://coyote-server:8080$2"); if test "$actual" != "$3"; then echo "expected HTTP $3, got $actual" >&2; exit 1; fi; if test "$3" = 200; then cat /tmp/response; fi' smoke "$machine_token" "$path" "$status"
  wait_for_fixture "$probe" 120s
}
kubectl -n "$namespace" exec deployment/coyote-server -c server -- sh -ec \
  'test "$COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED" = false; test "$COYOTE_SERVICE_ACCOUNT_CREDENTIAL_DEFAULT_LIFETIME" = 2160h; test "$COYOTE_SERVICE_ACCOUNT_CREDENTIAL_MAX_LIFETIME" = 2160h'
machine_probe machine-default-disabled "$machine_download" 401
helm upgrade "${control_args[@]}" --set auth.serviceAccountCredentials.enabled=true \
  --set-string auth.serviceAccountCredentials.defaultLifetime=30m,auth.serviceAccountCredentials.maxLifetime=2h --wait --timeout 3m
kubectl -n "$namespace" rollout status deployment/coyote-server --timeout=180s
enabled_pod_uid="$(kubectl -n "$namespace" get pod -l app.kubernetes.io/name=coyote-server -o jsonpath='{.items[0].metadata.uid}')"
[[ "$enabled_pod_uid" != "$pod_uid" ]]
pod_uid="$enabled_pod_uid"
kubectl -n "$namespace" exec deployment/coyote-server -c server -- sh -ec \
  'test "$COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED" = true; test "$COYOTE_SERVICE_ACCOUNT_CREDENTIAL_DEFAULT_LIFETIME" = 30m; test "$COYOTE_SERVICE_ACCOUNT_CREDENTIAL_MAX_LIFETIME" = 2h'
machine_probe machine-enabled "$machine_download" 200
kubectl -n "$namespace" logs machine-enabled >"$work_dir/machine-download"
[[ "$(shasum -a 256 "$work_dir/machine-download" | cut -d ' ' -f 1)" == "$checksum" ]]
machine_probe machine-denied-operation /api/info 401
echo "Machine credential default denial, Helm override rollout, artifact checksum and operation denial passed"
download_with_human_pat after

helm upgrade "${control_args[@]}" --set worker.enabled=false --wait --timeout 3m
[[ "$(kubectl -n portable-execution get deployment coyote-kubernetes-worker --ignore-not-found -o name)" == "" ]]
[[ "$(kubectl -n portable-execution get serviceaccount coyote-workspace-helper --ignore-not-found -o name)" == "" ]]
helm upgrade "${control_args[@]}" --wait --timeout 3m
kubectl -n portable-execution rollout status deployment/coyote-kubernetes-worker --timeout=180s
helm uninstall portable --namespace "$namespace"
[[ "$(kubectl -n "$namespace" get pvc coyote-data -o jsonpath='{.metadata.uid}')" == "$claim_uid" ]]
[[ "$(kubectl get namespace "$namespace" -o jsonpath='{.metadata.uid}')" == "$control_namespace_uid" ]]
[[ "$(kubectl get namespace portable-execution -o jsonpath='{.metadata.uid}')" == "$execution_namespace_uid" ]]
[[ "$(kubectl -n "$namespace" get secret coyote-database -o jsonpath='{.metadata.uid}')" == "$control_secret_uid" ]]
[[ "$(kubectl -n portable-execution get secret coyote-database -o jsonpath='{.metadata.uid}')" == "$worker_secret_uid" ]]
kubectl -n "$namespace" get secret coyote-runtime coyote-oidc >/dev/null
[[ "$(kubectl -n portable-execution get deployments,roles,rolebindings -o json | jq '.items | length')" == 0 ]]
[[ "$(kubectl -n portable-execution get serviceaccount coyote-kubernetes-worker coyote-workspace-helper --ignore-not-found -o name)" == "" ]]
[[ "$(helm list --all-namespaces --output json | jq length)" == 0 ]]
echo "Unified Helm smoke passed: automatic install, no-op, pending migration failure/retry, rollout ordering, worker toggle, scoped RBAC, authenticated persistence, uninstall, Secret/PVC/namespace retention"
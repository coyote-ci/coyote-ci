#!/usr/bin/env bash
set -euo pipefail
umask 077
root="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/coyote-maintenance-kind.XXXXXXXX")"
work="$(cd -P -- "$work" && pwd)"
cluster="coyote-maintenance-$$"
db="${cluster}-db"
registry="${cluster}-registry"
export KUBECONFIG="$work/kubeconfig" PGSERVICEFILE="$work/pg_service.conf"
export HELM_CONFIG_HOME="$work/helm-config" HELM_CACHE_HOME="$work/helm-cache" HELM_DATA_HOME="$work/helm-data"
cleanup() {
  local result=$?
  if ((result!=0)); then
    printf 'Kind smoke failed; private evidence: %s\n' "$work" >&2
    for failed_namespace in fixture-success fixture-failure; do
      kubectl --context "kind-$cluster" -n "$failed_namespace" get pods,jobs > "$work/$failed_namespace-workloads.txt" 2>&1 || true
      kubectl --context "kind-$cluster" -n "$failed_namespace" get events > "$work/$failed_namespace-events.txt" 2>&1 || true
    done
  fi
  kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  docker rm -f "$db" "$registry" >/dev/null 2>&1 || true
  if ((result==0)); then rm -rf -- "$work"; fi
}
trap cleanup EXIT
for tool in bash docker kind helm kubectl jq go psql openssl; do command -v "$tool" >/dev/null; done
mkdir -p "$work/fixture" "$work/source-migrations" "$work/chart/templates" "$work/releases" "$work/bin"
for migration in "$root"/backend/db/migrations/*.sql; do
  version="${migration##*/}"
  if ((10#${version%%_*} <= 72)); then cp "$migration" "$work/source-migrations/"; fi
done
cp -R "$root/backend/db/migrations" "$work/fixture/migrations"
(cd "$root/backend" && go build -o "$work/migrate" ./cmd/migrate &&
  CGO_ENABLED=0 GOOS=linux GOARCH="$(go env GOARCH)" go build -o "$work/fixture/migrate" ./cmd/migrate)

kind create cluster --name "$cluster" --image "${KIND_MAINTENANCE_NODE_IMAGE:-kindest/node:v1.34.0}" --wait 120s
context="kind-$cluster"
kube() { kubectl --context "$context" "$@"; }
docker run -d --name "$db" --network kind --publish 127.0.0.1::5432 -e POSTGRES_PASSWORD=fixture postgres:16-alpine >/dev/null
docker run -d --name "$registry" --network kind --publish 127.0.0.1::5000 registry:2 >/dev/null
pg_port="$(docker port "$db" 5432/tcp | cut -d: -f2)"
registry_port="$(docker port "$registry" 5000/tcp | cut -d: -f2)"
db_ip="$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$db")"
registry_host="127.0.0.1:$registry_port"
registry_config="/etc/containerd/certs.d/$registry_host"
docker exec "${cluster}-control-plane" mkdir -p "$registry_config"
printf '[host."http://%s:5000"]\n' "$registry" | docker exec -i "${cluster}-control-plane" cp /dev/stdin "$registry_config/hosts.toml"

printf '%s\n' 'FROM postgres:16-alpine' 'COPY migrate /usr/local/bin/migrate' 'COPY migrations /migrations' > "$work/fixture/Dockerfile"
fixture_image="$registry:5000/coyote-fixture:smoke"
docker build --provenance=false -t "$fixture_image" "$work/fixture" > "$work/build.log" 2>&1
kind load docker-image "$fixture_image" --name "$cluster"
docker exec "${cluster}-control-plane" ctr -n k8s.io images push --plain-http "$fixture_image" > "$work/push.log" 2>&1
image_digest="$(docker exec "${cluster}-control-plane" ctr -n k8s.io images ls | awk -v ref="$fixture_image" '$1==ref {print $3}')"
[[ "$image_digest" =~ ^sha256:[0-9a-f]{64}$ ]]
image="$registry_host/coyote-fixture@$image_digest"
docker exec "${cluster}-control-plane" ctr -n k8s.io images tag "$fixture_image" "$image"

cat > "$work/chart/Chart.yaml" <<'YAML'
apiVersion: v2
name: coyote-ci
version: 9.0.0
YAML
cat > "$work/chart/values.yaml" <<'YAML'
server: {replicas: 1}
frontend: {replicas: 1}
release: {version: '', manifestDigest: ''}
migration: {maintenanceAcknowledged: false}
fixture: {migrate: false}
YAML
cat > "$work/chart/templates/deployments.yaml" <<'YAML'
{{- range $role := list "server" "frontend" }}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: coyote-{{ $role }}
  namespace: {{ $.Release.Namespace }}
spec:
  {{- if not (index $.Values $role).replicasManagedExternally }}
  replicas: {{ (index $.Values $role).replicas }}
  {{- end }}
  selector: {matchLabels: {role: {{ $role }}}}
  template:
    metadata: {labels: {role: {{ $role }}}}
    spec:
      containers:
        - name: {{ $role }}
          image: {{ $.Values.fixture.image }}
          imagePullPolicy: IfNotPresent
          command: ["/bin/sleep", "3600"]
{{- end }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: coyote-control-plane
  namespace: {{ .Release.Namespace }}
  annotations:
    coyote-ci/release-version: {{ .Values.release.version | quote }}
    coyote-ci/manifest-digest: {{ .Values.release.manifestDigest | quote }}
data: {WORKER_KUBERNETES_NAMESPACE: ''}
YAML
cat > "$work/chart/templates/migration-job.yaml" <<'YAML'
{{- if .Values.fixture.migrate }}
apiVersion: batch/v1
kind: Job
metadata:
  name: coyote-migrate-{{ .Release.Name }}-{{ .Release.Revision }}
  namespace: {{ .Release.Namespace }}
  labels: {app.kubernetes.io/name: coyote-migrate, app.kubernetes.io/instance: {{ .Release.Name }}}
  annotations:
    helm.sh/hook: pre-upgrade
    coyote-ci/manifest-digest: {{ .Values.release.manifestDigest | quote }}
spec:
  backoffLimit: 0
  activeDeadlineSeconds: 100
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: migrate
          image: {{ .Values.fixture.image }}
          imagePullPolicy: IfNotPresent
          command: ["migrate", "-timeout=60s", "up"]
          env:
            - {name: DATABASE_URL_FILE, value: /db/url}
            - {name: MIGRATION_SCHEMA_TARGET, value: '76'}
            - {name: MIGRATION_GUARD_UPGRADE, value: 'true'}
            - {name: MIGRATION_MAINTENANCE_ACKNOWLEDGED, value: {{ .Values.migration.maintenanceAcknowledged | quote }}}
          volumeMounts: [{name: database-url, mountPath: /db, readOnly: true}]
      volumes: [{name: database-url, secret: {secretName: fixture-db}}]
{{- end }}
YAML
helm package "$work/chart" -d "$work" >/dev/null
helm push "$work/coyote-ci-9.0.0.tgz" "oci://$registry_host" --plain-http > "$work/chart-push.log" 2>&1
chart_digest="$(sed -nE 's/^Digest: (sha256:[a-f0-9]{64})$/\1/p' "$work/chart-push.log")"
jq -n --arg digest "$chart_digest" --arg repo "oci://$registry_host/coyote-ci" --arg image "$image" \
  '{schema_version:3,release:"9.0.0",helm:{name:"coyote-ci",repository:$repo,$digest},compatibility:{schema_target:"76"},
  components: (["server","frontend","mcp","worker","migrate"]|map({key:.,value:{$image}})|from_entries)}' > "$work/releases/9.0.0.json"
cat > "$work/bin/coyote" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == release && "$2" =~ ^(fetch|resolve)$ ]]
action="$2"; shift 2
while (($#)); do
  case "$1" in --version|--release) version="$2";; --release-source) source="$2";; --output) output="$2";; *) exit 20;; esac
  shift 2
done
manifest="$source/releases/$version.json"
if [[ "$action" == fetch ]]; then
  cp "$manifest" "$output"
else
  digest="$(openssl dgst -sha256 -r < "$manifest" | cut -d ' ' -f1)"
  jq -c --arg digest "sha256:$digest" '{release:{version:.release,manifestDigest:$digest},fixture:{image:.components.server.image}}' "$manifest" > "$output"
fi
SH
chmod +x "$work/bin/coyote"
export COYOTE_CLI="$work/bin/coyote"
export REAL_HELM
REAL_HELM="$(command -v helm)"
export REAL_KUBECTL
REAL_KUBECTL="$(command -v kubectl)"
cat > "$work/bin/helm" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1" == upgrade && " $* " == *' --wait '* ]]; then printf '%s\n' upgrade >> "$HELM_MUTATIONS"; fi
if [[ "$1" == upgrade && " $* " == *' --wait '* && " $* " == *'server.replicas=0'* ]]; then
  for ((index=1;index<=$#;index++)); do
    if [[ "${!index}" == --namespace ]]; then next=$((index+1)); namespace="${!next}"; fi
  done
  kubectl -n "$namespace" get pods -l 'role in (server,frontend)' -o json | jq -e '.items==[]' >/dev/null
  printf '%s\n' "$namespace" >> "$STOPPED_PROOF"
fi
if [[ " $* " == *' oci://127.0.0.1:'* ]]; then set -- "$@" --plain-http; fi
exec "$REAL_HELM" "$@"
SH
cat > "$work/bin/kubectl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
if [[ -f "$TRACK_RESTORE" && " $* " == *' scale deployment/'* ]]; then
  [[ " $* " == *' --resource-version='*' --current-replicas=1 '* ]]
  case " $* " in
    *' deployment/coyote-frontend '*' --replicas=0 '*) echo frontend >> "$SCALE_CALLS" ;;
    *' deployment/coyote-server '*' --replicas=2 '*)
      echo server >> "$SCALE_CALLS"
      if [[ -f "$FAIL_RESTORE" ]]; then exit 71; fi ;;
    *) exit 72 ;;
  esac
fi
exec "$REAL_KUBECTL" "$@"
SH
chmod +x "$work/bin/helm" "$work/bin/kubectl"
export PATH="$work/bin:$PATH" STOPPED_PROOF="$work/stopped-before-hook"
export HELM_MUTATIONS="$work/helm-mutations" TRACK_RESTORE="$work/track-restore" FAIL_RESTORE="$work/fail-restore" SCALE_CALLS="$work/scale-calls"

case_run() {
  local ns="$1" result="$2" url state
  local stage_args=()
  state="$work/$ns"; mkdir "$state"
  kube create namespace "$ns" >/dev/null
  docker exec "$db" createdb -U postgres "$ns"
  url="postgresql://postgres:fixture@127.0.0.1:$pg_port/$ns?sslmode=disable"
  DATABASE_URL="$url" "$work/migrate" -dir "$work/source-migrations" -target 72 -connect-wait 40s up > "$work/$ns-source.log"
  if [[ "$result" == success ]]; then
    psql -X -w -d "$url" -v ON_ERROR_STOP=1 -c "CREATE ROLE maintenance_probe LOGIN PASSWORD 'fixture-probe'" >/dev/null
  fi
  psql -X -w -d "$url" -v ON_ERROR_STOP=1 -c 'GRANT SELECT ON public.goose_db_version, public.builds, public.build_jobs, public.artifact_trigger_deliveries, public.external_image_builds TO maintenance_probe' >/dev/null
  printf '[%s]\nhost=127.0.0.1\nport=%s\nuser=maintenance_probe\npassword=fixture-probe\ndbname=%s\nsslmode=disable\n' "$ns" "$pg_port" "$ns" >> "$PGSERVICEFILE"
  printf 'postgresql://postgres:fixture@%s:5432/%s?sslmode=disable' "$db_ip" "$ns" > "$work/$ns-url"
  kube -n "$ns" create secret generic fixture-db --from-file="url=$work/$ns-url" >/dev/null
  helm install coyote "$work/coyote-ci-9.0.0.tgz" --kube-context "$context" --namespace "$ns" --set "fixture.image=$image" --wait --timeout 120s
  printf '%s\n' 'fixture: {migrate: true}' 'server: {replicas: 2}' 'frontend: {replicas: 0}' > "$work/$ns-values"
  if [[ "$result" == failure ]]; then
    psql -X -w -d "$url" -v ON_ERROR_STOP=1 -c 'CREATE TABLE local_auth_recovery (fixture integer);' >/dev/null
  else
    printf '%s\n' 'fixture: {migrate: true}' 'server: {replicas: 2, replicasManagedExternally: true}' 'frontend: {replicas: 0, replicasManagedExternally: true}' > "$work/$ns-values"
    printf '%s\n' 'fixture: {migrate: true}' 'server: {replicas: 1}' 'frontend: {replicas: 0}' > "$work/$ns-stage"
    stage_args=(--stage-values "$work/$ns-stage")
  fi
  maintain() { bash "$root/scripts/maintain-coyote.sh" "$@" --state "$state" --owner integration; }
  token() { maintain status | jq -er --arg key "$1" '.tokens[$key]'; }
  maintain preflight --kube-context "$context" --namespace "$ns" --helm-release coyote --version 9.0.0 \
    --release-source "$work" --values "$work/$ns-values" --pg-service "$ns" ${stage_args[@]+"${stage_args[@]}"}
  maintain drain --attest "$(token drain)" --quiet 2 --timeout 20
  maintain quiesce --attest "$(token holds)" --timeout 90
  local code=0
  maintain upgrade --approve "$(token upgrade)" --values "$work/$ns-values" --backup known-backup \
    --durable-backup durable-backup --restore-test restored-test || code=$?
  grep -Fxq "$ns" "$STOPPED_PROOF"
  if [[ "$result" == failure ]]; then
    [[ "$code" == 3 ]]
    maintain status | jq -e '.outcome=="unknown" and .intent.invoked==true' >/dev/null
    [[ "$(psql -X -w -d "service=$ns" -Atc 'SELECT max(version_id) FROM goose_db_version WHERE is_applied')" == 75 ]]
    kube -n "$ns" get deployments -o json | jq -e 'all(.items[]; .spec.replicas==0)' >/dev/null
    kube -n "$ns" get pods -l 'role in (server,frontend)' -o json | jq -e '.items==[]' >/dev/null
    code=0; maintain start --attest invalid --values "$work/$ns-values" || code=$?
    [[ "$code" == 3 ]]
    code=0; maintain reconcile || code=$?
    [[ "$code" == 3 ]]
  else
    [[ "$code" == 0 ]]
    maintain start --attest "$(token start)" --configuration stage --values "$work/$ns-stage"
    maintain status | jq -e '.phase=="started" and .configuration=="stage" and .verified.database.schema==76' >/dev/null
    maintain start --attest "$(token start)" --configuration final --values "$work/$ns-values"
    touch "$TRACK_RESTORE" "$FAIL_RESTORE"
    maintain resume --attest "$(token resume)" --acceptance smoke-accepted --values "$work/$ns-values" || code=$?
    [[ "$code" == 3 && "$(cat "$SCALE_CALLS")" == $'frontend\nserver' ]]
    maintain status | jq -e '.phase=="started" and .intent.policy=="approved" and .intent.invoked==true' >/dev/null
    kube -n "$ns" get deployments -o json | jq -e 'any(.items[]; .metadata.name=="coyote-server" and .spec.replicas==1) and
      any(.items[]; .metadata.name=="coyote-frontend" and .spec.replicas==0)' >/dev/null
    local helm_mutations
    helm_mutations="$(wc -l < "$HELM_MUTATIONS")"
    code=0; maintain reconcile || code=$?
    [[ "$code" == 3 && "$(cat "$SCALE_CALLS")" == $'frontend\nserver' ]]
    rm "$FAIL_RESTORE"
    maintain reconcile --restore-replicas --reference restoration-reviewed
    [[ "$(wc -l < "$HELM_MUTATIONS")" == "$helm_mutations" && "$(cat "$SCALE_CALLS")" == $'frontend\nserver\nserver' ]]
    rm "$TRACK_RESTORE"
    maintain status | jq -e '.phase=="resumed" and .verified.database.schema==76' >/dev/null
    helm get manifest coyote --kube-context "$context" --namespace "$ns" |
      awk '/^kind:/ {deployment = ($2=="Deployment")} deployment && /^  name:/ {server = ($2=="coyote-server"); seen = seen || server} deployment && server && /^  replicas:/ {managed = 1} END {exit !(seen && !managed)}'
    kube -n "$ns" get deployments -o json | jq -e 'any(.items[]; .metadata.name=="coyote-server" and .spec.replicas==2 and .status.readyReplicas==2) and
      any(.items[]; .metadata.name=="coyote-frontend" and .spec.replicas==0)' >/dev/null
  fi
}

case_run fixture-success success
case_run fixture-failure failure
check_database_restart() {
  local ns=fixture-success state="$work/fixture-success" original_start observed_start='' original_identity attempt new_port code=0
  original_identity="$(maintain status | jq -er .database)"
  original_start="$(psql -X -w -d "service=$ns" -Atc 'SELECT pg_postmaster_start_time()')"
  docker restart "$db" >/dev/null
  new_port="$(docker port "$db" 5432/tcp | cut -d: -f2)"
  printf '[%s]\nhost=127.0.0.1\nport=%s\nuser=maintenance_probe\npassword=fixture-probe\ndbname=%s\nsslmode=disable\n' \
    "$ns" "$new_port" "$ns" > "$PGSERVICEFILE"
  for ((attempt=0;attempt<20;attempt++)); do
    if observed_start="$(PGCONNECT_TIMEOUT=2 psql -X -w -d "service=$ns" -Atc 'SELECT pg_postmaster_start_time()' 2>/dev/null)"; then break; fi
    sleep 1
  done
  [[ -n "$observed_start" && "$observed_start" != "$original_start" ]]
  maintain reconcile 2> "$work/restart-reconcile.log" || code=$?
  [[ "$code" == 3 ]]
  grep -F 'PostgreSQL identity changed' "$work/restart-reconcile.log"
  maintain status | jq -e --arg original "$original_identity" '.phase=="resumed" and .database==$original' >/dev/null
}
check_database_restart
echo 'Kind maintenance smoke passed: real 72 to 76 upgrade, partial replica restoration, PostgreSQL restart, and partial 72 to 75 failure'
#!/usr/bin/env bash
set -Eeuo pipefail
umask 077
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
trap 'rm -rf -- "$fixture"' EXIT
REAL_HELM="$(command -v helm)"
export FIXTURE="$fixture" REAL_HELM CHART="$root/deploy/helm/coyote-ci"
export PATH="$fixture/bin:$PATH" COYOTE_CLI="$fixture/bin/coyote" TMPDIR="$fixture"
mkdir "$fixture/bin"
pin="$(printf '%064d' 1)"
export SERVER_IMAGE="registry.invalid/server@sha256:$pin" MIGRATE_IMAGE="registry.invalid/migrate@sha256:$pin"
jq -n --arg server "$SERVER_IMAGE" --arg migrate "$MIGRATE_IMAGE" --arg pin "$pin" '
  {schema_version:3,release:"1.2.3",helm:{name:"coyote-ci",repository:"oci://registry.invalid/charts/coyote-ci",digest:("sha256:"+$pin)},
   components:{server:{image:$server},migrate:{image:$migrate}},compatibility:{schema_target:"76"}}
' > "$fixture/manifest.json"
cp "$fixture/manifest.json" "$fixture/good-manifest.json"
sed '/^images:$/,/^secrets:$/ { /^secrets:$/!d; }' "$root/deploy/helm/examples/generic-values.yaml" > "$fixture/site.yaml"
sed '/^images:$/,/^serviceAccounts:$/ { /^serviceAccounts:$/!d; }' \
  "$root/deploy/helm/examples/gke-staging-control-plane-values.yaml" > "$fixture/gke.yaml"
export SITE_FILE="$fixture/site.yaml"

cat > "$fixture/bin/coyote" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == release ]]
case "$2" in
  fetch)
    [[ "$3 $4 $5 $6 $7" == '--version 1.2.3 --release-source fixture-store --output' ]]
    cp "$FIXTURE/manifest.json" "$8"
    printf 'fetch\n' >> "$FIXTURE/calls" ;;
  resolve)
    [[ "$3 $4 $5 $7" == '--release 1.2.3 --release-source --output' && "$6" == "$FIXTURE/coyote-operator."*/release-store ]]
    cmp "$FIXTURE/manifest.json" "$6/releases/1.2.3.json"
    digest="$(openssl dgst -sha256 -r < "$6/releases/1.2.3.json")"
    jq -n --arg server "$SERVER_IMAGE" --arg migrate "$MIGRATE_IMAGE" --arg digest "sha256:${digest%% *}" '
      {release:{version:"1.2.3",manifestDigest:$digest},images:{server:$server,migrate:$migrate,frontend:$server,worker:$server,mcp:$server},compatibility:{schema_target:"76"}}
    ' > "$8"
    cp "$8" "$FIXTURE/overlay.json"
    printf 'resolve\n' >> "$FIXTURE/calls" ;;
  *) exit 99 ;;
esac
EOF

cat > "$fixture/bin/helm" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2 $3" == "template coyote-operator oci://registry.invalid/charts/coyote-ci@sha256:$(printf '%064d' 1)" ]]
[[ " $* " == *' --api-versions operator-render.coyote-ci.com/v1 --show-only templates/operator-pod.yaml '* ]]
[[ " $* " == *" --values $FIXTURE/coyote-operator."*/site.yaml" --values $FIXTURE/coyote-operator."*/resolved.yaml* ]]
shift 3
case "$MODE" in
  missing-renderer) exit 98 ;;
  wrong-renderer)
    "$REAL_HELM" template coyote-operator "$CHART" "$@" | sed 's@"coyote-ci/operator-renderer":"v1"@"coyote-ci/operator-renderer":"other"@' ;;
  *) exec "$REAL_HELM" template coyote-operator "$CHART" "$@" ;;
esac
EOF

cat > "$fixture/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2 $3 $4 $5" == "--context selected-context --namespace $TEST_NAMESPACE --request-timeout=8s" ]]
shift 5
case "$1 $2 $3" in
  'get --raw /version') echo '{"gitVersion":"v1.33.1"}' ;;
  'get configmap coyote-control-plane')
    jq --arg mode "$MODE" '{metadata:{annotations:{"coyote-ci/release-version":.release.version,
      "coyote-ci/manifest-digest":(if $mode == "marker-mismatch" then "mismatch" else .release.manifestDigest end)}}}' "$FIXTURE/overlay.json" ;;
  'get jobs -l')
    printf 'jobs\n' >> "$FIXTURE/calls"
    "$REAL_HELM" template test "$CHART" --namespace "$TEST_NAMESPACE" --kube-version v1.33.1 \
      --values "$SITE_FILE" --values "$FIXTURE/overlay.json" \
      --show-only templates/migration-job.yaml > "$FIXTURE/migration.yaml"
    jq -n --arg image "$MIGRATE_IMAGE" --arg mode "$MODE" --slurpfile overlay "$FIXTURE/overlay.json" '
      {items:[{metadata:{annotations:{"coyote-ci/manifest-digest":$overlay[0].release.manifestDigest}},
       status:{conditions:[{type:(if $mode == "migration-active" then "Running" else "Complete" end),status:"True"}]},
       spec:{template:{spec:{serviceAccountName:"coyote-migrate",containers:[{name:"migrate",image:$image,env:[{name:"MIGRATION_SCHEMA_TARGET",value:"76"}]}],
        volumes:[{name:"database-url",projected:{defaultMode:292,sources:[{secret:{name:"coyote-database",items:[{key:"url",path:"database-url"}]}}]}}]}}}}]}
    ' ;;
  'create --raw '*)
    printf 'create\n' >> "$FIXTURE/calls"
    cp "$5" "$FIXTURE/submitted.json"
    if [[ "$MODE" == create-lost ]]; then exit 1; fi
    if [[ "$MODE" == diagnostics-write-* ]]; then mkdir "${5%/*}/diagnostics.txt"; fi
    jq '.metadata.uid = "uid-test"' "$5" > "$FIXTURE/pod.json"
    [[ "$MODE" != create-ambiguous ]] || exit 1
    cat "$FIXTURE/pod.json" ;;
  'get --raw '*)
    [[ -s "$FIXTURE/pod.json" ]] || exit 1
    if [[ "$MODE" == interrupted ]]; then kill -TERM "$PPID"; fi
    jq --arg mode "$MODE" '
      if $mode == "failed" or $mode == "diagnostics-write-failed" or $mode == "diagnostics-retain-failed" or $mode == "delete-request-failed" then .status = {phase:"Failed",containerStatuses:[{name:"operator",state:{terminated:{exitCode:1,reason:"Error"}}}]}
      elif $mode == "sidecar-deadline" then .status = {phase:"Failed",reason:"DeadlineExceeded",containerStatuses:[{name:"operator",state:{terminated:{exitCode:0,reason:"Completed"}}}]}
      elif $mode == "status-lost" then .status = {phase:"Failed",reason:"DeadlineExceeded"}
      elif $mode == "never-started" then .status = {phase:"Failed",containerStatuses:[{name:"operator",state:{terminated:{exitCode:128,reason:"StartError"}}}]}
      elif $mode == "timeout" or $mode == "interrupted" then .status = {phase:"Pending"}
      elif $mode == "replaced" then .metadata.uid = "uid-other"
      else .status = {phase:"Succeeded",containerStatuses:[{name:"operator",state:{terminated:{exitCode:0,reason:"Completed"}}}]} end
    ' "$FIXTURE/pod.json" ;;
  'delete --raw '*)
    [[ "$5" == - ]]
    jq -e '.kind == "DeleteOptions" and .preconditions.uid == "uid-test"' >/dev/null
    printf 'delete\n' >> "$FIXTURE/calls"
    [[ "$MODE" != replaced && "$MODE" != cleanup-unconfirmed ]] || exit 1
    if [[ "$MODE" == diagnostics-retain-failed ]]; then mkdir "$FIXTURE/$MODE"; fi
    rm "$FIXTURE/pod.json" ;;
  'get pod '*) [[ ! -e "$FIXTURE/pod.json" ]] ;;
  'logs '*)
    printf '%s\n' '2026/01/01 00:00:00 invalid local authentication recovery descriptor' 'postgres://private-value' ;;
  *) exit 99 ;;
esac
EOF
chmod +x "$fixture/bin/"*
cat > "$fixture/bash-env" <<'EOF'
sleep() { SECONDS=1000; }
mv() {
  [[ "$MODE" != observation-move-failed ]] || return 2
  command mv "$@"
}
jq() {
  if [[ "$MODE" == delete-request-* && "$1" == -cen ]]; then return 1; fi
  command jq "$@"
}
EOF

export TEST_NAMESPACE=portable-control MODE=success
args=(--version 1.2.3 --release-source fixture-store --values "$SITE_FILE" --kube-context selected-context --namespace "$TEST_NAMESPACE" --operation initialize)
invoke() {
  local expected="$1" code=0
  shift
  rm -f "$fixture/pod.json" "$fixture/calls"
  BASH_ENV="$fixture/bash-env" bash "$root/scripts/operate-coyote.sh" "$@" > "$fixture/output" 2>&1 || code=$?
  if [[ "$code" != "$expected" ]]; then cat "$fixture/output" >&2; printf 'Expected %s, got %s (%s)\n' "$expected" "$code" "$MODE" >&2; exit 1; fi
  [[ -z "$(find "$fixture" -maxdepth 1 -name 'coyote-operator.*' -print)" ]]
}
calls() { [[ "$(grep -cx "$1" "$fixture/calls" 2>/dev/null || true)" == "$2" ]]; }

invoke 2 --operation hash
invoke 2 "${args[@]}" --operation hash
invoke 2 "${args[@]:0:6}" --namespace "$TEST_NAMESPACE" --operation initialize
invoke 2 "${args[@]:0:10}" --operation apply-generation --upgrade
invoke 0 "${args[@]}" --upgrade
calls fetch 1; calls resolve 1; calls create 1; calls delete 1
jq -e '
  .spec as $pod | $pod.restartPolicy == "Never" and $pod.automountServiceAccountToken == false and $pod.activeDeadlineSeconds == 300
  and ($pod | has("hostNetwork") or has("initContainers") | not) and ($pod.volumes | map(.name) == ["database-url", "recovery"])
  and ($pod.containers[0] | .command == ["/app/server"] and .args == ["auth-recovery","initialize","--upgrade"]
    and (has("envFrom") or has("ports") | not) and all(.volumeMounts[]; .readOnly)
    and (.securityContext | .runAsUser > 0 and .readOnlyRootFilesystem and (.allowPrivilegeEscalation | not)
      and .capabilities.drop == ["ALL"] and .seccompProfile.type == "RuntimeDefault"))
' "$fixture/submitted.json" >/dev/null

for mode in marker-mismatch migration-active missing-renderer wrong-renderer; do
  MODE="$mode" invoke 2 "${args[@]}"
  calls create 0
done
for contract in '.compatibility.schema_target = "77"' '.helm.digest = "tag"' '.components.server.image = "server:tag"'; do
  jq "$contract" "$fixture/good-manifest.json" > "$fixture/manifest.json"
  invoke 2 "${args[@]}"
  calls create 0
done
cp "$fixture/good-manifest.json" "$fixture/manifest.json"

for pair in failed:1 never-started:2 create-ambiguous:0 create-lost:3 timeout:3 interrupted:3 replaced:3 cleanup-unconfirmed:4 sidecar-deadline:0 status-lost:3; do
  mode="${pair%:*}"
  MODE="$mode" invoke "${pair#*:}" "${args[@]}" --diagnostics-dir "$fixture/$mode"
  calls create 1
  if [[ "$mode" == create-lost ]]; then calls delete 0; else calls delete 1; fi
done
grep -q 'invalid local authentication recovery descriptor' "$fixture/failed/operator.txt"
if grep -q 'private-value' "$fixture/failed/operator.txt"; then exit 1; fi
[[ -z "$(find "$fixture/failed" \( \( -type d ! -perm 700 \) -o \( -type f ! -perm 600 \) \) -print)" ]]
grep -q 'Result code: 4' "$fixture/cleanup-unconfirmed/operator.txt"
[[ ! -e "$fixture/create-ambiguous" ]]

for pair in observation-move-failed:3 diagnostics-write-success:0 diagnostics-write-failed:1 diagnostics-retain-failed:1 delete-request-success:4 delete-request-failed:1; do
  mode="${pair%:*}"
  MODE="$mode" invoke "${pair#*:}" "${args[@]}" --diagnostics-dir "$fixture/$mode"
  calls create 1
  if [[ "$mode" == delete-request-* ]]; then
    calls delete 0
    name="$(jq -er '.metadata.name' "$fixture/submitted.json")"
    grep -Fq "Cleanup unconfirmed: context=selected-context namespace=$TEST_NAMESPACE name=$name uid=uid-test" "$fixture/output"
  else
    calls delete 1
  fi
  case "$mode" in
    diagnostics-*-failed)
      grep -q 'Could not retain diagnostics safely' "$fixture/output"
      [[ ! -e "$fixture/$mode/operator.txt" ]] ;;
    diagnostics-write-success) [[ ! -e "$fixture/$mode" ]] ;;
    *) grep -qx "Result code: ${pair#*:}" "$fixture/$mode/operator.txt" ;;
  esac
done

render() {
  local site="$1" target="$2"
  "$REAL_HELM" template test "$CHART" --namespace "$target" --kube-version v1.33.1 \
    --values "$site" --values "$fixture/overlay.json" --api-versions operator-render.coyote-ci.com/v1 \
    --show-only templates/operator-pod.yaml --set-string "operatorInvocation.name=coyote-operator-$(printf '%024d' 1),operatorInvocation.operation=apply-generation" \
    --set-file "operatorInvocation.siteValues=$site"
}
render "$fixture/gke.yaml" coyote-ci | sed '/^---$/d; /^# Source: /d' | jq -e '
  .spec | (has("automountServiceAccountToken") | not) and .serviceAccountName == "coyote-migrate"
  and (.volumes | map(.name) == ["database-url", "recovery"])
  and .volumes[0].csi.volumeAttributes.secretProviderClass == "coyote-migrate-secrets"
  and (.initContainers[0] | .restartPolicy == "Always" and (has("volumeMounts") | not) and .securityContext.readOnlyRootFilesystem
    and (.args | index("--address=127.0.0.1") != null and index("--http-address=127.0.0.1") != null)
    and .startupProbe.exec.command[0] == "/cloud-sql-proxy" and (.image | test("@sha256:[a-f0-9]{64}$")))
' >/dev/null
"$REAL_HELM" template test "$CHART" --namespace "$TEST_NAMESPACE" --values "$SITE_FILE" --values "$fixture/overlay.json" > "$fixture/ordinary.yaml"
if grep -q 'operator-pod.yaml\|coyote-ci/operator-renderer' "$fixture/ordinary.yaml"; then exit 1; fi
for image in server cloudSqlProxy; do
  cp "$SITE_FILE" "$fixture/override.yaml"
  printf '\nimages:\n  %s: "%s"\n' "$image" "$SERVER_IMAGE" >> "$fixture/override.yaml"
  if render "$fixture/override.yaml" "$TEST_NAMESPACE" >/dev/null 2>&1; then exit 1; fi
done
printf 'Operator release, Helm, security, outcome and cleanup regressions passed\n'
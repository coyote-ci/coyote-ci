#!/usr/bin/env bash
set -euo pipefail
umask 077
root="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d "${TMPDIR:-/tmp}/coyote-maintain-test.XXXXXXXX")"
fixture="$(cd -P -- "$fixture" && pwd)"
trap 'rm -rf -- "$fixture"' EXIT
export FIXTURE="$fixture" COYOTE_CLI=coyote
mkdir "$fixture/bin" "$fixture/state"
export PATH="$fixture/bin:$PATH"
digest="sha256:$(printf '%064d' 1)"
export FIXTURE_IMAGE="registry.local/coyote@$digest"
jq -n --arg digest "$digest" --arg image "$FIXTURE_IMAGE" '{schema_version:3,release:"9.0.0",
  helm:{name:"coyote-ci",repository:"oci://registry.local/coyote-ci",$digest},compatibility:{schema_target:"76"},
  components: (["server","frontend","mcp","worker","migrate"]|map({key:.,value:{$image}})|from_entries)}' > "$fixture/manifest"
printf '{}\n' > "$fixture/values"
printf '1\n' > "$fixture/revision"
printf '72\n' > "$fixture/schema"
printf '1\n' > "$fixture/replicas"
cat > "$fixture/bin/shim" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
tool="${0##*/}"
printf '%s %s\n' "$tool" "$*" >> "$FIXTURE/calls"
revision="$(cat "$FIXTURE/revision")"
replicas="$(cat "$FIXTURE/replicas")"
schema="$(cat "$FIXTURE/schema")"
hash="sha256:$(openssl dgst -sha256 -r < "$FIXTURE/manifest" | cut -d ' ' -f1)"
case "$tool" in
  coyote)
    [[ "$1" == release && "$2" =~ ^(fetch|resolve)$ ]]
    action="$2"
    while [[ "$1" != --output ]]; do shift; done
    if [[ "$action" == fetch ]]; then cp "$FIXTURE/manifest" "$2"; else printf '{}\n' > "$2"; fi ;;
  helm)
    case "$1" in
      status) jq -n --argjson version "$revision" '{name:"coyote",namespace:"control",$version,info:{status:"deployed"}}' ;;
      template)
        site_values=''
        while [[ "$1" != --output-dir ]]; do
          if [[ "$1" == --values && -z "$site_values" ]]; then site_values="$2"; fi
          shift
        done
        templates="$2/coyote-ci/templates"
        mkdir -p "$templates"
        jq -n --arg image "$FIXTURE_IMAGE" '
          {kind:"List",items:(["server","frontend"]|map(. as $role|{kind:"Deployment",metadata:{name:("coyote-"+$role),namespace:"control"},spec:{replicas:2,template:{spec:{containers:[{name:$role,$image}]}}}}))}' > "$templates/deployments.yaml"
        jq '{kind:"Job",metadata:{namespace:"control"},spec:{template:{spec:{serviceAccountName:"migrate",volumes:[
          {name:"database-url"} + (if .secrets then {csi:{volumeAttributes:{secretProviderClass:"coyote-migrate-secrets"}}} else {secret:{secretName:"db"}} end)
        ]}}}}' "$site_values" > "$templates/migration-job.yaml"
        if jq -e '.secrets and (.secrets.omitClass != true)' "$site_values" >/dev/null; then
          jq '{kind:"SecretProviderClass",metadata:{name:"coyote-migrate-secrets",namespace:"control"},
            spec:{provider:"gke",parameters:{secrets:"- resourceName: projects/\(.secrets.project)/secrets/\(.secrets.databaseUrl)/versions/latest\n  path: database-url\n"}}}' "$site_values" > "$templates/secrets.yaml"
        fi ;;
      upgrade)
        if [[ " $* " == *' --dry-run=server '* ]]; then
          if [[ -f "$FIXTURE/race" ]]; then touch "$FIXTURE/hpa"; fi
          if [[ -f "$FIXTURE/db-race" ]]; then printf '%s\n' replacement > "$FIXTURE/db-identity"; fi
          printf 'DESCRIPTION: Dry run complete\n'
        else
          [[ "$replicas" == 0 || " $* " != *'maintenanceAcknowledged=true'* ]]
          if [[ -f "$FIXTURE/partial" ]]; then printf '74\n' > "$FIXTURE/schema"; exit 1; fi
          printf '%s\n' "$((revision+1))" > "$FIXTURE/revision"
          printf '76\n' > "$FIXTURE/schema"
          if [[ " $* " != *'server.replicas=0'* ]]; then printf '2\n' > "$FIXTURE/replicas"; fi
          if [[ -f "$FIXTURE/interrupted" ]]; then exit 143; fi
        fi ;;
      *) exit 88 ;;
    esac ;;
  kubectl)
    case " $* " in
      *' get namespace '*)
        name="${@: -3:1}"
        jq -n --arg name "$name" --arg uid "$name-$(cat "$FIXTURE/identity" 2>/dev/null || echo original)" \
          '{metadata:{$name,$uid},status:{phase:"Active"}}' ;;
      *' get configmap '*) jq -n --arg hash "$hash" '{data:{WORKER_KUBERNETES_NAMESPACE:"exec"},metadata:{annotations:{"meta.helm.sh/release-name":"coyote","coyote-ci/release-version":"9.0.0","coyote-ci/manifest-digest":$hash}}}' ;;
      *' create --dry-run=client '*)
        manifests=()
        while (($#)); do
          if [[ "$1" == -f ]]; then manifests+=("$2"); shift; fi
          shift
        done
        jq -s '{kind:"List",items:[.[] | if .kind=="List" then .items[] else . end]}' "${manifests[@]}" ;;
      *' get deployments,replicasets,pods,jobs,hpa '*)
        if [[ " $* " == *' -n exec '* ]]; then
          if [[ -f "$FIXTURE/active" ]]; then printf '%s\n' '{"items":[{"kind":"Pod","metadata":{"namespace":"exec","name":"orphan"}}]}'; else echo '{"items":[]}'; fi
          exit 0
        fi
        jq -n --argjson revision "$revision" --argjson replicas "$replicas" --arg hash "$hash" --arg image "$FIXTURE_IMAGE" \
          --argjson hpa "$(if [[ -f "$FIXTURE/hpa" ]]; then echo true; else echo false; fi)" '
          def md: {namespace:"control"};
          {items: ((["server","frontend"]|map(. as $role|{kind:"Deployment",metadata:(md+{name:("coyote-"+$role),uid:$role,generation:(if $replicas==0 then 2 else 1 end),annotations:{"meta.helm.sh/release-name":"coyote","meta.helm.sh/release-namespace":"control"}}),
            spec:{replicas:$replicas,template:{spec:{containers:[{name:$role,$image}]}}},status:{observedGeneration:2,readyReplicas:$replicas,availableReplicas:$replicas,updatedReplicas:$replicas}})) +
            (["server","frontend"]|map(. as $role | if $replicas==0 then [] else
              [{kind:"ReplicaSet",metadata:(md+{uid:($role+"-rs"),ownerReferences:[{kind:"Deployment",uid:$role,controller:true}]})}] +
              [range($replicas)|{kind:"Pod",metadata:(md+{ownerReferences:[{kind:"ReplicaSet",uid:($role+"-rs"),controller:true}]}),spec:{containers:[{name:$role,$image}]},status:{conditions:[{type:"Ready",status:"True"}]}}] end)|add) +
            (if $revision>1 then [{kind:"Job",metadata:(md+{uid:"migration",name:("coyote-migrate-coyote-"+($revision|tostring)),labels:{"app.kubernetes.io/name":"coyote-migrate","app.kubernetes.io/instance":"coyote"},annotations:{"coyote-ci/manifest-digest":$hash}}),
            status:{conditions:[{type:"Complete",status:"True"}]},spec:{template:{spec:{containers:[{name:"migrate",$image,env:[{name:"MIGRATION_SCHEMA_TARGET",value:"76"}]}]}}}}] else [] end) +
            (if $hpa then [{kind:"HorizontalPodAutoscaler",metadata:md}] else [] end))}' ;;
      *' get deployment '*) name="${@: -3:1}"; jq -n --arg uid "${name#coyote-}" '{metadata:{$uid,resourceVersion:"123"}}' ;;
      *' scale '*) printf '0\n' > "$FIXTURE/replicas" ;;
      *) exit 89 ;;
    esac ;;
  psql)
    query="$(cat)"
    [[ "$query" == *'REPEATABLE READ READ ONLY'* && "$query" == *'statement_timeout'* && "$query" == *'artifact_trigger_deliveries'* ]]
    jq -n --argjson schema "$schema" --argjson builds "$(cat "$FIXTURE/builds" 2>/dev/null || echo 0)" \
      --argjson downstream "$(cat "$FIXTURE/downstream" 2>/dev/null || echo 0)" \
      --argjson clients "$(if [[ -f "$FIXTURE/sleep-failure" ]]; then echo 1; else echo 0; fi)" \
      --arg database "$(cat "$FIXTURE/db-identity" 2>/dev/null || echo fixture-db)" \
      '{$database,$schema,history:[range(1;$schema+1)],$builds,executions:0,$downstream,providerExecutions:0,$clients,prepared:0}' ;;
  mv)
    if [[ -f "$FIXTURE/failed-completion" && "${@: -1}" == "$FIXTURE/state/checkpoint.json" ]] &&
      jq -e --arg kind "$(cat "$FIXTURE/failed-completion")" '.data | .lastOperation.kind==$kind and .intent==null and
        .phase==(if $kind=="scale" then "quiesced" else "started" end)' "${@: -2:1}" >/dev/null; then
      exit 74
    fi
    exec /bin/mv "$@" ;;
  sleep) if [[ -f "$FIXTURE/sleep-failure" ]]; then exit 71; fi; exec /bin/sleep "$@" ;;
  date) printf '%s\n' "$(( $(/bin/date +%s) + $(cat "$FIXTURE/time-offset" 2>/dev/null || echo 0) ))" ;;
  *) exit 90 ;;
esac
SH
chmod +x "$fixture/bin/shim"
for tool in helm kubectl psql coyote gcloud date mv sleep; do ln -s shim "$fixture/bin/$tool"; done

state_dir="$fixture/state"
invoke() { bash "$root/scripts/maintain-coyote.sh" "$@" --state "$state_dir"; }
run() { invoke "$@" --owner operator; }
assert_exit() {
  local expected="$1" code=0; shift
  run "$@" > "$fixture/result" || code=$?
  [[ "$code" == "$expected" ]] || { cat "$fixture/result"; echo "expected $expected, got $code: $*" >&2; exit 1; }
  jq -e --argjson expected "$expected" '.outcome==(["success","failed","blocked","unknown"][$expected])' "$fixture/result" >/dev/null
}
token() { invoke status | jq -er --arg key "$1" '.tokens[$key]'; }
preflight() {
  run preflight --kube-context kind-test --namespace control --execution-namespace exec --helm-release coyote \
    --version 9.0.0 --release-source "$fixture" --values "$fixture/values" --pg-service fixture --require-admin "$@"
}
upgrade() {
  assert_exit "$1" upgrade --values "$fixture/values" --approve "$(token upgrade)" --backup backup-1 --durable-backup artifacts-1 --restore-test restored-1
}

printf '%s\n' '{"secrets":{"project":"original","databaseUrl":"primary"}}' > "$fixture/values"
for change in same project databaseUrl omitClass; do
  state_dir="$fixture/csi-$change"
  mkdir "$state_dir"
  jq --arg change "$change" 'if $change=="same" then . elif $change=="omitClass" then .secrets.omitClass=true else .secrets[$change]="different" end' \
    "$fixture/values" > "$fixture/stage-values"
  code=0
  preflight --stage-values "$fixture/stage-values" > "$fixture/result" 2> "$fixture/preflight-stderr" || code=$?
  case "$change" in
    same) [[ "$code" == 0 ]] && jq -e '.data.plans | (.stage.wiring|type=="string" and length>0) and .stage.wiring==.final.wiring' "$state_dir/checkpoint.json" >/dev/null ;;
    omitClass) [[ "$code" == 2 && ! -e "$state_dir/checkpoint.json" ]] && grep -q 'could not render approved chart workload plan' "$fixture/preflight-stderr" ;;
    *) [[ "$code" == 2 && ! -e "$state_dir/checkpoint.json" ]] && grep -q 'stage and final must use identical migration database wiring' "$fixture/preflight-stderr" ;;
  esac || { cat "$fixture/result" "$fixture/preflight-stderr"; echo "unexpected CSI preflight result for $change" >&2; exit 1; }
done
state_dir="$fixture/state"
printf '{}\n' > "$fixture/values"

printf '71\n' > "$fixture/schema"
if preflight; then echo 'unsupported schema was accepted' >&2; exit 1; fi
printf '72\n' > "$fixture/schema"
preflight
printf 'changed\n' > "$fixture/identity"
assert_exit 3 drain --attest "$(token drain)"
rm "$fixture/identity"
printf '1\n' > "$fixture/builds"
assert_exit 2 drain --attest "$(token drain)" --timeout 2 --quiet 1
printf '0\n' > "$fixture/builds"
printf '1\n' > "$fixture/downstream"
assert_exit 2 drain --attest "$(token drain)" --timeout 2 --quiet 1
printf '0\n' > "$fixture/downstream"
touch "$fixture/active"
assert_exit 2 drain --attest "$(token drain)" --timeout 2 --quiet 1
rm "$fixture/active"
assert_exit 0 drain --attest "$(token drain)" --timeout 6 --quiet 1
touch "$fixture/hpa"
assert_exit 2 quiesce --attest "$(token holds)"
rm "$fixture/hpa"
assert_exit 0 reconcile
touch "$fixture/sleep-failure"
assert_exit 3 quiesce --attest "$(token holds)" --timeout 5
jq -e '.phase=="drained" and .reconciliationRequired' "$fixture/result" >/dev/null
invoke status | jq -e '.intent.kind=="scale"' >/dev/null
rm "$fixture/sleep-failure"
printf 'scale\n' > "$fixture/failed-completion"
assert_exit 3 reconcile
jq -e '.phase=="drained" and .reconciliationRequired' "$fixture/result" >/dev/null
invoke status | jq -e '.intent.kind=="scale"' >/dev/null
rm "$fixture/failed-completion"
scale_calls="$(grep -c '^kubectl .* scale ' "$fixture/calls")"
assert_exit 0 reconcile
[[ "$scale_calls" == "$(grep -c '^kubectl .* scale ' "$fixture/calls")" ]]
printf '1000\n' > "$fixture/time-offset"
upgrade 2
rm "$fixture/time-offset"
assert_exit 0 reconcile
printf '# changed\n' >> "$fixture/values"
upgrade 2
printf '{}\n' > "$fixture/values"
touch "$fixture/race"
upgrade 3
if grep -E '^helm upgrade .*--wait' "$fixture/calls"; then exit 1; fi
rm "$fixture/race" "$fixture/hpa"
assert_exit 0 reconcile
touch "$fixture/db-race"
upgrade 3
invoke status | jq -e '.database=="fixture-db" and .intent.invoked==false and .reconciliationRequired' >/dev/null
assert_exit 3 reconcile
if grep -E '^helm upgrade .*--wait' "$fixture/calls"; then exit 1; fi
rm "$fixture/db-race" "$fixture/db-identity"
assert_exit 0 reconcile
touch "$fixture/interrupted"
upgrade 3
rm "$fixture/interrupted"
assert_exit 0 reconcile
assert_exit 2 start --values "$fixture/values" --attest "$(token start)"
assert_exit 0 reconcile --admin-intent --reference ticket-1
assert_exit 3 reconcile --admin-result 4 --reference ticket-1
assert_exit 3 start --values "$fixture/values" --attest "$(token start)"
assert_exit 0 reconcile --admin-verified success --reference ticket-2
helm_calls="$(grep -c '^helm upgrade .*--wait' "$fixture/calls")"
printf '%s\n' replacement > "$fixture/db-identity"
assert_exit 2 start --values "$fixture/values" --attest "$(token start)"
assert_exit 3 reconcile
invoke status | jq -e '.phase=="migrated" and .database=="fixture-db" and .intent==null' >/dev/null
[[ "$helm_calls" == "$(grep -c '^helm upgrade .*--wait' "$fixture/calls")" ]]
rm "$fixture/db-identity"
assert_exit 0 reconcile
printf 'deploy\n' > "$fixture/failed-completion"
assert_exit 3 start --values "$fixture/values" --attest "$(token start)"
jq -e '.phase=="migrated" and .reconciliationRequired' "$fixture/result" >/dev/null
invoke status | jq -e '.intent.kind=="deploy" and .intent.invoked==true' >/dev/null
rm "$fixture/failed-completion"
helm_calls="$(grep -c '^helm upgrade .*--wait' "$fixture/calls")"
assert_exit 0 reconcile
jq -e '.phase=="started" and (.reconciliationRequired|not)' "$fixture/result" >/dev/null
[[ "$helm_calls" == "$(grep -c '^helm upgrade .*--wait' "$fixture/calls")" ]]
assert_exit 0 resume --values "$fixture/values" --attest "$(token resume)" --acceptance acceptance-1
invoke status | jq -e '.phase=="resumed" and .verified.database.schema==76 and .sourceHistory[-1]==72' >/dev/null
if grep -E '^gcloud |release publish|--force-conflicts|--atomic|--server https:' "$fixture/calls"; then exit 1; fi
jq '.data.phase="preflight"' "$fixture/state/checkpoint.json" > "$fixture/changed"
mv "$fixture/changed" "$fixture/state/checkpoint.json"
assert_exit 2 reconcile
echo 'Maintenance checkpoint and guarded deployment regressions passed'
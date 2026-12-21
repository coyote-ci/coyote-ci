#!/usr/bin/env bash
# shellcheck disable=SC2015,SC2016
set -Eeuo pipefail
umask 077
script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/coyote-deploy.sh
source "$script_dir/lib/coyote-deploy.sh"

usage() {
  cat <<'USAGE'
maintain-coyote.sh preflight --state DIR --kube-context CONTEXT --namespace NS
  --helm-release NAME --version VERSION --release-source STORE --values FILE
  --pg-service NAME --owner ID [--execution-namespace NS ...] [--stage-values FILE]
  [--require-admin]
maintain-coyote.sh drain|quiesce --state DIR --owner ID --attest CURRENT_TOKEN
maintain-coyote.sh upgrade --state DIR --owner ID --values FILE --approve CURRENT_TOKEN
  --backup REF --durable-backup REF --restore-test REF
maintain-coyote.sh start --state DIR --owner ID --values FILE --attest CURRENT_TOKEN
  [--configuration stage|final]
maintain-coyote.sh resume --state DIR --owner ID --values FILE --attest CURRENT_TOKEN
  --acceptance REF
maintain-coyote.sh status --state DIR
maintain-coyote.sh reconcile --state DIR --owner ID [--reference REF]
  [--admin-intent | --admin-result 0|1|2|3|4 | --admin-verified success|not-started]
  [--restore-replicas --reference REF]

See deploy/docs/coordinated-maintenance.md for the attestations each token binds.
Exit: 0 success, 2 blocked, 1 failed, 3 unknown. Use a configured libpq service.
USAGE
}

log() { printf '%s\n' "$*" >&2; }
fail() { log "$*"; exit 2; }
unknown() { log "$*"; exit 3; }
kube() { kubectl --context "$context" --request-timeout=8s "$@"; }
now() { date +%s; }
valid_id() { [[ "$1" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]]; }
valid_ref() { [[ "$1" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,159}$ && "$1" != *://* ]]; }

private_dir() {
  [[ "$1" == /* && -d "$1" && ! -L "$1" && -O "$1" &&
    "$(cd -P -- "$1" && pwd)" == "$1" && -z "$(find "$1" -prune ! -perm 0700 -print)" ]]
}

checkpoint_summary() {
  jq -er '[.phase, (.intent!=null), (.admin|IN("pending","unknown","cleanup","failed"))] | @tsv' <<< "$1"
}

load_state() {
  local file="$state/checkpoint.json" data expected summary
  [[ -f "$file" && ! -L "$file" && -O "$file" && -z "$(find "$file" -prune ! -perm 0600 -print)" ]] || fail 'missing or unsafe checkpoint file'
  data="$(jq -ceS '.data | select(.format == 1 and (.phase | type == "string"))' "$file" 2>/dev/null)" || fail 'invalid checkpoint'
  printf '%s' "$data" > "$WORK_DIR/hash"
  expected="$(coyote_sha256 "$WORK_DIR/hash")"
  [[ "$(jq -r '.digest' "$file")" == "$expected" ]] || fail 'checkpoint integrity check failed'
  summary="$(checkpoint_summary "$data")" || unknown 'could not summarize checkpoint'
  read -r phase mutation_pending admin_pending <<< "$summary"
  checkpoint="$data"
  load_target
}

load_target() {
  context="$(jq -r .context <<< "$checkpoint")"
  namespace="$(jq -r .namespace <<< "$checkpoint")"
  release="$(jq -r .release <<< "$checkpoint")"
  version="$(jq -r .version <<< "$checkpoint")"
  source="$(jq -r .source <<< "$checkpoint")"
  pg_service="$(jq -r .pgService <<< "$checkpoint")"
  manifest="$(jq -r .manifest <<< "$checkpoint")"
  mapfile_namespaces="$(jq -r '.namespaces[].name' <<< "$checkpoint")"
}

save() {
  local temporary digest candidate summary
  candidate="$(jq -ceS "$@" <<< "$checkpoint")" || unknown 'could not update checkpoint'
  summary="$(checkpoint_summary "$candidate")" || unknown 'could not summarize checkpoint update'
  printf '%s' "$candidate" > "$WORK_DIR/hash" || unknown 'could not stage checkpoint hash'
  digest="$(coyote_sha256 "$WORK_DIR/hash")" || unknown 'could not hash checkpoint'
  temporary="$(mktemp "$state/.checkpoint.XXXXXXXX")" || unknown 'could not stage checkpoint'
  jq -cn --arg digest "$digest" --argjson data "$candidate" '{$digest,$data}' > "$temporary" &&
    mv -f -- "$temporary" "$state/checkpoint.json" || unknown 'could not commit checkpoint'
  checkpoint="$candidate"
  read -r phase mutation_pending admin_pending <<< "$summary"
}

finish() {
  local code=$? outcome=failed pending=false result_command="$command" result_phase="${phase:-none}"
  trap - EXIT
  set +e
  if [[ "$guard" == false ]]; then
    if [[ "$mutation_pending" == true ]]; then code=3; fi
    case "$code" in 0) outcome=success ;; 2) outcome=blocked ;; 3|130|143) outcome=unknown; code=3 ;; esac
    if [[ "$mutation_pending" == true || "$admin_pending" == true || "$outcome" == unknown ]]; then pending=true; fi
    case "$result_command" in preflight|drain|quiesce|upgrade|start|resume|reconcile|status) ;; *) result_command=invalid ;; esac
    case "$result_phase" in preflight|drained|quiesced|migrated|started|resumed) ;; *) result_phase=none ;; esac
    printf '{"outcome":"%s","phase":"%s","command":"%s","reconciliationRequired":%s}\n' \
      "$outcome" "$result_phase" "$result_command" "$pending"
  fi
  [[ "$locked" != true ]] || rmdir -- "$state/lock"
  [[ -z "$WORK_DIR" ]] || rm -rf -- "$WORK_DIR"
  exit "$code"
}

identity() {
  kube get namespace "$1" -o json | jq -ce --arg name "$1" 'select(.metadata.name==$name and .status.phase=="Active" and (.metadata.uid|type=="string")) | {name:.metadata.name,uid:.metadata.uid}'
}

check_identity() {
  local name expected
  [[ "$(identity kube-system)" == "$(jq -c .cluster <<< "$checkpoint")" ]] || return 1
  while IFS= read -r name; do
    expected="$(jq -c --arg name "$name" '.namespaces[] | select(.name==$name)' <<< "$checkpoint")"
    [[ "$(identity "$name")" == "$expected" ]] || return 1
  done <<< "$mapfile_namespaces"
}

helm_revision() {
  helm status "$release" --namespace "$namespace" --kube-context "$context" --output json 2>/dev/null |
    jq -er --arg name "$release" --arg ns "$namespace" 'select(.name==$name and .namespace==$ns and .info.status=="deployed") | .version | numbers | select(.>0)'
}

probe() {
  local result
  result="$(PGCONNECT_TIMEOUT=5 psql --dbname="service=$pg_service" -X -w -qAt 2>/dev/null <<'SQL'
\set ON_ERROR_STOP on
BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL statement_timeout = '5s';
SET LOCAL lock_timeout = '2s';
SET LOCAL idle_in_transaction_session_timeout = '10s';
SET LOCAL search_path = pg_catalog, public;
SET LOCAL row_security = off;
SELECT coalesce(max(version_id),0) AS schema,
       coalesce(max(version_id) IN (72,76),false) AS supported,
       coalesce(array_agg(version_id ORDER BY version_id) FILTER (WHERE version_id>0),ARRAY[]::bigint[])::text AS history
FROM (SELECT DISTINCT ON (version_id) version_id,is_applied FROM public.goose_db_version ORDER BY version_id,id DESC) versions
WHERE is_applied \gset
\if :supported
SELECT json_build_object('schema', :schema, 'history', :'history'::bigint[],
  'database', md5(json_build_array(current_database(), (SELECT oid FROM pg_database WHERE datname=current_database()),
    inet_server_addr(), inet_server_port(), pg_postmaster_start_time())::text),
  'builds', (SELECT count(*) FROM public.builds WHERE status NOT IN ('success','failed','canceled')),
  'executions', (SELECT count(*) FROM public.build_jobs WHERE status NOT IN ('success','failed','canceled')),
  'downstream', (SELECT count(*) FROM public.artifact_trigger_deliveries WHERE status='pending'),
  'providerExecutions', (SELECT count(*) FROM public.external_image_builds WHERE submission_state<>'terminal'),
  'clients', (SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()),
  'prepared', (SELECT count(*) FROM pg_prepared_xacts WHERE database=current_database()));
\else
SELECT json_build_object('schema', :schema);
\endif
COMMIT;
SQL
)" || return 1
  pg="$(jq -ce 'select((.schema==72 or .schema==76) and (.history==[range(1;.schema+1)]) and (.database|type=="string"))' <<< "$result")" || return 1
  if [[ -n "$checkpoint" ]]; then
    if ! jq -e --argjson observed "$pg" '.database==$observed.database' <<< "$checkpoint" >/dev/null; then
      log 'PostgreSQL identity changed or could not be verified; keep site holds and follow checkpoint reconstruction guidance'
      return 1
    fi
  fi
}

observe_cluster() {
  local name
  : > "$WORK_DIR/objects"
  while IFS= read -r name; do
    kube -n "$name" get deployments,replicasets,pods,jobs,hpa -o json |
      jq -ce --arg ns "$name" '.items | select(type=="array" and all(.[]; .metadata.namespace==$ns))' >> "$WORK_DIR/objects" || return 1
  done <<< "$mapfile_namespaces"
  objects="$(jq -cs 'add' "$WORK_DIR/objects")" || return 1
  deployments="$(jq -c --arg release "$release" --arg ns "$namespace" '
    [.[] | select(.kind=="Deployment" and .metadata.annotations["meta.helm.sh/release-name"]==$release and
      .metadata.annotations["meta.helm.sh/release-namespace"]==$ns) |
      {name:.metadata.name,namespace:.metadata.namespace,uid:.metadata.uid,gen:.metadata.generation,
       observed:(.status.observedGeneration // 0),replicas:.spec.replicas,ready:(.status.readyReplicas // 0),
       available:(.status.availableReplicas // 0),updated:(.status.updatedReplicas // 0),
       containers:[.spec.template.spec.containers[]|{name,image}]}] | sort_by(.namespace,.name)' <<< "$objects")" || return 1
}

check_workloads() {
  jq -e --argjson deps "$deployments" --arg release "$release" --arg ns "$namespace" --arg mode "$1" '
    def owner($kind): [.metadata.ownerReferences[]? | select(.controller==true and .kind==$kind) | .uid];
    def terminal: any(.status.conditions[]?; .status=="True" and (.type=="Complete" or .type=="Failed")) and ((.status.active // 0)==0);
    def finished: (.status.phase=="Succeeded" or .status.phase=="Failed") and .metadata.deletionTimestamp==null;
    def execution: .metadata.labels["app.kubernetes.io/managed-by"]=="coyote-ci" and
      ((.metadata.labels["coyote-ci.io/execution-job-id"] // "")|length>0);
    def migration: .metadata.labels["app.kubernetes.io/name"]=="coyote-migrate" and
      .metadata.labels["app.kubernetes.io/instance"]==$release and .metadata.namespace==$ns;
    def operator: .metadata.labels["coyote-ci/operator-renderer"]!=null;
    ($deps|map(.uid)) as $ids |
    [.[]|select(.kind=="ReplicaSet" and any(owner("Deployment")[]; IN($ids[])))|.metadata.uid] as $sets |
    [.[]|select(.kind=="Job" and (execution or migration) and terminal)|.metadata.uid] as $ended |
    all(.[];
      if .kind=="Deployment" then .metadata.uid|IN($ids[])
      elif .kind=="ReplicaSet" then .metadata.uid|IN($sets[])
      elif .kind=="HorizontalPodAutoscaler" then $mode=="drain"
      elif .kind=="Job" then (execution or migration) and terminal
      elif .kind=="Pod" then
        if any(owner("ReplicaSet")[]; IN($sets[])) then $mode!="stopped"
        elif operator then false
        else finished and any(owner("Job")[]; IN($ended[])) end
      else false end)' <<< "$objects" >/dev/null
}

dry_probe() {
  local schema="$1" mode="$2"
  probe && jq -e --argjson schema "$schema" --arg mode "$mode" '
    .schema==$schema and .builds==0 and .executions==0 and .downstream==0 and .providerExecutions==0 and
    .prepared==0 and ($mode!="stopped" or .clients==0)' <<< "$pg" >/dev/null
}

same_deployments() {
  jq -en --argjson actual "$deployments" --argjson expected "$1" '
    def ids: map({name,namespace,uid}) | sort_by(.namespace,.name);
    ($actual|ids)==($expected|ids)' >/dev/null
}

check_stopped() {
  local expected="$1"
  observe_cluster && same_deployments "$expected" && check_workloads stopped &&
    jq -e --argjson expected "$expected" 'all(.[]; . as $actual | .replicas==0 and .ready==0 and .observed>=.gen and
      any($expected[]; .uid==$actual.uid and $actual.gen==(.gen + (if .replicas==0 then 0 else 1 end))))' <<< "$deployments" >/dev/null
}

marker() {
  kube -n "$namespace" get configmap coyote-control-plane -o json | jq -e --arg release "$release" \
    --arg version "$version" --arg manifest "$manifest" '
    .metadata.annotations | .["meta.helm.sh/release-name"]==$release and
    .["coyote-ci/release-version"]==$version and .["coyote-ci/manifest-digest"]==$manifest' >/dev/null
}

migration_complete() {
  local revision="$1" migrate
  migrate="$(jq -r .migrate <<< "$checkpoint")"
  jq -e --arg ns "$namespace" --arg release "$release" --arg name "coyote-migrate-${release:0:25}" \
    --argjson revision "$revision" --arg manifest "$manifest" --arg image "$migrate" '
    any(.[]; .kind=="Job" and .metadata.namespace==$ns and .metadata.name==(($name|sub("-$";""))+"-"+($revision|tostring)) and
      .metadata.labels["app.kubernetes.io/instance"]==$release and .metadata.annotations["coyote-ci/manifest-digest"]==$manifest and
      any(.status.conditions[]?; .type=="Complete" and .status=="True") and
      any(.spec.template.spec.containers[]; .name=="migrate" and .image==$image and
        any(.env[]; .name=="MIGRATION_SCHEMA_TARGET" and .value=="76")))' <<< "$objects" >/dev/null
}

plan_ready() {
  local plan="$1" mode="$2"
  jq -e --argjson actual "$deployments" --argjson plan "$plan" --arg mode "$mode" '
    def owner($kind;$id): any(.metadata.ownerReferences[]?; .controller==true and .kind==$kind and .uid==$id);
    . as $objects |
    ($actual|length)==($plan|length) and all($plan[]; . as $want |
      any($actual[]; . as $dep | .name==$want.name and .namespace==$want.namespace and
        .containers==$want.containers and .observed>=.gen and
        .replicas==(if $mode=="stopped" then 0 else $want.replicas end) and
        .ready==.replicas and .available==.replicas and .updated==.replicas and
        ([$objects[]|select(.kind=="ReplicaSet" and owner("Deployment";$dep.uid))|.metadata.uid] as $sets |
         [$objects[]|select(.kind=="Pod" and (. as $pod | any($sets[]; . as $uid | $pod|owner("ReplicaSet";$uid))))] as $pods |
         ($pods|length)==$dep.replicas and all($pods[]; .metadata.deletionTimestamp==null and
           any(.status.conditions[]?; .type=="Ready" and .status=="True") and
           [.spec.containers[]|{name,image}]==$want.containers))))' <<< "$objects" >/dev/null
}

check_installed() {
  local revision="$1" configuration="$2" mode="$3" plan
  plan="$(jq -c --arg cfg "$configuration" '.plans[$cfg].roles' <<< "$checkpoint")"
  [[ "$(helm_revision)" == "$revision" ]] && marker && observe_cluster && check_workloads "$mode" &&
    migration_complete "$revision" && plan_ready "$plan" "$mode" &&
    dry_probe 76 "$mode"
}

fresh() {
  local timestamp="$1" interval="$2" current
  current="$(now)"
  [[ "$timestamp" =~ ^[0-9]{1,10}$ ]] && (( timestamp <= current && current - timestamp <= interval ))
}

observe_fence() {
  local policy="$1" revision="$2" source_schema stopped_deployments
  check_identity && [[ "$(helm_revision)" == "$revision" ]] || return 1
  source_schema="$(jq -r .sourceSchema <<< "$checkpoint")"
  stopped_deployments="$(jq -c .intent.deployments <<< "$checkpoint")"
  case "$policy" in
    stopped) check_stopped "$stopped_deployments" && dry_probe "$source_schema" stopped &&
      jq -e --argjson pg "$pg" '.approval.history==$pg.history and .sourceHistory==$pg.history' <<< "$checkpoint" >/dev/null ;;
    held) check_stopped "$stopped_deployments" && marker && migration_complete "$revision" && dry_probe 76 stopped ;;
    approved) check_installed "$revision" final running ;;
    *) return 1 ;;
  esac
}

fence() {
  fresh "$(jq -r .intent.at <<< "$checkpoint")" 900 && fresh "$(jq -r .holds.at <<< "$checkpoint")" 3600 || return 1
  if [[ "$1" == stopped ]]; then
    fresh "$(jq -r .sources.at <<< "$checkpoint")" 3600 && fresh "$(jq -r .approval.at <<< "$checkpoint")" 900 || return 1
  fi
  observe_fence "$@"
}

handoff() {
  local nonce="$1" policy="${9}" approval="${10}" revision
  [[ -d "$state/lock" && ! -L "$state/lock" ]] || fail 'maintenance writer is not locked'
  jq -e --arg nonce "$nonce" --arg ctx "$2" --arg ns "$3" --arg release "$4" --arg version "$5" \
    --arg source "$6" --arg manifest "$7" --arg values "$8" --arg policy "$policy" --arg approval "$approval" '
    .context==$ctx and .namespace==$ns and .release==$release and .version==$version and .source==$source and .manifest==$manifest and
    .intent.nonce==$nonce and .intent.values==$values and .intent.policy==$policy and .intent.invoked==false and
    (if $policy=="stopped" then $approval=="true" and .phase=="quiesced" and .approval.token==.intent.approval
     else $approval=="false" and (.phase=="migrated" or .phase=="started") end)' <<< "$checkpoint" >/dev/null || fail 'deployment does not match maintenance intent'
  revision="$(jq -r .revision <<< "$checkpoint")"
  fence "$policy" "$revision" || unknown 'final handoff could not verify maintenance conditions'
  save '.intent.invoked=true'
}

values_snapshot() {
  [[ -r "$1" && -f "$1" && -s "$1" ]] || fail 'values must be a readable nonempty regular file'
  cat < "$1" > "$WORK_DIR/site-values" || fail 'cannot snapshot values'
  values_digest="$(coyote_sha256 "$WORK_DIR/site-values")" || fail 'cannot hash values'
}

deploy_args() {
  args=(--kube-context "$context" --namespace "$namespace" --helm-release "$release" --version "$version"
    --release-source "$source" --values "$WORK_DIR/site-values" --expected-manifest "$manifest"
    --expected-values "$values_digest" --replica-policy "$1")
}

render_plan() {
  local policy="$1" directory role
  local overrides=()
  directory="$(mktemp -d "$WORK_DIR/render.XXXXXXXX")" || return 1
  if [[ "$policy" == held ]]; then
    for role in server frontend mcp worker; do overrides+=(--set "$role.replicasManagedExternally=false"); done
  fi
  helm template "$release" "$CHART_REF" --kube-context "$context" --namespace "$namespace" \
    --values "$WORK_DIR/site-values" --values "$WORK_DIR/resolved.yaml" ${overrides[@]+"${overrides[@]}"} \
    --output-dir "$directory" >/dev/null 2>&1 || return 1
  local manifests=(-f "$directory/coyote-ci/templates/deployments.yaml" -f "$directory/coyote-ci/templates/migration-job.yaml")
  if [[ -s "$directory/coyote-ci/templates/worker.yaml" ]]; then manifests+=(-f "$directory/coyote-ci/templates/worker.yaml"); fi
  if [[ -s "$directory/coyote-ci/templates/secrets.yaml" ]]; then manifests+=(-f "$directory/coyote-ci/templates/secrets.yaml"); fi
  kube create --dry-run=client --validate=false "${manifests[@]}" -o json 2>/dev/null |
    jq -ces --arg ns "$namespace" --argjson images "$images" '
    [ .[] | if .kind=="List" then .items[] else . end ] as $objects | $objects |
    {roles: ([.[] | select(.kind=="Deployment") |
      {name:.metadata.name,namespace:(.metadata.namespace // $ns),replicas:.spec.replicas,
       containers:[.spec.template.spec.containers[]|{name,image}]}] | sort_by(.namespace,.name)),
     db: [.[] | select(.kind=="Job") | (.metadata.namespace // $ns) as $jobNamespace | .spec.template.spec |
       {volumes:[.volumes[]|select(.name=="database-url")], account:.serviceAccountName,
        proxy:[.initContainers[]?|select(.name=="cloud-sql-proxy")|{image,args}]} |
       if .volumes[0].csi != null then
         .volumes[0].csi.volumeAttributes.secretProviderClass as $class |
         [$objects[] | select(.kind=="SecretProviderClass" and .metadata.name==$class and
           (.metadata.namespace // $ns)==$jobNamespace) | .spec] as $specs |
         if ($class|type=="string" and length>0) and ($specs|length)==1 and
            ($specs[0].provider|type=="string" and length>0) and
            ($specs[0].parameters.secrets|type=="string" and length>0)
         then .secretProviderClass=$specs[0]
         else error("migration database CSI volume requires one rendered SecretProviderClass with a resource mapping") end
       else . end]} |
    select((.roles|length)>=2 and (.db|length)==1 and (.db[0].volumes|length)==1 and
      any(.roles[]; .name=="coyote-server" and .namespace==$ns) and any(.roles[]; .name=="coyote-frontend" and .namespace==$ns) and
      all(.roles[]; any(.containers[]; . as $main | $images[$main.name]==$main.image)))'
}

make_plan() {
  local file="$1" configuration="$2" held approved wiring
  values_snapshot "$file"
  held="$(render_plan held)" && approved="$(render_plan approved)" || fail 'could not render approved chart workload plan'
  wiring="$(jq -cS '.db' <<< "$held")"
  printf '%s' "$wiring" > "$WORK_DIR/wiring"
  wiring="$(coyote_sha256 "$WORK_DIR/wiring")"
  jq -en --arg digest "$values_digest" --arg wiring "$wiring" --argjson held "$held" --argjson approved "$approved" \
    --argjson namespaces "$namespace_ids" '
    select(all($held.roles[]; .namespace as $ns | any($namespaces[]; .name==$ns))) |
    select(all($held.roles[]; (.replicas|type)=="number" and .replicas>=0)) |
    {$digest,$wiring,roles:$held.roles,external: [$approved.roles[] | select(.replicas==null) | {name,namespace}]}' > "$WORK_DIR/$configuration-plan" || fail 'workload plan requires explicit execution namespaces and valid replica counts'
}

expect_values() {
  local configuration="$1"
  values_snapshot "$values"
  [[ "$values_digest" == "$(jq -r --arg cfg "$configuration" '.plans[$cfg].digest' <<< "$checkpoint")" ]] || fail 'site values do not match approved bytes'
}

mutate_deploy() {
  local policy="$1" configuration="$2" nonce revision expected_revision diag
  revision="$(jq -r .revision <<< "$checkpoint")"
  expected_revision=$((revision+1))
  nonce="$(openssl rand -hex 16)"
  diag="$state/diagnostics-$nonce"
  save --arg nonce "$nonce" --arg policy "$policy" --arg values "$values_digest" --arg cfg "$configuration" \
    --arg diag "${diag##*/}" --argjson at "$(now)" --argjson revision "$expected_revision" --argjson deps "$deployments" '
    .intent={kind:"deploy",$nonce,$policy,$values,$cfg,$at,$revision,$diag,approval:.approval.token,deployments:$deps,invoked:false}'
  deploy_args "$policy"
  if [[ "$policy" == stopped ]]; then args+=(--acknowledge-maintenance); fi
  if ! bash "$script_dir/deploy-coyote.sh" "${args[@]}" --maintenance-state "$state" --maintenance-intent "$nonce" --diagnostics-dir "$diag" >&2; then
    load_state
    if [[ "$(jq -r .intent.invoked <<< "$checkpoint")" == false ]] && observe_fence "$policy" "$revision"; then
      save '.lastFailure=.intent | .intent=null'
      fail 'deployment was blocked before Helm mutation; inspect private diagnostics'
    fi
    unknown 'deployment outcome requires reconciliation'
  fi
  load_state
  if [[ "$policy" == approved ]]; then
    finish_external_restore "$expected_revision"
  else
    complete_deploy || unknown 'could not prove the Helm mutation completed as planned'
  fi
}

finish_external_restore() {
  local revision="$1" deadline=$((SECONDS+timeout))
  restore_external_replicas "$revision" || unknown 'could not restore approved externally managed replica counts'
  until complete_deploy; do
    (( SECONDS < deadline )) || unknown 'could not prove the Helm mutation completed as planned'
    sleep 2
  done
}

restore_external_replicas() {
  local revision="$1" prior plan changes ns name uid replicas wanted resource_version
  prior="$(jq -c .intent.deployments <<< "$checkpoint")"
  plan="$(jq -c .plans.final <<< "$checkpoint")"
  fresh "$(jq -r '.intent.replicaRestoreAttestation.at // .intent.at' <<< "$checkpoint")" 900 &&
    check_identity && [[ "$(helm_revision)" == "$revision" ]] &&
    marker && observe_cluster && same_deployments "$prior" && check_workloads running &&
    migration_complete "$revision" && dry_probe 76 running || return 1
  changes="$(jq -cer --argjson plan "$plan" '
    [ .[] | . as $deployment |
      ($plan.roles[] | select(.namespace==$deployment.namespace and .name==$deployment.name and .containers==$deployment.containers)) as $wanted |
      any($plan.external[]; .namespace==$deployment.namespace and .name==$deployment.name) as $external |
      {namespace,name,uid,replicas,wanted:$wanted.replicas, valid:(.replicas==$wanted.replicas or ($external and .replicas==1))} ] as $roles |
    select(($roles|length)==($plan.roles|length) and all($roles[]; .valid)) |
    [$roles[] | select(.replicas!=.wanted) | [.namespace,.name,.uid,.replicas,.wanted] | @tsv] | join("\n")' <<< "$deployments")" || return 1
  [[ -n "$changes" ]] || return 0
  while IFS=$'\t' read -r ns name uid replicas wanted; do
    resource_version="$(kube -n "$ns" get deployment "$name" -o json |
      jq -er --arg uid "$uid" --argjson replicas "$replicas" --arg release "$release" --arg ns "$namespace" '
        select(.metadata.uid==$uid and .spec.replicas==$replicas and .metadata.annotations["meta.helm.sh/release-name"]==$release and
          .metadata.annotations["meta.helm.sh/release-namespace"]==$ns) | .metadata.resourceVersion | strings')" || return 1
    kube -n "$ns" scale "deployment/$name" --resource-version="$resource_version" --current-replicas="$replicas" --replicas="$wanted" >/dev/null || return 1
  done <<< "$changes"
}

complete_deploy() {
  local expected_revision policy cfg mode next
  read -r expected_revision policy cfg < <(jq -r '.intent|[.revision,.policy,.cfg]|@tsv' <<< "$checkpoint")
  case "$policy" in
    stopped) mode=stopped; next=migrated ;;
    held) mode=running; next=started ;;
    approved) mode=running; next=resumed ;;
    *) return 1 ;;
  esac
  check_identity && check_installed "$expected_revision" "$cfg" "$mode" || return 1
  if [[ "$policy" == approved ]]; then
    same_deployments "$(jq -c .intent.deployments <<< "$checkpoint")" || return 1
  fi
  save_with_tokens --arg phase "$next" --arg cfg "$cfg" --argjson revision "$expected_revision" \
    --argjson observed "$(now)" --argjson pg "$pg" --argjson deps "$deployments" '
    .phase=$phase | .configuration=$cfg | .revision=$revision | .verified={at:$observed,database:$pg} |
    .currentDeployments=$deps | .lastOperation=.intent | .intent=null'
}

scale_down() {
  local schema="$1" target name ns replicas uid resource_version
  if [[ "$(jq -r '.intent.kind // ""' <<< "$checkpoint")" != scale ]]; then
    save --argjson deps "$deployments" --argjson at "$(now)" --argjson schema "$schema" \
      '.intent={kind:"scale",deployments:$deps,$at,$schema}'
  fi
  target="$(jq -c .intent.deployments <<< "$checkpoint")"
  check_identity && observe_cluster && same_deployments "$target" && check_workloads running || unknown 'workload ownership or controllers changed'
  while IFS=$'\t' read -r ns name uid replicas; do
    [[ "$replicas" == 0 ]] && continue
    resource_version="$(kube -n "$ns" get deployment "$name" -o json | jq -er --arg uid "$uid" 'select(.metadata.uid==$uid)|.metadata.resourceVersion')" || unknown 'deployment identity changed'
    kube -n "$ns" scale "deployment/$name" --resource-version="$resource_version" --current-replicas="$replicas" --replicas=0 >/dev/null || unknown 'scale outcome requires reconciliation'
  done < <(jq -r '.[]|[.namespace,.name,.uid,.replicas]|@tsv' <<< "$target")
  local deadline=$((SECONDS+timeout))
  until check_stopped "$target" && dry_probe "$schema" stopped; do
    (( SECONDS < deadline )) || unknown 'could not prove termination and database quiescence'
    sleep 2
  done
  complete_scale
}

complete_scale() {
  local next=quiesced
  [[ "$phase" != started ]] || next=migrated
  save_with_tokens --arg phase "$next" --argjson at "$(now)" --argjson pg "$pg" --argjson deps "$deployments" \
    '.phase=$phase | .verified={ $at,database:$pg } | .currentDeployments=$deps | .lastOperation=.intent | .intent=null'
}

consume_attestation() {
  local name="$1" token="$2" field="$3"
  [[ -n "$token" && "$token" == "$(jq -r --arg name "$name" '.tokens[$name] // ""' <<< "$checkpoint")" ]] || fail "current $name token required; run status"
  fresh "$(jq -r .tokenTime <<< "$checkpoint")" 900 || fail 'status token expired; run reconcile to refresh before authorizing'
  save --arg field "$field" --arg token "$token" --argjson at "$(now)" '.[$field]={$token,$at} | .tokens={}'
}

save_with_tokens() {
  local seed timestamp filter="${!#}"
  seed="$(openssl rand -hex 16)" || unknown 'could not generate checkpoint tokens'
  timestamp="$(now)" || unknown 'could not timestamp checkpoint tokens'
  save --arg seed "$seed" --argjson tokenTime "$timestamp" "${@:1:$(($#-1))}" \
    "$filter"' | .tokenTime=$tokenTime | .tokens={drain:($seed+"-drain"),holds:($seed+"-holds"),upgrade:($seed+"-upgrade"),start:($seed+"-start"),resume:($seed+"-resume")}'
  tokens_saved=true
}

refresh_tokens() { save_with_tokens '.'; }

command="${1:-help}"; shift || true
case "$command" in help|-h|--help) usage; exit 0 ;; esac
state='' phase='' checkpoint='' WORK_DIR='' guard=false locked=false mutation_pending=false admin_pending=false tokens_saved=false
context='' namespace='' release='' version='' source='' values='' stage_values='' pg_service='' owner=''
attest='' approve='' backup='' durable_backup='' restore_test='' acceptance='' reference=''
configuration=final timeout=120 quiet=15 admin_required=false admin_action='' admin_result=''
restore_replicas=false
execution_namespaces=''
trap finish EXIT
trap 'exit 3' INT TERM HUP
if [[ "$command" == __handoff ]]; then
  guard=true
  (($# == 11)) || fail 'invalid fixed maintenance handoff'
  state="$1"; shift
else
  while (($#)); do
    case "$1" in
      --require-admin) admin_required=true; shift; continue ;;
      --admin-intent) [[ -z "$admin_action" ]] || fail 'choose one administrative action'; admin_action=intent; shift; continue ;;
      --restore-replicas) restore_replicas=true; shift; continue ;;
    esac
    (($# >= 2)) && [[ -n "$2" && "$2" != -* && ! "$2" =~ [[:cntrl:]] ]] || fail "missing or invalid argument for $1"
    case "$1" in
      --state) state="$2" ;; --owner) owner="$2" ;; --kube-context) context="$2" ;; --namespace) namespace="$2" ;;
      --helm-release) release="$2" ;; --version) version="$2" ;; --release-source) source="$2" ;;
      --values) values="$2" ;; --stage-values) stage_values="$2" ;; --pg-service) pg_service="$2" ;;
      --execution-namespace) valid_id "$2" || fail 'invalid execution namespace'; execution_namespaces+="$2"$'\n' ;;
      --attest) attest="$2" ;; --approve) approve="$2" ;; --backup) backup="$2" ;;
      --durable-backup) durable_backup="$2" ;; --restore-test) restore_test="$2" ;;
      --configuration) configuration="$2" ;; --acceptance) acceptance="$2" ;; --reference) reference="$2" ;;
      --timeout) timeout="$2" ;; --quiet) quiet="$2" ;;
      --admin-result|--admin-verified) [[ -z "$admin_action" ]] || fail 'choose one administrative action'; admin_action="${1#--admin-}"; admin_result="$2" ;;
      *) fail "unknown option: $1" ;;
    esac
    shift 2
  done
fi
if [[ "$restore_replicas" == true ]]; then
  [[ "$command" == reconcile && -z "$admin_action$attest" ]] && valid_ref "$reference" ||
    fail 'replica restoration requires reconcile --restore-replicas --reference REF without another attestation'
fi
private_dir "$state" || fail 'checkpoint directory must already exist at an absolute, physical, owner-only (0700) path'
state_parent="${state%/*}"
[[ -n "$state_parent" && -O "$state_parent" && -z "$(find "$state_parent" -prune \( -perm -020 -o -perm -002 \) -print)" ]] || fail 'checkpoint parent must be owner controlled'
for executable in jq kubectl helm openssl psql; do command -v "$executable" >/dev/null || fail "missing $executable"; done
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/coyote-maintenance.XXXXXXXX")"
if [[ "$guard" == true ]]; then load_state; handoff "$@"; exit 0; fi
if [[ "$command" != status ]]; then
  mkdir -- "$state/lock" 2>/dev/null || fail 'checkpoint is locked; reconcile any abandoned writer lock deliberately'
  locked=true
fi
if [[ "$command" != preflight ]]; then
  [[ -z "$context$namespace$release$version$source$pg_service$stage_values$execution_namespaces" && "$admin_required" == false ]] || fail 'target is read from the checkpoint after preflight'
  load_state
  if [[ "$command" == status ]]; then
    jq -c '(.intent!=null or (.admin|IN("pending","unknown","cleanup","failed"))) as $pending |
      . + {outcome:(if $pending then "unknown" else "success" end),reconciliationRequired:$pending,
      evidenceType:{verified:"observations",sources:"site attestation",holds:"site attestation",approval:"operator attestation",admin:"operator report",acceptance:"site attestation"}}' <<< "$checkpoint"
    guard=true
    exit 0
  fi
  [[ "$owner" == "$(jq -r .owner <<< "$checkpoint")" ]] || fail 'designated site owner does not match'
  if [[ "$command" != reconcile ]] && jq -e '.intent!=null or (.admin|IN("pending","unknown","cleanup","failed"))' <<< "$checkpoint" >/dev/null; then
    unknown 'checkpoint requires reconciliation before further mutations'
  fi
  check_identity || unknown 'cluster or namespace identity changed or could not be verified'
fi
[[ "$timeout" =~ ^[1-9][0-9]{0,3}$ && "$quiet" =~ ^[1-9][0-9]{0,2}$ ]] || fail 'invalid quiet interval or timeout'
if [[ "$command" == drain ]] && (( quiet >= timeout )); then fail 'quiet interval must be shorter than the drain timeout'; fi

case "$command" in
  preflight)
    [[ ! -e "$state/checkpoint.json" && ! -L "$state/checkpoint.json" ]] || fail 'checkpoint already exists'
    [[ -n "$context" && -n "$values" && -n "$source" && "$source" != *[@?#]* ]] && valid_id "$namespace" && valid_id "$release" &&
      validate_release_version "$version" && valid_ref "$owner" && [[ "$pg_service" =~ ^[a-zA-Z0-9_.-]+$ ]] || fail 'explicit target, release, site owner, PostgreSQL service, and values are required'
    case "$source" in
      gs://*) ;;
      file:///*) source="file://$(cd -P -- "${source#file://}" && pwd)" || fail 'invalid local release source' ;;
      *://*) fail 'unsupported release store' ;;
      *) source="$(cd -P -- "$source" && pwd)" || fail 'invalid local release source' ;;
    esac
    COYOTE_CLI="${COYOTE_CLI:-coyote}"
    resolve_release_snapshot "$version" "$source" >&2 || fail 'could not resolve published release'
    manifest="$(coyote_sha256 "$MANIFEST")"
    images="$(jq -ce 'select(.compatibility.schema_target=="76") | .components | map_values(.image) |
      select(all(.server,.frontend,.worker,.mcp,.migrate; type=="string" and test("^[^@[:space:]]+@sha256:[a-f0-9]{64}$")))' "$MANIFEST")" || fail 'unsupported target release contract (expected schema 76 and five pinned images)'
    chart="${CHART_REF##*@}"
    cluster="$(identity kube-system)" || fail 'could not bind cluster identity'
    namespace_ids='[]'
    mapfile_namespaces="$(printf '%s\n%s' "$namespace" "$execution_namespaces" | sort -u | sed '/^$/d')"
    while IFS= read -r name; do
      ns_id="$(identity "$name")" || fail 'declared namespace not accessible'
      namespace_ids="$(jq -c --argjson item "$ns_id" '.+[$item]' <<< "$namespace_ids")"
    done <<< "$mapfile_namespaces"
    revision="$(helm_revision)" || fail 'installed Helm release is not deployed'
    installed_execution_namespace="$(kube -n "$namespace" get configmap coyote-control-plane -o json |
      jq -er '.data.WORKER_KUBERNETES_NAMESPACE // ""')" || fail 'cannot read installed execution namespace'
    [[ -z "$installed_execution_namespace" ]] || jq -e --arg ns "$installed_execution_namespace" 'any(.[]; .name==$ns)' <<< "$namespace_ids" >/dev/null ||
      fail 'declare the installed execution namespace explicitly'
    probe || fail 'unsupported source schema or PostgreSQL read probe failed'
    observe_cluster && jq -e --arg ns "$namespace" 'any(.[]; .namespace==$ns and .name=="coyote-server") and any(.[]; .namespace==$ns and .name=="coyote-frontend")' <<< "$deployments" >/dev/null || fail 'cannot establish ownership of installed workloads'
    make_plan "$values" final
    plans="$(jq -c '{final:.}' "$WORK_DIR/final-plan")"
    if [[ -n "$stage_values" ]]; then
      make_plan "$stage_values" stage
      plans="$(jq -c --slurpfile stage "$WORK_DIR/stage-plan" '.stage=$stage[0] | select(.stage.wiring==.final.wiring)' <<< "$plans")"
      [[ -n "$plans" ]] || fail 'stage and final must use identical migration database wiring'
      deploy_args held
      bash "$script_dir/deploy-coyote.sh" "${args[@]}" --dry-run >&2 || fail 'stage preview failed'
    fi
    values_snapshot "$values"
    deploy_args stopped
    bash "$script_dir/deploy-coyote.sh" "${args[@]}" --dry-run >&2 || fail 'stopped upgrade preview failed'
    deploy_args approved
    bash "$script_dir/deploy-coyote.sh" "${args[@]}" --dry-run >&2 || fail 'final configuration preview failed'
    checkpoint='{}'
    save --arg context "$context" --arg namespace "$namespace" --arg release "$release" --arg version "$version" \
      --arg source "$source" --arg pgService "$pg_service" --arg owner "$owner" --arg manifest "$manifest" --arg chart "$chart" \
      --argjson namespaces "$namespace_ids" --argjson cluster "$cluster" --argjson revision "$revision" --argjson images "$images" \
      --argjson pg "$pg" --argjson plans "$plans" --argjson deps "$deployments" --argjson admin "$admin_required" --argjson at "$(now)" '
      {format:1,phase:"preflight",$context,$namespace,$release,$version,$source,$pgService,$owner,$manifest,$chart,$namespaces,$cluster,
        $revision,sourceRevision:$revision,$images,migrate:$images.migrate,sourceSchema:$pg.schema,targetSchema:76,
        database:$pg.database,sourceHistory:$pg.history,$plans,sourceDeployments:$deps,currentDeployments:$deps,
        admin:(if $admin then "required" else "none" end), verified:{$at,database:$pg}}'
    ;;
  drain)
    [[ "$phase" == preflight || "$phase" == drained ]] || fail 'drain is out of sequence'
    consume_attestation drain "$attest" sources
    schema="$(jq -r .sourceSchema <<< "$checkpoint")"
    deadline=$((SECONDS+timeout)); quiet_since=-1
    while ((SECONDS < deadline)); do
      check_identity && [[ "$(helm_revision)" == "$(jq -r .revision <<< "$checkpoint")" ]] && observe_cluster || fail 'could not verify drain visibility'
      same_deployments "$(jq -c .sourceDeployments <<< "$checkpoint")" || unknown 'installed workload ownership changed'
      probe && [[ "$(jq -r .schema <<< "$pg")" == "$schema" ]] || fail 'database probe failed or schema changed'
      if check_workloads drain && jq -e '.builds+.executions+.downstream+.providerExecutions+.prepared==0' <<< "$pg" >/dev/null; then
        (( quiet_since >= 0 )) || quiet_since=$SECONDS
        if (( SECONDS - quiet_since >= quiet )); then break; fi
      else quiet_since=-1
      fi
      sleep 2
    done
    if (( quiet_since < 0 || SECONDS - quiet_since < quiet )); then
      save --argjson at "$(now)" --argjson pg "$pg" '.verified={$at,database:$pg} | .phase="preflight"'
      refresh_tokens
      fail 'drain timed out; no workloads were canceled'
    fi
    observe_cluster && check_workloads drain && dry_probe "$schema" drain || fail 'drain final recheck failed'
    save --argjson at "$(now)" --argjson pg "$pg" '.phase="drained" | .verified={$at,database:$pg}'
    ;;
  quiesce)
    [[ "$phase" == drained ]] || fail 'successful drain is required'
    fresh "$(jq -r .sources.at <<< "$checkpoint")" 3600 || fail 'source suspension attestation expired; drain again'
    consume_attestation holds "$attest" holds
    schema="$(jq -r .sourceSchema <<< "$checkpoint")"
    [[ "$(helm_revision)" == "$(jq -r .revision <<< "$checkpoint")" ]] && observe_cluster &&
      same_deployments "$(jq -c .sourceDeployments <<< "$checkpoint")" && check_workloads running && dry_probe "$schema" drain || fail 'drain or controller holds could not be revalidated'
    scale_down "$schema"
    ;;
  upgrade)
    [[ "$phase" == quiesced ]] || fail 'quiescence required'
    valid_ref "$backup" && valid_ref "$durable_backup" && valid_ref "$restore_test" || fail 'backup, durable-state backup, and restore rehearsal references required'
    expect_values final
    fresh "$(jq -r .sources.at <<< "$checkpoint")" 3600 && fresh "$(jq -r .holds.at <<< "$checkpoint")" 3600 || fail 'source or external hold attestation expired'
    consume_attestation upgrade "$approve" approval
    check_stopped "$(jq -c .currentDeployments <<< "$checkpoint")" && dry_probe "$(jq -r .sourceSchema <<< "$checkpoint")" stopped || fail 'cannot reestablish quiescence and source history'
    save --arg backup "$backup" --arg durable "$durable_backup" --arg restore "$restore_test" --argjson pg "$pg" \
      '.approval += {$backup,$durable,$restore} | .approval.history=$pg.history'
    mutate_deploy stopped final
    ;;
  start)
    [[ "$phase" == migrated || ( "$phase" == started && "$(jq -r .configuration <<< "$checkpoint")" == stage && "$configuration" == final ) ]] || fail 'start is out of sequence'
    [[ "$configuration" == final || "$configuration" == stage ]] || fail 'configuration must be stage or final'
    jq -e '.admin=="none" or .admin=="success"' <<< "$checkpoint" >/dev/null || fail 'required administration is not confirmed'
    expect_values "$configuration"
    consume_attestation start "$attest" holds
    revision="$(jq -r .revision <<< "$checkpoint")"
    if [[ "$phase" == started ]]; then
      check_installed "$revision" stage running || fail 'stage no longer matches approved state or is not drained'
      scale_down 76
    fi
    check_installed "$revision" "$(jq -r .configuration <<< "$checkpoint")" stopped || fail 'target history and stopped consumers not confirmed'
    mutate_deploy held "$configuration"
    ;;
  resume)
    [[ "$phase" == started && "$(jq -r .configuration <<< "$checkpoint")" == final ]] || fail 'approved final startup is required'
    valid_ref "$acceptance" || fail 'site acceptance reference required'
    expect_values final
    consume_attestation resume "$attest" holds
    check_installed "$(jq -r .revision <<< "$checkpoint")" final running || fail 'final workload state or target schema cannot be verified'
    save --arg ref "$acceptance" --argjson at "$(now)" '.acceptance={$ref,$at}'
    if jq -e '.plans.final.external|length>0' <<< "$checkpoint" >/dev/null; then mutate_deploy approved final; else save_with_tokens '.phase="resumed"'; fi
    ;;
  reconcile)
    if [[ "$restore_replicas" == true ]]; then
      jq -e '.phase=="started" and .configuration=="final" and .intent.kind=="deploy" and .intent.policy=="approved" and
        .intent.cfg=="final" and .intent.invoked==true and .intent.revision==(.revision+1)' <<< "$checkpoint" >/dev/null ||
        fail 'no invoked final ownership handoff to reconcile'
      save --arg ref "$reference" --argjson at "$(now)" '.intent.replicaRestoreAttestation={$ref,$at}'
      finish_external_restore "$(jq -r .intent.revision <<< "$checkpoint")"
    elif [[ -n "$admin_action" ]]; then
      [[ "$phase" == migrated && "$(jq -r '.intent==null' <<< "$checkpoint")" == true ]] || fail 'administrative handoff requires confirmed stopped target'
      valid_ref "$reference" || fail 'administrative reconciliation reference required'
      previous="$(jq -r .admin <<< "$checkpoint")"
      case "$admin_action:$admin_result:$previous" in
        intent::required|intent::none|intent::not-started)
          check_installed "$(jq -r .revision <<< "$checkpoint")" "$(jq -r .configuration <<< "$checkpoint")" stopped || fail 'cannot confirm stopped target for administration'
          result=pending ;;
        result:0:pending) result=success ;; result:1:pending) result=failed ;; result:2:pending) result=not-started ;;
        result:3:pending) result=unknown ;; result:4:pending) result=cleanup ;;
        verified:success:unknown|verified:success:cleanup|verified:success:failed|verified:success:pending) result=success ;;
        verified:not-started:unknown|verified:not-started:failed|verified:not-started:pending) result=not-started ;;
        *) fail 'invalid administrative result transition' ;;
      esac
      if [[ "$result" == success || "$result" == not-started ]]; then
        check_installed "$(jq -r .revision <<< "$checkpoint")" "$(jq -r .configuration <<< "$checkpoint")" stopped || unknown 'cannot prove stopped target and operator cleanup'
      fi
      save --arg result "$result" --arg ref "$reference" --argjson at "$(now)" '.admin=$result | .adminEvidence={$result,$ref,$at}'
      case "$result" in unknown|cleanup) exit 3 ;; failed) exit 1 ;; esac
    elif jq -e '.intent!=null' <<< "$checkpoint" >/dev/null; then
      case "$(jq -r .intent.kind <<< "$checkpoint")" in
        deploy)
          if ! complete_deploy; then
            [[ "$(jq -r .intent.invoked <<< "$checkpoint")" == false ]] &&
              observe_fence "$(jq -r .intent.policy <<< "$checkpoint")" "$(jq -r .revision <<< "$checkpoint")" || unknown 'deployment still unresolved; keep holds and inspect authoritative state'
            save '.lastFailure=.intent | .intent=null'
          fi ;;
        scale)
          check_stopped "$(jq -c .intent.deployments <<< "$checkpoint")" && dry_probe "$(jq -r .intent.schema <<< "$checkpoint")" stopped ||
            unknown 'scale still unresolved; site owner must establish stopped state before reconciling'
          complete_scale ;;
        *) unknown 'unrecognized mutation intent' ;;
      esac
    elif jq -e '.admin|IN("pending","unknown","cleanup","failed")' <<< "$checkpoint" >/dev/null; then
      unknown 'explicit administration reconciliation required'
    elif [[ -n "$attest" ]]; then
      [[ "$phase" == quiesced ]] || fail 'only quiesced source holds can be refreshed'
      [[ "$(helm_revision)" == "$(jq -r .revision <<< "$checkpoint")" ]] &&
        check_stopped "$(jq -c .currentDeployments <<< "$checkpoint")" && dry_probe "$(jq -r .sourceSchema <<< "$checkpoint")" stopped || fail 'cannot verify stopped source for renewed holds'
      consume_attestation holds "$attest" holds
      save '.sources=.holds'
    else
      probe || unknown 'cannot refresh checkpoint tokens without the original PostgreSQL identity and supported history'
    fi
    ;;
  *) fail 'unknown command; see --help' ;;
esac
if [[ "$tokens_saved" == false ]]; then refresh_tokens; fi
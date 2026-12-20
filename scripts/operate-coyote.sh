#!/usr/bin/env bash
set -Eeuo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib/coyote-deploy.sh"

usage() {
  cat <<'USAGE'
Usage: operate-coyote.sh --version VERSION --release-source STORE --values SITE.yaml
                         --kube-context CONTEXT --namespace NAMESPACE
                         --operation {initialize|apply-generation} [--upgrade]
                         [--diagnostics-dir DIR]

  --version VERSION        Exact published V3 release with operator renderer v1.
  --release-source STORE   Release store path, file:// URL, or gs:// location.
  --values SITE.yaml       Approved target installation values with Secret references.
  --kube-context CONTEXT   Required explicit Kubernetes context.
  --namespace NAMESPACE    Required existing control-plane namespace.
  --operation OPERATION    initialize or apply-generation.
  --upgrade                Use with initialize for an existing installation.
  --diagnostics-dir DIR    Save sanitized failure evidence in a new private directory.
  -h, --help               Show this help.

COYOTE_CLI selects the published CLI (default: coyote on PATH). Authenticate to
the release store, OCI registry and cluster beforehand. No Coyote API is used.
Exit: 0 success, 1 command failed, 2 not started, 3 unknown, 4 succeeded but
cleanup unconfirmed. Reconcile unknown outcomes before rerunning.
USAGE
}

fail() { printf 'ERROR: %s\n' "$*" >&2; exit 2; }
log() { printf '%s\n' "$*" >&2 || true; }

version='' release_source='' site_values='' kube_context='' namespace='' operation='' diagnostics_dir=''
upgrade=false
while (($#)); do
  case "$1" in
    --version|--release-source|--values|--kube-context|--namespace|--operation|--diagnostics-dir)
      flag="$1"
      (($# >= 2)) && [[ -n "$2" && "$2" != -* && ! "$2" =~ [[:cntrl:]] ]] || fail "missing or invalid argument for $flag"
      case "$flag" in
        --version) destination=version ;;
        --release-source) destination=release_source ;;
        --values) destination=site_values ;;
        --kube-context) destination=kube_context ;;
        --namespace) destination=namespace ;;
        --operation) destination=operation ;;
        --diagnostics-dir) destination=diagnostics_dir ;;
      esac
      [[ -z "${!destination}" ]] || fail "specify $flag only once"
      printf -v "$destination" '%s' "$2"
      shift 2 ;;
    --upgrade) [[ "$upgrade" == false ]] || fail 'specify --upgrade only once'; upgrade=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) fail 'unsupported argument (see --help)' ;;
  esac
done
validate_release_version "$version" || fail '--version requires an exact semantic release version'
[[ -n "$release_source" && -n "$site_values" && -n "$kube_context" && -n "$namespace" ]] || fail 'release source, site values, Kubernetes context and namespace are required'
[[ "$namespace" =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || fail 'invalid Kubernetes namespace'
case "$operation:$upgrade" in
  initialize:true) operation=initialize-upgrade ;;
  initialize:false|apply-generation:false) ;;
  *) fail 'choose initialize [--upgrade] or apply-generation' ;;
esac
[[ -f "$site_values" && -r "$site_values" && -s "$site_values" ]] || fail '--values requires a readable, nonempty regular file'
if [[ -n "$diagnostics_dir" ]]; then prepare_diagnostics_destination "$diagnostics_dir"; fi
COYOTE_CLI="${COYOTE_CLI:-coyote}"
for executable in "$COYOTE_CLI" helm kubectl jq openssl; do
  command -v "$executable" >/dev/null || fail "$executable not found"
done

umask 077
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/coyote-operator.XXXXXXXX")"
trap 'rm -rf -- "$WORK_DIR" || true' EXIT
interrupted=''
trap 'interrupted=INT' INT
trap 'interrupted=TERM' TERM
cat < "$site_values" > "$WORK_DIR/site.yaml" || fail 'could not snapshot site values'
grep -Eq '^[[:space:]]*[^[:space:]#]' "$WORK_DIR/site.yaml" || fail '--values file is empty'
resolve_release_snapshot "$version" "$release_source" || fail 'could not resolve the immutable release'

server_image="$(jq -er '.components.server.image | select(test("^[^@[:space:]]+@sha256:[a-f0-9]{64}$"))' "$MANIFEST")" || fail 'release has no immutable server image'
migrate_image="$(jq -er '.components.migrate.image | select(test("^[^@[:space:]]+@sha256:[a-f0-9]{64}$"))' "$MANIFEST")" || fail 'release has no immutable migration image'
schema="$(jq -er '.compatibility.schema_target | select(. == "76")' "$MANIFEST")" || fail 'operator renderer v1 requires schema target 76'
manifest_digest="$(openssl dgst -sha256 -r < "$MANIFEST")" || fail 'could not digest release snapshot'
manifest_digest="sha256:${manifest_digest%% *}"
run_name="coyote-operator-$(openssl rand -hex 12)"
[[ "$run_name" =~ ^coyote-operator-[a-f0-9]{24}$ ]] || fail 'could not allocate a unique Pod name'

kube() { kubectl --context "$kube_context" --namespace "$namespace" --request-timeout=8s "$@"; }
collection="/api/v1/namespaces/$namespace/pods"
resource="$collection/$run_name"
kube_version="$(kube get --raw /version 2>/dev/null | jq -er '.gitVersion')" || fail 'cannot verify target Kubernetes version'
if ! helm template coyote-operator "$CHART_REF" --namespace "$namespace" --kube-version "$kube_version" \
    --api-versions operator-render.coyote-ci.com/v1 --show-only templates/operator-pod.yaml \
    --values "$WORK_DIR/site.yaml" --values "$WORK_DIR/resolved.yaml" \
    --set-string "operatorInvocation.name=$run_name,operatorInvocation.operation=$operation" \
    --set-file "operatorInvocation.siteValues=$WORK_DIR/site.yaml" > "$WORK_DIR/render" 2>/dev/null; then
  fail 'operator render rejected: check chart support, OCI authentication, site values and image overrides'
fi
if ! jq -eRs --arg name "$run_name" --arg namespace "$namespace" --arg version "$version" --arg digest "$manifest_digest" \
    --arg operation "$operation" --arg image "$server_image" '
  split("\n") | map(select(length > 0 and . != "---" and (startswith("# Source: ") | not))) | join("\n") | fromjson
  | select(.apiVersion == "v1" and .kind == "Pod" and .metadata.name == $name and .metadata.namespace == $namespace
      and .metadata.labels["coyote-ci/operator-renderer"] == "v1" and .metadata.annotations["coyote-ci/release-version"] == $version
      and .metadata.annotations["coyote-ci/manifest-digest"] == $digest and .metadata.annotations["coyote-ci/operator-operation"] == $operation
      and .spec.restartPolicy == "Never" and .spec.activeDeadlineSeconds == 300 and (.spec.containers | length) == 1
      and .spec.containers[0].name == "operator" and .spec.containers[0].image == $image)
' "$WORK_DIR/render" > "$WORK_DIR/pod.json" 2>/dev/null; then
  fail 'chart did not return exactly one matching operator renderer v1 Pod'
fi
if ! kube get configmap coyote-control-plane -o json 2>/dev/null | jq -e --arg version "$version" --arg digest "$manifest_digest" '
  .metadata.annotations | .["coyote-ci/release-version"] == $version and .["coyote-ci/manifest-digest"] == $digest
' >/dev/null; then
  fail 'installation release marker is unavailable or does not match the selected release'
fi
if ! kube get jobs -l app.kubernetes.io/name=coyote-migrate -o json 2>/dev/null |
  jq -e --arg digest "$manifest_digest" --arg schema "$schema" --arg image "$migrate_image" --slurpfile operator "$WORK_DIR/pod.json" '
    def terminal: any(.status.conditions[]?; .status == "True" and (.type == "Complete" or .type == "Failed"));
    def proxy: [.initContainers[]? | select(.name == "cloud-sql-proxy") | [.image, [.args[] | select(. != "--http-address=127.0.0.1")]]];
    $operator[0].spec as $pod
    | (.items | all(terminal)) and (.items | any(
        .metadata.annotations["coyote-ci/manifest-digest"] == $digest
        and any(.status.conditions[]?; .status == "True" and .type == "Complete")
        and (.spec.template.spec | .serviceAccountName == $pod.serviceAccountName
          and ([.volumes[]? | select(.name == "database-url")] == [$pod.volumes[] | select(.name == "database-url")])
          and (proxy == ($pod | proxy))
          and any(.containers[]?; .name == "migrate" and .image == $image
            and any(.env[]?; .name == "MIGRATION_SCHEMA_TARGET" and .value == $schema)))))
  ' >/dev/null; then
  fail 'no matching completed migration with the selected release and database wiring, or a migration is still active'
fi
log 'Migration evidence matched; the current database schema and site configuration equivalence are not independently verified.'
[[ -z "$interrupted" ]] || fail 'interrupted before submission'
log "Submitting one Pod: context=$kube_context namespace=$namespace name=$run_name"

match_pod() {
  jq -e --arg name "$run_name" --arg namespace "$namespace" --arg digest "$manifest_digest" --arg operation "$operation" '
    select(.metadata.name == $name and .metadata.namespace == $namespace and .metadata.labels["coyote-ci/operator-renderer"] == "v1"
      and .metadata.annotations["coyote-ci/manifest-digest"] == $digest and .metadata.annotations["coyote-ci/operator-operation"] == $operation)
    | .metadata.uid | strings | select(length > 0)
  ' -r "$WORK_DIR/observed.json" 2>/dev/null
}

observe() { kube get --raw "$resource" > "$WORK_DIR/latest.json" 2>/dev/null; }
deadline=$((SECONDS + 300))
uid=''
if kube create --raw "$collection" -f "$WORK_DIR/pod.json" > "$WORK_DIR/observed.json" 2>/dev/null; then
  uid="$(match_pod)" || uid=''
fi
if [[ -z "$uid" ]]; then
  log 'Create outcome unconfirmed; checking the same name without resubmitting.'
  if observe && mv "$WORK_DIR/latest.json" "$WORK_DIR/observed.json"; then
    uid="$(match_pod)" || uid=''
  fi
fi

outcome=3
if [[ -n "$uid" ]]; then
  log "Tracking Pod UID: $uid"
  while [[ -z "$interrupted" ]] && ((SECONDS < deadline)); do
    if observe; then
      if ! jq -e --arg uid "$uid" '.metadata.uid == $uid' "$WORK_DIR/latest.json" >/dev/null 2>&1; then break; fi
      mv "$WORK_DIR/latest.json" "$WORK_DIR/observed.json" || break
      if ! result="$(jq -r '
        ([.status.containerStatuses[]? | select(.name == "operator")] | first // {}) as $main
        | $main.state.terminated as $end
        | if ($main.restartCount // 0) != 0 then "3"
          elif $end.reason == "Completed" and $end.exitCode == 0 then "0"
          elif $end.reason == "Error" and $end.exitCode == 1 then "1"
          elif .status.phase == "Failed" and .status.reason == "DeadlineExceeded" and $main.state.waiting != null and $main.lastState.terminated == null then "2"
          elif .status.phase == "Failed" and ($end.reason == "ContainerCannotRun" or $end.reason == "StartError") and $main.lastState.terminated == null then "2"
          elif .status.phase == "Failed" or .status.phase == "Succeeded" then "3"
          else "wait" end
      ' "$WORK_DIR/observed.json" 2>/dev/null)"; then break; fi
      case "$result" in
        0|1|2) outcome="$result"; break ;;
        wait) ;;
        *) break ;;
      esac
    fi
    [[ -z "$interrupted" ]] || break
    sleep 1 || break
  done
fi

collect_diagnostics() {
  printf 'Pod: %s\nUID: %s\n' "$run_name" "${uid:-unconfirmed}" || return
  if [[ -n "$uid" ]]; then
    jq -c '
      def reason: if IN("Completed", "Error", "ContainerCannotRun", "StartError", "DeadlineExceeded", "Evicted", "OOMKilled", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError", "ContainerCreating", "CrashLoopBackOff") then . else "other" end;
      {phase: (.status.phase | if IN("Pending", "Running", "Succeeded", "Failed", "Unknown") then . else "unknown" end),
       reason: (.status.reason | reason), containers: [(.status.containerStatuses[]?, .status.initContainerStatuses[]?)
         | select(.name == "operator" or .name == "cloud-sql-proxy") | {name, restartCount,
            exitCode: .state.terminated.exitCode, reason: ((.state.terminated.reason // .state.waiting.reason) | reason)}]}
    ' "$WORK_DIR/observed.json" 2>/dev/null || true
    if [[ "$outcome" == 1 ]]; then
      kube logs "$run_name" -c operator --tail=8 --limit-bytes=2048 2>/dev/null |
        sed -nE 's#^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} (local authentication recovery requires an available, migrated PostgreSQL database|invalid local authentication recovery descriptor|local authentication recovery is not initialized|local authentication recovery state does not match the requested operation)$#\1#p' || true
    fi
  fi
}

diagnostics_ready=false
if [[ -n "$diagnostics_dir" ]] && collect_diagnostics > "$WORK_DIR/diagnostics.txt"; then
  diagnostics_ready=true
fi

cleanup=unconfirmed
if [[ -n "$uid" ]]; then
  cleanup_deadline=$((SECONDS + 25))
  cleanup=false
  if delete_request="$(jq -cen --arg uid "$uid" '{apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid}}' 2>/dev/null)" &&
      printf '%s\n' "$delete_request" | kube delete --raw "$resource" -f - > /dev/null 2>&1; then
    while ((SECONDS < cleanup_deadline)); do
      if remaining="$(kube get pod "$run_name" --ignore-not-found -o json 2>/dev/null)"; then
        if [[ -z "$remaining" ]] || jq -e --arg uid "$uid" '.metadata.uid | strings | length > 0 and . != $uid' <<< "$remaining" >/dev/null 2>&1; then
          cleanup=true
          break
        fi
      fi
      sleep 1 || break
    done
  fi
fi
if [[ "$cleanup" != true ]]; then
  log "Cleanup unconfirmed: context=$kube_context namespace=$namespace name=$run_name uid=${uid:-unconfirmed}; reconcile by recorded identity."
  if [[ "$outcome" == 0 ]]; then outcome=4; fi
fi

if [[ "$outcome" != 0 && -n "$diagnostics_dir" ]]; then
  if [[ "$diagnostics_ready" == true ]] &&
      printf 'Result code: %s\nSignal: %s\nUID gone: %s\n' "$outcome" "${interrupted:-none}" "$cleanup" >> "$WORK_DIR/diagnostics.txt" &&
      check_diagnostics_destination operator.txt < "$WORK_DIR/diagnostics.txt" 2>/dev/null; then
    log "Private diagnostics: $DIAGNOSTICS_PARENT/$DIAGNOSTICS_NAME/operator.txt"
  else
    log 'Could not retain diagnostics safely; no existing files were overwritten.'
  fi
fi

case "$outcome" in
  0|4) log 'Confirmed operator success.' ;;
  1) log 'Confirmed command failure (exit 1); investigate before rerunning.' ;;
  2) log 'Confirmed the operator command never started.' ;;
  3) log 'Unknown operator outcome; reconcile the Pod and database state before any deliberate rerun.' ;;
esac
exit "$outcome"
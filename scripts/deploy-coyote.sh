#!/usr/bin/env bash
# Deploy a published Coyote product version.
set -Eeuo pipefail

usage() {
  cat <<'USAGE'
Usage:
  ./deploy-coyote.sh --version VERSION --values SITE.yaml --release-source STORE
    --kube-context CONTEXT --namespace NAMESPACE --helm-release RELEASE [--dry-run]

Options:
  --version VERSION    Deploy an already-published product release.
  --values FILE        Replace live values with a complete site values file.
                       Apply it over target chart defaults, before the immutable
                       release overlay and invocation migration approvals.
  --dry-run            Validate and preview without deploying.
  --diagnostics-dir DIR
                       On Helm dry-run or upgrade failure, save the failed
                       command output in a new private directory. The output
                       may contain sensitive material.
  --approve-online-upgrade
                       Approve pending migrations for this target upgrade after
                       reviewing compatibility with all running consumers.
  --acknowledge-maintenance
                       Acknowledge that work is stopped, builds drained, backups
                       taken, and database consumers quiesced out of band.
  --kube-context CONTEXT --namespace NAMESPACE --helm-release RELEASE
  --release-source STORE
                       Explicit target (all four required). Published versions
                       and complete values only; preauthenticate the registry.
  -h, --help           Show this help.

Migration approvals default to false on every invocation. Choose at most one
approval mode; neither option performs compatibility review or workload drain.

Environment overrides:
  COYOTE_CLI           CLI executable (default: coyote on PATH)

Deployment uses the fetched release manifest's digest-pinned Helm reference.
Prerequisites: jq, release-store access, OCI registry authentication as needed,
and Kubernetes access.
USAGE
}

fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
log() { printf '\n==> %s\n' "$*" >&2; }

VERSION=''
SITE_VALUES=''
DIAGNOSTICS_DIR=''
DRY_RUN=false
ONLINE_UPGRADE_APPROVED=false
MAINTENANCE_ACKNOWLEDGED=false
explicit_context='' explicit_namespace='' explicit_release='' explicit_source=''
expected_manifest='' expected_values='' maintenance_state='' maintenance_intent='' replica_policy=''
while (($#)); do
  case "$1" in
    --version)
      (($# >= 2)) && [[ -n "$2" && "$2" != -* ]] || fail 'missing value for --version'
      [[ -z "$VERSION" ]] || fail 'specify --version only once'
      VERSION="$2"
      shift 2 ;;
    --values)
      (($# >= 2)) && [[ -n "$2" && "$2" != -* ]] || fail 'missing file for --values'
      [[ -z "$SITE_VALUES" ]] || fail 'specify --values only once'
      SITE_VALUES="$2"
      shift 2 ;;
    --diagnostics-dir)
      (($# >= 2)) && [[ -n "$2" && "$2" != -* ]] || fail 'missing directory for --diagnostics-dir'
      [[ -z "$DIAGNOSTICS_DIR" ]] || fail 'specify --diagnostics-dir only once'
      DIAGNOSTICS_DIR="$2"
      shift 2 ;;
    --dry-run) DRY_RUN=true; shift ;;
    --kube-context|--namespace|--helm-release|--release-source|--expected-manifest|--expected-values|--maintenance-state|--maintenance-intent|--replica-policy)
      (($# >= 2)) && [[ -n "$2" && "$2" != -* ]] || fail "missing value for $1"
      case "$1" in
        --kube-context) destination=explicit_context ;;
        --namespace) destination=explicit_namespace ;;
        --helm-release) destination=explicit_release ;;
        --release-source) destination=explicit_source ;;
        --expected-manifest) destination=expected_manifest ;;
        --expected-values) destination=expected_values ;;
        --maintenance-state) destination=maintenance_state ;;
        --maintenance-intent) destination=maintenance_intent ;;
        --replica-policy) destination=replica_policy ;;
      esac
      [[ -z "${!destination}" ]] || fail "specify $1 only once"
      printf -v "$destination" '%s' "$2"
      shift 2 ;;
    --approve-online-upgrade) ONLINE_UPGRADE_APPROVED=true; shift ;;
    --acknowledge-maintenance) MAINTENANCE_ACKNOWLEDGED=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) fail "unknown argument: $1 (see --help)" ;;
  esac
done
[[ -n "$explicit_context" && -n "$explicit_namespace" && -n "$explicit_release" && -n "$explicit_source" &&
  -n "$VERSION" && -n "$SITE_VALUES" ]] ||
  fail 'explicit deployment requires all target fields, a published version and replacement values'
[[ "$ONLINE_UPGRADE_APPROVED" == true && "$MAINTENANCE_ACKNOWLEDGED" == true ]] && fail 'choose either online upgrade approval or maintenance acknowledgement, not both'
[[ -f "$SITE_VALUES" && -r "$SITE_VALUES" && -s "$SITE_VALUES" ]] ||
  fail '--values requires a readable, nonempty regular file'

# shellcheck source=scripts/lib/coyote-deploy.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib/coyote-deploy.sh"
validate_release_version "$VERSION" || fail "unexpected release version: $VERSION"

retain_helm_diagnostics() {
  [[ -n "$DIAGNOSTICS_DIR" ]] || return 0
  if check_diagnostics_destination "$1" 2>/dev/null < "$WORK_DIR/$1"; then
    log "Helm diagnostics retained at: ${DIAGNOSTICS_PARENT%/}/$DIAGNOSTICS_NAME/$1"
  else
    log 'Could not retain Helm diagnostics safely; no existing files were overwritten'
  fi
}

if [[ -n "$expected_manifest$expected_values$maintenance_state$maintenance_intent$replica_policy" ]]; then
  [[ "$expected_manifest" =~ ^sha256:[a-f0-9]{64}$ && "$expected_values" =~ ^sha256:[a-f0-9]{64}$ &&
    "$ONLINE_UPGRADE_APPROVED" == false && "$replica_policy" =~ ^(stopped|held|approved)$ ]] || fail 'invalid maintenance deployment inputs'
  if [[ "$DRY_RUN" == false ]]; then
    [[ -n "$maintenance_state" && "$maintenance_intent" =~ ^[a-f0-9]{32}$ ]] || fail 'maintenance handoff required'
  fi
  if [[ "$MAINTENANCE_ACKNOWLEDGED" == true && "$replica_policy" != stopped ]]; then
    fail 'maintenance acknowledgement requires stopped workload configuration'
  fi
fi

if [[ -n "$DIAGNOSTICS_DIR" ]]; then
  prepare_diagnostics_destination "$DIAGNOSTICS_DIR"
fi

COYOTE_CLI="${COYOTE_CLI:-coyote}"
COYOTE_RELEASE_STORE="$explicit_source"
COYOTE_HELM_RELEASE="$explicit_release"
COYOTE_NAMESPACE="$explicit_namespace"
COYOTE_KUBE_CONTEXT="$explicit_context"
command -v "$COYOTE_CLI" >/dev/null || fail "CLI executable not found: $COYOTE_CLI"
for exe in helm kubectl jq; do command -v "$exe" >/dev/null || fail "$exe not found in PATH"; done
# Avoid leaving configuration (which may include secrets) in a world-readable /tmp file.
umask 077
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/coyote-deploy.XXXXXXXX")"
trap 'rm -rf -- "$WORK_DIR"' EXIT

VALUES_FILE="$WORK_DIR/site-values.yaml"
cat 2>/dev/null < "$SITE_VALUES" > "$VALUES_FILE" || fail 'could not snapshot --values file'
grep -Eq '^[[:space:]]*[^[:space:]#]' "$VALUES_FILE" || fail '--values file is empty'

[[ "$COYOTE_KUBE_CONTEXT" == "$(kubectl config current-context)" ]] || log "Using explicitly configured context: $COYOTE_KUBE_CONTEXT (current default differs)"

log "Preparing $COYOTE_HELM_RELEASE release $VERSION on $COYOTE_KUBE_CONTEXT / $COYOTE_NAMESPACE"

helm status "$COYOTE_HELM_RELEASE" --namespace "$COYOTE_NAMESPACE" --kube-context "$COYOTE_KUBE_CONTEXT" >/dev/null 2>&1 || \
  fail 'existing Helm release not accessible'

resolve_release_snapshot "$VERSION" "$COYOTE_RELEASE_STORE"

HELM_ARGS=(
  "$COYOTE_HELM_RELEASE" "$CHART_REF"
  --namespace "$COYOTE_NAMESPACE"
  --kube-context "$COYOTE_KUBE_CONTEXT"
  --reset-values
  --values "$VALUES_FILE"
  --values "$WORK_DIR/resolved.yaml"
  --set "migration.onlineUpgradeApproved=$ONLINE_UPGRADE_APPROVED"
  --set "migration.maintenanceAcknowledged=$MAINTENANCE_ACKNOWLEDGED"
)

if jq -e '(.compatibility.upgrade_from // "") == ""' "$MANIFEST" >/dev/null; then
  HELM_ARGS+=(--set-string compatibility.upgrade_from=)
fi

verify_snapshots() {
  [[ "$(coyote_sha256 "$MANIFEST")" == "$expected_manifest" &&
    "$(coyote_sha256 "$VALUES_FILE")" == "$expected_values" &&
    "$(coyote_sha256 "$WORK_DIR/resolved.yaml")" == "$resolved_digest" ]] || fail 'maintenance deployment snapshot changed or did not match approval'
}
if [[ -n "$replica_policy" ]]; then
  resolved_digest="$(coyote_sha256 "$WORK_DIR/resolved.yaml")"
  verify_snapshots
  if [[ "$replica_policy" != approved ]]; then
    for role in server frontend mcp worker; do
      HELM_ARGS+=(--set "$role.replicasManagedExternally=false")
      if [[ "$replica_policy" == stopped ]]; then HELM_ARGS+=(--set "$role.replicas=0"); fi
    done
  fi
fi

log 'Running Helm server-side dry run'
if ! helm upgrade "${HELM_ARGS[@]}" --dry-run=server --hide-secret > "$WORK_DIR/dry-run.txt" 2>&1; then
  retain_helm_diagnostics dry-run.txt
  fail 'Helm dry-run failed; no upgrade was performed (review values and chart validation in a protected session)'
fi
if ! grep -q 'DESCRIPTION: Dry run complete' "$WORK_DIR/dry-run.txt"; then
  retain_helm_diagnostics dry-run.txt
  fail 'Helm dry-run did not report completion'
fi
log 'Helm dry run succeeded'

if [[ "$DRY_RUN" == true ]]; then
  log "Preview successful: $VERSION. No Kubernetes upgrade was performed."
  exit 0
fi

log "Upgrading $COYOTE_HELM_RELEASE to $VERSION"
if [[ -n "$replica_policy" ]]; then
  verify_snapshots
  bash "$(dirname -- "${BASH_SOURCE[0]}")/maintain-coyote.sh" __handoff \
    "$maintenance_state" "$maintenance_intent" "$explicit_context" "$explicit_namespace" "$explicit_release" \
    "$VERSION" "$explicit_source" "$expected_manifest" "$expected_values" "$replica_policy" "$MAINTENANCE_ACKNOWLEDGED" ||
    fail 'maintenance handoff blocked; no Helm upgrade was performed'
  verify_snapshots
fi
if ! helm upgrade "${HELM_ARGS[@]}" --wait --timeout 15m > "$WORK_DIR/upgrade.txt" 2>&1; then
  retain_helm_diagnostics upgrade.txt
  fail 'Helm upgrade failed; inspect release status and migration state in a protected session'
fi

log 'Confirming deployment status'
helm status "$COYOTE_HELM_RELEASE" --namespace "$COYOTE_NAMESPACE" --kube-context "$COYOTE_KUBE_CONTEXT" >/dev/null 2>&1 ||
  fail 'could not confirm Helm release status'
log "Deployment successful: $VERSION"
log "Finished: $COYOTE_HELM_RELEASE $VERSION"

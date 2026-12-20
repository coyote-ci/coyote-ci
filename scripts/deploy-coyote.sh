#!/usr/bin/env bash
# Deploy a published Coyote product version, or publish a completed build and deploy it.
set -Eeuo pipefail
# shellcheck source=scripts/lib/coyote-deploy.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib/coyote-deploy.sh"

usage() {
  cat <<'USAGE'
Usage:
  ./deploy-coyote.sh --version 0.0.16
  ./deploy-coyote.sh --version 0.0.16 --values site-values.yaml --dry-run
  ./deploy-coyote.sh --build <build-uuid>
  ./deploy-coyote.sh --version 0.0.16 --dry-run

Options:
  --version VERSION    Deploy an already-published product release.
  --build UUID         Publish a completed generic build as a product release,
                       then deploy the version reported by the publisher.
  --values FILE        Replace live values with a complete site values file.
                       Apply it over target chart defaults, before the immutable
                       release overlay and invocation migration approvals.
  --dry-run            Validate and preview without deploying (NOTE: with
                       --build, publishing still occurs).
  --diagnostics-dir DIR
                       On Helm dry-run or upgrade failure, save the failed
                       command output in a new private directory. The output
                       may contain sensitive material.
  --force-conflicts    Allow Helm to take ownership of conflicting fields
                       during server-side apply (opt-in recovery only).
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
  COYOTE_CLI           CLI path (default: ./backend/tmp/coyote)
  COYOTE_SERVER        API URL (default: https://ci.coyote-ci.com)
  COYOTE_RELEASE_STORE Release store (default: gs://bryanchoate-coyote-ci-releases)
  COYOTE_CHART_REPO    Publication-only Helm OCI repository (default: oci://us-central1-docker.pkg.dev/bryanchoate/coyote-ci/charts/coyote-ci)
  COYOTE_HELM_RELEASE  Helm release name (default: coyote-ci)
  COYOTE_NAMESPACE     Helm namespace (default: coyote-ci)
  COYOTE_KUBE_CONTEXT  Kube context (default: gke_bryanchoate_us-central1_coyote-ci-autopilot)

Deployment uses the fetched release manifest's digest-pinned Helm reference;
COYOTE_CHART_REPO cannot override the chart selected for deployment.

Prerequisites: jq, release-store and Artifact Registry access, Helm registry
login, and Kubernetes access. --build also requires the Coyote API, a token,
and a complete generic application release.
USAGE
}

fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
log() { printf '\n==> %s\n' "$*" >&2; }

VERSION=''
BUILD=''
SITE_VALUES=''
DIAGNOSTICS_DIR=''
DRY_RUN=false
FORCE_CONFLICTS=false
ONLINE_UPGRADE_APPROVED=false
MAINTENANCE_ACKNOWLEDGED=false
explicit_context='' explicit_namespace='' explicit_release='' explicit_source=''
expected_manifest='' expected_values='' maintenance_state='' maintenance_intent='' replica_policy=''
while (($#)); do
  case "$1" in
    --version|--build)
      (($# >= 2)) || fail "missing value for $1"
      if [[ "$1" == --version ]]; then VERSION="$2"; else BUILD="$2"; fi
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
    --force-conflicts) FORCE_CONFLICTS=true; shift ;;
    --approve-online-upgrade) ONLINE_UPGRADE_APPROVED=true; shift ;;
    --acknowledge-maintenance) MAINTENANCE_ACKNOWLEDGED=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) fail "unknown argument: $1 (see --help)" ;;
  esac
done
[[ -n "$VERSION" && -n "$BUILD" ]] && fail 'use either --version or --build, not both'
[[ -n "$VERSION" || -n "$BUILD" ]] || { usage >&2; exit 2; }
[[ "$ONLINE_UPGRADE_APPROVED" == true && "$MAINTENANCE_ACKNOWLEDGED" == true ]] && fail 'choose either online upgrade approval or maintenance acknowledgement, not both'
if [[ -n "$SITE_VALUES" ]]; then
  [[ -f "$SITE_VALUES" && -r "$SITE_VALUES" && -s "$SITE_VALUES" ]] ||
    fail '--values requires a readable, nonempty regular file'
fi

retain_helm_diagnostics() {
  [[ -n "$DIAGNOSTICS_DIR" ]] || return 0
  if check_diagnostics_destination "$1" 2>/dev/null < "$WORK_DIR/$1"; then
    log "Helm diagnostics retained at: ${DIAGNOSTICS_PARENT%/}/$DIAGNOSTICS_NAME/$1"
  else
    log 'Could not retain Helm diagnostics safely; no existing files were overwritten'
  fi
}

explicit=false
if [[ -n "$explicit_context$explicit_namespace$explicit_release$explicit_source" ]]; then
  [[ -n "$explicit_context" && -n "$explicit_namespace" && -n "$explicit_release" && -n "$explicit_source" &&
    -n "$VERSION" && -n "$SITE_VALUES" && -z "$BUILD" && "$FORCE_CONFLICTS" == false ]] ||
    fail 'explicit deployment requires all target fields, a published version and replacement values, without force-conflicts'
  explicit=true
fi
if [[ -n "$expected_manifest$expected_values$maintenance_state$maintenance_intent$replica_policy" ]]; then
  [[ "$explicit" == true && "$expected_manifest" =~ ^sha256:[a-f0-9]{64}$ && "$expected_values" =~ ^sha256:[a-f0-9]{64}$ &&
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

COYOTE_CLI_ORIGINAL="${COYOTE_CLI:-}"
COYOTE_CLI="${COYOTE_CLI:-./backend/tmp/coyote}"
COYOTE_SERVER="${COYOTE_SERVER:-https://ci.coyote-ci.com}"
COYOTE_RELEASE_STORE="${COYOTE_RELEASE_STORE:-gs://bryanchoate-coyote-ci-releases}"
COYOTE_CHART_REPO="${COYOTE_CHART_REPO:-oci://us-central1-docker.pkg.dev/bryanchoate/coyote-ci/charts/coyote-ci}"
COYOTE_HELM_RELEASE="${COYOTE_HELM_RELEASE:-coyote-ci}"
COYOTE_NAMESPACE="${COYOTE_NAMESPACE:-coyote-ci}"
COYOTE_KUBE_CONTEXT="${COYOTE_KUBE_CONTEXT:-gke_bryanchoate_us-central1_coyote-ci-autopilot}"

if [[ "$explicit" == true ]]; then
  COYOTE_CLI="${COYOTE_CLI_ORIGINAL:-coyote}"
  COYOTE_RELEASE_STORE="$explicit_source"
  COYOTE_HELM_RELEASE="$explicit_release"
  COYOTE_NAMESPACE="$explicit_namespace"
  COYOTE_KUBE_CONTEXT="$explicit_context"
fi
command -v "$COYOTE_CLI" >/dev/null || fail "CLI executable not found: $COYOTE_CLI"
for exe in helm kubectl jq; do command -v "$exe" >/dev/null || fail "$exe not found in PATH"; done
if [[ -n "$BUILD" && "$COYOTE_CHART_REPO" != oci://*/coyote-ci ]]; then
  fail 'COYOTE_CHART_REPO must be an oci:// URL ending in /coyote-ci'
fi
# Avoid leaving configuration (which may include secrets) in a world-readable /tmp file.
umask 077
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/coyote-deploy.XXXXXXXX")"
trap 'rm -rf -- "$WORK_DIR"' EXIT

if [[ -n "$SITE_VALUES" ]]; then
  VALUES_FILE="$WORK_DIR/site-values.yaml"
  cat 2>/dev/null < "$SITE_VALUES" > "$VALUES_FILE" || fail 'could not snapshot --values file'
  grep -Eq '^[[:space:]]*[^[:space:]#]' "$VALUES_FILE" || fail '--values file is empty'
fi

[[ "$COYOTE_KUBE_CONTEXT" == "$(kubectl config current-context)" ]] || log "Using explicitly configured context: $COYOTE_KUBE_CONTEXT (current default differs)"

if [[ "$explicit" == false ]]; then
  gcloud auth print-access-token | helm registry login \
    -u oauth2accesstoken \
    --password-stdin \
    us-central1-docker.pkg.dev
fi

if [[ -n "$BUILD" ]]; then
  log "Publishing completed build $BUILD"
  # The publisher handles immutable release creation; do not manually push chart
  # or write manifest. Publishing is a side effect even when --dry-run is set.
  PUBLISH_OUTPUT="$WORK_DIR/publish.txt"
  if ! "$COYOTE_CLI" --server "$COYOTE_SERVER" --output human release publish-coyote \
      --build "$BUILD" \
      --helm-repository "$COYOTE_CHART_REPO" \
      --immutable-chart-tags-confirmed \
      --public-cli-archives \
      --release-source "$COYOTE_RELEASE_STORE" >"$PUBLISH_OUTPUT" 2>&1; then
    cat "$PUBLISH_OUTPUT" >&2
    fail 'publication failed; if the build was already published, deploy with --version instead'
  fi
  cat "$PUBLISH_OUTPUT"
  VERSION="$(sed -nE 's/^Published Coyote release ([^ ]+) \(sha256:[[:xdigit:]]+\).*$/\1/p' "$PUBLISH_OUTPUT" | head -n 1)"
  [[ -n "$VERSION" ]] || fail 'publisher succeeded but its output did not contain a version; inspect the output and use --version'
fi

validate_release_version "$VERSION" || fail "unexpected release version: $VERSION"
log "Preparing $COYOTE_HELM_RELEASE release $VERSION on $COYOTE_KUBE_CONTEXT / $COYOTE_NAMESPACE"

# Check that the release is installed before taking a snapshot of live values.
helm status "$COYOTE_HELM_RELEASE" --namespace "$COYOTE_NAMESPACE" --kube-context "$COYOTE_KUBE_CONTEXT" >/dev/null 2>&1 || \
  fail 'existing Helm release not accessible'

if [[ "$explicit" == true ]]; then
  resolve_release_snapshot "$VERSION" "$COYOTE_RELEASE_STORE"
else
  resolve_release_snapshot "$VERSION" "$COYOTE_RELEASE_STORE" "$COYOTE_SERVER"
fi

if [[ -z "$SITE_VALUES" ]]; then
  log 'Saving existing Helm values (including computed defaults)'
  VALUES_FILE="$WORK_DIR/live-values.yaml"
  helm get values "$COYOTE_HELM_RELEASE" \
    --namespace "$COYOTE_NAMESPACE" \
    --kube-context "$COYOTE_KUBE_CONTEXT" \
    --all --output yaml > "$VALUES_FILE" 2>/dev/null || fail 'could not obtain live Helm values'
  [[ -s "$VALUES_FILE" ]] || fail 'could not obtain live Helm values'
fi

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

if [[ -n "$SITE_VALUES" ]] && jq -e '(.compatibility.upgrade_from // "") == ""' "$MANIFEST" >/dev/null; then
  HELM_ARGS+=(--set-string compatibility.upgrade_from=)
fi

if [[ "$FORCE_CONFLICTS" == true ]]; then
  log 'WARNING: Helm may take ownership of conflicting fields from other field managers.'
  HELM_ARGS+=(--force-conflicts)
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

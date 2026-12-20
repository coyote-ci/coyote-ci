#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
temp_dir="$(mktemp -d)"
trap 'rm -rf "$temp_dir"' EXIT
mkdir "$temp_dir/bin"

cat >"$temp_dir/bin/gcloud" <<'EOF'
#!/usr/bin/env bash
[[ "$*" == 'auth print-access-token' ]] || exit 1
printf 'fixture-token\n'
EOF

cat >"$temp_dir/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == 'config current-context' ]]
printf '%s\n' "$COYOTE_KUBE_CONTEXT"
EOF

cat >"$temp_dir/bin/coyote" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$CLI_LOG"
if [[ " $* " == *' release publish-coyote '* ]]; then
  [[ " $* " == *' --public-cli-archives '* ]]
  printf 'Published Coyote release 0.0.16 (sha256:%064d)\n' 0
  exit 0
fi
[[ " $* " != *' --public-cli-archives '* ]]
operation=resolve
if [[ " $* " == *' release fetch '* ]]; then
  operation=fetch
  [[ "${TEST_FETCH_FAIL:-false}" == false ]] || exit 1
else
  [[ " $* " == *' release resolve '* ]]
fi
output=''
source=''
version=''
while (($#)); do
  case "$1" in
    --output) output="$2"; shift ;;
    --release-source) source="$2"; shift ;;
    --release|--version) version="$2"; shift ;;
  esac
  shift
done
[[ "$version" == 0.0.16 && -n "$output" ]]
if [[ "$operation" == fetch ]]; then
  [[ "$source" == "$COYOTE_RELEASE_STORE" ]]
  cp "$TEST_MANIFEST" "$output"
else
  [[ "$source" != "$COYOTE_RELEASE_STORE" ]]
  cmp "$source/releases/$version.json" "$TEST_MANIFEST"
  printf '%s\n' '{"release":{"version":"0.0.16","manifestDigest":"sha256:fixture"},"images":{"server":"registry/server@sha256:fixture"},"compatibility":{"schema_target":"76"}}' >"$output"
fi
EOF

cat >"$temp_dir/bin/helm" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  registry) [[ "${TEST_NO_REGISTRY:-false}" == false ]] && read -r token && [[ "$token" == fixture-token ]]; exit $? ;;
  status) exit 0 ;;
  get)
    [[ "$*" == *' --all --output yaml' ]]
    printf 'get values\n' >>"$GET_LOG"
    printf 'migration:\n  onlineUpgradeApproved: true\n  maintenanceAcknowledged: true\n'
    exit 0 ;;
  upgrade) ;;
  *) exit 1 ;;
esac
printf '%s\n' "$*" >>"$HELM_LOG"
[[ "$3" == "$EXPECTED_CHART_REFERENCE" ]]
[[ "${TEST_CHART_UNAVAILABLE:-false}" == false ]] || exit 1
dry_run=false
values_count=0
online_seen=false
maintenance_seen=false
reset=false
hide_secret=false
force=false
clear_range=false
while (($#)); do
  case "$1" in
    --version) echo 'mutable chart version selection is forbidden' >&2; exit 1 ;;
    --reset-values) reset=true ;;
    --values)
      [[ "$reset" == true ]]
      values_count=$((values_count + 1))
      case "$values_count" in
        1) site_values="$2" ;;
        2) release_values="$2" ;;
        *) exit 1 ;;
      esac
      shift ;;
    --set)
      [[ "$values_count" == 2 ]]
      case "$2" in
        "migration.onlineUpgradeApproved=$EXPECTED_ONLINE") online_seen=true ;;
        "migration.maintenanceAcknowledged=$EXPECTED_MAINTENANCE") maintenance_seen=true ;;
        *) exit 1 ;;
      esac
      shift ;;
    --dry-run=server) dry_run=true ;;
    --hide-secret) hide_secret=true ;;
    --force-conflicts) force=true ;;
    --set-string) [[ "$2" == compatibility.upgrade_from= ]]; clear_range=true; shift ;;
  esac
  shift
done
[[ "$online_seen" == true && "$maintenance_seen" == true ]]
[[ "$force" == "${EXPECTED_FORCE:-false}" ]]
if [[ -n "${TEST_SITE_VALUES:-}" ]]; then
  [[ ! -s "$GET_LOG" && "$site_values" != "$TEST_SITE_VALUES" && "$clear_range" == true ]]
  [[ "$(find "$site_values" -perm 0600 -print)" == "$site_values" ]]
  if ! jq -e 'type == "object"' "$site_values" >/dev/null 2>&1; then
    echo 'invalid values: fixture-sensitive-diagnostic' >&2
    exit 1
  fi
  jq -es '.[0] * .[1] | .server.replicas == 0 and .release.version == "0.0.16" and
    .release.manifestDigest == "sha256:fixture" and .images.server == "registry/server@sha256:fixture" and
    .compatibility.schema_target == "76"' "$site_values" "$release_values" >/dev/null
  if [[ "$dry_run" == true ]]; then
    cmp "$site_values" "$TEST_SITE_VALUES"
    cp "$site_values" "$SNAPSHOT_LOG"
    printf 'changed after validation\n' >"$TEST_SITE_VALUES"
  else
    cmp "$site_values" "$SNAPSHOT_LOG"
  fi
else
  [[ -s "$GET_LOG" && "$site_values" == */live-values.yaml && "$clear_range" == false ]]
fi
if [[ "$dry_run" == true ]]; then
  [[ "$hide_secret" == true ]]
  if [[ "${TEST_DRY_RUN_FAIL:-false}" == true ]]; then
    echo 'fixture-sensitive-diagnostic' >&2
    exit 1
  fi
  if [[ "${TEST_DRY_RUN_INCOMPLETE:-false}" == true ]]; then
    echo 'fixture-sensitive-diagnostic'
    exit 0
  fi
elif [[ "${TEST_UPGRADE_FAIL:-false}" == true ]]; then
  echo 'fixture-sensitive-diagnostic'
  echo 'fixture-sensitive-stderr' >&2
  exit 1
fi
if [[ "${TEST_SENSITIVE_SUCCESS:-false}" == true ]]; then echo 'fixture-sensitive-diagnostic'; fi
if [[ "$dry_run" == true ]]; then printf 'DESCRIPTION: Dry run complete\n'; fi
EOF
chmod +x "$temp_dir/bin/"*

export PATH="$temp_dir/bin:$PATH"
export COYOTE_CLI="$temp_dir/bin/coyote"
export COYOTE_SERVER=https://example.invalid
export COYOTE_RELEASE_STORE=gs://test-releases
export COYOTE_CHART_REPO=oci://example.invalid/charts/coyote-ci
export COYOTE_HELM_RELEASE=test-coyote COYOTE_NAMESPACE=test-coyote COYOTE_KUBE_CONTEXT=test-context
export CLI_LOG="$temp_dir/cli.log" HELM_LOG="$temp_dir/helm.log"
export GET_LOG="$temp_dir/get.log" SNAPSHOT_LOG="$temp_dir/snapshot.log"
export TEST_MANIFEST="$temp_dir/manifest.json"
chart_digest="sha256:$(printf '%064d' 1)"
export EXPECTED_CHART_REFERENCE="oci://manifest.example.invalid/release-charts/coyote-ci@$chart_digest"
jq -n --arg digest "$chart_digest" '{
  schema_version: 3, release: "0.0.16",
  helm: {name: "coyote-ci", repository: "oci://manifest.example.invalid/release-charts/coyote-ci", version: "0.0.16", digest: $digest}
}' >"$TEST_MANIFEST"

for source in version build; do
  for preview in true false; do
    for approval in none online maintenance; do
      args=("--$source" "0.0.16")
      if [[ "$source" == build ]]; then args=(--build test-build); fi
      if [[ "$preview" == true ]]; then args+=(--dry-run); fi
      export EXPECTED_ONLINE=false EXPECTED_MAINTENANCE=false
      case "$approval" in
        online) args+=(--approve-online-upgrade); EXPECTED_ONLINE=true ;;
        maintenance) args+=(--acknowledge-maintenance); EXPECTED_MAINTENANCE=true ;;
      esac
      : >"$HELM_LOG"
      : >"$CLI_LOG"
      : >"$GET_LOG"
      bash "$repo_root/scripts/deploy-coyote.sh" "${args[@]}" >"$temp_dir/output" 2>&1 || {
        cat "$temp_dir/output" >&2
        exit 1
      }
      expected_calls=2
      if [[ "$preview" == true ]]; then expected_calls=1; fi
      [[ "$(wc -l <"$HELM_LOG" | tr -d ' ')" == "$expected_calls" ]]
      [[ "$(grep -c ' release fetch ' "$CLI_LOG")" == 1 ]]
      [[ "$(wc -l <"$GET_LOG" | tr -d ' ')" == 1 ]]
      if [[ "$source" == build ]]; then
        [[ "$(grep -c ' release publish-coyote ' "$CLI_LOG")" == 1 ]]
      elif grep -q ' release publish-coyote ' "$CLI_LOG"; then
        echo 'version deployment attempted publication' >&2; exit 1
      fi
    done
  done
done

: >"$CLI_LOG"
: >"$HELM_LOG"
if bash "$repo_root/scripts/deploy-coyote.sh" --build test-build --approve-online-upgrade --acknowledge-maintenance >"$temp_dir/output" 2>&1; then
  echo 'conflicting migration approvals were accepted' >&2
  exit 1
fi
grep -q 'choose either online upgrade approval or maintenance acknowledgement' "$temp_dir/output"
[[ ! -s "$CLI_LOG" && ! -s "$HELM_LOG" ]]

valid_manifest="$TEST_MANIFEST"
for mutation in 'del(.helm)' '.helm.digest = "sha256:bad"' '.helm.repository = "oci://example.invalid/coyote-ci:0.0.16"' '.release = "0.0.17"'; do
  export TEST_MANIFEST="$temp_dir/invalid.json"
  jq "$mutation" "$valid_manifest" >"$TEST_MANIFEST"
  : >"$HELM_LOG"
  if bash "$repo_root/scripts/deploy-coyote.sh" --version 0.0.16 >"$temp_dir/output" 2>&1; then
    echo "invalid manifest was accepted: $mutation" >&2
    exit 1
  fi
  grep -q 'valid digest-pinned coyote-ci Helm descriptor' "$temp_dir/output"
  [[ ! -s "$HELM_LOG" ]]
done
export TEST_MANIFEST="$valid_manifest" EXPECTED_ONLINE=false EXPECTED_MAINTENANCE=false

: >"$HELM_LOG"
if TEST_FETCH_FAIL=true bash "$repo_root/scripts/deploy-coyote.sh" --version 0.0.16 >"$temp_dir/output" 2>&1; then
  echo 'failed manifest fetch was accepted' >&2
  exit 1
fi
[[ ! -s "$HELM_LOG" ]]

: >"$HELM_LOG"
if TEST_CHART_UNAVAILABLE=true bash "$repo_root/scripts/deploy-coyote.sh" --version 0.0.16 >"$temp_dir/output" 2>&1; then
  echo 'unavailable pinned chart was accepted' >&2
  exit 1
fi
[[ "$(wc -l <"$HELM_LOG" | tr -d ' ')" == 1 ]]
grep -q -- '--dry-run=server' "$HELM_LOG"

site_values="$temp_dir/site values.yaml"
site_fixture='{"server":{"replicas":0},"release":{"version":"0.0.99","manifestDigest":"site"},"images":{"server":"site:latest"},"compatibility":{"schema_target":"1","upgrade_from":"site"},"migration":{"onlineUpgradeApproved":true,"maintenanceAcknowledged":true}}'
for approval in none online maintenance; do
  args=(--version 0.0.16 --values "$site_values")
  export EXPECTED_ONLINE=false EXPECTED_MAINTENANCE=false EXPECTED_FORCE=false
  case "$approval" in
    online) args+=(--approve-online-upgrade); EXPECTED_ONLINE=true ;;
    maintenance) args+=(--acknowledge-maintenance --force-conflicts); EXPECTED_MAINTENANCE=true; EXPECTED_FORCE=true ;;
  esac
  printf '%s\n' "$site_fixture" >"$site_values"
  : >"$HELM_LOG"; : >"$CLI_LOG"; : >"$GET_LOG"
  TEST_SITE_VALUES="$site_values" bash "$repo_root/scripts/deploy-coyote.sh" "${args[@]}" >"$temp_dir/output" 2>&1 || {
    cat "$temp_dir/output" >&2
    exit 1
  }
  [[ ! -s "$GET_LOG" && "$(wc -l <"$HELM_LOG" | tr -d ' ')" == 2 ]]
  [[ "$(grep -c ' release fetch ' "$CLI_LOG")" == 1 && "$(grep -c ' release resolve ' "$CLI_LOG")" == 1 ]]
  ! grep -q ' release publish-coyote ' "$CLI_LOG" || exit 1
  sed -n '1s/ --dry-run=server --hide-secret$//p' "$HELM_LOG" >"$temp_dir/preview-args"
  sed -n '2s/ --wait --timeout 15m$//p' "$HELM_LOG" >"$temp_dir/upgrade-args"
  cmp "$temp_dir/preview-args" "$temp_dir/upgrade-args"
done

expect_failure() {
  local expected="$1"
  shift
  : >"$HELM_LOG"; : >"$CLI_LOG"; : >"$GET_LOG"
  if bash "$repo_root/scripts/deploy-coyote.sh" --version 0.0.16 "$@" >"$temp_dir/output" 2>&1; then
    echo "expected failure: $expected" >&2
    exit 1
  fi
  grep -q -- "$expected" "$temp_dir/output"
  [[ ! -s "$GET_LOG" ]]
  ! grep -q 'fixture-sensitive-' "$temp_dir/output" || exit 1
}

expect_failure 'missing file for --values' --values
expect_failure 'missing file for --values' --values --dry-run
expect_failure 'missing file for --values' --values ''
expect_failure 'specify --values only once' --values "$site_values" --values "$site_values"
expect_failure 'readable, nonempty regular file' --values "$temp_dir/absent"
expect_failure 'readable, nonempty regular file' --values "$temp_dir"
: >"$site_values"
expect_failure 'readable, nonempty regular file' --values "$site_values"
printf '  \n # comment only\n' >"$site_values"
expect_failure 'file is empty' --values "$site_values"
[[ ! -s "$HELM_LOG" && ! -s "$CLI_LOG" ]]

export EXPECTED_ONLINE=false EXPECTED_MAINTENANCE=false EXPECTED_FORCE=false
printf '{invalid values\n' >"$site_values"
TEST_SITE_VALUES="$site_values" expect_failure 'no upgrade was performed' --values "$site_values"
[[ "$(wc -l <"$HELM_LOG" | tr -d ' ')" == 1 ]]
printf '%s\n' "$site_fixture" >"$site_values"
TEST_SITE_VALUES="$site_values" TEST_DRY_RUN_FAIL=true expect_failure 'no upgrade was performed' --values "$site_values"
[[ "$(wc -l <"$HELM_LOG" | tr -d ' ')" == 1 ]]

mkdir "$temp_dir/work" "$temp_dir/unsafe"
chmod g+w "$temp_dir/unsafe"
export TMPDIR="$temp_dir/work"
diagnostics_dir="$temp_dir/diagnostics with spaces"

assert_diagnostics() {
  local filename="$1"
  local physical_dir
  physical_dir="$(cd -P "$diagnostics_dir" && pwd -P)"
  [[ "$(find "$diagnostics_dir" -type d -perm 0700 -print)" == "$diagnostics_dir" ]]
  [[ "$(find "$diagnostics_dir" ! -path "$diagnostics_dir" -print)" == "$diagnostics_dir/$filename" ]]
  [[ "$(find "$diagnostics_dir/$filename" -type f -perm 0600 -print)" == "$diagnostics_dir/$filename" ]]
  grep -q 'fixture-sensitive-diagnostic' "$diagnostics_dir/$filename"
  grep -Fq "Helm diagnostics retained at: $physical_dir/$filename" "$temp_dir/output"
  [[ -z "$(ls -A "$TMPDIR")" ]]
}

printf '%s\n' "$site_fixture" >"$site_values"
TEST_SITE_VALUES="$site_values" TEST_DRY_RUN_FAIL=true expect_failure 'no upgrade was performed' --values "$site_values"
[[ -z "$(ls -A "$TMPDIR")" ]]
! grep -q 'diagnostics retained' "$temp_dir/output" || exit 1

printf '%s\n' "$site_fixture" >"$site_values"
TEST_SITE_VALUES="$site_values" TEST_DRY_RUN_FAIL=true expect_failure 'no upgrade was performed' --values "$site_values" --diagnostics-dir "$diagnostics_dir"
assert_diagnostics dry-run.txt
[[ "$(wc -l <"$HELM_LOG" | tr -d ' ')" == 1 ]]

expect_failure 'requires a new path' --diagnostics-dir "$diagnostics_dir"
grep -q 'fixture-sensitive-diagnostic' "$diagnostics_dir/dry-run.txt"
expect_failure 'requires a new path' --diagnostics-dir "$site_values"
ln -s "$temp_dir/absent" "$temp_dir/dangling"
expect_failure 'requires a new path' --diagnostics-dir "$temp_dir/dangling"
expect_failure 'requires a new path' --diagnostics-dir "$temp_dir/unsafe/diagnostics"
expect_failure 'missing directory for --diagnostics-dir' --diagnostics-dir --dry-run
expect_failure 'specify --diagnostics-dir only once' --diagnostics-dir "$temp_dir/first" --diagnostics-dir "$temp_dir/second"
[[ ! -s "$HELM_LOG" && ! -s "$CLI_LOG" ]]

diagnostics_dir="$temp_dir/incomplete"
printf '%s\n' "$site_fixture" >"$site_values"
TEST_SITE_VALUES="$site_values" TEST_DRY_RUN_INCOMPLETE=true expect_failure 'did not report completion' --values "$site_values" --diagnostics-dir "$diagnostics_dir"
assert_diagnostics dry-run.txt

diagnostics_dir="$temp_dir/upgrade-failure"
printf '%s\n' "$site_fixture" >"$site_values"
TEST_SITE_VALUES="$site_values" TEST_UPGRADE_FAIL=true expect_failure 'Helm upgrade failed' --values "$site_values" --diagnostics-dir "$diagnostics_dir"
assert_diagnostics upgrade.txt
grep -q 'fixture-sensitive-stderr' "$diagnostics_dir/upgrade.txt"
[[ "$(wc -l <"$HELM_LOG" | tr -d ' ')" == 2 ]]

diagnostics_dir="$temp_dir/success"
for preview in true false; do
  args=(--version 0.0.16 --values "$site_values" --diagnostics-dir "$diagnostics_dir")
  if [[ "$preview" == true ]]; then args+=(--dry-run); fi
  printf '%s\n' "$site_fixture" >"$site_values"
  TEST_SITE_VALUES="$site_values" TEST_SENSITIVE_SUCCESS=true bash "$repo_root/scripts/deploy-coyote.sh" "${args[@]}" >"$temp_dir/output" 2>&1
  [[ ! -e "$diagnostics_dir" && -z "$(ls -A "$TMPDIR")" ]]
  ! grep -q 'fixture-sensitive-' "$temp_dir/output" || exit 1
done

printf '%s\n' "$site_fixture" > "$site_values"
: > "$CLI_LOG"
: > "$HELM_LOG"
TEST_NO_REGISTRY=true TEST_SITE_VALUES="$site_values" bash "$repo_root/scripts/deploy-coyote.sh" \
  --kube-context explicit-context --namespace explicit-ns --helm-release explicit-release \
  --release-source "$COYOTE_RELEASE_STORE" --version 0.0.16 --values "$site_values" --dry-run > "$temp_dir/output" 2>&1
grep -q 'upgrade explicit-release .*--namespace explicit-ns --kube-context explicit-context' "$HELM_LOG"
if grep -Eq -- '--server|publish' "$CLI_LOG"; then exit 1; fi
echo 'Deploy replacement values, migration approval, explicit target, chart identity, and diagnostics tests passed'
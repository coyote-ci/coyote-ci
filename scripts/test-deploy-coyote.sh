#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
temp_dir="$(mktemp -d)"
trap 'rm -rf "$temp_dir"' EXIT
mkdir "$temp_dir/bin"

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
[[ "$1" == release ]]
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
  status) exit 0 ;;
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
    --force-conflicts) exit 1 ;;
    --set-string) [[ "$2" == compatibility.upgrade_from= ]]; clear_range=true; shift ;;
  esac
  shift
done
[[ "$online_seen" == true && "$maintenance_seen" == true ]]
[[ "$site_values" != "$TEST_SITE_VALUES" && "$clear_range" == true ]]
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
unset COYOTE_CLI
export COYOTE_RELEASE_STORE=gs://test-releases
export COYOTE_HELM_RELEASE=test-coyote COYOTE_NAMESPACE=test-coyote COYOTE_KUBE_CONTEXT=test-context
export CLI_LOG="$temp_dir/cli.log" HELM_LOG="$temp_dir/helm.log"
export SNAPSHOT_LOG="$temp_dir/snapshot.log"
export TEST_MANIFEST="$temp_dir/manifest.json"
chart_digest="sha256:$(printf '%064d' 1)"
export EXPECTED_CHART_REFERENCE="oci://manifest.example.invalid/release-charts/coyote-ci@$chart_digest"
jq -n --arg digest "$chart_digest" '{
  schema_version: 3, release: "0.0.16",
  helm: {name: "coyote-ci", repository: "oci://manifest.example.invalid/release-charts/coyote-ci", version: "0.0.16", digest: $digest}
}' >"$TEST_MANIFEST"

script="$repo_root/scripts/deploy-coyote.sh"
target=(--kube-context test-context --namespace test-coyote --helm-release test-coyote --release-source "$COYOTE_RELEASE_STORE")
site_values="$temp_dir/site values.yaml"
site_fixture='{"server":{"replicas":0},"release":{"version":"0.0.99","manifestDigest":"site"},"images":{"server":"site:latest"},"compatibility":{"schema_target":"1","upgrade_from":"site"},"migration":{"onlineUpgradeApproved":true,"maintenanceAcknowledged":true}}'
printf '%s\n' "$site_fixture" >"$site_values"

deploy() { bash "$script" "${target[@]}" --version 0.0.16 "$@"; }

expect_early_failure() {
  local expected="$1"
  shift
  if PATH=/nonexistent /bin/bash "$script" "$@" >"$temp_dir/output" 2>&1; then
    echo "expected early failure: $expected" >&2
    exit 1
  fi
  [[ "$(<"$temp_dir/output")" == "ERROR: $expected" ]]
}

expect_early_failure 'unknown argument: --build (see --help)' "${target[@]}" --values "$site_values" --build test-build --dry-run
expect_early_failure 'choose either online upgrade approval or maintenance acknowledgement, not both' \
  "${target[@]}" --version 0.0.16 --values "$site_values" --approve-online-upgrade --acknowledge-maintenance
complete_args=("${target[@]}" --version 0.0.16 --values "$site_values")
for ((index=0; index<${#complete_args[@]}; index+=2)); do
  expect_early_failure 'explicit deployment requires all target fields, a published version and replacement values' \
    "${complete_args[@]:0:index}" "${complete_args[@]:index+2}"
done
expect_early_failure 'missing value for --version' "${target[@]}" --values "$site_values" --version --dry-run
expect_early_failure 'specify --version only once' "${complete_args[@]}" --version 0.0.17

valid_manifest="$TEST_MANIFEST"
for mutation in 'del(.helm)' '.helm.digest = "sha256:bad"' '.helm.repository = "oci://example.invalid/coyote-ci:0.0.16"' '.release = "0.0.17"'; do
  export TEST_MANIFEST="$temp_dir/invalid.json"
  jq "$mutation" "$valid_manifest" >"$TEST_MANIFEST"
  : >"$HELM_LOG"
  if deploy --values "$site_values" >"$temp_dir/output" 2>&1; then
    echo "invalid manifest was accepted: $mutation" >&2
    exit 1
  fi
  grep -q 'valid digest-pinned coyote-ci Helm descriptor' "$temp_dir/output"
  [[ ! -s "$HELM_LOG" ]]
done
export TEST_MANIFEST="$valid_manifest" EXPECTED_ONLINE=false EXPECTED_MAINTENANCE=false

: >"$HELM_LOG"
if TEST_FETCH_FAIL=true deploy --values "$site_values" >"$temp_dir/output" 2>&1; then
  echo 'failed manifest fetch was accepted' >&2
  exit 1
fi
[[ ! -s "$HELM_LOG" ]]

: >"$HELM_LOG"
if TEST_CHART_UNAVAILABLE=true deploy --values "$site_values" >"$temp_dir/output" 2>&1; then
  echo 'unavailable pinned chart was accepted' >&2
  exit 1
fi
[[ "$(wc -l <"$HELM_LOG" | tr -d ' ')" == 1 ]]
grep -q -- '--dry-run=server' "$HELM_LOG"

for approval in none online maintenance; do
  args=(--values "$site_values")
  export EXPECTED_ONLINE=false EXPECTED_MAINTENANCE=false
  case "$approval" in
    online) args+=(--approve-online-upgrade); EXPECTED_ONLINE=true ;;
    maintenance) args+=(--acknowledge-maintenance); EXPECTED_MAINTENANCE=true ;;
  esac
  printf '%s\n' "$site_fixture" >"$site_values"
  : >"$HELM_LOG"; : >"$CLI_LOG"
  TEST_SITE_VALUES="$site_values" deploy "${args[@]}" >"$temp_dir/output" 2>&1 || {
    cat "$temp_dir/output" >&2
    exit 1
  }
  [[ "$(wc -l <"$HELM_LOG" | tr -d ' ')" == 2 ]]
  [[ "$(grep -c '^release fetch ' "$CLI_LOG")" == 1 && "$(grep -c '^release resolve ' "$CLI_LOG")" == 1 ]]
  ! grep -q ' release publish-coyote ' "$CLI_LOG" || exit 1
  sed -n '1s/ --dry-run=server --hide-secret$//p' "$HELM_LOG" >"$temp_dir/preview-args"
  sed -n '2s/ --wait --timeout 15m$//p' "$HELM_LOG" >"$temp_dir/upgrade-args"
  cmp "$temp_dir/preview-args" "$temp_dir/upgrade-args"
done

expect_failure() {
  local expected="$1"
  shift
  : >"$HELM_LOG"; : >"$CLI_LOG"
  if deploy "$@" >"$temp_dir/output" 2>&1; then
    echo "expected failure: $expected" >&2
    exit 1
  fi
  grep -q -- "$expected" "$temp_dir/output"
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

export EXPECTED_ONLINE=false EXPECTED_MAINTENANCE=false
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

printf '%s\n' "$site_fixture" >"$site_values"
expect_failure 'requires a new path' --values "$site_values" --diagnostics-dir "$diagnostics_dir"
grep -q 'fixture-sensitive-diagnostic' "$diagnostics_dir/dry-run.txt"
expect_failure 'requires a new path' --values "$site_values" --diagnostics-dir "$site_values"
ln -s "$temp_dir/absent" "$temp_dir/dangling"
expect_failure 'requires a new path' --values "$site_values" --diagnostics-dir "$temp_dir/dangling"
expect_failure 'requires a new path' --values "$site_values" --diagnostics-dir "$temp_dir/unsafe/diagnostics"
expect_failure 'missing directory for --diagnostics-dir' --values "$site_values" --diagnostics-dir --dry-run
expect_failure 'specify --diagnostics-dir only once' --values "$site_values" --diagnostics-dir "$temp_dir/first" --diagnostics-dir "$temp_dir/second"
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
  args=(--values "$site_values" --diagnostics-dir "$diagnostics_dir")
  if [[ "$preview" == true ]]; then args+=(--dry-run); fi
  printf '%s\n' "$site_fixture" >"$site_values"
  TEST_SITE_VALUES="$site_values" TEST_SENSITIVE_SUCCESS=true deploy "${args[@]}" >"$temp_dir/output" 2>&1
  [[ ! -e "$diagnostics_dir" && -z "$(ls -A "$TMPDIR")" ]]
  ! grep -q 'fixture-sensitive-' "$temp_dir/output" || exit 1
done

printf '%s\n' "$site_fixture" > "$site_values"
: > "$CLI_LOG"
: > "$HELM_LOG"
TEST_SITE_VALUES="$site_values" bash "$script" \
  --kube-context explicit-context --namespace explicit-ns --helm-release explicit-release \
  --release-source "$COYOTE_RELEASE_STORE" --version 0.0.16 --values "$site_values" --dry-run > "$temp_dir/output" 2>&1
grep -q 'upgrade explicit-release .*--namespace explicit-ns --kube-context explicit-context' "$HELM_LOG"
if grep -Eq -- '--server|publish' "$CLI_LOG"; then exit 1; fi
echo 'Deploy replacement values, migration approval, explicit target, chart identity, and diagnostics tests passed'
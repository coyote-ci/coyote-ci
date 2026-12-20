# shellcheck shell=bash disable=SC2034,SC2119,SC2120
validate_release_version() {
  [[ "$1" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]]
}

coyote_sha256() {
  local digest
  digest="$(openssl dgst -sha256 -r < "$1")" || return
  digest="${digest%% *}"
  [[ "$digest" =~ ^[a-f0-9]{64}$ ]] || return 1
  printf 'sha256:%s\n' "$digest"
}

resolve_release_snapshot() {
  local version="$1" source="$2"
  local cli=("$COYOTE_CLI")
  if (($# == 3)); then cli+=(--server "$3"); fi
  log 'Fetching immutable product release manifest'
  local snapshot="$WORK_DIR/release-store"
  mkdir -p "$snapshot/releases" || return
  MANIFEST="$snapshot/releases/$version.json"
  "${cli[@]}" release fetch --version "$version" --release-source "$source" --output "$MANIFEST" || return
  [[ -s "$MANIFEST" ]] || fail 'release fetch did not write its manifest'

  log 'Resolving immutable product release image references from the fetched manifest'
  "${cli[@]}" release resolve --release "$version" --release-source "$snapshot" --output "$WORK_DIR/resolved.yaml" || return
  [[ -s "$WORK_DIR/resolved.yaml" ]] || fail 'release resolve did not write its overlay'

  CHART_REF="$(jq -er --arg version "$version" '
    select(.schema_version == 3 and .release == $version and .helm.name == "coyote-ci")
    | select(.helm.repository | strings | test("^oci://[^[:space:]@?#]+/coyote-ci$"))
    | select(.helm.digest | strings | test("^sha256:[a-f0-9]{64}$"))
    | .helm.repository + "@" + .helm.digest
  ' "$MANIFEST")" || fail 'release manifest does not contain a valid digest-pinned coyote-ci Helm descriptor'
}

check_diagnostics_destination() (
  CDPATH='' cd -P -- "$DIAGNOSTICS_PARENT" || return 1
  [[ "$PWD" == "$DIAGNOSTICS_PARENT" && -O . && -w . &&
    "$(find . -prune ! -perm -020 ! -perm -002 -print)" == . &&
    ! -e "$DIAGNOSTICS_NAME" && ! -L "$DIAGNOSTICS_NAME" ]] || return 1
  if (($#)); then
    mkdir -m 700 -- "$DIAGNOSTICS_NAME" || return 1
    umask 077
    set -o noclobber
    cat > "$DIAGNOSTICS_NAME/$1"
  fi
)

prepare_diagnostics_destination() {
  local path="$1"
  [[ "$path" != */ && ! "$path" =~ [[:cntrl:]] ]] ||
    fail '--diagnostics-dir requires a new directory path without a trailing slash or control characters'
  DIAGNOSTICS_NAME="${path##*/}"
  if ! DIAGNOSTICS_PARENT="$(CDPATH='' cd -P -- "$(dirname -- "$path")" 2>/dev/null && pwd -P)" ||
    [[ "$DIAGNOSTICS_PARENT" =~ [[:cntrl:]] ]] || ! check_diagnostics_destination 2>/dev/null; then
    fail '--diagnostics-dir requires a new path in an operator-owned parent not writable by group or others'
  fi
}
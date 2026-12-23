#!/usr/bin/env bash
set -euo pipefail
export repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
real_docker=$(command -v docker)
scratch=$(mktemp -d "${TMPDIR:-/tmp}/coyote-installer-XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
cd "$scratch"
mkdir bin
export FIXTURE="$scratch/manifest.json" PATH="$scratch/bin:$PATH"
cat > bin/curl <<'SH'
#!/bin/sh
while [ "$#" -gt 3 ]; do shift; done
case "$1" in
  */releases/1.2.3.json) cp "$FIXTURE" "$3";;
  https://raw.githubusercontent.com/coyote-ci/coyote-ci/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/*)
    [ "${FAIL_ASSETS:-}" != yes ] || exit 22
    cp "$repo/${1#*/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/}" "$3";;
  *) exit 1;;
esac
SH
cat > bin/docker <<'SH'
#!/bin/sh
case "$*" in 'buildx imagetools inspect --raw '*@sha256:*) ;; *) exit 1;; esac
printf '{"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"platform":{"os":"linux","architecture":"amd64"}},{"platform":{"os":"linux","architecture":"%s"}}]}\n' "${TEST_ARCH:-arm64}"
SH
chmod +x bin/*
jq -n --arg digest "$(printf '%064d' 1)" '
  {commit:("a"*40),created_at:"2026-01-01T00:00:00Z"} as $source |
  {release:"1.2.3",schema_version:3,assembly:{build_id:"1",source:$source},
   components:(["frontend","worker","server","mcp","migrate"]|map({key:.,value:{version:"1.2.3",image:("registry.example/"+.+"@sha256:"+$digest),build:{id:"1",source:$source}}})|from_entries),
   helm:{name:"coyote-ci",version:"1.2.3",repository:"oci://registry.example/charts/coyote-ci",digest:("sha256:"+$digest)},
   compatibility:{maintenance:"active",schema_target:"123"},
   cli_artifacts:{"linux-arm64":{filename:"coyote_linux_arm64.tar.gz",url:"https://example.org/coyote_linux_arm64.tar.gz",size:1,sha256:$digest,build_id:"1"}}}' > good.json
install_release() { sh "$repo/deploy/compose/install-assets.sh" 1.2.3; }
for invalid in 'del(.components.worker)' '.release="2.0.0"' '.components.server.image="example.org/server:latest"' '.assembly.source.commit="main"' '.compatibility.schema_target="0"'; do
  jq "$invalid" good.json > "$FIXTURE"
  if install_release 2>/dev/null || [[ -e releases/1.2.3 ]]; then exit 1; fi
done
cp good.json "$FIXTURE"
if TEST_ARCH=386 install_release 2>/dev/null || FAIL_ASSETS=yes install_release 2>/dev/null; then exit 1; fi
install_release
cmp good.json releases/1.2.3/manifest.json
R=$scratch/releases/1.2.3
SITE=$scratch/site
cmp "$repo/deploy/compose/keyring.yml" "$R/keyring.yml"
sh "$R/install-assets.sh" init
grep -Eq '^[0-9a-f]{64}$' site/secrets/push_event
tree=https://github.com/coyote-ci/coyote-ci/blob/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
links=$(grep -Eo '\]\([^)]+\)' "$R/single-host-compose.md")
while IFS= read -r link; do
  target=${link:2:${#link}-3}
  [[ $target == "$tree/"* ]] || exit 1
  path=${target#"$tree/"}
  [[ -f "$repo/${path%%#*}" ]] || exit 1
  if [[ $path == *'#'* ]]; then
    sed -nE 's/^#+ (.*)$/\1/p' "$repo/${path%%#*}" | tr '[:upper:] ' '[:lower:]-' | tr -d '.,' | grep -Fx "${path#*#}" >/dev/null
  fi
done <<< "$links"
walkthrough_wrapper() {
  awk -v heading="$1" '$0 == heading {section=1; next} section && /^### / {exit}
    section && /^COYOTE_COMPOSE_PROJECT=/ {body=1} body {print} body && /^\)$/ {exit}' \
    "$R/single-host-compose.md"
}
walkthrough_wrapper '### Start local evaluation' > dc.sh
test -s dc.sh
docker() {
  [[ "$1" == compose && "$*" == *' config --format json' ]] || return 1
  "$real_docker" "$@"
}
unset COYOTE_COMPOSE_PROJECT
source ./dc.sh
export MIGRATION_SCHEMA_TARGET=999
evaluation_site=$SITE
dc --profile mcp config --format json > evaluation.json
jq -e --slurpfile manifest good.json --arg site "$SITE" '
  .name=="coyote" and .services.server.environment.AUTH_MODE=="disabled" and
  (.services.frontend.ports[0].published|tostring)=="3000" and
  .services.worker.environment.WORKER_EXECUTION_WORKSPACE_ROOT==($site+"/workspaces") and
  all(.secrets[]; .file|startswith($site+"/secrets/")) and
  (.services as $services | all($manifest[0].components|to_entries[]; $services[.key].image==.value.image)) and
  .services.migrate.environment.MIGRATION_SCHEMA_TARGET==$manifest[0].compatibility.schema_target' evaluation.json >/dev/null
walkthrough_wrapper '### Start privately and verify' > dc-auth.sh
test -s dc-auth.sh
(
  mkdir coyote-auth-install
  cd coyote-auth-install
  sh "$R/install-assets.sh" init
  sed 's/^WEB_PORT=3000$/WEB_PORT=3001/' site/site.env > site/site.env.port
  mv site/site.env.port site/site.env
  unset COYOTE_COMPOSE_PROJECT
  source ../dc-auth.sh
  for secret in database_url postgres_password session push_event; do
    test -s "$SITE/secrets/$secret"
    if cmp -s "$evaluation_site/secrets/$secret" "$SITE/secrets/$secret"; then exit 1; fi
  done
  export SITE_DIR="$evaluation_site" WORKSPACE_ROOT="$evaluation_site/workspaces" WEB_PORT=3000
  dc config --format json | jq -e --slurpfile evaluation ../evaluation.json --arg site "$SITE" '
      .name=="coyote-auth" and .services.server.environment.AUTH_MODE=="oidc" and
      .services.frontend.ports[0].host_ip=="127.0.0.1" and
      (.services.frontend.ports[0].published|tostring)=="3001" and
      (.services|has("db")) and
      .services.worker.environment.WORKER_EXECUTION_WORKSPACE_ROOT==($site+"/workspaces") and
      any(.services.worker.volumes[]; .source==($site+"/workspaces") and .source==.target) and
      all(.secrets[]; .file|startswith($site+"/secrets/")) and
      ([$evaluation[0].volumes[].name] as $used | all(.volumes[]; .name as $name | ($used|index($name))==null)) and
      (.volumes|keys)==($evaluation[0].volumes|keys)' >/dev/null
  COYOTE_COMPOSE_PROJECT=coyote-proxy DB_OVERLAY= AUTH_OVERLAY="$R/header.yml" TRUSTED_PROXY_NETWORK=coyote-private-proxy \
    dc --profile mcp config --format json | jq -e --slurpfile manifest ../good.json '
      .services as $services | .name=="coyote-proxy" and ($services|has("db")|not) and ($services|has("mcp")) and
      $services.server.environment.AUTH_MODE=="header" and
      ($services.frontend.ports//[]|length)==0 and
      all($manifest[0].components|to_entries[]; $services[.key].image==.value.image) and
      $services.migrate.environment.MIGRATION_SCHEMA_TARGET==$manifest[0].compatibility.schema_target' >/dev/null
)
printf 'Passed packaged evaluation and authenticated walkthrough isolation checks.\n'
[[ $(wc -l < releases/1.2.3/release.env) -eq 6 ]]
if install_release 2>/dev/null; then exit 1; fi
printf 'Passed release lock, exact commit, negative input, partial download and overwrite checks.\n'

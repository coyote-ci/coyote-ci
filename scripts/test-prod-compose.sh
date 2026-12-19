#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export SITE_DIR=/tmp/coyote-structural WORKSPACE_ROOT=/tmp/coyote-structural/workspaces TRUSTED_PROXY_NETWORK=coyote-private-proxy
export MIGRATION_SCHEMA_TARGET=76
digest=$(printf '%064d' 1)
for component in SERVER FRONTEND WORKER MIGRATE MCP; do export "COYOTE_${component}_IMAGE=example.org/$component@sha256:$digest"; done
for database in external bundled; do
  for auth in application deployment recovery recovery-no-keyring header evaluation; do
    for profile in off on; do
      args=(-p coyote-structural -f docker-compose.prod.yml)
      [[ $database != bundled ]] || args+=(-f deploy/compose/postgres.yml)
      case "$auth" in
        application|recovery) args+=(-f deploy/compose/keyring.yml) ;;
        header|evaluation) args+=(-f "deploy/compose/$auth.yml") ;;
      esac
      [[ $profile == off ]] || args+=(--profile mcp)
      policy=${auth%-no-keyring}
      [[ $auth != header && $auth != evaluation ]] || policy=
      BOOTSTRAP_ADMIN_EMAILS=operator@example.invalid COYOTE_APPLICATION_CONFIG_MODE="$policy" COYOTE_APPLICATION_CONFIG_EPOCH=2 \
        COYOTE_PUBLIC_URL=https://site.example docker compose --env-file /dev/null "${args[@]}" config --format json | jq -e --arg db "$database" --arg auth "$auth" --arg profile "$profile" --arg policy "$policy" '
        .services as $s | .name=="coyote-structural" and
        (($s|has("db"))==($db=="bundled")) and (($s|has("mcp"))==($profile=="on")) and
        (if $db=="bundled" then $s.migrate.depends_on.db.condition=="service_healthy" else true end) and
        all($s[]; .build==null and .container_name==null) and
        all($s|to_entries[]|select(.key!="frontend"); (.value.ports//[]|length)==0) and
        (if $auth=="header" then ($s.frontend.ports//[]|length)==0 else ($s.frontend.ports|length)==1 and $s.frontend.ports[0].host_ip=="127.0.0.1" end) and
        ($s.server.environment.AUTH_MODE==(if $auth=="evaluation" then "disabled" elif $auth=="header" then "header" else "oidc" end)) and
        ($s.server.environment.COYOTE_APPLICATION_CONFIG_MODE==$policy) and
        (($s.server.environment.BOOTSTRAP_ADMIN_EMAILS // "")== (if $auth=="header" then "operator@example.invalid" else "" end)) and
        ([$s.server.secrets[].source]|sort)==(if $auth=="application" or $auth=="recovery" then ["application_keyring","database_url","local_auth_recovery","push_event","session"] elif $policy!="" then ["database_url","local_auth_recovery","push_event","session"] else ["database_url","push_event"] end) and
        (if $policy!="" then
          $s.server.environment.COYOTE_LOCAL_AUTH_RECOVERY_FILE=="/run/secrets/local_auth_recovery" and .secrets.local_auth_recovery.file=="/tmp/coyote-structural/secrets/local-auth-recovery.yaml" and
          $s.server.environment.SESSION_SECRET_FILE=="/run/secrets/session"
        else ($s.server.environment|has("COYOTE_LOCAL_AUTH_RECOVERY_FILE") or has("SESSION_SECRET_FILE")|not) and (.secrets|has("local_auth_recovery")|not) end) and
        (if $auth=="application" or $auth=="recovery" then
          $s.server.environment.COYOTE_APPLICATION_CONFIG_KEYRING_FILE=="/run/secrets/application_keyring" and .secrets.application_keyring.file=="/tmp/coyote-structural/secrets/application-keyring.yaml"
        else ($s.server.environment|has("COYOTE_APPLICATION_CONFIG_KEYRING_FILE")|not) end) and
        all($s[]; all((.environment // {})|keys[]; test("^(OIDC_|SESSION_COOKIE_SECURE$|COYOTE_AUTH_PROVIDER_RECOVERY_FILE$)")|not)) and
        all($s|to_entries[]|select(.key!="server"); all(.value.secrets[]?; .source!="local_auth_recovery" and .source!="application_keyring")) and
        ([$s|to_entries[]|select(any(.value.secrets[]?; .source=="push_event"))|.key]==["server"]) and
        all($s|to_entries[]|select(.key=="server" or .key=="worker" or .key=="mcp"); .value.depends_on.migrate.condition=="service_completed_successfully") and
        $s.migrate.environment.MIGRATION_SCHEMA_TARGET=="76" and $s.worker.environment.WORKER_MOUNT_DOCKER_SOCKET=="false" and
        any($s.worker.volumes[]; .type=="bind" and .source==.target and .target==$s.worker.environment.WORKER_EXECUTION_WORKSPACE_ROOT) and
        ([$s|to_entries[]|select(any(.value.volumes[]?;.target=="/var/run/docker.sock"))|.key]==["worker"])' >/dev/null
    done
  done
done
if env -u COYOTE_MIGRATE_IMAGE docker compose --env-file /dev/null -f docker-compose.prod.yml config --quiet 2>/dev/null; then exit 1; fi
printf 'Passed 24 database/auth/MCP render combinations and missing-image rejection.\n'
BOOTSTRAP_ADMIN_EMAILS=operator@example.invalid SESSION_SECRET=synthetic-compose-fixture \
  COYOTE_PUBLIC_URL=https://site.example docker compose --env-file /dev/null -f docker-compose.yml \
  -f deploy/compose/native-development.yml -f deploy/compose/keyring.yml config --format json | jq -e '
    .services.server.environment.AUTH_MODE=="oidc" and .services.server.environment.COYOTE_APPLICATION_CONFIG_MODE=="deployment" and
    (.services.server.environment|has("BOOTSTRAP_ADMIN_EMAILS") or has("SESSION_SECRET")|not) and
    ([.services.server.secrets[].source]|sort)==["application_keyring","local_auth_recovery","session"] and
    all(.services|to_entries[]|select(.key!="server"); all(.value.secrets[]?; .source!="local_auth_recovery" and .source!="application_keyring"))' >/dev/null

for compose_file in docker-compose.yml docker-compose.prod.yml; do
  for mode in defaults overrides empty; do
    enabled=false default_lifetime=2160h max_lifetime=2160h
    settings=(env -u COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED -u COYOTE_SERVICE_ACCOUNT_CREDENTIAL_DEFAULT_LIFETIME -u COYOTE_SERVICE_ACCOUNT_CREDENTIAL_MAX_LIFETIME)
    case "$mode" in
      overrides) enabled=true default_lifetime=30m max_lifetime=2h ;;
      empty) enabled= default_lifetime= max_lifetime= ;;
    esac
    if [[ "$mode" != defaults ]]; then
      settings+=("COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED=$enabled"
        "COYOTE_SERVICE_ACCOUNT_CREDENTIAL_DEFAULT_LIFETIME=$default_lifetime"
        "COYOTE_SERVICE_ACCOUNT_CREDENTIAL_MAX_LIFETIME=$max_lifetime")
    fi
    "${settings[@]}" docker compose --env-file /dev/null -f "$compose_file" --profile mcp config --format json |
      jq -e --arg enabled "$enabled" --arg default "$default_lifetime" --arg max "$max_lifetime" '
        .services as $services |
        ($services.server.environment | [.COYOTE_SERVICE_ACCOUNT_CREDENTIALS_ENABLED,
          .COYOTE_SERVICE_ACCOUNT_CREDENTIAL_DEFAULT_LIFETIME, .COYOTE_SERVICE_ACCOUNT_CREDENTIAL_MAX_LIFETIME]) == [$enabled,$default,$max] and
        all($services|to_entries[]|select(.key!="server");
          all((.value.environment // {})|keys[]; startswith("COYOTE_SERVICE_ACCOUNT_CREDENTIAL")|not))' >/dev/null
  done
done
printf 'Passed server-only machine credential defaults, overrides, and explicit empty inputs for both Compose files.\n'

export repo=$PWD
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
jq -n --arg digest "$digest" '
  {commit:("a"*40),created_at:"2026-01-01T00:00:00Z"} as $source |
  {release:"1.2.3",schema_version:3,assembly:{build_id:"1",source:$source},
   components:(["frontend","worker","server","mcp","migrate"]|map({key:.,value:{version:"1.2.3",image:("registry.example/"+.+"@sha256:"+$digest),build:{id:"1",source:$source}}})|from_entries),
   helm:{name:"coyote-ci",version:"1.2.3",repository:"oci://registry.example/charts",digest:("sha256:"+$digest)},
  compatibility:{maintenance:"active",schema_target:"76"},cli_artifacts:{"linux-arm64":{filename:"cli",url:"https://example.org/cli",size:1,sha256:$digest,build_id:"1"}}}' > good.json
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
startup=$("$real_docker" compose -f "$R/docker-compose.prod.yml" config --format json | jq -r '
  .services.server.command[0] | gsub("\\$\\$";"$") | sub("/run/secrets/push_event";"fixture-push-event") | sub("exec /app/server";"exec printenv PUSH_EVENT_SECRET")')
push_start() {
  env -u PUSH_EVENT_SECRET sh -ec "$startup"
}
if push_start >/dev/null 2>&1; then exit 1; fi
for invalid in '' a "$(printf '%064d' 0 | tr 0 z)"; do
  printf '%s' "$invalid" > fixture-push-event
  if push_start >/dev/null 2>&1; then exit 1; fi
done
cp site/secrets/push_event fixture-push-event
[[ $(push_start) == "$(cat site/secrets/push_event)" ]]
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
docker() { "$real_docker" "$@"; }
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
  COYOTE_COMPOSE_PROJECT=coyote-proxy DB_OVERLAY= AUTH_OVERLAY="$R/header.yml" \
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

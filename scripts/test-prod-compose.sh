#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export SITE_DIR=/tmp/coyote-structural WORKSPACE_ROOT=/tmp/coyote-structural/workspaces TRUSTED_PROXY_NETWORK=coyote-private-proxy
export MIGRATION_SCHEMA_TARGET=123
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
        COYOTE_PUBLIC_URL=https://site.example docker compose --env-file /dev/null "${args[@]}" config --format json |
        jq -e --arg db "$database" --arg auth "$auth" --arg profile "$profile" --arg policy "$policy" --arg target "$MIGRATION_SCHEMA_TARGET" '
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
        $s.migrate.environment.MIGRATION_SCHEMA_TARGET==$target and $s.worker.environment.WORKER_MOUNT_DOCKER_SOCKET=="false" and
        all($s|to_entries[]|select(.key!="db"); .value.image==env["COYOTE_"+(.key|ascii_upcase)+"_IMAGE"]) and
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

startup=$(docker compose --env-file /dev/null -f docker-compose.prod.yml config --format json | jq -er '
  .services.server.command[0] | gsub("\\$\\$";"$") | sub("/run/secrets/push_event";"fixture-push-event") | sub("exec /app/server";"exec printenv PUSH_EVENT_SECRET")')
scratch=$(mktemp -d "${TMPDIR:-/tmp}/coyote-compose-test-XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
cd "$scratch"
push_start() {
  env -u PUSH_EVENT_SECRET sh -ec "$startup"
}
if push_start >/dev/null 2>&1; then exit 1; fi
for invalid in '' a "$(printf '%064d' 0 | tr 0 z)"; do
  printf '%s' "$invalid" > fixture-push-event
  if push_start >/dev/null 2>&1; then exit 1; fi
done
printf '%s\n' "$digest" > fixture-push-event
[[ $(push_start) == "$digest" ]]
printf 'Passed server startup secret validation.\n'

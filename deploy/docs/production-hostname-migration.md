# Production hostname migration

Historical record for the approved 0.0.44 hostname change. Do not run these commands against schema 76 or later. Current native deployments require a coordinated canonical origin, qualified callbacks and catalog verification; see the [native authentication runbook](native-authentication.md) and [provider registration](../../backend/docs/oidc-provider-registration.md).

Serve both `coyote-ci.bryanchoate.com` and `ci.coyote-ci.com` on `136.82.20.177` before making the new host canonical. Keep the Coyote 0.0.44 images, migration image, schema, and resource names unchanged. This runbook is for an approved production change window, not CI. Certificate provisioning, DNS, and identity-provider changes are owned outside this runbook. Confirm the identity owner has registered the new exact `/auth/callback` URL and retained the old one before phase two.

## Capture the baseline privately

Run from the app repository in Bash. Set `PROD_CONTEXT`, `PROD_GCP_PROJECT`, `PROD_DB_READONLY_SERVICE` (an existing `psql` service), `NEW_CERTIFICATE` (the Certificate Manager certificate name), `COYOTE_CLI`, and the reviewed `HOSTNAME_PATCH_BASE` and `HOSTNAME_PATCH_HEAD` Git refs for this change. Use Helm with OCI support, authenticated registry access, `kubectl`, `gcloud`, Docker, `psql`, `jq`, and Mike Farah `yq` v4. Do not enable shell tracing or share the saved Helm files.

```bash
set -euo pipefail
umask 077
: "${PROD_CONTEXT:?}" "${PROD_GCP_PROJECT:?}" "${PROD_DB_READONLY_SERVICE:?}"
: "${NEW_CERTIFICATE:?}" "${COYOTE_CLI:?}" "${HOSTNAME_PATCH_BASE:?}" "${HOSTNAME_PATCH_HEAD:?}"
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/coyote-hostname.XXXXXXXX")}
NS=coyote-ci
RELEASE=coyote-ci
VERSION=0.0.44
OLD_HOST=coyote-ci.bryanchoate.com
NEW_HOST=ci.coyote-ci.com
IP=136.82.20.177
ADDRESS=coyote-staging-gateway-ip
CERT_MAP=coyote-staging-gateway-map
GATEWAY=coyote-temporary-public
helm_prod() { helm --kube-context "$PROD_CONTEXT" -n "$NS" "$@"; }
kube_prod() { kubectl --context "$PROD_CONTEXT" -n "$NS" "$@"; }
revision() { helm_prod history "$RELEASE" -o json | jq -er '[.[] | select(.status == "deployed")] | last.revision'; }
yaml_json() { yq eval -N -o=json -I=0 '.' "$1"; }
check_host() {
  local host=$1 headers="$WORK/$1-http.headers"
  test "$(curl -sS -D "$headers" -o /dev/null -w '%{http_code}' --resolve "$host:80:$IP" "http://$host/readyz?migration=1")" = 301
  tr -d '\r' < "$headers" | grep -Fxi "location: https://$host/readyz?migration=1"
  curl -fsS --resolve "$host:443:$IP" "https://$host/readyz" >/dev/null
  curl -fsS --resolve "$host:443:$IP" "https://$host/" >/dev/null
}
```

Capture once, before either phase. Keep the printed private directory path for rollback.

```bash
test ! -e "$WORK/base-revision"
kubectl config get-contexts "$PROD_CONTEXT"
BASE_REV=$(revision)
printf 'Private baseline: %s (revision %s)\n' "$WORK" "$BASE_REV"
helm_prod history "$RELEASE" -o json > "$WORK/history.json"
helm_prod get values "$RELEASE" --revision "$BASE_REV" --all -o yaml > "$WORK/live-values.yaml"
helm_prod get manifest "$RELEASE" --revision "$BASE_REV" > "$WORK/live-manifest.yaml"
helm_prod get hooks "$RELEASE" --revision "$BASE_REV" > "$WORK/live-hooks.yaml"
kube_prod get gateway "$GATEWAY" -o yaml > "$WORK/live-gateway.yaml"
kube_prod get httproutes -o yaml > "$WORK/live-routes.yaml"
kube_prod get configmap coyote-control-plane -o json | jq -e --arg old "https://$OLD_HOST" \
  '.data.COYOTE_PUBLIC_URL == $old and .data.OIDC_REDIRECT_URL == ($old + "/auth/callback")'
printf '%s\n' "$BASE_REV" > "$WORK/base-revision"
```

Review all routes attached to the Gateway in the saved baseline. Hostless listeners can admit other same-namespace routes. Stop if an unexpected route is attached, or if the release or live resources do not match this plan.

## Verify the exact release and schema

Resolve the immutable 0.0.44 manifest, compare its recorded digest, component pins and schema target to the live Helm values, and inspect the deployed images. A pod's `imageID` may be a platform image digest rather than the multi-platform index in the Deployment; do not replace an index pin with a pod's `imageID`.

```bash
mkdir -p "$WORK/store/releases"
MANIFEST="$WORK/store/releases/$VERSION.json"
curl -fsS "https://storage.googleapis.com/bryanchoate-coyote-ci-releases/releases/$VERSION.json" -o "$MANIFEST"
RECORDED_DIGEST=$(yq -er '.release.manifestDigest' "$WORK/live-values.yaml")
test "sha256:$(shasum -a 256 "$MANIFEST" | awk '{print $1}')" = "$RECORDED_DIGEST"
"$COYOTE_CLI" release resolve --release "$VERSION" --release-source "$WORK/store" --output "$WORK/pins.yaml"
yaml_json "$WORK/pins.yaml" > "$WORK/pins.json"
yaml_json "$WORK/live-values.yaml" | jq -e --arg version "$VERSION" --slurpfile pins "$WORK/pins.json" '
  . as $live | $pins[0] as $expected |
  $live.release.version == $version and
  $live.compatibility.schema_target == $expected.compatibility.schema_target and
  all($expected.images | to_entries[]; $live.images[.key] == .value)'

yaml_json "$WORK/live-manifest.yaml" | jq -r 'select(.kind == "Deployment") | [.metadata.namespace, .metadata.name] | @tsv' |
  while IFS=$'\t' read -r namespace deployment; do
    kubectl --context "$PROD_CONTEXT" -n "$namespace" get deployment "$deployment" -o json
  done > "$WORK/live-deployments.json"
jq -es --slurpfile pins "$WORK/pins.json" '
  $pins[0].images as $images |
  [.[].spec.template.spec.containers[] | select(.name as $name | $images | has($name))] as $apps |
  ([$apps[].name] | (index("server") != null and index("frontend") != null)) and
  all($apps[]; .image == $images[.name])' "$WORK/live-deployments.json"
MIGRATE_IMAGE=$(jq -er '.images.migrate' "$WORK/pins.json")
TARGET=$(jq -er '.compatibility.schema_target' "$WORK/pins.json")
yaml_json "$WORK/live-hooks.yaml" | jq -e --arg image "$MIGRATE_IMAGE" --arg target "$TARGET" '
  select(.kind == "Job") | any(.spec.template.spec.containers[];
    .name == "migrate" and .image == $image and
    any(.env[]; .name == "MIGRATION_SCHEMA_TARGET" and .value == $target))'
test "$(docker run --rm --network none "$MIGRATE_IMAGE" target)" = "$TARGET"
docker run --rm --network none --entrypoint /bin/sh "$MIGRATE_IMAGE" -c '
  for file in /migrations/*.sql; do name=${file##*/}; printf "%s\n" "${name%%_*}"; done
' | sed 's/^0*//' | sort -n > "$WORK/image-versions.txt"
test "$(tail -n 1 "$WORK/image-versions.txt")" = "$TARGET"
psql -XqAt -v ON_ERROR_STOP=1 "service=$PROD_DB_READONLY_SERVICE" > "$WORK/db-versions.txt" <<'SQL'
BEGIN READ ONLY;
SELECT version_id FROM (
  SELECT DISTINCT ON (version_id) version_id, is_applied
  FROM public.goose_db_version ORDER BY version_id, id DESC
) versions WHERE is_applied AND version_id > 0 ORDER BY version_id;
COMMIT;
SQL
diff -u "$WORK/image-versions.txt" "$WORK/db-versions.txt"
```

If any comparison fails, stop; do not guess digests, substitute checkout defaults, or approve migrations. Keep both migration approvals false. The normal pre-upgrade hook must run but must have no SQL to apply. Keep other deploys and database migrations paused until both phases are complete. See the [database migration runbook](database-migrations.md).

## Check DNS and certificate readiness

```bash
yaml_json "$WORK/live-gateway.yaml" | jq -e --arg map "$CERT_MAP" --arg address "$ADDRESS" --arg ip "$IP" '
  .metadata.annotations["networking.gke.io/certmap"] == $map and
  .spec.gatewayClassName == "gke-l7-global-external-managed" and
  .spec.addresses == [{type:"NamedAddress", value:$address}] and any(.status.addresses[]; .value == $ip)'
test "$(gcloud compute addresses describe "$ADDRESS" --global --project "$PROD_GCP_PROJECT" --format='value(address)')" = "$IP"
for host in "$OLD_HOST" "$NEW_HOST"; do
  test "$(dig +short A "$host")" = "$IP"
done
gcloud certificate-manager maps entries list --map "$CERT_MAP" --project "$PROD_GCP_PROJECT" --format=json > "$WORK/cert-entries.json"
jq -e --arg old "$OLD_HOST" --arg new "$NEW_HOST" --arg cert "$NEW_CERTIFICATE" '
  any(.[]; .hostname == $old and .state == "ACTIVE") and
  any(.[]; .hostname == $new and .state == "ACTIVE" and
    any(.certificates[]; endswith("/certificates/" + $cert)))' "$WORK/cert-entries.json"
gcloud certificate-manager certificates describe "$NEW_CERTIFICATE" --location global --project "$PROD_GCP_PROJECT" --format=json |
  jq -e --arg host "$NEW_HOST" '.managed.state == "ACTIVE" and (.managed.domains | index($host) != null)'
```

Keep the old certificate and DNS active. Certificate Manager readiness is not a substitute for checking TLS against the load balancer after reconciliation.

## Prepare phase overrides and preview

Pull the deployed release's OCI chart by digest and apply only the reviewed three-file chart patch. Do not republish or overwrite the immutable release. If the existing chart does not match the patch or the dry-run shows unrelated changes, stop and review; do not deploy the whole checkout chart as a substitute. The standard deploy helper selects the original OCI chart; it does not take a replacement chart.

```bash
CHART_REF=$(jq -er '.helm.repository + "@" + .helm.digest' "$MANIFEST")
helm pull "$CHART_REF" --untar --untardir "$WORK"
CHART="$WORK/coyote-ci"
git diff "$HOSTNAME_PATCH_BASE" "$HOSTNAME_PATCH_HEAD" -- \
  deploy/helm/coyote-ci/templates/gateway.yaml deploy/helm/coyote-ci/values.yaml deploy/helm/coyote-ci/values.schema.json > "$WORK/chart.patch"
test -s "$WORK/chart.patch"
git -C "$CHART" apply --check -p4 "$WORK/chart.patch"
git -C "$CHART" apply -p4 "$WORK/chart.patch"

jq -n --arg old "$OLD_HOST" --arg new "$NEW_HOST" '{gateway:{hostnames:[$old,$new]},
  auth:{publicURL:("https://"+$old), oidc:{redirectURL:("https://"+$old+"/auth/callback")}},
  migration:{onlineUpgradeApproved:false, maintenanceAcknowledged:false}}' > "$WORK/phase-one.json"
jq --arg url "https://$NEW_HOST" '.auth.publicURL = $url | .auth.oidc.redirectURL = ($url + "/auth/callback")' \
  "$WORK/phase-one.json" > "$WORK/phase-two.json"

upgrade() { helm_prod upgrade "$RELEASE" "$CHART" --reset-values -f "$WORK/live-values.yaml" -f "$@"; }
for phase in phase-one phase-two; do
  helm lint --strict "$CHART" -n "$NS" -f "$WORK/live-values.yaml" -f "$WORK/$phase.json"
  helm template "$RELEASE" "$CHART" -n "$NS" --is-upgrade -f "$WORK/live-values.yaml" -f "$WORK/$phase.json" > "$WORK/$phase-render.yaml"
done
upgrade "$WORK/phase-one.json" --dry-run=server --hide-secret > "$WORK/phase-one-preview.txt" 2>&1
```

Review the private preview against the baseline: only listener/route hostname settings should change in phase one, aside from normal migration-hook revision metadata. Phase two should change only the two server ConfigMap URLs relative to phase one. Confirm the exact migration image, schema target and application pins in each preview. Never use `--no-hooks` or replace the complete captured values with the repo overlay. Do not rerun the deploy helper with 0.0.44 or another chart without hostname-list support; it can restore single-host routing while leaving OIDC pointed at the new host.

## Phase one: enable both hosts

```bash
test "$(revision)" = "$BASE_REV"
upgrade "$WORK/phase-one.json" --wait --timeout 15m
kube_prod wait --for=condition=Programmed "gateway/$GATEWAY" --timeout=10m
kube_prod get gateway "$GATEWAY" -o yaml
kube_prod get httproute "$GATEWAY" coyote-temporary-http-redirect -o yaml
check_host "$OLD_HOST"
check_host "$NEW_HOST"
```

Verify the Gateway is `Programmed` at `$IP` and each expected parent has `Accepted=True` and `ResolvedRefs=True` for the current route generation. Verify fresh login on the **old** host; the new host cannot complete fresh login yet. If all checks pass, record the rollback point:

```bash
EDGE_REV=$(revision)
printf '%s\n' "$EDGE_REV" > "$WORK/edge-revision"
helm_prod get values "$RELEASE" --revision "$EDGE_REV" --all -o yaml > "$WORK/edge-values.yaml"
```

## Phase two: switch the canonical URL

Confirm the identity owner has both callbacks registered and repeat the read-only Goose history comparison if the database may have changed. If the live worker has a separate old-host public URL override, stop and review that configuration before switching; the chart does not set one. Use the URLs together and explicitly restart the server; a ConfigMap change does not refresh existing pod environment variables.

```bash
test "$(revision)" = "$(cat "$WORK/edge-revision")"
upgrade "$WORK/phase-two.json" --dry-run=server --hide-secret > "$WORK/phase-two-preview.txt" 2>&1
```

Review the preview before running:

```bash
upgrade "$WORK/phase-two.json" --wait --timeout 15m
kube_prod rollout restart deployment/coyote-server
kube_prod rollout status deployment/coyote-server --timeout=5m
test "$(kube_prod exec deployment/coyote-server -c server -- printenv COYOTE_PUBLIC_URL)" = "https://$NEW_HOST"
test "$(kube_prod exec deployment/coyote-server -c server -- printenv OIDC_REDIRECT_URL)" = "https://$NEW_HOST/auth/callback"
check_host "$OLD_HOST"
check_host "$NEW_HOST"
```

- Open `https://ci.coyote-ci.com/auth/login` in a fresh browser session. Verify the provider returns to `https://ci.coyote-ci.com/auth/callback`, the UI is signed in, and UI logout returns to the signed-out state. Old-host cookies will not transfer. Start fresh logins on the new host; the old host remains a traffic alias, not a second login origin.
- Use an existing authorized artifact token and a known build, artifact and checksum. Pass the token via standard input rather than a command argument. For webhook verification, use the existing GitHub App credentials and inspect a **new** approved test delivery after the new destination is configured; do not replay arbitrary production events. For other push senders, inspect their own delivery records. Trigger or observe an approved build with a notification or SCM update and verify its newly generated link starts with `https://ci.coyote-ci.com/builds/` and resolves to the expected build.

```bash
: "${COYOTE_ARTIFACT_TOKEN:?}" "${BUILD_ID:?}" "${ARTIFACT_ID:?}" "${ARTIFACT_SHA256:?}"
printf 'Authorization: Bearer %s\n' "$COYOTE_ARTIFACT_TOKEN" | curl -fsS -H @- \
  "https://$NEW_HOST/api/builds/$BUILD_ID/artifacts/$ARTIFACT_ID/download" -o "$WORK/artifact"
printf '%s  %s\n' "$ARTIFACT_SHA256" "$WORK/artifact" | shasum -a 256 -c -
# With gh configured for the existing GitHub App JWT:
gh api /app/hook/config --jq '.url'
gh api --method GET /app/hook/deliveries -f per_page=10 --jq '.[] | {id, delivered_at, event, status_code}'
```

Confirm the configured webhook URL uses the new host and the intended registration path and that the new delivery completed with `2xx`. Keep published historical links working on the old alias. Update external clients and senders only after the new host passes verification. Do not run the staging end-to-end script against either production hostname.

## Rollback

If the deploy shell exited, set `WORK` to the original private directory and rerun only the first setup block to restore functions and variables. Do not recapture the baseline.

If phase two regresses, restore the recorded **edge-only** revision, restart the server to reload the restored auth URLs, and verify fresh old-host login:

```bash
helm_prod rollback "$RELEASE" "$(cat "$WORK/edge-revision")" --wait --timeout 15m
kube_prod rollout restart deployment/coyote-server
kube_prod rollout status deployment/coyote-server --timeout=5m
check_host "$OLD_HOST"
check_host "$NEW_HOST"
helm_prod history "$RELEASE"
```

If phase one regresses or the alias itself must be removed, restore the original revision. Repoint migrated webhook senders first when feasible. If skipping directly to the original revision after phase two was attempted, also restart the server as above.

```bash
helm_prod rollback "$RELEASE" "$(cat "$WORK/base-revision")" --wait --timeout 15m
check_host "$OLD_HOST"
helm_prod history "$RELEASE"
```

After either rollback, verify fresh login on the old host and record the resulting Helm revision. Keep both DNS records, certificates, and registered callbacks during rollback. Do not run Goose `down`, change application digests, or remove database state. Retain the private evidence according to operational policy.
#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

docker run --rm --pull=never --network none --add-host server:127.0.0.1 \
  --mount "type=bind,src=$PWD/frontend/nginx.conf,dst=/etc/nginx/conf.d/default.conf,readonly" \
  nginx:alpine sh -ec '
    nginx -t
    nginx
    expect_status() {
      target=$1 expected=$2
      shift 2
      output=$(wget -S -O /dev/null -T 3 "$@" "http://127.0.0.1:3000$target" 2>&1 || true)
      if ! printf "%s\n" "$output" | grep -Eq "HTTP/1\.[01] $expected( |$)"; then
        printf "Expected HTTP %s from the proxy\n" "$expected" >&2
        exit 1
      fi
    }
    oversized=$(printf "%012000d" 0)
    expect_status "/auth/callback/custom?code=private-early-rejection" 400 --header "X-Large: $oversized"
    expect_status "/auth/recovery/login?marker=private-early-recovery" 400 --header "X-Large: $oversized"
    expect_status "/api/control?marker=public-early" 400 --header "X-Large: $oversized"
    expect_status "/auth/callback/custom?code=private-unavailable" 502
    expect_status "/api/control?marker=public-upstream" 502
    printf "%s\n" "pid /tmp/oidc-upstream.pid;" "events {}" \
      "http { access_log off; server { listen 8080;" \
      "location = /auth/callback/custom { return 400; }" \
      "location = /auth/callback/github { return 302 /; }" \
      "location = /auth/recovery/login {" \
      "  add_header Referrer-Policy strict-origin always;" \
      "  add_header Cache-Control no-store always;" \
      "  add_header Set-Cookie \"recovery=private-relay; Secure; HttpOnly; SameSite=Strict\" always;" \
      "  if (\$request_method = GET) { return 200; }" \
      "  if (\$http_host != ci.example.invalid) { return 403; }" \
      "  if (\$http_origin != https://ci.example.invalid) { return 403; }" \
      "  if (\$http_cookie != recovery=private-cookie) { return 403; }" \
      "  return 204;" \
      "} location / { return 404; } } }" > /tmp/oidc-upstream.conf
    nginx -c /tmp/oidc-upstream.conf
    expect_status "/auth/callback?code=private-removed&state=private-state" 404
    expect_status "/auth/callback/github?code=private-redirect" 302
    expect_status "/auth/callback/custom?error=access_denied&error_description=private-bad-request" 400
    expect_status "/auth/callback/missing/path?state=private-not-found" 404
    expect_status "/auth/recovery/login" 200
    expect_status "/auth/recovery/login" 204 --post-data "password=private-body" \
      --header "Host: ci.example.invalid" --header "Origin: https://ci.example.invalid" --header "Cookie: recovery=private-cookie"
    response=$(wget -S -O /dev/null -T 3 http://127.0.0.1:3000/auth/recovery/login 2>&1)
    printf "%s\n" "$response" | grep -q "Referrer-Policy: strict-origin"
    printf "%s\n" "$response" | grep -q "Cache-Control: no-store"
    printf "%s\n" "$response" | grep -q "Set-Cookie: recovery=private-relay; Secure; HttpOnly; SameSite=Strict"
    nginx -s stop
    echo proxy-callback-statuses-verified
  ' 2>&1 | awk '
    /private-/ { leaked=1; next }
    /public-early/ { early=1 }
    /public-upstream/ { upstream=1 }
    /proxy-callback-statuses-verified/ { passed=1 }
    /^Expected HTTP|^nginx:/ { print }
    END {
      if (leaked) { print "Nginx logged authentication material"; exit 1 }
      if (!passed || !early || !upstream) { print "Proxy statuses or log controls were not verified"; exit 1 }
      print "Authentication material absent from Nginx logs; qualified callbacks and recovery request/response headers verified."
    }'
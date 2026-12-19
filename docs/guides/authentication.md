# Configure authentication

Use [authenticated Compose](../../deploy/docs/single-host-compose.md#authenticated-deployment) or [Helm](../../deploy/helm/README.md#install-a-published-release) and check the exact release before applying these schema-76 instructions. Coyote has no general local password accounts.

| Server mode | Where identity comes from | Use |
| --- | --- | --- |
| `oidc` | The application-managed OAuth catalog, or restricted local recovery in deployment/recovery mode | Native sign-in for shared sites. Ordinary OAuth sessions are required for normal sign-in approval and service-account administration. |
| `header` | Identity asserted by an authenticating reverse proxy on a private backend path | Use only with a proxy you operate and trust. Coyote does not verify the proxy's upstream login itself. |
| `disabled` | Synthetic administrator without login | Isolated loopback evaluation only. Never proxy, tunnel or expose it to other users or workloads. |

**Do not expose a site with a missing mode.** The server rejects unsupported values and the source development default is disabled. Before exposing the site, inspect the effective `AUTH_MODE` on every API replica and require anonymous denial on `/api/me` through the intended ingress. `/api/healthz` and `/api/readyz` do not require a Coyote identity. Do not recover from a login, issuer or proxy error by switching to disabled mode.

## Register a native provider

1. Set the canonical HTTPS `COYOTE_PUBLIC_URL` (Helm: `auth.publicURL`), without a path or trailing slash. Include a nondefault port if used externally. Mount shared signing material and a dedicated descriptor and initialize recovery using the [operator runbook](../../deploy/docs/native-authentication.md).
2. Register the exact named callback, for example `https://ci.example.org/auth/callback/work`, and follow the [provider reference](../../backend/docs/oidc-provider-registration.md#register-a-provider). Verify and publish the provider in the catalog, rather than injecting a client secret through deployment configuration. The mounted keyring is independent of the recovery password and signing material.
3. Route `/auth` and its subpaths unchanged. Validate and preserve canonical `Host`, `Origin`, `Referer` and cookies, and replace untrusted forwarded headers at the edge. Exclude authentication data from logging, tracing and caches. Do not allow direct access around the edge.
4. [Establish and verify administrators](identity-administration.md#establish-and-verify-administrators), then test an approved ordinary user and an unapproved identity. Provider authentication alone cannot create, reactivate or link a Coyote user.

### Multiple providers and GitHub sign-in

Give each catalog registration a stable ID and an exact `/auth/callback/<id>` path. Preserve existing issuer, registration and tenant pins during cutover. The first eligible registration is the default for `/auth/login`. Coordinate policy epoch or mode changes across the whole fleet; a verified catalog publication does not change mode.

[GitHub.com sign-in](../../backend/docs/oidc-provider-registration.md#githubcom-sign-in) uses a dedicated **OAuth App** of kind `github`, without requested scopes. It is not OIDC discovery, a repository credential or the [GitHub App for SCM and webhooks](github-app-integration.md). Verify your provider in authorized staging using the [acceptance checklist](../../backend/docs/oidc-provider-registration.md#staging-acceptance-checklist); do not relax callback validation if it fails.

## Trust an authenticating proxy

- Require HTTPS and verified identity at the proxy. Use the same canonical public origin as in native mode. Strip all client-supplied instances of `X-Coyote-User-Email` and `X-Coyote-User-Name`, then set them exclusively from the verified identity. Replace forwarded headers too. Coyote resolves the asserted email against its local profile; it does not provision a user from a header.
- Permit backend access only from the trusted proxy path, never from clients or build workloads. Remove direct frontend/backend listeners reachable by clients and restrict access to the private service networks. The packaged [header overlay](../../deploy/docs/single-host-compose.md#configure-identity-and-ingress) removes the frontend host publication; it is not itself an authenticating proxy. Implement sign-in, session handling and sign-out at the proxy.
- Check that an anonymous request carrying identity headers is still denied, and that supplying them in an authenticated request cannot change the observed identity. Verify there is no reachable bypass on another listener or hostname. If allowing bearer or webhook routes through the proxy, keep them explicitly routed and subject to their own application authentication; never fabricate human headers for them.

## Sessions and sign-out

Native login issues a signed, HTTP-only Coyote cookie with a 24-hour default lifetime. Browser sign-out posts to `/auth/logout` and clears that browser's Coyote cookie. It does not end the provider's SSO session, revoke a PAT, or sign out other devices. A new login may succeed without a provider prompt. Use a fresh browser profile to verify an independent identity. On current releases, [disabling a human](identity-administration.md#disable-or-reactivate-a-human) invalidates their existing Coyote sessions; it does not terminate external SSO. Trusted-header login follows the proxy's session policy, but Coyote still requires an active local user.
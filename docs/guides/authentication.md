# Configure authentication

Use [authenticated Compose](../../deploy/docs/single-host-compose.md#authenticated-deployment) or [Helm](../../deploy/helm/README.md#install-a-published-release) and check the exact release before applying these current-source instructions. Coyote has no password login.

| Server mode | Where identity comes from | Use |
| --- | --- | --- |
| `oidc` | A deployment-configured provider and a signed Coyote browser session | Preferred for a shared site; required for sign-in approval and service-account administration. The portable Helm chart requires this mode. |
| `header` | Identity asserted by an authenticating reverse proxy on a private backend path | Use only with a proxy you operate and trust. Coyote does not verify the proxy's upstream login itself. |
| `disabled` | Synthetic administrator without login | Isolated loopback evaluation only. Never proxy, tunnel or expose it to other users or workloads. |

**Do not expose a site with an unknown or missing mode.** The current server defaults to disabled and parses unsupported values as disabled. Before exposing the site, inspect the effective `AUTH_MODE` on every API replica and require anonymous denial on `/api/me` through the intended ingress. `/api/healthz` and `/api/readyz` do not require a Coyote identity. Do not recover from a login, issuer or proxy error by switching to disabled mode.

## Register a native provider

1. Pick one canonical origin, such as `https://ci.example.org`, and set `COYOTE_PUBLIC_URL` (Helm: `auth.publicURL`) to that origin, without a path or trailing slash. Include a nondefault port if used externally. Use that origin for browser login and administrative mutations.
2. Register a confidential client for the exact discovery issuer. Match its scheme, host, tenant or realm path, and trailing slash exactly. Use HTTPS discovery and endpoints, signed ID tokens and S256 PKCE. For the single-provider configuration register `https://ci.example.org/auth/callback` exactly; configure the matching issuer, client ID and redirect URL in the [reference](../../backend/docs/oidc-provider-registration.md#legacy-single-provider-configuration). The packaged Compose file derives the redirect URL from the public origin.
3. Inject the client secret into the server through a protected file, Kubernetes Secret or equivalent deployment secret. Keep an independent stable session signing key shared by API replicas. Do not put credential values in a provider array, Compose env file, Helm values or logs. Keep Secure cookies enabled for HTTPS.
4. Route `/auth` and its subpaths unchanged through the frontend. The edge must validate the public host and replace incoming forwarded scheme, host and client-address headers with trusted values; send the canonical public `Host` and `X-Forwarded-Proto: https` to the frontend. Preserve the externally visible scheme and host on the proxy chain. Exclude callback query strings from ingress, proxy and trace logs. Do not allow direct access around the edge.
5. [Establish and verify administrators](identity-administration.md#establish-and-verify-administrators), then test an approved ordinary user and an unapproved identity. Provider authentication alone cannot create, reactivate or link a Coyote user.

### Multiple providers and GitHub sign-in

On a release that ships the registry and schema 72, configure [the provider registry](../../backend/docs/oidc-provider-registration.md#provider-registry) in Compose or Helm. Give each registration a stable ID and its own exact same-origin callback, normally `/auth/callback/{id}`. Preserve existing issuer, registration ID and tenant pins during a migration. Check the [rollout rules](../../backend/docs/oidc-provider-registration.md#login-requests-and-rollouts) before changing providers, client IDs, or secrets. Deploy coordinated config to all API replicas and restart them; a stale replica still uses its old configuration.

Opt-in [GitHub.com sign-in](../../backend/docs/oidc-provider-registration.md#githubcom-and-google-together) uses a dedicated **OAuth App** of kind `github`, without requested scopes. It is not OIDC discovery, a repository credential or the [GitHub App for SCM and webhooks](github-app-integration.md). Keep a separately bound recovery administrator before adding it. Provider examples describe what Coyote implements, not a live interoperability certification. Verify the exact issuer/client at your site; for GitHub, follow the [staging checklist](../../backend/docs/oidc-provider-registration.md#staging-acceptance-checklist) without relaxing callback validation if it fails.

## Trust an authenticating proxy

- Require HTTPS and verified identity at the proxy. Use the same canonical public origin as in native mode. Strip all client-supplied instances of `X-Coyote-User-Email` and `X-Coyote-User-Name`, then set them exclusively from the verified identity. Replace forwarded headers too. Coyote resolves the asserted email against its local profile; it does not provision a user from a header.
- Permit backend access only from the trusted proxy path, never from clients or build workloads. Remove direct frontend/backend listeners reachable by clients and restrict access to the private service networks. The packaged [header overlay](../../deploy/docs/single-host-compose.md#configure-identity-and-ingress) removes the frontend host publication; it is not itself an authenticating proxy. Implement sign-in, session handling and sign-out at the proxy.
- Check that an anonymous request carrying identity headers is still denied, and that supplying them in an authenticated request cannot change the observed identity. Verify there is no reachable bypass on another listener or hostname. If allowing bearer or webhook routes through the proxy, keep them explicitly routed and subject to their own application authentication; never fabricate human headers for them.

## Sessions and sign-out

Native login issues a signed, HTTP-only Coyote cookie with a 24-hour default lifetime. Browser sign-out posts to `/auth/logout` and clears that browser's Coyote cookie. It does not end the provider's SSO session, revoke a PAT, or sign out other devices. A new login may succeed without a provider prompt. Use a fresh browser profile to verify an independent identity. On current releases, [disabling a human](identity-administration.md#disable-or-reactivate-a-human) invalidates their existing Coyote sessions; it does not terminate external SSO. Trusted-header login follows the proxy's session policy, but Coyote still requires an active local user.
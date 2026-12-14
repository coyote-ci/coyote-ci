# OIDC provider registration

Native OIDC supports arbitrary standards-compatible providers configured at deployment. It uses authorization code flow with S256 PKCE, independent state and nonce, and signed ID tokens. Coyote verifies the issuer, audience, authorized party when applicable, expiry, nonce and subject before resolving the local identity. The legacy single-provider settings still use `/auth/login` and `/auth/callback`.

## Provider registry

Set `AUTH_MODE=oidc`, `COYOTE_PUBLIC_URL` to the canonical browser origin, and `OIDC_PROVIDERS` to a JSON array. The registry replaces the legacy provider settings when present. Each entry requires `id`, `label`, `issuer`, `client_id`, `callback_uri`, and exactly one of `client_secret_env` or `client_secret_file`. These fields refer to secrets available to the API process; do not put the values in the registry. Optional `scopes` is a space-separated string that must include `openid`; the default is `openid email profile`, with no offline access. `revision` is an optional operator-controlled string for invalidating pending requests across a coordinated change. `google_hosted_domain` and `directory_tenant_id` are optional Google admission and directory settings, not provider types.

Register each exact callback URI at its provider. It must be on `COYOTE_PUBLIC_URL`, normally `/auth/callback/{id}`. One provider can retain `/auth/callback` for migration. IDs, issuers and callbacks must be distinct. Issuers must match discovery exactly, including any realm path or trailing slash. Use HTTPS for public origins, issuers and discovered endpoints; HTTP is supported only for `localhost` and numeric loopback IPs. A generic provider must support discovery, a confidential OAuth client, signed ID tokens and S256 PKCE; no vendor plugin is needed. For example:

```json
[
	{"id":"default","label":"Google","issuer":"https://accounts.google.com","client_id":"google-client","client_secret_env":"GOOGLE_LOGIN_SECRET","callback_uri":"https://ci.example.org/auth/callback"},
	{"id":"entra","label":"Microsoft Entra ID","issuer":"https://login.microsoftonline.com/00000000-0000-0000-0000-000000000000/v2.0","client_id":"entra-client","client_secret_env":"ENTRA_LOGIN_SECRET","callback_uri":"https://ci.example.org/auth/callback/entra"},
	{"id":"okta","label":"Okta","issuer":"https://example.okta.com/oauth2/default","client_id":"okta-client","client_secret_env":"OKTA_LOGIN_SECRET","callback_uri":"https://ci.example.org/auth/callback/okta"},
	{"id":"keycloak","label":"Keycloak","issuer":"https://sso.example.org/realms/engineering","client_id":"coyote","client_secret_env":"KEYCLOAK_LOGIN_SECRET","callback_uri":"https://ci.example.org/auth/callback/keycloak"},
	{"id":"custom","label":"Engineering SSO","issuer":"https://id.example.org","client_id":"coyote","client_secret_file":"/run/secrets/custom_oidc","callback_uri":"https://ci.example.org/auth/callback/custom"}
]
```

Use the actual tenant ID for Entra, not a tenant-agnostic discovery alias. Authentik, Auth0 and other providers use the same fields with their own discovery issuer. Keep the existing Google registration ID and tenant settings when migrating that registration into the array. Treat provider labels as public.

`GET /api/auth/config` returns `providers` with only `id`, `label` and a same-origin `login_url`. The existing `login_url` remains `/auth/login`, which starts the first provider. Until the chooser ships, use `/auth/login/{id}` to pick another provider. A native OIDC global administrator can read `GET /api/admin/oidc/registrations` for active registration IDs, labels, issuers, admission tenants and supported approval methods. Neither endpoint returns OAuth credentials, client IDs, or secret references.

### Legacy single-provider configuration

| Environment | Helm `auth.oidc` | Purpose |
| --- | --- | --- |
| `OIDC_ISSUER_URL` | `issuerURL` | Pinned issuer URL. HTTP is allowed only for `localhost` and numeric loopback addresses; use HTTPS for other hosts, including development container service names. |
| `OIDC_REGISTRATION_ID` | `registrationID` | Stable lowercase identifier; omitted defaults to `default`. Explicitly name the registration before configuring a directory tenant. |
| `OIDC_GOOGLE_HOSTED_DOMAIN` | `googleHostedDomain` | Optional exact Google Workspace domain for **first binding**, only with `https://accounts.google.com`. Match the signed `hd` claim, not the email suffix or the login request hint. |
| `OIDC_DIRECTORY_TENANT_ID` | `directoryTenantID` | Optional stable Workspace customer ID (`C...`, not `my_customer`). Requires an explicit registration ID and hosted domain. Reserves the directory namespace only; it does not enable directory access. |

Schema 71 reserves each configured registration ID permanently on startup. The pin contains the exact issuer URL, hosted-domain restriction, directory customer (if any) and admission tenant. The admission tenant is the configured Workspace customer ID if present, otherwise the configured Google hosted domain if present, otherwise the exact issuer URL. A customer ID here names the approval scope; the signed `hd` claim does not prove directory membership. The server rejects changes to a reserved authority, reuse of a pinned issuer under another ID, and conflicts with an existing schema-70 directory pin. Client secrets and client IDs are not part of the pin. Registration activity and credentials remain deployment configuration, not database or API resources.

## Login Requests and Rollouts

By default, the session cookie is Secure on HTTPS and not Secure on HTTP loopback. Registry mode derives this from `COYOTE_PUBLIC_URL`; legacy mode derives it from `OIDC_REDIRECT_URL`. An explicit `SESSION_COOKIE_SECURE` overrides the session setting only, not the temporary login binding cookie. Keep Secure enabled on HTTPS deployments.

Schema 72 adds short-lived Postgres login requests. Each attempt has its own host-only, HTTP-only, SameSite=Lax browser cookie, secure over HTTPS. Postgres holds state and browser-binding digests, the registration ID, exact callback URI and configuration revision, the nonce and verifier, and a ten-minute expiry. A correlated callback (including an IdP error) consumes the row atomically before exchange. Crossed callbacks, replays, expired attempts, retired providers and incompatible revisions cannot exchange a code. Coyote validates a response `iss` when present and requires it when discovery advertises support. Each API replica can consume requests and periodically deletes expired ones. Restrict database access and do not log SQL bind values or browser callback queries at proxies, ingress, IdPs, or APM collectors.

1. Apply schema 72 with the matching migration image. Before enabling the new API, route `/auth` and its subpaths to the backend without path rewrites. Keep the canonical public origin and shared session secret unchanged for existing sessions. For legacy configuration without a public URL, the callback remains usable, but set `COYOTE_PUBLIC_URL` explicitly for administrative same-origin mutations.
2. Update registration configuration on all API replicas together. Drain or stop old API replicas before serving an issuer/client/callback change or retirement; a stale replica still enforces its old deployment configuration. Pending pre-72 login attempts must restart. Registry changes do not require replacing workers or reissuing existing PATs or machine credentials.
3. To retire a registration, remove it from the registry on every replica and disable its OAuth client at the provider if appropriate. Leave its durable pin and existing bindings intact. Ordinary retirement does not end existing local sessions; explicitly retire an identity to revoke its sessions. If re-enabling the same registration, bump `revision` to prevent a recent old attempt from becoming valid again.
4. To rotate a secret without changing the client ID, create the new secret, update the reference or value, restart all replicas and retire the old secret after the overlap. Protect the session secret separately. Ordinary rotation does not change the login revision; bump `revision` in registry mode when intentionally rejecting in-flight requests. No database pin change is needed.
5. Before changing a client ID, verify subject stability at the provider (including pairwise subject identifiers) and test a bound manual administrator. Client-ID changes reject pending logins and never remap subjects. If a new client receives different subjects, stop and plan an explicit recovery and onboarding path. Keep a separately bound manual recovery administrator and remove stale bootstrap settings referencing a retired provider before startup.

## First binding and recovery

An active profile must exist before login. Unbound profiles require a pending approval for their registration and tenant, and must pass the configured tenant check. An established binding resolves by the exact issuer and subject regardless of changed or missing email or `hd`. Google issuer spelling is kept verbatim, including the legacy `accounts.google.com` value. Sign-in does not provision or reactivate users, link directory identities, or change roles. Binding consumes the approval and commits with the first-bind audit event; an inactive profile cannot bind or sign in.

An active native OIDC global administrator can inspect (`GET`), set (`PUT`) or revoke (`DELETE`) `/api/users/{id}/oidc-approval`. Mutations require same-origin browser evidence against `COYOTE_PUBLIC_URL`; PATs, machine credentials and trusted-header identities cannot use these operations. GET returns `data.approval`, which is `null` when no approval is pending. PUT and DELETE return 204. One approval is allowed per human; a conflicting approval must be revoked before replacement. Revocation does not unbind a user. Use one of these bodies, with the actual registration ID and admission tenant:

```json
{"registration_id":"google-work","tenant":"C12345","method":"verified_email"}
```

```json
{"registration_id":"work","tenant":"https://id.example.org","method":"exact_subject","issuer":"https://id.example.org","subject":"verified-immutable-subject"}
```

- `verified_email` is supported only for Google. The token must carry boolean `email_verified: true` and an address Google is authoritative for (a Gmail address or a Google Workspace identity with a valid signed `hd`). The normalized email must equal the existing provisioning email. Third-party Google account emails without `hd` require exact-subject approval.
- `exact_subject` requires independently verified evidence of both the exact issuer spelling and opaque subject for this OIDC client. Do not infer a subject from an email, directory user ID or an unverified token. The email claim is not used for this method.

### Schema 71 Cutover

1. Before switching, verify at least one active manually assigned administrator can sign in with the existing Google binding. Keep the existing registration ID, issuer, hosted domain, directory customer, callback URL and session secret. Without a directory pin, an omitted registration ID continues to mean `default`. Do not alter existing identity bindings or the schema-70 pin.
2. Review unbound humans, including admins. Migration 71 does not backfill approvals or historical provider attribution. After upgrading, explicitly approve each intended profile through the API or leave it pending. Do not admit the whole previous user list by email.
3. If no bound administrator can recover access, configure a scoped bootstrap entry before cutover. Set `BOOTSTRAP_ADMIN_EMAILS`, `OIDC_BOOTSTRAP_REGISTRATION_ID` and `OIDC_BOOTSTRAP_TENANT` to the intended authority. For Google with trustworthy email, omit `OIDC_BOOTSTRAP_SUBJECT`; otherwise supply the independently verified subject and exactly one email. Exact-subject bootstrap uses the configured issuer spelling. An absent human is provisioned as a manual admin; an existing active admin keeps its binding and role. An existing non-admin is not promoted in OIDC mode; use an unused recovery address or get the intended human explicitly promoted before cutover. Bootstrap never reactivates users, replaces a conflicting approval, or recreates a revoked approval. In Helm, set `auth.bootstrapAdminEmails` and `auth.oidc.bootstrapRegistrationID`, `bootstrapTenant` and optionally `bootstrapSubject`. Remove bootstrap settings once recovery access is verified.
4. Apply schema 71 and switch all API replicas together. Do not leave a pre-71-auth binary serving callbacks: it can still bind an unscoped profile. The migration is forward-only; use a forward fix, not an uncoordinated downgrade to the old admission behavior. Verify bound admin login, then verify an approved and an unapproved test profile before reopening onboarding.

## Directory identity boundary

Google Workspace directory reconciliation and effective authorization remain Google-only. In registry mode set `COYOTE_DIRECTORY_REGISTRATION_ID` (Helm: `server.directory.registrationID`) to the Google Workspace registration already pinned to the directory customer. The legacy single-provider setup can still select its sole registration implicitly. Directory evidence is tied to the existing registration, customer, immutable directory identity and durable Google issuer/subject binding. An approval or session from an unrelated issuer confers no Google directory roles. See [Google Workspace directory](../../deploy/docs/google-workspace-directory.md). Pin and approval ledger events contain only the registration ID and, for approvals, the method; no email, issuer, subject, credentials or directory evidence are written in event metadata.
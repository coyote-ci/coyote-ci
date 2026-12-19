# OIDC provider registration

Native OIDC supports arbitrary standards-compatible providers configured at deployment. It uses authorization code flow with S256 PKCE, independent state and nonce, and signed ID tokens. Coyote verifies the issuer, audience, authorized party when applicable, expiry, nonce and subject before resolving the local identity. The legacy single-provider settings still use `/auth/login` and `/auth/callback`.

## Opt-in authentication catalog

Schema 74 supports one application-owned authentication catalog plus one deployment-owned recovery registration. Schema 75 adds the administrative API and durable candidate verification. Without `COYOTE_AUTH_PROVIDER_RECOVERY_FILE`, the deployment registry and legacy settings below behave as before. The opt-in is for installations with an existing bound, active direct global administrator. It does not bootstrap an installation, import the deployment registry, or auto-link accounts.

The effective catalog is resolved per login, callback, and public provider listing. Only one source is effective: an eligible application revision or the deployment recovery registration. Providers are never merged. Named callback URIs are `${COYOTE_PUBLIC_URL}/auth/callback/{id}`; `/auth/login` selects the first effective provider. See [application configuration operations](../../deploy/docs/application-configuration.md#authentication-catalog-and-recovery) for the opt-in file and rollout procedure.

Application writes use expected revisions, validate settings and OIDC discovery before taking database locks, and commit pins, settings, encrypted credentials, and audit events together. Discovery is not proof of working candidate credentials. Credentials removed from the effective catalog are retired; immutable authority pins and identity bindings remain. A different provider requires a separately approved identity, not a binding change. Directory-derived project roles require the effective Google registration and its pinned tenant; no GitHub identity inherits those grants.

The administrative API uses the typed authentication catalog lifecycle. Generic configuration writers reject authentication catalog mutations. The guarded publication transaction rechecks the expected and effective revisions, live administrator and session generation, immutable proof, and recovery and credential invariants before committing. A conflict does not partially publish or consume proof.

Each new login stores the effective **catalog** revision with its state and browser correlation. After exchange, callback admission compares that revision under a shared catalog lock in the transaction that resolves the user, writes a binding audit, consumes any approval, and authorizes the session. Publication takes the exclusive lock. If publication wins, the attempt must start again. If admission wins, the already-authorized session can remain valid. No provider request runs under the lock, and the session cookie is issued only after commit.

Dynamic OIDC discovery and token/key requests use verified HTTPS, the issuer origin or an explicitly allowed endpoint origin, and bounded direct connections to validated public addresses. Redirects and outbound proxies are not used. GitHub.com uses its fixed authorization and API origins. These new outbound restrictions do not change legacy deployment mode.

### Verify a candidate

Use the [authentication provider REST API](../../docs/guides/rest-api.md#manage-authentication-providers) with a native global administrator browser session. Register the exact named callback URI with the provider before testing. Start authorization in that same browser, follow the returned URL, then check the operation status and publish the verified operation explicitly. The callback rechecks discovery endpoints and exchanges the code with the candidate client credentials. For OIDC it validates the signed ID token and relevant claims; for GitHub.com it verifies the authenticated user's immutable identifier. This flow never signs the tester in, binds or admits an identity, consumes an approval, or issues a Coyote session.

The provider's cross-site redirect loads a same-origin completion page. That page submits the callback in the same browser, where Coyote can revalidate the administrator session even with `SESSION_COOKIE_SAME_SITE=strict`. The redirect itself does not exchange the code or consume the browser attempt.

A staged operation expires after 15 minutes. Its single-use browser attempts and successful proofs last at most 10 and 5 minutes respectively, and never outlive the operation. Failed tests can be retried while the operation is current. Activation or reactivation requires a successful test for every selected provider, and at least one must match the initiating administrator's existing issuer and subject. Ordinary changes require a test for added or reintroduced providers, OAuth-relevant setting changes, and credential replacements. Label changes, reordering, and retirement do not require OAuth proof. Successful publication removes the staged credentials; periodic cleanup removes expired and permanently stale operations.

Publication compares the tested authorization, token, and key endpoints (or the fixed GitHub.com endpoints) against the endpoints used to prepare the candidate. A mismatch prevents publication without consuming proof. Run a fresh verification against the intended provider configuration before retrying. All provider requests run before the commit transaction takes database locks. Demotion discards that administrator's staged operations and pending callbacks, even if they are promoted again before the cleanup job runs.

## Provider registry

Set `AUTH_MODE=oidc`, `COYOTE_PUBLIC_URL` to the canonical browser origin, and `OIDC_PROVIDERS` to a JSON array. The registry replaces the legacy provider settings when present. Each entry requires `id`, `label`, `client_id`, `callback_uri`, and exactly one of `client_secret_env` or `client_secret_file`. These fields refer to secrets available to the API process; do not put secret values in the registry. `kind` defaults to `oidc`; OIDC entries require `issuer`. Their optional `scopes` is a space-separated string that must include `openid`; the default is `openid email profile`, with no offline access. `revision` is an optional operator-controlled string for invalidating pending requests across a coordinated change. `google_hosted_domain` and `directory_tenant_id` apply only to eligible Google OIDC registrations. The opt-in `github` kind must omit `issuer`, `scopes`, and both Google fields.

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

`GET /api/auth/config` returns `providers` with only `id`, `label` and a same-origin `login_url`. The existing `login_url` remains `/auth/login`, which starts the first provider. The sign-in chooser displays configured labels when multiple registrations are active; a sole provider keeps one-click sign-in. A native browser-session global administrator can read `GET /api/admin/oidc/registrations` for active registrations, including their `kind`, issuers, admission tenants and supported methods. Neither endpoint returns OAuth credentials, client IDs, or secret references.

### GitHub.com and Google together

Create a dedicated [GitHub.com OAuth App](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/creating-an-oauth-app) for human Coyote sign-in, with homepage `https://ci.example.org` and authorization callback URL **`https://ci.example.org/auth/callback/github`** for registration ID `github`. Use the deployment's real HTTPS origin and exact named path. This app is not a GitHub App for SCM or webhooks, a repository credential, or a GitHub Actions workload identity. Do not reuse an OAuth App that has asked for scopes: Coyote requests none and rejects tokens unless the response explicitly reports an empty scope. Use a separate app for each environment.

Store the client secret in the server's secret environment or a read-only secret file. Use the existing [Helm Secret reference](../../deploy/helm/README.md) or [Compose secret configuration](../../deploy/docs/single-host-compose.md); keep secrets out of registry JSON, source control, and logs.

```json
[
	{"kind":"oidc","id":"default","label":"Google","issuer":"https://accounts.google.com","client_id":"google-client-id","client_secret_env":"GOOGLE_LOGIN_SECRET","callback_uri":"https://ci.example.org/auth/callback"},
	{"kind":"github","id":"github","label":"GitHub","client_id":"github-client-id","client_secret_env":"GITHUB_LOGIN_SECRET","callback_uri":"https://ci.example.org/auth/callback/github"}
]
```

When moving legacy Google to the registry, copy its actual registration ID (`default` if omitted), exact issuer spelling, hosted domain and directory customer, client ID, exact callback, and effective scopes (`OIDC_SCOPES` or the defaults). Leave `revision` unset for an unchanged legacy revision, put Google first to preserve the default, and keep the public origin and session secret unchanged. A secret reference can change without changing the revision. Preserve any pinned directory registration selection and verify a separately bound recovery administrator before adding GitHub. Do not change the pinned identity authority or reorder effective scopes as part of this migration.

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

Schema 72 adds short-lived Postgres login requests. Each attempt has its own host-only, HTTP-only, SameSite=Lax browser cookie, secure over HTTPS. Postgres holds state and browser-binding digests, the registration ID, exact callback URI and configuration revision, the nonce and verifier, and a ten-minute expiry. A correlated callback (including an IdP error) consumes the row atomically before exchange. Crossed callbacks, replays, expired attempts, retired providers and incompatible revisions cannot exchange a code. Each API replica can consume requests and periodically deletes expired ones. Restrict database access and do not log SQL bind values or browser callback queries at proxies, ingress, IdPs, or APM collectors.

For OIDC providers, Coyote validates a response `iss` when present and requires it when discovery advertises support. For GitHub.com OAuth, Coyote requires exactly one `iss` matching `https://github.com/login/oauth`, including on a provider denial. This callback issuer is not a registration setting and does not change the durable identity namespace `urn:coyote:identity:github.com`.

1. Apply schema 72 with the matching migration image. Before enabling the new API, route `/auth` and its subpaths to the backend without path rewrites. Keep the canonical public origin and shared session secret unchanged for existing sessions. For legacy configuration without a public URL, the callback remains usable, but set `COYOTE_PUBLIC_URL` explicitly for administrative same-origin mutations.
2. Update registration configuration on all API replicas together. Drain or stop old API replicas before serving an issuer/client/callback change or retirement; a stale replica still enforces its old deployment configuration. Pending pre-72 login attempts must restart. Registry changes do not require replacing workers or reissuing existing PATs or machine credentials.
3. To retire a registration, remove it from the registry on every replica and disable its OAuth client at the provider if appropriate. Leave its durable pin and existing bindings intact. Ordinary retirement does not end existing local sessions; disable the affected Coyote users if their sessions must end. For GitHub rollback, retain the working Google registration and use a coordinated configuration rollback rather than downgrading schema or binaries. Verify recovery-admin access afterward. If re-enabling the same registration, bump `revision` to prevent a recent old attempt from becoming valid again.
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

### Approving a GitHub identity

Look up a known GitHub username using the public API. The example uses Ruby's integer parser to avoid rounding large IDs:

```sh
curl -fsS https://api.github.com/users/USERNAME | ruby -rjson -e 'profile = JSON.parse(STDIN.read); id = profile.fetch("id"); abort "not a GitHub user" unless profile.fetch("type") == "User" && id.is_a?(Integer) && (1..9223372036854775807).cover?(id); puts id'
```

Confirm that the returned ID belongs to the intended contributor through a separate trusted channel, for example by asking them to independently retrieve it and confirm it during an established team conversation. A public lookup alone does not prove that the person requesting access controls the account.

In **Settings → Users → Sign-in approval**, choose the active, unbound Coyote human and the GitHub registration, enter the numeric ID, confirm verification, and create the approval. GitHub supports exact subject only; the fixed issuer and tenant are both `urn:coyote:identity:github.com`. The first successful sign-in consumes the approval and binds that ID to the existing Coyote UUID. Username and email changes do not change the binding or overwrite the Coyote profile. One human can have only one external binding. Revoke a pending approval to stop first binding, or disable the user to block sign-in and invalidate existing sessions. Revoking an approval never unbinds an account.

### Schema 71 Cutover

1. Before switching, verify at least one active manually assigned administrator can sign in with the existing Google binding. Keep the existing registration ID, issuer, hosted domain, directory customer, callback URL and session secret. Without a directory pin, an omitted registration ID continues to mean `default`. Do not alter existing identity bindings or the schema-70 pin.
2. Review unbound humans, including admins. Migration 71 does not backfill approvals or historical provider attribution. After upgrading, explicitly approve each intended profile through the API or leave it pending. Do not admit the whole previous user list by email.
3. If no bound administrator can recover access, configure a scoped bootstrap entry before cutover. Set `BOOTSTRAP_ADMIN_EMAILS`, `OIDC_BOOTSTRAP_REGISTRATION_ID` and `OIDC_BOOTSTRAP_TENANT` to the intended authority. For Google with trustworthy email, omit `OIDC_BOOTSTRAP_SUBJECT`; otherwise supply the independently verified subject and exactly one email. Exact-subject bootstrap uses the configured issuer spelling. An absent human is provisioned as a manual admin; an existing active admin keeps its binding and role. An existing non-admin is not promoted in OIDC mode; use an unused recovery address or get the intended human explicitly promoted before cutover. Bootstrap never reactivates users, replaces a conflicting approval, or recreates a revoked approval. In Helm, set `auth.bootstrapAdminEmails` and `auth.oidc.bootstrapRegistrationID`, `bootstrapTenant` and optionally `bootstrapSubject`. Remove bootstrap settings once recovery access is verified.
4. Apply schema 71 and switch all API replicas together. Do not leave a pre-71-auth binary serving callbacks: it can still bind an unscoped profile. The migration is forward-only; use a forward fix, not an uncoordinated downgrade to the old admission behavior. Verify bound admin login, then verify an approved and an unapproved test profile before reopening onboarding.

## Directory identity boundary

Google Workspace directory reconciliation and effective authorization remain Google-only. In registry mode set `COYOTE_DIRECTORY_REGISTRATION_ID` (Helm: `server.directory.registrationID`) to the Google Workspace registration already pinned to the directory customer. The legacy single-provider setup can still select its sole registration implicitly. Directory evidence is tied to the existing registration, customer, immutable directory identity and durable Google issuer/subject binding. An approval or session from an unrelated issuer confers no Google directory roles. See [Google Workspace directory](../../deploy/docs/google-workspace-directory.md). Pin and approval ledger events contain only the registration ID and, for approvals, the method; no email, issuer, subject, credentials or directory evidence are written in event metadata.

## Staging Acceptance Checklist

Run only against an authorized HTTPS staging deployment with a dedicated GitHub OAuth App, separate Google recovery admin, and disposable GitHub accounts. Use separate browser profiles for each identity. Record the deployment revision, case, and pass/fail without retaining secrets or callback query strings. Do not export HARs or enable raw request/response logging. This checklist is for live validation; mocked tests do not satisfy it.

1. Deploy both registrations on all replicas. In a signed-out browser confirm the chooser shows both configured labels. Verify the bound Google admin can still sign in and open Users.
2. With the unapproved GitHub test account, inspect only the outbound authorize request's `code_challenge_method=S256` and presence of `code_challenge`, with no requested scope or nonce. Complete the callback against the real provider and confirm login is denied.
3. Approve the verified ID on a staging Coyote user with a manual project viewer grant but no maintainer or directory grants. Sign in again. Successful sign-in with the unchanged adapter confirms GitHub accepted the verifier and the token response contained an explicit empty `scope`. If it fails, do not relax validation: isolate the failing stage with safe status/field-presence indicators in staging, without capturing token bodies, verifier, code, or secret, and report the discrepancy. Confirm the expected UUID and profile, approval consumption and one bind audit event, permitted viewer access, and denial of a maintainer-only operation.
4. With separate disposable fixtures, verify a revoked approval and a disabled user with a pending approval cannot bind. Disable the already-bound test user and confirm an existing browser session loses access and a fresh login is denied. Restore only disposable fixtures if needed for later tests.
5. Change only a dedicated test account's username and email. Look up the new username, verify the same numeric ID, and sign in again to confirm the same Coyote UUID, profile, and grants. Attempt GitHub login using a test identity whose email matches an existing Google-bound Coyote user; verify no auto-link or reassignment, and that Google still resolves to its own UUID. Verify a Google directory-only grant is not available to the GitHub-bound user.
6. Inspect staging application, ingress/proxy, tracing and audit records and public responses during successful and denied attempts. Callback logs must omit queries; credentials, tokens, authorization codes and raw upstream bodies must not appear. Inspect results in place and record pass/fail only. Finally retire GitHub on all replicas, verify new GitHub attempts fail, verify existing local session behavior, and confirm the Google recovery admin can still sign in.
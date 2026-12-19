# OAuth provider registration

At schema 76, native sign-in uses only the eligible, application-managed OAuth catalog. Configure Google, a standards-compatible OIDC provider, or GitHub.com in **Auth Providers** or through the [administrative API](../../docs/guides/rest-api.md#manage-authentication-providers). There is no deployment provider registry, native email bootstrap or fallback OAuth provider. See [native authentication operations](../../deploy/docs/native-authentication.md) for first installation, upgrade and recovery.

## Register a provider

1. Select a stable, lowercase registration ID. Register exactly `${COYOTE_PUBLIC_URL}/auth/callback/<id>` with the provider. The unqualified callback is not supported. `/auth/login` starts the first eligible provider; `/auth/login/<id>` starts the selected provider.
2. For OIDC, create a confidential client with discovery, signed ID tokens and S256 PKCE. Enter the exact HTTPS issuer (including its tenant or realm path and any trailing slash), client ID and write-only client secret. Optional `scopes` is an array and must include `openid`; the default is `openid email profile`. Use the actual tenant ID for Microsoft Entra ID, not a tenant-agnostic discovery alias.
3. Provide any required endpoint allowlist as exact HTTPS origins. Coyote uses verified TLS and bounded direct connections to validated public addresses, without redirects or outbound proxies. Private-network endpoints are not supported. Built-in Google endpoint origins and GitHub.com's fixed endpoints are handled by their adapters.
4. If using Google Workspace reconciliation, retain the exact issuer, registration ID, signed hosted-domain restriction and directory customer ID (`C...`). The directory customer is an immutable scope, not an ID-token claim. Set `COYOTE_DIRECTORY_REGISTRATION_ID` to the effective Google registration. A different issuer cannot confer those directory grants.

Keep credentials out of the deployment config, browser logs and Git. Provider settings and encrypted credentials are published through the typed catalog lifecycle, not generic application configuration writes. The immutable pin contains registration, issuer and tenant attributes, not client ID or credentials. Preserve existing pins and bindings through client changes. Test that a new client receives the same subject before changing it; providers can issue client-specific subjects.

### GitHub.com sign-in

Use a dedicated [GitHub.com OAuth App](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/creating-an-oauth-app) for each environment. For registration ID `github`, use the exact callback `https://ci.example.org/auth/callback/github`. This is not a GitHub App for SCM, webhooks or workload identity. Set kind `github`, client ID and secret; omit issuer, scopes and Google fields. Coyote asks for no scopes and rejects an OAuth token response without an explicit empty `scope`.

GitHub admission supports exact subject only. Its tenant and durable issuer are both `urn:coyote:identity:github.com`; the OAuth response `iss` is `https://github.com/login/oauth`. The subject is the canonical numeric account ID, never the username or email. Independently confirm account control; a public profile lookup alone is not proof. In recovery, use the [exact administrator proof procedure](../../deploy/docs/native-authentication.md#onboard-an-exact-external-administrator).

## Verify and publish a candidate

Start candidate authorization in the same browser tab as the initiating administrator session. Register the qualified callback before testing. The callback rechecks discovery endpoints, exchanges the code with candidate credentials, then validates OIDC signed ID-token claims or the immutable GitHub account identity. It does not sign in, bind a user, consume an admission approval or issue a session. The same-origin completion relay supports Strict administrator cookies without exposing the cross-site callback parameters to logs.

Staging expires after 15 minutes. An individual attempt and proof last at most 10 and 5 minutes respectively, and never outlive the operation. Use explicit publication and its expected revision. Activation and reactivation require every selected provider to be verified and at least one exact identity proof for the ordinary acting administrator. Added or reintroduced providers, OAuth-relevant settings, and replacement credentials require proof. Label edits, reordering and retirement do not. Restricted local recovery must stage a complete ordered replacement with credentials for every provider and prove a separate exact external administrator. It cannot publish an unverified change or an incomplete repair.

Publication rechecks administrator eligibility, proof, endpoints, expected revision, policy epoch and credentials before changing the durable catalog. Drift or a conflicting publish requires fresh verification. Historical pins and bindings survive provider retirement. Published changes are effective without a restart only for eligible application-mode replicas; publication does not switch the deployment mode. Complete coordinated policy rollouts before admitting traffic.

## Login requests and rollouts

`GET /api/auth/config` exposes public registration IDs, labels and login URLs only when eligible; `/auth/login` chooses the first registration. It never includes credentials. Deployment and recovery modes offer only [restricted local login](../../deploy/docs/native-authentication.md#mode-and-file-contract).

Native OAuth uses code flow with S256 PKCE, independent state and nonce, and signed ID tokens for OIDC. Login requests are short-lived durable PostgreSQL rows bound to a host-only browser cookie, an exact registration, callback and effective revision. The server consumes a correlated request before exchange and fences identity admission against publication. Stale, expired, crossed or replayed callbacks cannot create a session. Coyote requires response `iss` when OIDC discovery advertises support, verifies it when present, and requires exactly one matching GitHub callback issuer. No provider request runs under the admission lock.

Keep canonical HTTPS and the same shared browser signing secret across replicas. Do not cache or log authentication paths with query strings, request bodies, response bodies or cookie values. Preserve `strict-origin`, same-origin evidence, and Strict relay behavior at proxies. To retire a provider, publish the updated catalog; the durable pin and user bindings stay in place. If sessions must end, disable affected Coyote users. Never change credential deployment settings to bypass verification or roll back to an old image on an incompatible schema.

## First binding and recovery

An active profile must exist before login. An unbound profile requires an approval for its registration and tenant. An established binding resolves by exact issuer and subject, not email or username. OAuth sign-in does not create or reactivate users, link directory identities or grant roles. First binding consumes approval and commits its audit event before the browser session is issued.

An ordinary native global administrator can inspect (`GET`), set (`PUT`) or revoke (`DELETE`) `/api/users/{id}/oidc-approval` with same-origin evidence for writes. `verified_email` applies only to Google's authoritative verified email (Gmail or a Workspace identity with the valid signed hosted-domain claim); the normalized email must equal the profile's provisioning address. `exact_subject` requires independently verified exact issuer and subject, never a value inferred from email, username or an unverified token. Revoking approval does not unbind an existing user. Local recovery is limited to exact approval operations for eligible separate direct global administrators; header identities and bearer credentials cannot administer native approvals.

## Staging acceptance checklist

Use only authorized disposable identities and a dedicated HTTPS staging OAuth App. Verify a bound Google administrator and a separately approved GitHub account, deny an unapproved or disabled identity, and check preserved UUIDs, exact approval consumption, one binding audit and correct project authorization. Confirm email or username changes never rebind accounts and a GitHub session does not inherit Google directory grants. Verify qualified callbacks, same-tab candidate proof, no secret leakage and provider retirement without reintroducing a configuration fallback. Observe status and field presence only; do not collect callback queries, HARs or raw upstream bodies.
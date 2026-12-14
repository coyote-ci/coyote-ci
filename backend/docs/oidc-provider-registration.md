# OIDC provider registration

Native OIDC uses one operator-configured registration per deployment. Coyote verifies issuer, audience, signature, expiry and nonce before using claims. Client configuration, default scopes, `/auth/login`, `/auth/callback` and session cookies do not change. Configure the same registration on every API replica.

| Environment | Helm `auth.oidc` | Purpose |
| --- | --- | --- |
| `OIDC_ISSUER_URL` | `issuerURL` | Pinned issuer URL. HTTP is allowed only for `localhost` and numeric loopback addresses; use HTTPS for other hosts, including development container service names. |
| `OIDC_REGISTRATION_ID` | `registrationID` | Stable lowercase identifier; omitted defaults to `default`. Explicitly name the registration before configuring a directory tenant. |
| `OIDC_GOOGLE_HOSTED_DOMAIN` | `googleHostedDomain` | Optional exact Google Workspace domain for **first binding**, only with `https://accounts.google.com`. Match the signed `hd` claim, not the email suffix or the login request hint. |
| `OIDC_DIRECTORY_TENANT_ID` | `directoryTenantID` | Optional stable Workspace customer ID (`C...`, not `my_customer`). Requires an explicit registration ID and hosted domain. Reserves the directory namespace only; it does not enable directory access. |

Schema 71 reserves each configured registration ID permanently on startup. The pin contains the exact issuer URL, hosted-domain restriction, directory customer (if any) and admission tenant. The admission tenant is the configured Workspace customer ID if present, otherwise the configured Google hosted domain if present, otherwise the exact issuer URL. A customer ID here names the approval scope; the signed `hd` claim does not prove directory membership. The server rejects changes to a reserved authority and conflicts with an existing schema-70 directory pin. Client secrets and client IDs are not part of the pin; ordinary secret rotation needs no database change. Check IdP subject stability before changing a client ID. Registration activity and credentials remain deployment configuration, not database or API resources.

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

Google Workspace directory reconciliation and effective authorization remain unchanged. Directory evidence is tied to the existing registration, customer, immutable directory identity and durable OIDC binding. An approval confers no directory roles. See [Google Workspace directory](../../deploy/docs/google-workspace-directory.md). Pin and approval ledger events contain only the registration ID and, for approvals, the method; no email, issuer, subject, credentials or directory evidence are written in event metadata.
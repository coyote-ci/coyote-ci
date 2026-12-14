# OIDC provider registration

Native OIDC uses one operator-configured registration per deployment. The registration pins the issuer for discovery and token verification. Coyote verifies audience, signature, expiry and nonce before using claims. Existing client configuration, default scopes, routes and session keys do not change. Configure the same registration on every API replica.

| Environment | Helm `auth.oidc` | Purpose |
| --- | --- | --- |
| `OIDC_ISSUER_URL` | `issuerURL` | Pinned issuer URL. HTTP is allowed only for `localhost` and numeric loopback addresses; use HTTPS for other hosts, including development container service names. |
| `OIDC_REGISTRATION_ID` | `registrationID` | Stable lowercase identifier; omitted defaults to `default`. Explicitly name the registration before configuring a directory tenant. |
| `OIDC_GOOGLE_HOSTED_DOMAIN` | `googleHostedDomain` | Optional exact Google Workspace domain for **first binding**, only with `https://accounts.google.com`. Match the signed `hd` claim, not the email suffix or the login request hint. |
| `OIDC_DIRECTORY_TENANT_ID` | `directoryTenantID` | Optional stable Workspace customer ID (`C...`, not `my_customer`). Requires an explicit registration ID and hosted domain. Reserves the directory namespace only; it does not enable directory access. |

Treat the registration ID and its issuer/directory tenant as immutable once assigned. Changing OAuth credentials for the same registration does not require a new ID. Do not recycle the ID for a different issuer or customer. The contract is deployment configuration, not a mutable database or API resource. A change of authority requires explicit operator review of existing unbound preauthorizations before deploying it. When enabling a hosted-domain restriction, update replicas together so an old replica cannot admit an out-of-domain first bind during a rolling update.

## First binding and recovery

- A previously unbound, active profile is eligible only under the deployment's sole registration. An administrator must already have preauthorized its exact email; a verified email is used only to claim that unbound invitation. Unknown emails are not provisioned. If configured, a missing, invalid or different hosted domain prevents the first bind. Leaving the domain unset preserves the existing invite-only policy, including for consumer Google accounts.
- An established binding resolves only by the exact issuer and subject, even if the email or hosted domain changes. Google issuer spelling is kept verbatim, including the legacy `accounts.google.com` value when returned by Google. Neither an email match nor a registration ID can replace a binding. Inactive profiles still cannot sign in.
- Administrators created by `BOOTSTRAP_ADMIN_EMAILS` follow the same admission policy while unbound; bootstrap does not exempt them or reactivate anyone. Verify a manually assigned recovery administrator can sign in before tightening policy. An already-bound active recovery administrator can still authenticate when the directory service is unavailable; Google OIDC itself must still be available.
- Additional registrations or provider selection must not reuse this deployment-wide admission rule: explicitly scope unbound invitations to their approved registration and tenant before enabling multiple providers.

## Directory identity boundary

A future adapter must establish the relationship between the **stored** OIDC issuer/subject and an immutable directory subject in the configured registration/customer. The association contract checks that exact pair and namespace against trusted adapter evidence. It does not derive a Directory user ID from a Google `sub`, match by email, or treat `hd` as proof of customer membership. No Google immutable identity linkage is assumed here. An authoritative way to verify that relationship is required before enabling the adapter. No directory API calls, links, mappings, reconciliation jobs, or grants are enabled by these settings.

There is no schema change or attribution backfill. Existing identities, roles, memberships, credentials and authentication generations are unchanged. First binding still writes its existing audit event in the same transaction as the binding. Startup config is operator-managed and not an in-app mutation. No provider claims or directory evidence are written to the ledger.
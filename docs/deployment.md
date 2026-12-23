# Choose and verify a Coyote deployment

Start with [packaged Docker Compose evaluation](../deploy/docs/single-host-compose.md#first-installation) to try a saved build without compiling Coyote. Use [authenticated Compose](../deploy/docs/single-host-compose.md#authenticated-deployment) for a shared site on one dedicated Docker host. Kubernetes is optional; choose it if you already operate a cluster or need execution capacity to scale independently.

For shared sites, choose an [authentication mode and provider](guides/authentication.md) and arrange [administrator recovery and identity ownership](guides/identity-administration.md) before publishing ingress.

## Choose a topology

| Path | Who it is for and what you provide | Authentication, execution and state | Operator responsibility and limits |
| --- | --- | --- | --- |
| [Contributor development](contributing/local-development.md) | Coyote contributors with a source checkout, Git, Docker and Compose v2 | Loopback synthetic admin by default; Docker steps, bundled PostgreSQL 17 and local blob volumes | Build from source and keep it private. The dev stack passes the daemon socket into steps; it is not the packaged evaluator or a production install. |
| [Packaged Compose evaluation](../deploy/docs/single-host-compose.md#first-installation) | First-time evaluators with a trusted Linux amd64 or arm64 Docker host, Compose 2.24.4+ and Buildx | Explicit disabled-auth overlay; Docker worker; bundled PostgreSQL 17 and filesystem volumes | Keep the port on loopback. Use a disposable project and trusted proof workload. Published ARM64 runtime evidence does not establish AMD64 runtime acceptance. |
| [Authenticated Compose](../deploy/docs/single-host-compose.md#authenticated-deployment) | Teams running a single dedicated Docker host with the packaged release | HTTPS OIDC, or a trusted authenticating proxy with the header overlay; Docker worker; bundled or external PostgreSQL, filesystem or opt-in GCS | Own ingress, credentials, Docker host and storage. One host is a failure domain. Keep the step socket disabled and keep the worker and daemon workspace paths aligned. |
| [Kubernetes and Helm](../deploy/helm/README.md#install-a-published-release) | Cluster operators with Helm OCI support, kubectl, pre-created execution namespace when enabling workers, ingress and registry access | HTTPS OIDC; optional Kubernetes worker; external PostgreSQL and a writable PVC or opt-in GCS | Provision DB, secrets, certificates and storage. The chart installs neither these dependencies nor an IdP. Separate execution capacity does not imply API or DB high availability. |
| [External PostgreSQL](../deploy/docs/single-host-compose.md#authenticated-deployment) and [GCS storage](../deploy/docs/gcp-gcs-artifacts.md) | Storage choices for a self-hosted site, not separate topologies | DB connectivity for migrator and runtime consumers; GCS access only where configured. Filesystem is the default. | Manage network access, verified DB TLS, schema permissions and least-privilege storage identities. Back up metadata and authoritative bytes together. Changing providers does not copy data. |
| [Optional MCP](guides/mcp.md#deploy-and-connect) | Operators providing authenticated read-only diagnostics to agents | Standalone, Compose profile or Helm ClusterIP; uses the migrated DB and scoped human PATs; no worker or artifact-store access needed | Supply controlled routing and test bearer denial and allowed operations. Not enabled by installing the web UI; do not expose it through an unauthenticated gateway. |

**Trust boundary:** Never proxy, tunnel, or publish disabled-auth evaluation. A Docker socket gives host-equivalent authority even when the API is private. Run trusted engineering workloads unless you establish additional isolation appropriate for untrusted code. A passed installation checklist does not establish hardened multi-tenant isolation. Use only a documented auth mode: the current server parser falls back to disabled for an unrecognized mode. For authenticated topology and network boundaries, start with [production operations](../deploy/docs/operations.md#protect-access).

## Select a release

1. Pick an **exact published version** that supports the intended deployment and capabilities. Use the release notice and [V3 product manifest](releases.md#v3-application-release-manifest) together. Record the version, manifest checksum, `.assembly.source.commit`, and `.compatibility.schema_target`. Do not infer publication from a Git branch, a tag, a source schema target, or a container tag.
2. Keep the digest-pinned server, frontend, worker, migrate and MCP images from that manifest together. For Compose, download the installer from the documented immutable source commit; it obtains the matching overlays and writes `release.env`. For Helm, use the manifest's OCI chart digest and the release overlay from `coyote release resolve`. Use the overlay last, as in the [Helm walkthrough](../deploy/helm/README.md#get-the-release-without-a-checkout). A CLI archive checksum, chart digest and image index digest identify different assets.
3. Use the manifest's migration image and target. Before upgrading an existing DB, check the [migration runbook](../deploy/docs/database-migrations.md) and release notes; readiness is not an upgrade or rollback plan. The CLI is optional for Compose and used by the Helm walkthrough. Follow [CLI installation](guides/cli-installation.md) for platform and archive checks, then [check CLI/server compatibility](guides/cli-installation.md#check-cli-and-server-compatibility) against the actual instance.

Deployment consumes a selected published release; it does not publish one. For
release producers, see [Publish a Completed Build](releases.md#publish-a-completed-build).
Use the [Compose](../deploy/docs/single-host-compose.md#first-installation) or
[Helm](../deploy/helm/README.md#get-the-release-without-a-checkout) guide that
matches the selected release and verify its topology-specific acceptance. Use
the selected manifest, not the declaration on the current source branch, for
the migration target. The historical 0.0.35 evidence below predates the
[schema 76 native-auth cutover](../deploy/docs/native-authentication.md#upgrade-a-pre-cutover-installation)
and does not verify native recovery. Do not reuse old deployment provider values
or assume a previous server can run against a migrated database.

## Installation acceptance

**Authenticated release gate:** Confirm the effective server `AUTH_MODE` is
exactly `oidc` or `header` before exposing the service. An unrecognized value
falls back to `disabled` in the current implementation. In a clean client with
no session or token, require denial on the protected `/api/me` route through
the intended ingress. A healthy public probe or a successful login is not
evidence that anonymous application access is denied.

Record the exact version, manifest or image digests, schema target, host architecture or cluster, selected auth/storage modes, and enabled integrations. Record the result of each applicable check; mark skipped checks as not verified. Do not record tokens, secrets, callback queries or sensitive logs.

| Check | Expected result | Where to investigate |
| --- | --- | --- |
| Process liveness | Services start and respond to their liveness probes. A successful one-shot migrator exits, rather than staying up. | Service or Pod status and logs; [installation diagnostics](../deploy/docs/operations.md#diagnose-the-installation). |
| DB and schema readiness | Migration container exits zero or Helm hook succeeds; `/api/readyz` succeeds and the migrator used the selected manifest target. | [Migration failures and retry](../deploy/docs/database-migrations.md#failure-and-retry), DB reachability, TLS and credentials. |
| Worker heartbeat | For an execution-enabled site, the intended worker appears in **Workers** with a fresh persisted heartbeat. For Docker, `docker version` inside the worker shows a daemon connection. | [Worker status](../backend/README.md#worker-status), then [queue and worker diagnostics](../deploy/docs/operations.md#diagnose-the-installation). |
| Exposure and authorization | Evaluation: only the loopback frontend is published and the synthetic user is expected. Shared site: pass the authenticated checks below before broadening ingress access. | [Protect access](../deploy/docs/operations.md#protect-access). |
| Saved build | A disposable saved job completes as `success` on the intended backend. | [First build](getting-started.md) and [execution lifecycle logs](reference/execution-lifecycle.md). |
| Persisted logs | Reopen the completed build and see the expected step marker in its recorded logs. | [Build investigation](guides/builds-and-notifications.md) and [execution lifecycle logs](reference/execution-lifecycle.md). |
| Artifact integrity | Download by build and artifact ID or from the build UI; compare exact expected bytes or a recorded checksum. | [Artifacts and releases](guides/artifacts-and-releases.md) and the configured [storage guide](../deploy/docs/gcp-gcs-artifacts.md). |
| Restart persistence | On an isolated acceptance site, restart with the same DB and blob stores. The same build, log and exact artifact remain available; the worker heartbeat returns. | [Compose persistence check](../deploy/docs/single-host-compose.md#check-persistence-and-stop) and [recovery boundaries](../deploy/docs/production-architecture.md#what-survives-a-failure). |
| Optional integrations | Verify only those enabled: MCP denies missing/invalid tokens and permits a scoped read; a configured webhook rejects an unauthorized delivery and a valid fixture reaches the intended job; a configured notification reaches its test recipient. | [MCP troubleshooting](guides/mcp.md#troubleshoot-by-error-layer), [webhook diagnostics](../deploy/docs/operations.md#github-app-webhook-troubleshooting), and [notifications](guides/builds-and-notifications.md). |

Readiness alone does not test authentication, registry access, execution, or blob storage. A saved-build proof is not a test of every integration or a security audit.

### Authenticated checks

Run these in addition to the general checks, using a restricted ingress, disposable private projects and identities, and the exact installed release. Record a check as unsupported or unverified when appropriate; do not silently substitute current source behavior for an older binary. Use independent clients for anonymous, browser, and bearer tests. Do not retain response cookies, raw credentials, sensitive bodies or callback queries in evidence.

| Check | Expected result | Where to investigate |
| --- | --- | --- |
| Release and schema | Running images and migrator match the manifest; the migration target was reached before runtime startup. HTTPS succeeds with a valid certificate; browser redirects and callbacks stay on the configured public origin with their registered paths. | [Release selection](#select-a-release), [migration runbook](../deploy/docs/database-migrations.md), [native provider configuration](guides/authentication.md#register-a-native-provider). |
| Anonymous application access | `/api/me` returns `401` when the request reaches Coyote without credentials. A trusted authenticating edge may instead deny or redirect to login; it must not return an authenticated payload. Public health/readiness endpoints such as `/api/readyz` can return `200` and are not an auth test. No public backend bypass. | [Authentication modes](guides/authentication.md), [installation diagnostics](../deploy/docs/operations.md#diagnose-the-installation). |
| Trusted headers, if enabled | An anonymous client sending identity headers still cannot access the app. A signed-in low-privilege user cannot change the identity returned by `/api/me` by supplying those headers. Confirm no alternate client route to the backend. | [Trusted proxy requirements](guides/authentication.md#trust-an-authenticating-proxy). |
| Initial and recovery administrators | Native: initialization precedes the listener; restricted local login works without an IdP or keyring in deployment/recovery, and fails in application mode. Candidate proof does not sign in or bind; after publication and the coordinated mode switch, a separate external administrator can sign in. Header: verify independent administrator access after removing bootstrap entries. | [Administrator setup and recovery](guides/identity-administration.md#establish-and-verify-administrators). |
| Ordinary human access | An approved, active user signs in as the expected profile. The user can read a granted project but cannot read an ungranted private project or use global administration. An unprovisioned identity, or an unapproved first-binding identity where approvals apply, cannot sign in. | [Provision and grant access](guides/identity-administration.md#provision-and-grant-access-to-humans), [REST authorization](guides/rest-api.md#choose-an-identity). |
| PAT scope and revocation | On a known resource the owner can access, a PAT with the release's required read scope succeeds; a valid PAT without that scope is denied even though it can identify its owner on `/api/me`. Revoke the allowed PAT and verify it no longer authenticates on the same route; check expiry similarly with a disposable token. Test without a browser session or other credentials. | [API token scope grants](../backend/docs/api-tokens.md#scope-grants), [credential lifecycle](guides/identity-administration.md#issue-rotate-and-revoke-credentials). |
| Account and machine lifecycle, if supported and enabled | Disabling a disposable human denies its old Coyote session and PAT; reactivation requires a fresh login and new PAT. For machine access, check an allowed known-ID read, denial outside the exact grant and denial after revocation or expiry. | [Human lifecycle](guides/identity-administration.md#disable-or-reactivate-a-human), [machine policy](../backend/docs/service-account-credentials.md#instance-policy). |
| Authenticated execution and stored bytes | The intended worker reports a fresh heartbeat. A user with permission runs a disposable saved job on that backend; its terminal result, reopened step log and downloaded artifact bytes agree with the proof. Repeat the persistence check where applicable. | [First build](getting-started.md), [worker diagnostics](../deploy/docs/operations.md#diagnose-the-installation). |
| SCM webhook, if enabled | Missing or invalid webhook credentials are rejected. A valid test delivery reaches the intended repository/job. Browser sign-in is not webhook authentication. | [GitHub App webhook troubleshooting](../deploy/docs/operations.md#github-app-webhook-troubleshooting). |
| MCP, if enabled | On `/mcp`, missing and invalid bearer credentials fail; a suitably scoped human PAT can perform an allowed read, and a valid but underscoped PAT cannot. Private readiness alone proves none of this. | [MCP troubleshooting](guides/mcp.md#troubleshoot-by-error-layer). |

Successful login proves neither correct authorization nor a secure deployment. Do not open ingress until the applicable access checks pass.

## What has been verified

- **Published runtime acceptance:** [0.0.35 acceptance](https://github.com/coyote-ci/coyote-ci/pull/563) records a checkout-free Linux ARM64 Compose install, persisted logs and exact artifact retrieval across a restart. It also records Kubernetes/Helm installation with HTTPS and OIDC, successful builds, and same-workload controller adoption on schema 63. It does not establish AMD64 runtime acceptance, newer-release acceptance, or node-loss recovery.
- **Candidate and fixture checks:** [Compose candidate acceptance](https://github.com/coyote-ci/coyote-ci/pull/555) covered external PostgreSQL, OIDC, trusted-header spoof protection and MCP bearer auth. Compose topology checks and Helm lint/render validate configuration, not running services. [Kind smoke harnesses](kind-kubernetes-smoke.md) exercise local execution and recovery; the [Helm kind fixture](../deploy/helm/README.md#install-and-validate) is not a real IdP login test.
- **Your site:** Repeat the checklist for the exact release and infrastructure you operate. Managed database and storage access, ingress, provider login and optional integrations depend on site configuration. A prior runtime result or a current static pass is not acceptance of your installation.

The historical Compose acceptance does not cover the local Git bundle walkthrough.

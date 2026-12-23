# Runtime behavior and diagnostic reference

For site installation and live acceptance, see [deployment-examples](https://github.com/coyote-ci/deployment-examples). Site administrators own infrastructure, maintenance and restoration.

## Protect access

See [supported authentication modes and proxy requirements](../../docs/guides/authentication.md). Never publish disabled-auth evaluation or expose a path that bypasses a trusted authenticating proxy.

## Diagnose the installation

Liveness, [database readiness](database-migrations.md#failure-and-retry), [worker heartbeat](../../backend/README.md#worker-status), [execution lifecycle logs](../../docs/reference/execution-lifecycle.md) and artifact retrieval describe different product boundaries. A healthy API does not prove a worker is able to execute or an object store can return saved bytes.

### GitHub App webhook troubleshooting

Browser login does not authenticate SCM webhooks. See the [GitHub App integration guide](../../docs/guides/github-app-integration.md) for registration, event routing and delivery troubleshooting.

## Back up and restore

Use the site owner's procedure. A recovery point must preserve PostgreSQL and the authoritative artifact and workspace bytes referenced by it; runtime writers and incompatible replicas must not continue through an inconsistent restore. See [state and failure boundaries](production-architecture.md#what-survives-a-failure).

## Personal API token cutover

See the [product token reference](../../backend/docs/api-tokens.md) for scopes and lifecycle behavior.
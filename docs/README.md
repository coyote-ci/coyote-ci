# Coyote documentation

**New here?** [Choose and verify a deployment](deployment.md), then [run your first build](getting-started.md): create a project, save a job, follow its log and download the file it produced.

| To do this | Start here |
| --- | --- |
| Choose a topology, select a release and verify an installation | [Deployment chooser and acceptance checklist](deployment.md) |
| Install an authenticated shared site | [Docker Compose](https://coyote-ci.com/docs/install/docker-compose/), [Kubernetes](https://github.com/coyote-ci/deployment-examples/tree/main/kubernetes), [authentication configuration](guides/authentication.md) |
| Provision administrators and users, grant access, or rotate credentials | [Identity administration](guides/identity-administration.md) |
| Scale execution or understand recovery limits | [Production architecture and recovery](../deploy/docs/production-architecture.md) |
| Install and configure the CLI | [CLI installation](guides/cli-installation.md) |
| Look up CLI commands, outputs and permissions | [CLI command reference](reference/cli.md) |
| Secure, monitor, upgrade or restore a site | [Production operations](../deploy/docs/operations.md) |
| Save a job, author a pipeline, reuse dependencies | [Jobs and pipelines](guides/jobs-and-pipelines.md) |
| Migrate GitHub Actions CI or enable GitHub App triggers | [Manual migration](guides/migrate-from-github-actions.md), [GitHub App integration and cutover](guides/github-app-integration.md) |
| Investigate a failure or receive notifications | [Builds and notifications](guides/builds-and-notifications.md) |
| Find, version and release build outputs | [Artifacts and releases](guides/artifacts-and-releases.md) |
| Automate a saved-job run at an exact commit | [Agent workflows](guides/agent-workflows.md) |
| Connect a coding agent for read-only diagnostics | [MCP integration](guides/mcp.md) |
| Integrate directly over HTTP | [REST API integration](guides/rest-api.md) |

## References

| Topic | Canonical references |
| --- | --- |
| Pipeline and execution | [Pipeline language](reference/pipeline.md), [execution states and locking](../backend/docs/state-machine.md), [Kubernetes execution](../backend/docs/kubernetes-execution.md), [server and worker settings](../backend/README.md#configuration) |
| Execution diagnosis | [Lifecycle logs and correlation](reference/execution-lifecycle.md) |
| Identity and programmatic access | [Identity and roles](../backend/README.md#identity-sessions-and-access), [API tokens](../backend/docs/api-tokens.md), [Swagger contract](../backend/docs/swagger.yaml), [trusted helper identity](workspace-helper-capabilities.md), [Slack identity and scopes](slack-workspace-integration.md) |
| Artifacts and workspaces | [Artifact model](../backend/docs/artifact-model.md), [workspace revision format and restore](../backend/docs/workspace-revisions.md), [generic application releases](../backend/docs/application-releases.md) |
| Software distribution | [Coyote product publication and compatibility](releases.md), [Helm OCI packaging](helm-oci-distribution.md), [database migrations and rollout](../deploy/docs/database-migrations.md) |

Working on Coyote itself? See [contributing](../CONTRIBUTING.md) and [local development](contributing/local-development.md).

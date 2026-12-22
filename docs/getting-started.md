# Your first Coyote build

Run one saved job, then check its output two ways: read a line in the step log and download the file containing that line. You don't need a compiler, CLI, private repository or Git credentials.

## Open Coyote

[Choose a deployment](deployment.md) if you do not have an instance yet. For [packaged Compose evaluation](../deploy/docs/single-host-compose.md#start-local-evaluation), open `http://127.0.0.1:3000` on the Docker host. Never expose its disabled-auth port to others. For a shared site, use [authenticated installation](guides/authentication.md) and [provision a human and grant project access](guides/identity-administration.md#provision-and-grant-access-to-humans). Sign in and use a project where you can create and run a job.

## Save a job

1. In **Projects > Project directory**, expand **Create Project**. Enter `Demo` for Name and `demo` for Slug, then create the project.
2. Open **Projects > All jobs**, then **Create Job**. Select Demo and name the job `Proof`. For local evaluation, choose **Manual URL** and use the [disposable Git origin](../deploy/docs/single-host-compose.md#run-a-proof-build) and ref `main`. On a shared instance, use an approved test repository and its default branch, not an arbitrary untrusted checkout. Leave the job enabled for manual runs.
3. Choose **Inline YAML** and paste the complete pipeline below. Save the job. The pipeline definition lives with the job and does not run repository code, but the server and execution environment still need access to the Git source. The execution backend must be able to pull the public Alpine image.

```yaml coyote-example=first-saved-job
version: 1
pipeline: {name: proof, image: "alpine:3.20"}
steps:
  - name: verify
    run: echo coyote-compose-ok | tee proof.txt
    artifacts: [{name: proof, path: proof.txt}]
```

## Inspect the result

Choose **Run Now**. In **Activity > Builds**, open the new Proof build. The `verify` step should finish successfully. Open its logs and find `coyote-compose-ok`. Under artifacts, download `proof.txt` and open it: it contains exactly `coyote-compose-ok` followed by a newline. No `git push` or registry credentials are required.

For a new installation, complete the rest of the [acceptance checklist](deployment.md#installation-acceptance), including restart persistence on a disposable site.

The saved job is reusable: [install and configure the CLI](guides/cli-installation.md) and [run it from the CLI](guides/agent-workflows.md), or [put its pipeline in your repository](guides/jobs-and-pipelines.md) so future changes are reviewed alongside your code.

Writing an integration? Use the [REST API guide](guides/rest-api.md) to discover the instance, select a scoped identity, and run and inspect the saved job over HTTP.

Investigating from a coding agent? On an authenticated instance with MCP enabled, use the [MCP integration guide](guides/mcp.md) for read-only investigation of a known build.

Moving an existing workflow? Follow the [GitHub Actions migration guide](guides/migrate-from-github-actions.md) to run a repository-backed pipeline and verify its package.

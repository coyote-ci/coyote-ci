# Run a saved job from an agent

Use the [Proof job](../getting-started.md) as the common contract between a developer and an agent. The agent submits a Git ref, follows one build ID, and retrieves the same output the browser shows. The CLI is native to macOS, Linux and Windows; the shell examples below use a POSIX shell and jq.

## Connect with scoped access

Use the CLI archive for your OS and architecture from the [product release manifest](../releases.md), verify its published checksum, and put the `coyote` executable on your PATH. Set `COYOTE_SERVER` to the instance's base URL (for local evaluation, `export COYOTE_SERVER=http://127.0.0.1:3000`). On an authenticated instance, inject `COYOTE_TOKEN` from your secret store; never put the raw token in a pipeline, chat transcript or command history.

Create a personal token through Settings. The complete CLI example below needs `project:read` for the saved-job lookup, `build:run` to start it, `build:read` for build and step status, `build:logs` for live and persisted logs, and `artifact:read` for listing and downloading output. For inspection only, omit `build:run` and grant `project:read` only if discovery is needed. The owner's current permissions still apply. See [API tokens](../../backend/docs/api-tokens.md).

## Run, inspect, download

Run in a directory without an existing `proof.txt`. `--yes` avoids a confirmation prompt; `--json` makes the build ID parseable. Watch exits zero on success. A nonzero exit can also mean a client or connection error, so check the build status before attributing it to a failed step.

```sh
build=$(coyote job run Proof --project demo --ref main --yes --json | jq -er '.run.build_id') || exit 1
if coyote build watch "$build"; then
  coyote build artifacts download "$build" --artifact proof.txt --output proof.txt || exit 1
  printf 'coyote-compose-ok\n' | cmp - proof.txt
else
  coyote build status "$build"
  coyote build logs "$build"
  exit 1
fi
```

When exactly one step failed, `coyote build logs "$build" --failed` selects it. For multiple failures use the step index instead. Fix the source, push it to Git, then submit the updated ref. Preserve the old ID when reporting the cause.

## REST and read-only MCP

`coyote build status` and `coyote build watch` report the failed step's diagnostic when available and show the applicable `coyote build logs <build-id> --step <index>` command. Log access still requires `build:logs`. Status JSON can include `failed_step.diagnostic`; watch NDJSON can include `diagnostic` and `notices` on `step_finished`. Existing exit codes and step indexes are unchanged. The legacy `exit_code` does not identify which process exited.

On the authenticated build-steps API, `step.job.diagnostic` is optional and available with project access and `build:read`. Consumers can use `code`, `category`, optional `phase`, and `command_state` for decisions. `message` is sanitized display text. `command_exit_code`, `helper_exit_code`, and `timeout_scope` are present only when known. `step.job.notices` contains separate nonfatal observations. Log contents and streams still require `build:logs`; anonymous responses are unchanged.

Using the job ID from the saved job URL and the scoped token described above, the equivalent authenticated REST flow is:

```sh
api=${COYOTE_SERVER%/}/api
request() { curl -fsS -H "Authorization: Bearer $COYOTE_TOKEN" "$@"; }
build=$(request -H 'Content-Type: application/json' -d '{"ref":"main"}' \
  "$api/jobs/$JOB_ID/run" | jq -er '.data.id') || exit 1
request "$api/builds/$build" | jq '.data.status'
```

Check status until terminal, then use `GET /api/builds/{buildID}/steps/{stepIndex}/logs` for persisted logs. List `GET /api/builds/{buildID}/artifacts` and download the chosen ID from `GET /api/builds/{buildID}/artifacts/{artifactID}/download`. See the [OpenAPI contract](../../backend/docs/swagger.yaml) for response envelopes.

For inspection without execution authority, connect an MCP client to the instance's configured `/mcp` endpoint with a scoped token. Start with `coyote_get_build`, then `coyote_get_build_failures` for step metadata, and `coyote_get_step_logs` for bounded, cursor-based log chunks. Artifact version and provenance tools return metadata, not bytes or storage URLs. Retrieve the actual file through the CLI or REST API. See [MCP deployment and access](../../deploy/docs/single-host-compose.md#authenticated-deployment).

**Planned: pre-commit validation.** Submitting uncommitted workspace changes for remote CI, inspecting failures, fixing and retrying before a Git commit is planned. Today's CLI and API run Git refs; neither uploads your working tree.

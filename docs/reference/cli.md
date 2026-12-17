# Coyote CLI command reference

Start with [installation and configuration](../guides/cli-installation.md) or
the [exact-commit walkthrough](../guides/agent-workflows.md). The reference
below describes the implemented CLI. `coyote --help` and `coyote help <command>`
show human help without connecting to an instance.
For integrations that call Coyote over HTTP directly, see the [REST API guide](../guides/rest-api.md).
For read-only tool discovery and diagnostics inside a coding agent, see the [MCP integration guide](../guides/mcp.md).

## Connection and output

`--context <name>` selects a named context ahead of `COYOTE_CONTEXT` or the
stored current context. `--server <url>` overrides `COYOTE_SERVER` or the
context server. Supply the instance base URL, not `/api`. See the installation
guide for credential precedence and storage. Use a scoped personal access token
(PAT) owned by a human with the required project permissions. Token scopes do
not confer project access. Service accounts cannot replace human PATs for
ordinary CLI workflows. Never pass raw tokens in command arguments.

For commands with both renderers, use `--json` or `--output json` for structured
stdout, or `--output human` for text. `--json` takes precedence, then an explicit
output mode, then the applicable context default, then human. Watch streams
NDJSON instead of a single JSON document. On artifact download, product manifest
fetch and release resolution, `--output` is a filesystem destination (or `-`
for raw manifest stdout on fetch). Use `--json` separately for artifact
download metadata. The store-only product commands do not implement a JSON
renderer; a fetched manifest can itself be JSON data.

| Command | Purpose, options and output |
| --- | --- |
| `version` | Print local CLI metadata. JSON: `cli.version`, `cli.commit`, `cli.build_date`. No server required. |
| `context add <name> --server <url> [--default-output <human\|json>]` | Save or update a named context locally; select it if no current context is set. Optional output preference; no connection test. JSON: `context`. |
| `context list` | List stored contexts. JSON: `current_context`, `contexts[]`. No server required. |
| `context use <name>` | Set the stored current context; overrides still apply. JSON: `context`. Unknown names fail locally. |
| `context current` | Show the selected named context and its selection `source`; JSON: `context`, `source`. Requires a selected context. |
| `auth token set [--stdin]` | Save a token for the selected context. Reads stdin with `--stdin`; otherwise uses `COYOTE_TOKEN` if set, then prompts (masked on a terminal). Use secret injection for unattended authentication; do not type secrets into the command line. JSON: `context`, `server_url`, `auth_source`; never the token. This does not verify server access. |
| `auth status` | Verify connection and identity via the selected server; no specific PAT scope. JSON: `context.name`, `context.server_url`, `auth.source`, `auth.authenticated`, `auth.auth_mode`, `auth.auth_method`, `user`. `authenticated` reflects whether a token was supplied on a successful request; it is false on a tokenless open instance. |
| `server info` | Read instance metadata and capabilities; no specific PAT scope. JSON: `context`, `server_url`, `server.version`, `server.api_version`, optional `server.commit`, `server.build_date`, `server.capabilities`. Capability metadata is not a permission check or a compatibility guarantee. |

Context objects include `name`, `server_url`, `credential_ref`,
`default_output`, and `current`. Context configuration is local and is not
project administration. The commands in the table support human and JSON output.

## Discover and submit saved jobs

| Command | Purpose, arguments and flags | Human PAT requirements | JSON stdout |
| --- | --- | --- | --- |
| `project list` | List visible projects. | `project:read`; results restricted to visible projects. | `projects[]` |
| `project show <project-id-or-slug>` | Read one visible project. | Viewer and `project:read`. | `project` |
| `job list --project <id-or-slug>` | List saved jobs in the required project. | Viewer and `project:read`. | `project_selector`, `jobs[]` |
| `job show <job-id-or-name> [--project <id-or-slug>]` | Read a saved job; names require a project, IDs do not. | Viewer and `project:read`. | `job` |
| `job run <job-id-or-name> --ref <ref> [--project <id-or-slug>] [--yes]` | Submit a saved job. Ref is required, with no default; accepts branch, tag or commit SHA. Use a full pushed SHA for reproducibility. Use `--yes` for JSON or noninteractive stdin; otherwise the CLI prompts. | `project:read` for lookup even by ID, plus maintainer and `build:run` for submission. | `run.job_id`, `job_name`, `project_id`, `ref`, `build_id`, `status`, optional `web_url` (all under `run`). |

Projects identify `id`, `name`, `slug`; jobs identify `id`, `project_id`,
`name`, `repository_url`, `default_ref`, `priority`, `enabled`, `trigger_mode`,
and may include `pipeline_source`, `pipeline_path`, `latest_build` and
`web_url`. Lists/show commands support human output too. Submission success is
acceptance, not execution success. Persist `run.build_id`, not `run.job_id`.
No CLI command creates/edits saved jobs, uploads uncommitted changes, or
validates a standalone pipeline. Ask a human to set up SCM and saved jobs.

## Inspect, recover and download

All commands in this table support human output and the indicated structured
output. Reads require at least viewer access to the relevant project.

| Command | Purpose, arguments and flags | Human PAT requirements | Structured stdout |
| --- | --- | --- | --- |
| `build status <build-id>` | Read build and step metadata. No extra flags. A successful read exits zero even for a failed build. | `build:read`. | `build` with `id`, `status`, optional `sha`, `ref`, `error`, timing, `current_steps`, `application_version`, `scm_status` and other metadata. Optional `failed_step` contains `index`, `name`, `status`, optional `exit_code` and `diagnostic`. |
| `build watch <build-id>` | Follow one build until `success`, `failed`, or `canceled`; no command-specific deadline flag. | `build:read`; `build:logs` for the live stream. | NDJSON events described below. |
| `build logs <build-id> [--step <index> \| --failed] [--tail <N>]` | Read persisted logs. Omit selectors for all steps. `--failed` requires exactly one failed step. Omit `--tail` for the default server window; explicitly supplied N must be positive. | `build:logs`. | `build_id`, optional `selected_step`, `truncated`, and `logs[]` with `step_index`, `step_name`, `timestamp`, `line`, `message`, optional `stream`. |
| `build retry <build-id> [--yes]` (alias `build rerun`) | Replay a stored terminal build. `--yes` is required with JSON or noninteractive stdin; otherwise prompts. Does not select a new ref or reload updated YAML. | Maintainer and `build:run`; also grant `build:read` if inspecting the source/new build. | `retried.source_build_id`, `retried.build_id`, `retried.status`, optional `retried.web_url`. |
| `build artifacts <build-id>` | List collected files; no extra flags. An empty list need not indicate a command failure. | `artifact:read`, without `build:read`. | `build_id`, `artifacts[]` with `id`, `path`, `size_bytes`, `created_at` and optional `name`, `step_id`, `content_type`; no SHA-256 field. |
| `build artifacts download <build-id> (--artifact <selector> \| --all) [--output <path>] [--force]` | Download by ID, exact path, then name/basename; ambiguous matches require ID or full path. A single download defaults to the artifact basename in the current directory; `--all` requires an output directory. No overwrite without `--force`. A failed batch may have written earlier files without emitting success JSON. | `artifact:read`. | `build_id`, `downloaded[]` with `artifact_id`, `artifact_path`, `local_path`, `size_bytes`, `downloaded_bytes` and other file metadata. |
| `build artifact-triggers <build-id>` | Inspect trigger dispatch, including recursive blocking. | `build:read`; delivery details are filtered by consumer project visibility. | `build_id`, `build_trigger_kind`, `recursive_dispatch_blocked`, `summary` (`delivery_count`, `queued_count`, `failed_count`), `deliveries[]` (PAT: `delivery_id`, `status`). |
| `build artifact-triggers retry <delivery-id>` | Retry a failed trigger delivery by delivery ID, not a build ID. | **Unavailable with PAT.** Hand off to a producer-project maintainer with an interactive session. The CLI registers the command but token configuration does not provide that session. | `result`, optional `message`, `delivery` on success; not usable via ordinary CLI PAT authentication. |

## Application releases

An [application release](../../backend/docs/application-releases.md) tracks
outputs from a project's build. It may still be `pending` or become `failed`
after a successful build. Use the release ID, not the build ID or version.

| Command | Purpose and options | Human PAT requirements | Output |
| --- | --- | --- | --- |
| `release show <release-id>` | Read a release and its expected outputs. No extra flags. | Viewer, `build:read` and `artifact:read`. | Human summary or top-level JSON `id`, `build_id`, `project_id`, optional `job_id`, `application_version`, `status`, optional `auto_channel`, and `outputs[]`. Outputs identify `id`, `kind`, `key`, `name`, `status` and applicable `artifact_id`, `target_image_reference`, `immutable_reference`. PAT reads omit failure text and execution-job links. |
| `release promote <release-id> [--channel stable]` | Promote a complete application release; `stable` is the default and only supported channel. This is a mutation, not a wait command. | Maintainer and `channel:promote`. Keep this write scope out of a read-only or run-only workflow. | Human confirmation or top-level release JSON; the PAT promotion response does not provide output evidence. |

## Coyote product releases

These commands manage **Coyote software distribution**, not channels for your
project's application. Use the [product release runbook](../releases.md) for
publication policy and recovery. Store-only operations require filesystem or
cloud release-store access, not a Coyote PAT. `--release-source` is required
and accepts a path, `file://` URL, or `gs://` location; reads and writes require
the corresponding storage permissions. Unless marked optional, the flags
below are required.

| Command | Arguments, options and behavior | Output |
| --- | --- | --- |
| `release resolve` | `--release <version>` **or** `--channel <latest\|stable>`, `--release-source <store>`, `--output <file>`. Resolve a manifest to a Helm values overlay. | Overlay file and human confirmation. |
| `release fetch` | `--version <version>`, `--release-source <store>`, `--output <file-or->`. Retrieve exact manifest bytes; `-` writes only raw bytes to stdout. | Manifest bytes and human confirmation only when writing a file. Missing manifest exits 3. |
| `release publish` | `--manifest <file>`, `--release-source <store>`, optional `--channel <latest\|stable>`. Publish manifest; optional promotion is a separate effect. | Human release and digest confirmation. |
| `release import` | `--file <file>`, `--release-source <store>`, `--expected-digest <digest>`. Verify SHA-256 of exact bytes and import the existing manifest. | Human release and digest confirmation. |
| `release promote-channel` | `--release <version>`, `--channel <latest\|stable>`, `--release-source <store>`. Point a product channel at an existing manifest. | Human previous/new target, manifest digest and change indication. Missing manifest exits 3. |
| `release publish-coyote` | `--build <id>`, `--release-source <store>`, `--helm-repository <OCI-repository-ending-in-/coyote-ci>`, `--immutable-chart-tags-confirmed`; optional `--public-cli-archives` (GCS) and `--channel <latest\|stable>`. Requires a successful build and complete application release with matching version, source commit and publication evidence. Requires viewer access with `build:read` and `artifact:read` for the bridge, plus independent release-store publication permissions. | Human confirmation or top-level JSON `release`, `manifest_digest`. This is a release-operator handoff, not part of routine agent execution. |

Product-store writes can have succeeded before a later step fails. Inspect the
store and channel state before repeating an operation.

## Automation contract

These are CLI objects, not REST `data` envelopes. For example, submission's
stdout has this shape:

```json
{"run":{"job_id":"job-1","job_name":"Proof","project_id":"project-1","ref":"0123456789abcdef0123456789abcdef01234567","build_id":"build-1","status":"queued"}}
```

After execution, `build status --json` can report a failed build while the
command itself exits zero. This projection shows the fields used for revision
and failure checks:

```json
{"build":{"id":"build-1","sha":"0123456789abcdef0123456789abcdef01234567","status":"failed"},"failed_step":{"index":1,"name":"test","status":"failed","exit_code":1}}
```

Check the CLI exit separately from JSON parsing. For watch, parse individual
lines and match `build_id`; don't require log events to decide the build state:

```ndjson
{"type":"build_status","build_id":"build-1","timestamp":"2026-07-07T00:00:00Z","status":"running"}
{"type":"logs_unavailable","build_id":"build-1","timestamp":"2026-07-07T00:00:01Z"}
{"type":"terminal","build_id":"build-1","timestamp":"2026-07-07T00:00:02Z","status":"failed","exit_code":1}
```

Every event has `type`, `build_id`, `timestamp`; other fields depend on the
event. `step_started` and `step_finished` can carry `step_index`, `step_name`,
`step_id`, `status`; `step_finished` can add `exit_code`, `diagnostic`,
`notices`. `log_chunk` carries stream and text. A log authorization denial can
disable the stream without ending watch. Other stream failures can end the command without
a terminal event. Reconcile with `build status` before acting.

| Exit | Meaning |
| --- | --- |
| `0` | Command succeeded. For watch specifically, terminal `success`. |
| `1` | General failure, or watch observed `failed` or `canceled`. The latter need not print an error on stderr. |
| `2` | Command validation, rejected confirmation, or mapped API validation/conflict. |
| `3` | Local context/client configuration failure, or missing product manifest for fetch/promote-channel. |
| `4`, `5`, `6` | Mapped API authentication, authorization, or not-found error, respectively. |
| `8`, `9` | Mapped API transport or server error, respectively. |
| `130` | CLI context canceled (also used for a mapped context deadline). |

Errors are text on stderr, not JSON error envelopes; some CLI parser errors
use the generic exit code. A read may return success for a failed resource.
Watch can leave partial stdout before a connection error or a local deadline.
Bound process wall time separately from the client's default 10-second HTTP
request timeout, and
reconcile mutations using saved IDs, not exit codes alone.

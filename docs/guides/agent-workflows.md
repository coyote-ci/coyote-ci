# Run a saved job at an exact commit

This walkthrough is for an IDE coding agent operating an existing job. The
[Proof job](../getting-started.md) is a starting point for local evaluation.
For the commit-and-push steps, use your own repository or a writable fork and
configure the saved job to point to it; the public Proof fixture is not a
repository agents should push to.
See the [CLI reference](../reference/cli.md) for command contracts.
Use the [REST API guide](rest-api.md) for direct HTTP integrations or when the CLI is unavailable.

## Human setup handoff

Before the agent starts, a human must create the project, configure SCM access
for the repository and workers, and create and enable the saved job in Coyote.
Agree on the remote, branch to push, project slug, exact job name, and expected
outputs. A push can itself trigger a build; use a branch excluded from automatic
triggers if this exercise must submit only one build. Do not have the agent
change job settings or credentials to get around an access failure. A
**repository-backed pipeline** is required when the
pipeline definition must come from the very commit being built; an inline
saved pipeline is not versioned by the submitted SHA. See
[Jobs and pipelines](jobs-and-pipelines.md).

Have the human mint a least-privilege personal access token (PAT) in Settings
and inject `COYOTE_TOKEN` through the secret store. The owner needs viewer
access plus `project:read` for discovery, maintainer access plus `build:run` for
submission, and the scopes `build:read`, `build:logs`, and `artifact:read` for
the corresponding reads. Omit scopes not needed by the task. Do not use an
administrator token or service-account credentials for this workflow. Never
put tokens in command arguments, prompts, repo files, or logs; disable shell
tracing around credentials. See [API tokens](../../backend/docs/api-tokens.md).

## Connect and discover

[Install and configure the CLI](cli-installation.md) from verified release
metadata or a trusted source revision. Run the blocks in order in the same
POSIX-compatible shell, from a Git working tree. They need Git, jq, and
standard shell tools (`mktemp`, `date`, `sleep`, `awk`); bounded watch uses GNU
`timeout` (`gtimeout` from GNU coreutils on macOS), and checksum verification
uses `sha256sum` or `shasum`. On Windows use a compatible shell with these tools
and the CLI on `PATH`; these are not PowerShell recipes. Run in a private
workspace: responses and logs may contain sensitive project data.

```sh
deadline=timeout
command -v "$deadline" >/dev/null 2>&1 || deadline=gtimeout
command -v "$deadline" >/dev/null 2>&1 || exit 1
coyote version || exit 1
auth_json=$(coyote auth status --json) || exit 1
printf '%s\n' "$auth_json" | jq . || exit 1
coyote server info --json || exit 1
coyote project list --json || exit 1
project=demo
coyote job list --project "$project" --json || exit 1
job_name=Proof
job_json=$(coyote job show "$job_name" --project "$project" --json) || exit 1
job_id=$(printf '%s\n' "$job_json" | jq -er '.job.id | strings | select(length > 0)') || exit 1
```

Check server and API versions, then try the permitted reads above. A missing
capability, scope, or project grant is not interchangeable. Check that the job
is enabled; confirm the repository and pipeline configuration with the job owner
or in the UI when the PAT response omits those fields. Job IDs avoid ambiguity on
subsequent runs.

## Commit, push, and submit

Use the approved remote and destination. Review staged changes before committing;
do not include secret files or the guide's generated responses.

```sh
git diff --cached --stat
git commit -m 'Update the source for the saved Coyote job' || exit 1
sha=$(git rev-parse --verify 'HEAD^{commit}') || exit 1
git push origin "$sha:refs/heads/my-approved-branch" || exit 1

run_dir=$(mktemp -d) || exit 1
printf '%s\n' "$sha" > "$run_dir/requested-sha"
printf '%s\n' "$job_id" > "$run_dir/job-id"
date -u '+%Y-%m-%dT%H:%M:%SZ' > "$run_dir/submitted-at"
if ! "$deadline" 1m coyote job run "$job_id" --ref "$sha" --yes --json > "$run_dir/run.json"; then
  printf 'Submission did not return success. Reconcile before resubmitting: %s\n' "$run_dir" >&2
  exit 1
fi
if ! build=$(jq -er '.run.build_id | strings | select(length > 0)' "$run_dir/run.json"); then
  printf 'No usable build ID. Reconcile before resubmitting: %s\n' "$run_dir" >&2
  exit 1
fi
printf '%s\n' "$build" > "$run_dir/build-id"
printf 'Build %s; evidence in %s\n' "$build" "$run_dir"
```

Never retry a timed-out or interrupted submission blindly. The server may
have accepted it before the response was lost; `--yes` is not an idempotency
key. Keep the requested SHA, job ID, response and time. Check job history in
the UI (or ask the project operator), match the revision and submission time,
and recover the ID before deciding whether another submission is safe. The
latest build alone is not proof when other callers can submit builds.

## Verify and monitor

Keep the same ID even if watch fails. This snapshot check requires the reported
SHA to equal the full requested SHA, not `build.ref` or the echoed `run.ref`.
An absent SHA is not verification; repeat the status check within a bounded
window if metadata is not yet available. The CLI reports resolved source SHA
when available, with source/trigger SHA fallbacks; this is server metadata,
not an independent checkout attestation.

```sh
attempt=1
while :; do
  "$deadline" 30s coyote build status "$build" --json > "$run_dir/status.json" || exit 1
  if jq -e '.build.sha | strings | length > 0' "$run_dir/status.json" >/dev/null; then
    break
  fi
  [ "$attempt" -lt 6 ] || { printf 'Source SHA unavailable; inspect %s\n' "$build" >&2; exit 1; }
  attempt=$((attempt + 1))
  sleep 5
done
jq -e --arg sha "$sha" '.build.sha == $sha' "$run_dir/status.json" || exit 1

watch_rc=0
"$deadline" 15m coyote build watch "$build" --json > "$run_dir/watch.ndjson" || watch_rc=$?
jq -c 'select(.type == "terminal" or .type == "logs_unavailable")' "$run_dir/watch.ndjson"
printf 'Watch exit: %s\n' "$watch_rc"
"$deadline" 30s coyote build status "$build" --json > "$run_dir/status.json" || exit 1
jq -e --arg sha "$sha" '.build.sha == $sha' "$run_dir/status.json" || exit 1
jq '{status: .build.status, error: .build.error, failed_step}' "$run_dir/status.json"
```

Watch emits one JSON object per line, not a JSON array. Only a terminal event
or a fresh status snapshot establishes a terminal outcome. Without watch, poll
status with both a per-call deadline and a maximum number of attempts (for
example, 20 attempts at 15-second intervals, stopping at a terminal state).
GNU `timeout` normally returns 124 on expiry; that is a client deadline and
does not cancel the remote build. `logs_unavailable` means watch can continue
without the stream. Do not treat watch stderr or any nonzero exit as proof
that the build itself failed.

## Diagnose and submit the correction

```sh
jq '.failed_step | {index, status, exit_code, diagnostic}' "$run_dir/status.json"
jq -c 'select(.type == "step_finished") | {step_index, status, diagnostic, notices}' \
  "$run_dir/watch.ndjson"
coyote build logs "$build" --failed --tail 100 --json
```

`--failed` requires exactly one failed step. For several failures, inspect
watch `step_finished` events or the build UI and use `--step <index>` instead.
Use `code`, `category`, optional `phase`, and `command_state` to classify a
diagnostic. `command_exit_code`, `helper_exit_code`, and `timeout_scope` are
optional; the legacy step `exit_code` alone does not identify which process
exited. See [Investigate a failure](builds-and-notifications.md#investigate-a-failure)
for the limits of timeout and helper evidence. `notices` are separate, nonfatal observations. Persisted logs need
`build:logs`; missing evidence does not establish that a command never ran.

Correct source or repository-backed pipeline files, review/stage changes,
and repeat commit, push, and submission with the **new** SHA. Keep the old
build ID and evidence for comparison. For an inline pipeline correction, ask
the human to update the saved job before resubmitting. `build retry` replays
a stored terminal build; it does not pick up your corrected commit or current
pipeline edits. JSON Schema validation is useful for file shape but does not
prove instance admission or execution. There is no standalone CLI pipeline
validation, programmatic saved-job administration, or working-tree submission.

## Collect outputs and check release completion

After status reports `success`, list artifacts and select the intended ID.
This example expects one artifact whose path is `proof.txt`. For another job,
substitute the expected path. The CLI's list and download JSON do not expose
SHA-256. Use the optional metadata lookup below or an exact digest from a
trusted checksum manifest. Never use a digest from a different build or a
moving channel.

```sh
jq -e '.build.status == "success"' "$run_dir/status.json" >/dev/null || exit 1
coyote build artifacts "$build" --json > "$run_dir/artifacts.json" || exit 1
artifact_path=proof.txt
artifact_id=$(jq -er --arg path "$artifact_path" \
  '[.artifacts[] | select(.path == $path)] | select(length == 1) | .[0].id' \
  "$run_dir/artifacts.json") || exit 1
```

### Optional: read the recorded artifact checksum

The two metadata lookups in this section require `curl` with `--header @-`
support (7.55.0 or later) and a human PAT injected as `COYOTE_TOKEN`. Use the
same trusted server confirmed by `auth status`, over HTTPS except for a trusted
local loopback instance. Keep shell tracing off. The helper also disables it
before expanding the token, passes the header through stdin, ignores curl's
config file, and neither follows redirects nor prints response bodies.

```sh
api=$(printf '%s\n' "$auth_json" | jq -er '.context.server_url | strings | rtrimstr("/")') || exit 1
api=$api/api
read_metadata() (
  set +x
  if [ -z "${COYOTE_TOKEN:-}" ]; then
    printf 'Inject a scoped COYOTE_TOKEN before the REST lookup\n' >&2
    exit 1
  fi
  printf 'Authorization: Bearer %s\n' "$COYOTE_TOKEN" |
    curl -q --silent --show-error --connect-timeout 5 --max-time 15 \
      --header @- --output "$2" --write-out '%{http_code}' -- "$api/$1"
)
```

Run the artifact lookup when you need its checksum:

```sh
http=$(read_metadata "artifacts/$artifact_id" "$run_dir/artifact.json") || exit 1
[ "$http" = 200 ] || { printf 'Artifact metadata: HTTP %s\n' "$http" >&2; exit 1; }
expected_sha256=$(jq -er --arg artifact "$artifact_id" --arg build "$build" '
  .data | select(.id == $artifact and .build_id == $build) |
  .checksum_sha256 // "" | strings | ascii_downcase |
  select(. == "" or test("^[0-9a-f]{64}$"))' "$run_dir/artifact.json") || exit 1
```

`GET /api/artifacts/{artifactID}` requires project viewer access and
`artifact:read`. On HTTP 200, `.data.id` and `.data.build_id` identify the
exact artifact; `.data.checksum_sha256` is `null` if no checksum was recorded.
HTTP 404 with `error.code` `artifact_not_found` means the artifact is missing,
not that the checksum alone is missing. For either lookup, HTTP 401 means
authentication failed; HTTP 403 can indicate a missing token scope
(`error.code` `missing_token_scope`) or denied project access. Other unexpected
HTTP statuses and curl transport failures are lookup errors. Only parse success
fields after HTTP 200.

### Download and verify with the CLI

If you skipped the lookup, set `expected_sha256` only if you have a trusted
digest for this exact artifact; otherwise leave it unset.

```sh
coyote build artifacts download "$build" --artifact "$artifact_id" \
  --output "$run_dir/proof.txt" --json > "$run_dir/download.json" || exit 1
if [ -n "${expected_sha256:-}" ]; then
  if command -v sha256sum >/dev/null 2>&1; then
    computed=$(sha256sum "$run_dir/proof.txt") || exit 1
  else
    computed=$(shasum -a 256 "$run_dir/proof.txt") || exit 1
  fi
  actual_sha256=$(printf '%s\n' "$computed" | awk '{print $1}')
  [ "$actual_sha256" = "$expected_sha256" ] || { printf 'SHA-256 mismatch\n' >&2; exit 1; }
else
  printf 'No independently recorded digest; download not checksum-verified\n' >&2
fi
```

### Optional: find and check the application release

If the [application release](../../backend/docs/application-releases.md) ID is
not already known, use the `read_metadata` setup above. You can skip the
artifact request itself. The build lookup and the CLI release read both require
project viewer access and `build:read` plus `artifact:read`.

```sh
http=$(read_metadata "builds/$build/application-release" "$run_dir/release-lookup.json") || exit 1
case "$http" in
  200) release_id=$(jq -er --arg build "$build" '
    .data | select(.build_id == $build) | .id | strings | select(length > 0)' \
    "$run_dir/release-lookup.json") || exit 1 ;;
  404) unset release_id; printf 'No application release returned for build %s\n' "$build" >&2 ;;
  *) printf 'Application release lookup: HTTP %s\n' "$http" >&2; exit 1 ;;
esac
```

HTTP 200 returns the release ID as `.data.id`, not `.data.build_id`. HTTP 404
can mean no release exists for that build or the feature is not configured;
it is not a failed release status. If the job is expected to create a release,
check the configuration rather than substituting a release from another build.
Once you have `release_id`, return to the CLI:

```sh
if [ -n "${release_id:-}" ]; then
  coyote release show "$release_id" --json > "$run_dir/release.json" || exit 1
  jq -e --arg build "$build" '.build_id == $build' "$run_dir/release.json" || exit 1
  jq '{status, application_version, outputs}' "$run_dir/release.json"
fi
```

The read requires both `build:read` and `artifact:read`. Inspect the release
and its outputs separately: `pending`,
`complete`, and `failed` are release states, not build states. A successful
build does not imply publication has completed. Recheck pending releases with
a deadline and escalate a failed or persistently pending release to the
project operator. Product release publication is a separate operator workflow.

## Troubleshooting

| Symptom | Check and next action |
| --- | --- |
| Authentication fails | `auth status --json` exits nonzero; check target URL/context, token injection, expiry and revocation. Ask the owner for a replacement; never print the token. |
| Missing token scope | Exit 5 with missing-scope guidance: confirm all scopes for the command, including `project:read` on `job run`. Replace the PAT with the minimum sufficient scopes. |
| Insufficient project permission | Exit 5 without missing-scope guidance, or a resource hidden from discovery. Confirm viewer access for reads or maintainer access for submission on the exact project with the owner. A wider token scope does not grant membership. |
| Project or saved job missing | Exit 6 or no match. Check the context, slug, exact name and project visibility; use the ID where possible. Ask a human to create or enable missing jobs. |
| Source revision inaccessible | Confirm the full SHA was pushed to the repository in `job.repository_url`. Check `.build.error` and, where present, diagnostic `code` `workspace_revision_unavailable` or `workspace_source_checkout_failed`. Ask the operator to repair SCM access; do not fall back to `main`. |
| Queued or no worker activity | Check `.build.status` and `.build.current_steps`; ask the operator to inspect the queue, worker availability, eligibility and capacity. A watch deadline does not cancel the build. |
| Setup or helper failure | Inspect `diagnostic.code`, `category`, `phase`, `command_state`, and `helper_exit_code` when present. For example, `workspace_prepare_failed`, `workspace_helper_request_timeout`, and `execution_configuration_invalid` call for checking checkout, helper or runtime configuration before editing application code. |
| Timeout or command failure | `command_timeout`, `execution_deadline_exceeded` and `command_failed` are different; use `timeout_scope` and `command_exit_code` when present. Inspect persisted step logs before changing configuration or code. |
| Logs unavailable | `logs_unavailable` in watch may indicate denied stream access; status still works. Verify `build:logs` and project visibility, then try persisted `build logs`. If permitted but empty, check the selected step and retention with the operator. |
| Artifact missing | Check the selected build and artifact list, expected relative path and producing step. Look for `artifact_collection_failed` or related diagnostics. A successful build alone does not establish that a specific optional output exists. |
| Release pending or failed | Check `release show` and per-output status. A pending release may be reconciling; bound polling. For failed outputs, ask the operator to check publication configuration and failure evidence omitted from PAT responses. |

For other integrations, see the [OpenAPI contract](../../backend/docs/swagger.yaml)
and the [MCP diagnostic walkthrough](mcp.md#diagnose-a-build-and-verify-the-correction). Use MCP for read-only inspection of a known build; keep discovery, exact-SHA submission, and live monitoring on the CLI or REST API.

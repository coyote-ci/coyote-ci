# Connect a GitHub App and cut over CI

Continue after the [manual GitHub Actions migration](migrate-from-github-actions.md): the `migration-demo` project and `Route Slug CI` saved job already exist, and a manual build produced the expected tarball. This guide reuses that job and its `.coyote/pipeline.yml`. **Leave GitHub Actions enabled and keep its existing requirements in place during the pilot.** Linking a repository and changing triggers are configuration changes; the API examples do not submit builds.

## Before you start

On a shared site, finish [authenticated installation](authentication.md) and [grant the operator's project access](identity-administration.md#provision-and-grant-access-to-humans) before adding SCM credentials. A GitHub App authenticates SCM and webhook integrations; it does not sign human users into Coyote. [GitHub.com sign-in](authentication.md#multiple-providers-and-github-sign-in) uses a separate OAuth App where supported.

- Arrange access to manage a GitHub App, install it on the target account and repository, and later edit the repository's rules or branch protection. These permissions may belong to different people.
- In Coyote, a **global administrator** manages Source Control. A **project owner or maintainer** can link the existing job using an interactive session. A deployment operator must configure the server-side secrets. Do not share session cookies, tokens, private keys, or webhook secrets with an agent. Have the authorized operator execute changes requiring their session.
- GitHub must be able to reach the Coyote HTTPS webhook endpoint. Coyote must reach the GitHub API and the execution environment must be able to fetch source and run the existing pipeline. For Kubernetes, verify [source workspace preparation and artifact collection](../../backend/docs/kubernetes-execution.md) on your installation. Use a disposable pilot branch and workers without production credentials or privileged deployment access.

## Create and register the App

1. In GitHub, [create a GitHub App](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app) under the account that will manage it. Give it a name and a homepage URL, for example your Coyote instance URL. If installation is needed only on the owning account, restrict the App to that account. Leave the webhook inactive until you have the Coyote endpoint.
2. Set these **repository permissions**: **Metadata: Read-only** (GitHub's baseline for repository lookup); **Contents: Read-only** (checkout and Push events); **Pull requests: Read-only** if using PR triggers; **Commit statuses: Read and write** if reporting results to GitHub. No Checks permission, Contents write, Pull requests write, or organization permissions are needed for this guide. A user authorization or setup callback URL, OAuth during installation, device flow, client secret, GitHub personal access token, and `GITHUB_STATUS_TOKEN` are not needed.
3. Generate an App private key in GitHub and record the numeric **App ID**. Generate a separate high-entropy webhook secret. Put the complete RSA private-key PEM (including its line breaks) and the webhook secret into your deployment's secret store, injected as separate environment variables, for example `COYOTE_GITHUB_APP_PRIVATE_KEY` and `COYOTE_GITHUB_APP_WEBHOOK_SECRET`. Make the key available to the Coyote server and any worker process that resolves App credentials for checkout, and the webhook secret to the server receiving events. Configure your deployment to load the values before testing; a filesystem path is not a PEM value.
4. As a Coyote global administrator, go to **Settings > Source Control > Integrations** and create a GitHub App registration. Enter the App ID, a display name, the API and web base URLs (`https://api.github.com` and `https://github.com` for GitHub.com), and the **environment variable names** as the private-key and webhook secret references. Do not enter the values, a `$` prefix, or an `env:` prefix. Copy the webhook endpoint shown on the saved integration: `https://<coyote-origin>/api/webhooks/github/apps/<coyote-app-registration-id>`. If using a reverse proxy, confirm the copied endpoint uses the public host GitHub can reach.
5. In GitHub, activate the App webhook with that endpoint and the **same webhook secret value** stored on the server. Keep SSL verification enabled. Subscribe to **Push**, and to **Pull request** for the PR pilot. App lifecycle deliveries and ping do not register repositories or prove a build can be triggered. No separate repository webhook is needed. If you grant new permissions to an already installed App, confirm they have been accepted on the installation.
6. Install the App on the target account, granting access to **only the pilot repository** where practical. In Coyote **Source Control > Connections**, create an installation connection for the App registration. Supply a display name, the numeric installation ID, the account login, the account type (`Organization` or `User`), and the numeric target account ID. Use **Test connection** and confirm the reported account and healthy result before continuing. This validates installation authentication and an API probe; it does not prove access to every repository or permission to write statuses.
7. In **Source Control > Repositories**, register the GitHub repository under that connection by either its GitHub repository ID or its owner and name. Confirm the canonical owner/name, clone URL, default branch, and Coyote repository registration ID. **Refresh metadata** re-reads GitHub through the same connection using the stored GitHub repository ID. Installation and repository registration are manual; GitHub events do not populate the Coyote lists automatically.

## Identifier reference

Treat IDs as strings in scripts. An App registration can have multiple installation connections; use the connection for the repository you actually installed the App on.

| Identifier | Where to get it | Where it is used |
| --- | --- | --- |
| GitHub App ID | Numeric **App ID** on the GitHub App settings page, not its client ID | Coyote **Integrations** form |
| Coyote App registration ID | Saved integration or `data.github_apps[].id` from `GET /api/settings/scm/github-apps` | Last segment of the webhook URL; parent of the connection |
| GitHub installation ID | Numeric ID in the GitHub installation settings URL or the `installation.id` of a GitHub delivery | Coyote **Connections** form |
| GitHub target account ID | Numeric user or organization ID from GitHub's account API or an installation payload's `installation.account.id` | **Target account ID** in the connection form, not the installation ID |
| Coyote connection ID | Saved connection or `data.connections[].id` from `GET /api/settings/scm/connections` | Coyote repository registration and connection diagnostics |
| GitHub provider repository ID | `id` from GitHub's repository API or `repository.id` in a delivery. Alternatively enter owner/name in Coyote | Repository lookup within the installation; not the job's `repository_id` |
| Coyote registered repository ID | Saved Coyote repository or `data.repositories[].id` from `GET /api/settings/scm/repositories` | `repository_id` in a Coyote job request |
| Coyote project ID | `project_id` on the saved job response | Confirms the job is in the intended project. The project slug is used in the status context instead |
| Coyote job ID | `id` in the saved job response; look it up by project slug and name below | `PUT /api/jobs/{jobID}` and the final segment of the status context |

The SCM settings endpoints require a global admin session. Use the UI or inspect their JSON responses in the signed-in browser; do not use a scoped personal token for SCM administration.

## Link the existing job and enable a trigger

The browser job creation form takes a Git URL, not a repository registration ID. The editor displays an existing registration and supports basic trigger settings, but does not link or replace a registration or expose the full branch/tag allowlists. A URL-only job is not linked for GitHub App routing, even if its URL matches a registered repository.

### Project-to-connection enforcement

SCM-linked work requires a grant for the exact Coyote project UUID and the exact Coyote connection UUID behind the registered repository. A grant on another connection, even one for the same GitHub installation, does not count. A grant delegates use of repositories accessible through that installation, including private repositories; it does not enable a disabled connection. Existing job bindings do not create grants automatically.

Revoking a grant leaves existing job bindings in place but prevents saving a binding that requires the revoked grant and admitting new SCM builds, including webhook, manual, and replay builds. Queued work is checked when claimed, and claimed work is checked again before a fresh workload launch. Runtime source and checkout handoffs recheck authorization before delivering private source or credentials, even when an installation credential is cached. An infrastructure failure is not a grant denial; it must not authorize work or be treated as proof that a workload is absent.

Revocation does not change access to historical builds, logs, artifacts, or provenance under existing read permissions. It does not forcibly cancel an already launched workload or prevent recovery and observation of an existing Kubernetes Job or remote image build. It does block a subsequent handoff that needs fresh authorization. Credentials or source already delivered are not recalled.

Revoking and regranting a pair creates a new grant incarnation. It does not retroactively restore an authorization already captured under the revoked incarnation, including a credential handoff in progress. Freshly admitted work can use the new grant. Repeating `PUT` without revoking preserves the existing incarnation.

### Prepare and verify an enforcement rollout

Before upgrading, inventory the exact project and connection pairs used by saved jobs, queued work, and integrations expected to trigger or replay builds. Explicitly approve and stage each intended pair; investigate unmatched pairs rather than granting them automatically.

Use an interactive global administrator session (not a PAT or service account) and the Coyote connection and project UUIDs:

- `PUT /api/settings/scm/connections/{connectionID}/project-grants/{projectID}` with no body creates the grant (`201`) or returns the unchanged grant (`200`). A disabled connection can be staged, but remains disabled.
- `GET /api/settings/scm/connections/{connectionID}/project-grants` returns `data.grants`. Compare this list with the approved inventory before restoring traffic or dispatch.
- `DELETE /api/settings/scm/connections/{connectionID}/project-grants/{projectID}` with no body returns `204` even if the grant was already absent, provided both resources still exist. It does not delete jobs, repository registrations, or build history.

Pause SCM build admission and dispatch during cutover. Drain or isolate old control planes and workers, including standalone workers and embedded execution controllers. Apply the database migrations and replace both tiers before resuming; do not rely on a mixed-version fleet. In staging, verify a granted pair can admit, claim, launch, and acquire source; an ungranted or revoked pair cannot; and historical reads and recovery of an existing workload still work. Do not rely on revocation to finish an ambiguous remote image submission: if the provider cannot locate it, recovery can remain pending without resubmitting. Resolve that recovery gap before enabling enforcement for this workload path.

Prefer rolling forward. If a binary rollback is necessary, keep SCM admission, dispatch, and runtime credential acquisition stopped or isolated from non-enforcing binaries until the enforcing fleet is restored and reverified. Do not use a rollback or a blanket regrant to work around policy denials.

Run the following in the developer console of the **signed-in Coyote tab**, on the Coyote origin. Read and fill in the values before running it. It uses the browser's same-origin session cookie and does not ask you to extract it. `GET /api/jobs/resolve?project=migration-demo&name=Route%20Slug%20CI` and `GET /api/jobs/{jobID}` can also be called with a personal token carrying `project:read` and project access. **`PUT /api/jobs/{jobID}` requires interactive authorization; there is no PAT scope or service-account credential for it.** For an agent without that session, give the prepared update to a human operator for review and execution. See [API tokens](../../backend/docs/api-tokens.md) and the [REST contract](../../backend/docs/swagger.yaml).

Start with `mode = 'push'`. Use an existing pilot branch that contains the pipeline, and enter its short name without `refs/heads/`. Change `mode` to `'pr'` and rerun for a separate PR-only experiment. Use `'both'` only when you want both event paths and accept that a single commit can queue two builds. The example changes only the link and the automatic SCM trigger settings, including clearing old branch/tag settings for a reproducible pilot. It does not send `repository_url`, copy the GET response into the PUT, or send pipeline, default ref, priority, enabled state, or artifact settings.

```js
(async () => {
  const projectSlug = 'migration-demo';
  const jobName = 'Route Slug CI';
  const registeredRepositoryId = 'REPLACE_WITH_COYOTE_REGISTERED_REPOSITORY_ID';
  const pilotBranch = 'REPLACE_WITH_PILOT_BRANCH';
  const mode = 'push'; // 'push', 'pr', or 'both'

  if ([registeredRepositoryId, pilotBranch].some(value => !value || value.startsWith('REPLACE_')) ||
      !['push', 'pr', 'both'].includes(mode)) {
    throw new Error('Fill in the repository ID and pilot branch, and select a valid mode.');
  }

  async function request(path, options) {
    const response = await fetch(path, { ...options, credentials: 'same-origin' });
    if (response.status !== 200 || !response.headers.get('content-type')?.includes('application/json')) {
      throw new Error(`${path}: expected HTTP 200 JSON, got HTTP ${response.status}`);
    }
    return (await response.json()).data;
  }

  const query = new URLSearchParams({ project: projectSlug, name: jobName });
  const resolved = await request(`/api/jobs/resolve?${query}`);
  if (!resolved?.id) throw new Error('Could not resolve the saved job ID.');
  const jobPath = `/api/jobs/${encodeURIComponent(resolved.id)}`;
  const before = await request(jobPath);
  if (before?.id !== resolved.id || before.name !== jobName || !before.enabled ||
      before.pipeline_path !== '.coyote/pipeline.yml' ||
      (before.repository_id && before.repository_id !== registeredRepositoryId)) {
    throw new Error('Unexpected job, pipeline, enabled state, or existing repository link. Stop and review.');
  }
  console.table({ projectId: before.project_id, jobId: before.id, currentUrl: before.repository_url,
    registeredRepositoryId, mode, pilotBranch });
  if (!window.confirm('Confirm the registration is for this job\'s repository and apply the update?')) return;

  const update = {
    repository_id: registeredRepositoryId,
    push_enabled: mode !== 'pr',
    pull_request_enabled: mode !== 'push',
    trigger_mode: 'branches',
    push_branch: '',
    branch_allowlist: [pilotBranch],
    tag_allowlist: [],
  };
  const after = await request(jobPath, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(update),
  });
  if (after?.id !== before.id || after.repository_id !== registeredRepositoryId ||
      after.push_enabled !== update.push_enabled || after.pull_request_enabled !== update.pull_request_enabled ||
      after.trigger_mode !== update.trigger_mode || after.branch_allowlist?.length !== 1 ||
      after.branch_allowlist[0] !== pilotBranch ||
      ['pipeline_path', 'pipeline_yaml', 'default_ref', 'default_commit_sha', 'name', 'priority',
        'enabled', 'managed_image', 'artifact_triggers'].some(key =>
        JSON.stringify(after[key]) !== JSON.stringify(before[key]))) {
    throw new Error('The update returned an unexpected job. Re-read it before retrying or changing triggers.');
  }
  console.log('Saved job:', after.id, 'Repository:', after.repository_id, 'Trigger mode:', mode);
})();
```

Expect `200` with the updated job under `data`. If the request fails, inspect the Network response: check the session and project role for `401`/`403`, the job and registration IDs for `404`, conflicting source fields or invalid settings for `400`, and a disabled registered repository for `409`. Re-read the job before retrying after an ambiguous error. A successful update is not a build or a status; the next matching delivery is the verification step.

## What triggers a build

| Setting or event | Current behavior |
| --- | --- |
| Defaults | A new job is enabled, with push and PR triggers off. Push mode defaults to `branches`. The job's manual default ref does not filter webhooks. |
| Push to a branch | Requires `push_enabled` and mode `branches` or `branches_and_tags`. `branch_allowlist` matches exact short names such as `main` or `release/1.x`. An empty list falls back to `push_branch` if set, otherwise it accepts any branch. |
| Push to a tag | Requires `push_enabled` and mode `tags` or `branches_and_tags`. `tag_allowlist` matches exact names or a single trailing `*` as a prefix match (`v1.*` matches `v1.2.0`). Empty means any tag in an enabled tag mode. These are not Actions globs. |
| Push revision | Uses the delivery's `after` SHA, falling back to `head_commit.id` when `after` is absent. Deleted refs and non-branch/non-tag refs do not build. |
| Same-repository PR | Requires `pull_request_enabled`. Only `opened`, `reopened`, and `synchronize` trigger. Coyote builds the exact PR head SHA, not a test merge commit. Base ref and SHA are recorded as metadata. **Push branch and tag filters do not constrain PRs**, even in the pilot above. No separate PR branch filter is provided here. |
| Other PR or merge events | Fork PRs, missing head repositories, other PR actions, and `merge_group` do not trigger this integration. Do not require Coyote on those paths without another verified way to satisfy the requirement. |

An enabled job must be linked to the repository registered under the incoming App installation connection. One branch update can emit both `push` and `pull_request` (`synchronize`); these are different deliveries and can each queue a build with the same SHA. Redelivery of an already claimed delivery ID is different: it does not queue a second build.

**Trust boundary:** A valid signature authenticates the delivery, not the checkout. Same-repository authors can change code and the pipeline on their branches. Coyote uses a repository-scoped short-lived installation token for registered checkout; that is source access, not an isolation guarantee. Do not pass App secrets to jobs or use production secrets, privileged containers, shared sensitive workspaces, or deployment-capable workers for untrusted code. Coyote's job permissions and GitHub's installation permissions are distinct; restrict administrative access and install on only the repositories you intend Coyote to read.

## Verify the GitHub status

Coyote posts a **commit status**, not a GitHub Checks API run. It uses the App installation token with **Commit statuses: Read and write**. A reportable saved-job build needs the registered repository identity and a SHA. No per-job Checks toggle or custom context is used. The context is `coyote/<project-slug>/<job-id>` (long contexts are truncated); copy the exact name GitHub shows. Renaming a project slug or recreating a job can change the name you must require. Set `COYOTE_PUBLIC_URL` on the server to include a build details link; status reporting does not require the link.

| Coyote build state | GitHub status |
| --- | --- |
| Pending, queued, preparing, running | `pending` |
| Succeeded | `success` |
| Failed | `failure` |
| Canceled | `error` |

Open the status on the **exact tested SHA** in GitHub and confirm the context, publisher App, state, and link if configured. On Coyote, open the matching build or use `coyote build status <build-id>` (`--json` for structured output) with a personal token carrying `build:read` and access to the project. Compare the desired and last sent states, delivery state, attempts, and last error when shown. An eligible delivery failure can retry independently of the build; a successful Coyote build alone does not prove GitHub received a status. Push and PR runs of the **same job on the same SHA** share a context. One green status does not establish that both trigger paths ran; compare the trigger and build IDs in Coyote.

## Troubleshoot

| Symptom | Check or recovery |
| --- | --- |
| GitHub cannot reach Coyote | In the GitHub App's **Advanced > Recent deliveries**, check the HTTPS endpoint, TLS, and response. Use the Coyote App registration ID in the path. Correlate the delivery GUID (`X-GitHub-Delivery`) with Coyote's [lifecycle logs](../reference/execution-lifecycle.md). |
| Signature rejected or configuration unavailable | `401` means signature validation failed: verify the same webhook secret on both sides and that the proxy preserves the raw body and `X-Hub-Signature-256`. Check the registration and server-side environment reference for configuration errors. Never paste secrets into diagnostics. |
| Delivery is 2xx but no build appears | Check the event and installation ID, whether its connection is enabled, the repository registration under that connection, the job's Coyote `repository_id`, the job and trigger enable flags, and push mode/allowlists. Unknown or disabled connections and unsupported events can return 2xx with zero builds. Check PR head repository and action. |
| Redelivery did not queue a build | A claimed delivery is deduplicated by provider and delivery ID, even after a later processing failure. Check Coyote for an already-created build first; after fixing the cause, use a fresh eligible GitHub event or an intentional manual run for the exact SHA. A manual run does not verify webhook routing. |
| Build exists but GitHub status is missing or stale | Compare SHAs and inspect Coyote's delivery details. Check the App permission and installation access, the enabled connection, and current repository metadata. Check whether a newer build owns the shared context. A GitHub green status and a successful build must refer to the revision your merge policy evaluates. |
| Repository renamed, transferred, or removed from the installation | For a rename that preserves ID and access, refresh metadata so status reporting uses current coordinates. Refresh cannot move a registration to another connection. After a transfer, reinstall, or access change, test the intended connection and confirm access. If the installation changed, register under the new connection and explicitly relink the job with its new Coyote repository ID. Existing build snapshots keep their old connection. Do not remove the Actions safety net while repairing access. |

## Cut over gradually

1. Leave the existing Actions workflow enabled and required. Run the push and, where applicable, the PR pilots separately so a status from one does not hide a missing result from the other. On each eligible revision compare the source SHA, test results, and downloaded package using the [manual verification](migrate-from-github-actions.md#verify-the-downloaded-package). If Actions checks out a test merge SHA and Coyote checks out the PR head, compare the same revision explicitly for the pilot; this does not establish merge-result parity.
2. On disposable revisions verify a passing status, a deliberately failing status, and a missing status on a SHA that has never been reported. For the push pilot, push to a branch or tag outside the configured filters and verify no new build from that delivery. A filtered event does not post a skipped or neutral Coyote status. Check a fresh SHA so an earlier push, PR, or manual run cannot mask the result. Restore passing source after testing.
3. Use a representative protected pilot branch or ruleset. Add the exact observed Coyote context, select the Coyote GitHub App as the expected source where GitHub offers it, and keep Actions required while testing. Confirm that GitHub accepts the successful result for the evaluated SHA and blocks the failed and missing results. Only require the context on paths where it always reports. See [GitHub's required status check rules](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-protected-branches/about-protected-branches#require-status-checks-before-merging).
4. Keep Actions wherever Coyote does not cover the same behavior: fork PRs, merge queue or merge-result validation, or unrelated workflow jobs and deployment gates. After confirming equivalent coverage and updating the applicable protection or rulesets, remove only the redundant Actions requirement **before** disabling its workflow or redundant job. Do not disable an entire workflow that still does required work.
5. For rollback, re-enable the old Actions job or workflow, verify it produces a fresh result for the expected SHA, then restore its requirement and remove the Coyote requirement where appropriate. Leave protection in place during the transition. Disable the Coyote job's automatic triggers afterward if necessary; do not disable a shared installation connection just to stop one job.

## Support boundaries

**Implemented:** manual App and installation registration, repository lookup and refresh, API-based job linking, push and same-repository head PR triggers, and commit status delivery. **Backend-dependent:** authenticated checkout, worker network access and isolation, workspace and artifact support, and successful outbound status delivery with GitHub permissions. **Unsupported by this flow:** automatic installation or repository reconciliation, fork PRs, merge-result and merge-queue builds, Checks API runs, and direct Actions workflow parity. **Verify on your instance:** deployed version and job API, real webhook reachability, private checkout, artifact collection, status publication and branch rules for each relevant event. Custom base URLs are supported by the client, but these GitHub.com instructions do not establish end-to-end compatibility with any particular GitHub Enterprise Server version.
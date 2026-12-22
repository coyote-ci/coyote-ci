# Migrate a GitHub Actions workflow to Coyote

Move a small Node.js package from checkout, install, test, package, and upload in GitHub Actions to a manually run Coyote job. A successful migration produces a downloadable `route-slug-1.0.0.tgz` from the exact commit you intended to test. **Keep the existing GitHub Actions workflow enabled.** This guide does not configure automatic SCM triggers, replace required checks, or cut over production CI.

## Prerequisites

- An existing Coyote instance where you can create a project and saved job, run it, and read logs and artifacts. If this is your first run, start with [Your First Build](../getting-started.md). A Docker execution worker is sufficient; on Kubernetes, ask the instance operator to confirm that source workspace preparation and artifact collection are enabled.
- A GitHub repository and a branch you can push to. Use a public repository for this example so Coyote can read it without Git credentials. Coyote must be able to read GitHub; its worker must be able to pull the public Node image and reach the public npm registry. The example uses no private dependencies, registry login, or deployment target.
- Git, a POSIX shell, and `tar` to verify the result. For the optional CLI procedure, also install `coyote` and `jq`.

This example does not assert compatibility with a specific Coyote release. Use the actual instance to verify the workflow before changing anything in GitHub Actions.

## Reproduce the starting repository

The sample is a small JavaScript library that turns page titles into URL slugs. Copy these files into a working copy of a repository you already control, or use them as a model for your own project. All paths in headings are relative to the repository root. Commit the lockfile with the source; both CI definitions use `npm ci`, not `npm install`.

### `app/package.json`

```json
{
  "name": "route-slug",
  "version": "1.0.0",
  "type": "module",
  "exports": "./index.js",
  "files": ["index.js"],
  "scripts": { "test": "node --test" },
  "dependencies": { "slugify": "1.6.6" }
}
```

### `app/package-lock.json`

```json
{
  "name": "route-slug",
  "version": "1.0.0",
  "lockfileVersion": 3,
  "requires": true,
  "packages": {
    "": {
      "name": "route-slug",
      "version": "1.0.0",
      "dependencies": { "slugify": "1.6.6" }
    },
    "node_modules/slugify": {
      "version": "1.6.6",
      "resolved": "https://registry.npmjs.org/slugify/-/slugify-1.6.6.tgz",
      "integrity": "sha512-h+z7HKHYXj6wJU+AnS/+IH8Uh9fdcX1Lrhg1/VMdf9PwoBQXFcXiAdsy2tSK0P6gKwJLXp02r90ahUCqHk9rrw==",
      "engines": { "node": ">=8.0.0" }
    }
  }
}
```

### `app/index.js`

```js
import slugify from 'slugify';

export function routeSlug(title) {
  return slugify(title, { lower: true, strict: true });
}
```

### `app/index.test.js`

```js
import assert from 'node:assert/strict';
import test from 'node:test';
import { routeSlug } from './index.js';

test('turns a title into a route slug', () => {
  assert.equal(routeSlug('Hello, Coyote!'), 'hello-coyote');
});
```

## Before: GitHub Actions workflow

### `.github/workflows/ci.yml`

```yaml coyote-example=github-actions-workflow coyote-kind=non-pipeline
name: Route slug CI
on: [push, pull_request]
permissions:
  contents: read
jobs:
  package:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-node@v4
        with:
          node-version: '24'
      - name: Install dependencies
        working-directory: app
        run: npm ci
      - name: Test
        working-directory: app
        run: npm test
      - name: Package
        working-directory: app
        run: mkdir -p ../dist && npm pack --pack-destination ../dist
      - uses: actions/upload-artifact@v4
        with:
          name: route-slug
          path: dist/route-slug-1.0.0.tgz
          if-no-files-found: error
```

## After: Coyote pipeline

### `.coyote/pipeline.yml`

```yaml coyote-example=github-actions-migration
version: 1
pipeline:
  name: route-slug
  image: node:24-bookworm-slim
steps:
  - name: test
    working_dir: app
    run: npm ci && npm test
  - name: package
    depends_on: [test]
    run: >-
      mkdir -p dist &&
      (cd app && npm pack --pack-destination ../dist) &&
      test -s dist/route-slug-1.0.0.tgz
    artifacts:
      - name: route-slug
        path: dist/route-slug-1.0.0.tgz
```

## Why these choices work

| GitHub Actions behavior | Coyote equivalent or limit | Migration decision |
| --- | --- | --- |
| `actions/checkout` | Direct: a repository-backed saved job checks out its source revision. | Configure the Git URL, ref, and pipeline path on the job. No checkout step is needed. |
| `runs-on` and `setup-node` | Alternative: commands run in an execution image with the tools they need. | Use the public Node 24 image with `sh`, Node, and npm. It is not the GitHub-hosted Ubuntu runner. An image tag can move; use an approved digest if you need an immutable environment. |
| `run` and `working-directory` | Direct: `run` and `working_dir`. | Run npm from `app`. Install and test in one step so the test uses that step's `node_modules`. |
| Ordered steps and `needs` | Direct for success-based ordering: implicit order or explicit `depends_on`. | `package` waits for `test` to succeed. Omitting `depends_on` gives the same order here. A nonempty list replaces implicit predecessors; `[]` makes a step a root. |
| `upload-artifact` | Direct for collecting a file, with backend-dependent setup. | Start `package` at the workspace root and use `cd app` only inside the command. The command checks for the exact tarball under root `dist/`, where both collectors look for it. Kubernetes needs artifact collection enabled separately. Verify that the artifact can be downloaded. |
| `actions/cache` | Alternative, with backend-dependent setup: Coyote has tool-specific cache presets, not arbitrary Actions cache keys and paths. | Leave caching off. `npm ci` must succeed without a warmed cache. |
| `on: push` and `pull_request` | Configured on the saved job with an SCM integration, not in pipeline YAML. Event parity is not assumed. | Use **Run Now** or `coyote job run` only. Leave automatic triggers off for this walkthrough. |
| Other `uses` actions, expression contexts, matrices, and service containers | Unsupported as direct pipeline syntax; no general equivalent is established here. | Replace an action with explicit commands or an appropriate image where possible. Keep the existing workflow for behavior you cannot reproduce. |

**Ordering is not data transfer.** A dependency controls when a step can run. Workspace state is the files the execution backend makes available within a build; do not assume a shared writable directory or a merge of parallel workspaces. This packaging step needs only the committed files in `app`; it neither imports `node_modules` nor consumes generated files from `test`. A cache is optional reuse across executions, not a required input. An artifact is an explicitly collected output for download or separately configured consumption; declaring it does not attach it to a dependent step.

See [artifact paths in the pipeline reference](../reference/pipeline.md#artifact-paths) for how non-root steps and custom pipeline locations affect collection, and [Jobs and Pipelines](jobs-and-pipelines.md) for execution settings.

## Commit and configure the saved job

1. On a branch in your target repository, add `.coyote/pipeline.yml` alongside the existing workflow. If reproducing the example, also add the four files under `app/` and the Actions workflow. Commit and push the branch to the remote Coyote will read. Record the full commit SHA with `git rev-parse HEAD` after committing. Coyote reads from Git; it cannot run changes that exist only in your working tree.
2. In Coyote, open **Projects > Project directory**, create a project named `Migration Demo`, and use the slug `migration-demo`.
3. Open **Projects > All jobs > Create Job**. Select `Migration Demo`, name the job `Route Slug CI`, choose **Manual URL**, and enter the target repository's URL and your pushed branch as the default ref. Select **File in repository**, enter `.coyote/pipeline.yml`, keep the job enabled, and save it. Leave push, pull request, and other automatic triggers off. These settings live on the saved job, not in the YAML.

## Run and inspect in the browser

1. On the saved job, select **Run Now**. In **Activity > Builds**, open the new build and check its source ref and commit against the SHA you recorded. If they differ, stop and correct the ref or use the exact-SHA CLI procedure below.
2. Open **Execution**. Confirm `test` runs and passes before `package`. In the test log, look for `turns a title into a route slug` and a passing test summary. In the package log, look for `route-slug-1.0.0.tgz`.
3. If the build is queued and has no step output, check the queue and worker availability. For a failed step, open **View step logs** on the failure summary or open the step in **Execution**. Check source access and the pipeline path if the revision could not be loaded, image availability if the command did not start, and the first npm error if it ran. If packaging passes but the artifact is missing, check the declared path and whether the backend has artifact collection enabled. See [Builds and Notifications](builds-and-notifications.md) for failure diagnosis.
4. On the build's **Artifacts** section, download `route-slug-1.0.0.tgz` from this build, not a channel or a previous run. Use the verification below.

## Run and inspect with the scoped CLI

Use the browser to create the project and job first. Follow the [CLI installation guide](cli-installation.md) to verify and install the archive for your OS and architecture, or build from a trusted source revision. If neither CLI installation path is available, use the browser procedure.

Set `COYOTE_SERVER` to your Coyote instance's base URL, without `/api`. On an authenticated instance, open **My API Tokens** and create a personal token with `project:read` for the job lookup, `build:run` for submission, `build:read` for status, `build:logs` for logs, and `artifact:read` for artifact listing and download. The token owner must also have access to the project and permission to run the job. Supply `COYOTE_TOKEN` through your environment or secret manager; do not put it in Git, a pipeline, a prompt, or shell history. A local evaluation instance with identity disabled does not need a token; never expose it to other users. See [API tokens](../../backend/docs/api-tokens.md) for scope details.

From the target repository checkout, with `HEAD` at the commit you already pushed, run the following in a POSIX shell. Use a directory with no existing `route-slug-1.0.0.tgz`; the download does not overwrite by default.

```sh
ref=$(git rev-parse --verify 'HEAD^{commit}') || exit 1
run=$(coyote job run 'Route Slug CI' --project migration-demo --ref "$ref" --yes --json) || exit 1
build=$(printf '%s\n' "$run" | jq -er '.run.build_id') || exit 1
printf 'Build ID: %s\n' "$build"
coyote build status "$build" || exit 1
if coyote build watch "$build"; then
  status=$(coyote build status "$build" --json) || exit 1
  actual=$(printf '%s\n' "$status" | jq -er '.build.sha') || exit 1
  if [ "$actual" != "$ref" ]; then
    printf 'Expected source %s but build %s reports %s\n' "$ref" "$build" "$actual" >&2
    exit 1
  fi
  coyote build artifacts "$build" || exit 1
  coyote build artifacts download "$build" \
    --artifact dist/route-slug-1.0.0.tgz --output route-slug-1.0.0.tgz || exit 1
else
  coyote build status "$build"
  coyote build logs "$build"
  exit 1
fi
```

`--yes` avoids an interactive confirmation. JSON output provides the build ID and full source SHA without scraping terminal output. Watch exits zero on build success; a nonzero exit can also mean a client or connection problem, so check status before concluding the command failed. For exactly one failed step, use `coyote build logs "$build" --failed`; otherwise use `coyote build logs "$build" --step <index>` with the index shown in status. After fixing source or YAML, commit and push it, then submit the new SHA rather than retrying the old build.

Use a repository-backed job when the pipeline definition must also come from
that exact commit. For unattended process deadlines and submission recovery,
follow the [agent workflow guide](agent-workflows.md). For HTTP clients, see the
[REST API guide](rest-api.md#run-and-inspect-an-exact-revision).

## Verify the downloaded package

From the target checkout at the built commit, adjust the archive path below if your browser saved it elsewhere:

```sh
tar -tzf route-slug-1.0.0.tgz
tar -xOzf route-slug-1.0.0.tgz package/index.js | cmp - app/index.js
```

The archive should contain `package/index.js` and `package/package.json`, not `node_modules` or test files. `cmp` should exit zero with no output. Record the source SHA, Coyote build ID, successful test, and download result before calling the manual migration validated. Keep GitHub Actions enabled until the Coyote migration has been validated; automatic SCM triggers and production cutover are a separate step.

Next, follow [Connect a GitHub App and cut over CI](github-app-integration.md) to link this saved job, pilot automatic builds alongside GitHub Actions, and decide whether Coyote can replace a required status.

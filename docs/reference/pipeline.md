# Pipeline language

A saved job can supply inline YAML or read a file such as `.coyote/pipeline.yml` at the build's Git ref. Both use the same language. For the steps to create and run a job, see [Jobs and pipelines](../guides/jobs-and-pipelines.md).

For a complete repository-backed example, see [Migrate a GitHub Actions workflow](../guides/migrate-from-github-actions.md).

## Who owns what

| Owner | Responsibility |
| --- | --- |
| Pipeline YAML | What a build does: commands, execution images and environment, dependencies, and declarations for outputs and caches. It can select a granted resource profile, but does not provision capacity or services. |
| Saved job | Which repository and default ref to use, whether the definition is inline or loaded from a repository path, whether the job is enabled, and when it runs (manual or configured triggers). Repository YAML is read at the build's selected Git ref and snapshotted onto the build. Inline YAML can also run against a repository checkout when the job has a source. |
| Project | Groups jobs and controls access. A resource profile grant applies to the project; a YAML name does not create or change that grant. |
| Worker | Claims eligible work and runs it on its configured backend. YAML does not select the backend, assign a worker, or set worker concurrency. |
| Instance administration | Configures compatible server and workers, SCM access, image pulls, resource-profile grants, storage, Kubernetes helpers, and external image-build infrastructure. Do not put these credentials or settings in pipeline YAML. |

## Core fields

Write one YAML document. Use the types below, omit optional fields you do not need, and use `[]` only where an empty list is intended. Do not depend on YAML scalar coercion, nulls in place of typed values, or extra YAML documents being processed. Unknown core fields and structures that cannot be decoded are parse errors. Validation rejects invalid declarations and dependency graphs before execution. A valid document does not prove that images, tools, directories, source credentials, or backend capabilities are available.

### Document and pipeline settings

| Field | Type and requirement | Meaning and default |
| --- | --- | --- |
| `version` | Required integer; only `1` | Language version, not a release or application version. Missing or unsupported versions are rejected. |
| `steps` | Required nonempty sequence of step or group mappings | At least one executable step is required. List order defines the [implicit dependency graph](#groups-and-dependencies), not a strict launch order once dependencies are overridden. |
| `pipeline` | Optional mapping | Omit it when no metadata or defaults are needed. Its core fields are `name`, `image`, and [`cache`](#cache-declarations). The release-related fields are linked below. |
| `pipeline.name` | Optional string | Recorded as the pipeline name on the build. Omit it to leave that metadata unset. It does not rename the saved job, select a project, or participate in dependency matching. |
| `pipeline.image` | Optional nonblank string | Default execution image for command steps on Docker and Kubernetes. Omit it to use the configured `WORKER_EXECUTION_DEFAULT_IMAGE` (ships with `alpine:3.20`). |
| `env` | Optional mapping of string keys to string values | Shared environment for command steps, including group children. Omit it for no shared YAML variables. Put it at the document root, not under `pipeline`. |

### Command step fields

These fields belong on individual command steps, including children of a group. Ordering and names also apply to image-producing steps.

| Field | Type and requirement | Meaning, default, and constraints |
| --- | --- | --- |
| `name` | Required nonblank string | Human-readable step label and dependency target. Names must be unique across all steps after trimming surrounding whitespace and ignoring case. |
| `run` | Nonblank string; required unless using `command` or declaring an `image_build` step | Shell script passed to `sh -c`; use `run: \|` for multiline scripts. A failing exit status fails the step. Use `set -e` or explicit checks when intermediate failures should stop a multiline script. The image or worker must provide `sh` and the tools the script uses. |
| `command` | Optional string alias for `run` | Use one spelling per step; prefer `run`. If both are present, nonblank `run` wins. This is a script string, not an argument list or alternate shell selector. |
| `image` | Optional nonblank string | Overrides `pipeline.image` for this command only. Use an image reference the runtime can pull; syntax, availability, and pull authorization are runtime concerns. In-process execution ignores image selection and uses the worker's tools. |
| `env` | Optional mapping of string keys to string values | Overrides top-level values by exact key; other top-level keys remain. An empty map does not clear inherited values. Use names matching `[A-Za-z_][A-Za-z0-9_]*` in both maps or validation fails. Quote numbers and booleans intended as strings. Values are environment data, not YAML-level shell substitutions. Coyote can set its own variables after this merge, such as `COYOTE_TRIGGER_TYPE` for an artifact-triggered build. Leave Coyote-provided names alone, and do not put credentials in YAML. |
| `working_dir` | Optional relative path string | Omit it or use `.` to start at the command base. Use a path inside that base, with `/` separators; absolute paths and paths that escape it are rejected. YAML validation does not check that a directory exists. Ensure it exists in the step's input workspace. |
| `timeout_seconds` | Optional positive integer in seconds | Omit it for no explicit step command timeout; zero and negative values are invalid. This is not a build or queue timeout. See the [matrix](#backend-capability-matrix) for enforcement, especially the Kubernetes helper prerequisite. |
| `resource_profile` | Optional string | A named [command resource profile](#command-resource-profiles), supported only on Kubernetes. Omit it for backend defaults. |
| `depends_on` | Optional sequence of strings | Omit to inherit the implicit predecessors, use `[]` for none, or supply a replacement list. See [groups and dependencies](#groups-and-dependencies). |
| `cache` | Optional mapping | If omitted, inherits `pipeline.cache`; if present, replaces it entirely. See [cache declarations](#cache-declarations). |

For inline YAML and `.coyote/pipeline.yml`, the command base is the workspace root. For a custom repository pipeline path such as `services/api/ci.yml`, the command base is `services/api`; `working_dir: scripts` starts the command at `services/api/scripts`. Do not rely on the runner to create a missing directory or on symlinks pointing outside the workspace; runtime handling is not portable. There is no pipeline-wide `working_dir`, `timeout_seconds`, or `resource_profile` setting. A shell `cd` affects only the running command, not the path Coyote uses for cache fingerprinting or artifact collection.

`image_build` produces an image instead of running a shell script. Do not combine it with `run`, `command`, or a step execution `image`. An image used to run a command is not an instruction to build an image. See [Kubernetes execution](../../backend/docs/kubernetes-execution.md) for external controller requirements.

### Command example

Complete pipeline. No repository files are needed. The timed step requires the timeout helper on Kubernetes, and its optional artifact requires the separate artifact helper there.

```yaml
version: 1
pipeline:
  name: proof
  image: alpine:3.20
env:
  GREETING: hello
steps:
  - name: write proof
    working_dir: .
    timeout_seconds: 30
    env: {GREETING: welcome}
    run: |
      printf '%s\n' "$GREETING" > proof.txt
    artifacts: [{name: proof, path: proof.txt}]
  - name: show environment
    image: alpine:3.21
    command: printf '%s\n' "$GREETING"
```

The first command uses the pipeline image and writes `welcome` to the workspace. The second uses its own image on container backends and prints `hello`: a step override does not affect later steps.

## Artifact paths

The **workspace root** is the root of the build's files, including the repository checkout when there is one. The **effective command directory** is where Coyote starts `run`. For inline YAML and the default `.coyote/pipeline.yml`, `working_dir` is relative to the workspace root. For a custom repository pipeline file such as `services/api/ci.yml`, it is relative to the file's containing directory. Omitting `working_dir` or using `.` starts the command at that base. A shell `cd` changes the command's directory, not the directory recorded by Coyote.

| Declaration | Local collection (including Docker) | Kubernetes artifact helper |
| --- | --- | --- |
| Step-level `artifacts` on a producing step | Relative to the workspace root, regardless of `working_dir`. | Relative to the step's effective command directory. |
| Top-level `artifacts` for build-wide outputs | Relative to the workspace root for inline YAML or the default pipeline path. With a custom pipeline path, relative to its containing directory. | Relative to the workspace root, including with a custom pipeline path. |

Prefer step-level declarations and exact paths for named outputs. For a portable step in inline YAML or the default repository pipeline, start at the workspace root, use `cd` inside `run` if needed, and write the output at the declared workspace-root path. With a custom nested pipeline file or a non-root `working_dir`, check the path rules for the actual backend. On Kubernetes, the operator must also enable artifact collection.

For `pipeline.application_version`, `pipeline.release`, and the top-level declarations used to identify release outputs, see [application releases](../../backend/docs/application-releases.md).

## Command resource profiles

Put `resource_profile` next to `run` on a command step, including a command inside a group. This fragment belongs in a `version: 1` pipeline. To run it, use a Kubernetes worker, a project granted `compute-large`, an image with `make`, and a workspace with a `Makefile` in the command directory:

```yaml
steps:
  - name: compile
    resource_profile: compute-large
    run: make
```

Omit the field for the normal backend defaults. An explicit selection never means "try this size, otherwise use the default". Names start with a lowercase ASCII letter, use lowercase letters, digits and single internal hyphens, and are at most 63 characters. Nulls, empty names, inline quantities, group-level selections and selections on `image_build` are invalid. Only Kubernetes command execution supports explicit profiles. This setting does not choose a Cloud Build machine, increase concurrency, reserve cluster capacity or measure consumption.

Admission rejects an unknown profile, a profile not granted to the build's project, or a profile on an unsupported backend. Admission records the name and exact CPU and memory in the immutable job specification. On Kubernetes, only the command container's CPU and memory requests and limits are changed, not the helpers' resources. A grant is not a guarantee that the Pod can schedule or that it won't run out of memory. Retry, partial rerun and full rerun are new admissions: they retain the original quantities only if today's grant permits both. If denied, request a fresh build to resolve the current profile. Removing a grant does not resize or revoke an already admitted attempt.

See [operator configuration](../../backend/docs/kubernetes-execution.md#execution-resource-profiles) for rollout and enforcement limits.

## Groups and dependencies

Each item in the top-level `steps` list is either a step or a `group` wrapper. `group` is a mapping with a required nonblank string `name` and a required nonempty `steps` sequence. Its children are ordinary steps; they cannot contain nested groups. Put execution fields such as `run`, `image`, `resource_profile`, `cache`, and `depends_on` on the children, not on the wrapper. A group name labels its children; a group is not an executable step or a dependency target.

**Implicit ordering.** The first entry has no predecessors. An ordinary step inherits the preceding entry's frontier, then becomes the sole frontier for the next entry. Every child of a group inherits the same incoming frontier; the group's children do not implicitly depend on one another. The outgoing frontier is **all** children of the group. Thus, after a group, an ordinary step waits for all its children by default; another group gives each of its children those same predecessors. Eligible siblings can run concurrently when the backend and available capacity allow it.

**Explicit ordering.** `depends_on` is an optional sequence of step-name strings. It changes only the incoming edges of the step on which it appears, not the frontier inherited by later entries:

| Declaration | Direct predecessors |
| --- | --- |
| Omitted | Use the implicit frontier. |
| `depends_on: []` | None. The step can run independently, wherever it appears. |
| `depends_on: [build, lint]` | Wait for exactly those direct predecessors, including any dependencies they must satisfy first. This replaces, not extends, the implicit list. |

Names match after trimming surrounding whitespace and ignoring case. Dependency targets can be declared later, within the same group, or in a different group. Moving a producer later can create a cycle if it still implicitly depends on its consumer. Use globally unique step names, including across groups. Blank, repeated, unknown, and self dependency names are invalid, as are cycles formed by any combination of implicit and explicit edges.

**Failure and readiness.** A step is eligible only after every direct predecessor succeeds. A failed or timed-out step blocks its dependents, and therefore blocks their dependents as well. It does not by itself stop eligible work on independent branches. The build fails when there is failed or blocked work and no running or runnable step can make further progress. Do not expect blocked steps to execute cleanup or to each record a separate command failure. The graph controls readiness; worker capacity and backend behavior determine whether eligible commands actually overlap.

### Dependency example

Complete pipeline. It uses Alpine and does not require repository files:

```yaml
version: 1
pipeline: {image: alpine:3.20}
steps:
  - name: Check source
    run: pwd
  - group:
      name: Inspect
      steps:
        - name: Check tools
          depends_on: []
          run: uname -m
        - name: List files
          run: ls
  - group:
      name: Verify
      steps:
        - name: Report tools
          depends_on: [check tools]
          run: echo tools checked
        - name: Report inspection
          run: echo inspection complete
  - name: Finish
    run: echo verified
```

`Check tools` has no dependencies; `List files` inherits `Check source`. `Report tools` depends only on `Check tools`, while `Report inspection` inherits both children of `Inspect`. `Finish` waits for both reports. Dependencies require predecessor success; they do not request file transfer or a merge of mutable sibling filesystems.

### Forward reference example

Complete pipeline. No repository files are needed. On Kubernetes this uses trusted workspace helpers; on a local backend the two steps can use the same build workspace.

```yaml
version: 1
pipeline: {image: alpine:3.20}
steps:
  - name: consumer
    depends_on: [producer]
    run: test "$(cat message.txt)" = ready
  - name: producer
    depends_on: []
    run: printf '%s\n' ready > message.txt
```

`producer` runs first. Without its `depends_on: []`, it would implicitly wait for `consumer`, creating a validation error. The file is available because this is a single-predecessor workspace on a supported execution path, not because `depends_on` itself copies files.

## Workspaces and checkpoints

The workspace is the build's working tree, not the container image filesystem. Source preparation uses the build's selected revision for repository-backed work, or starts without a checkout when no source is configured. Images, environment overrides, and files outside the workspace are not inherited from predecessor commands.

With trusted workspace helpers, Kubernetes starts each command in its own writable workspace. The planner chooses its input based on the resolved graph:

| Direct predecessors | Workspace input |
| --- | --- |
| None | The prepared source baseline, not the preceding step's files. |
| One | The successful predecessor's published workspace checkpoint. When several children share that predecessor, each gets its own writable copy (**fan-out**). Changes in one copy do not reach the other children. |
| More than one | The nearest common ancestor's published checkpoint, or the source baseline if the branches have no common ancestor (**fan-in**). The command still waits for every direct predecessor to succeed. It does not receive the branch tips or a merge of their files. |

For example, if `prepare` feeds `compile-linux` and `compile-windows`, a `report` step that depends on both compiles starts from `prepare`'s checkpoint, not either output tree. An expected checkpoint that is missing or cannot be restored is a workspace failure, not a fallback to source. Only successful commands publish a workspace checkpoint; a prepare or publication failure can fail the step even if the script itself would succeed.

Docker and in-process execution normally reuse a mutable build directory on the worker. That can preserve changes between commands, but it is not isolated fan-out or a deterministic fan-in input. With a configured revision store, these backends can restore a single linear predecessor if the local workspace is absent. They do not portably restore fan-out or fan-in on a worker without that workspace. Do not rely on same-worker sibling side effects for portable pipelines. When a consumer needs files from several branches, keep the producer and consumer in one linear workspace path where practical, or arrange explicit publication and retrieval of the files. Declaring an artifact makes it collectable; it does not mount it in another step.

## Cache declarations

Use tool caches to speed up repeat builds. They are optional and do not install dependencies or replace artifacts or workspace checkpoints. Always run the dependency installation or build command needed on a cold cache. A missing lockfile or a cache miss is not a pipeline validation error and must not make the build incorrect.

| `preset` | Lockfile in the effective command directory | Components and container cache paths |
| --- | --- | --- |
| `go` | `go.sum` | `go-module`: `/go/pkg/mod`; `go-build`: `/root/.cache/go-build` |
| `node` | `package-lock.json` | `node`: `/root/.npm` (npm's download cache, not `node_modules`) |
| `python-uv` | `uv.lock` | `python-uv`: `/root/.cache/uv` |

Coyote looks for the preset's lockfile in the prepared input workspace **before** the command, using the resolved `working_dir`, not a directory selected by `cd` inside `run`. If the lockfile is absent, restore and save are skipped; `go.mod`, `pnpm-lock.yaml`, and `yarn.lock` are not substitutes. The fingerprint hashes the lockfile's workspace-relative path and contents, so moving the file or changing its bytes changes the key. Reuse for a saved job is scoped to that job and the matching cache identity; it is not a project-wide share. On Kubernetes the Go components have separate keys, and `go-build` also keys on the execution image reference. A mutable tag is not proof of identical image contents. Use an image and tool settings that write to the preset paths, particularly if the image uses a non-root user or custom cache variables.

`pipeline.cache` is an optional default mapping. A step that omits `cache` inherits it; otherwise the step's mapping **replaces the whole declaration**, including the preset, policy, and component overrides. With neither mapping, there is no preset cache. Every cache mapping has these fields:

| Field | Type and requirement | Meaning |
| --- | --- | --- |
| `preset` | Required string | One of `go`, `node`, or `python-uv`. Repeat it even if a step only changes the policy. |
| `policy` | Optional string; defaults to `pull-push` | `pull-push` restores before the command and may save after success; `pull` only restores; `push` only saves after success; `off` does neither. To turn off an inherited declaration, repeat its preset and set `policy: 'off'`. |
| `components` | Optional mapping from component name to policy string | Use exact names from the selected preset. With Kubernetes cache helpers, each listed policy replaces the declaration's policy for that component; unlisted components inherit it. Docker uses the declaration-level policy for the whole preset and does not apply these overrides. |

Unknown presets, policy values, component names, and custom cache fields are rejected. There are no author-defined `scope`, `paths`, `key.files`, fallback keys, or custom presets. Docker needs a worker cache store and cache metadata. Kubernetes needs trusted workspace helpers, the separate cache helper gate, and a server cache store and metadata repository. In-process commands do not mount preset cache paths. A declaration alone cannot enable these features. See [backend configuration](../../backend/README.md#configuration) and [workspace helper capabilities](../workspace-helper-capabilities.md).

Check step logs for hits, misses, and skipped operations. A storage or helper fault is distinct from a normal miss: local cache I/O errors are reported separately from the command result; on Kubernetes, a failed cache-restore init container can prevent the command from starting, while a cache-save failure is reported as a warning and does not by itself fail a successful command.

### Cache example

Complete pipeline for a repository with a Go module and packages to test and vet at the command base. Commit `go.sum` to enable reuse, and use a worker with the [cache prerequisites](#backend-capability-matrix) configured to observe a hit.

```yaml
version: 1
pipeline:
  image: golang:1.27.5
  cache:
    preset: go
    components: {go-build: 'off'}
steps:
  - name: test
    run: go test ./...
  - name: vet
    cache: {preset: go, policy: pull}
    run: go vet ./...
```

On Kubernetes, `test` can restore and save modules but does not restore or publish a compiler cache. `vet` uses `pull` for both components because its declaration replaces the default. Docker uses `pull-push` for the entire `test` preset and `pull` for the entire `vet` preset.

## Backend capability matrix

This matrix describes command execution unless it explicitly mentions `image_build`. Operator configuration is separate from pipeline validation. The Kubernetes gates apply even when the YAML parses successfully.

| Capability | Docker | Kubernetes | In-process |
| --- | --- | --- | --- |
| Execution image | Per-step container. Step image overrides pipeline image; otherwise use the instance default. Requires a Docker daemon and image access. | Same image precedence. Runs in a Kubernetes Job and requires a cluster, controller, and Pod image access. | Ignored. Commands use the worker's own `sh` and tools. |
| Named `resource_profile` | Not supported; explicit selections are rejected. | Supported for command steps with a configured catalog and project grant. No fallback for a denied selection. | Not supported; explicit selections are rejected. |
| Workspace isolation | Per-step containers bind-mount the build's host workspace. Container isolation is not step-by-step workspace isolation. | A separate `emptyDir` per execution Pod. Trusted workspace helpers are required for source checkout and multi-step workspace transport. | No container isolation; commands run as worker processes using a host workspace. |
| Workspace restoration | Reuses a compatible local workspace or can restore a linear predecessor with configured revision persistence and an available checkpoint. | Trusted helpers and revision storage restore published inputs before the command and publish after success. | Same host workspace and linear restoration behavior as Docker. |
| Fan-out and fan-in | Dependency scheduling works, but local branches can share a mutable workspace. No portable restoration of isolated branches or fan-in. | With trusted workspace helpers: isolated writable branches and common-ancestor or source inputs at fan-in. No sibling merge. | Same graph and shared-workspace limits as Docker. |
| Preset caching | Worker store and metadata required for reuse; one snapshot and policy per preset. No component-policy enforcement. | Trusted workspace helpers, `COYOTE_KUBERNETES_CACHE_HELPER_ENABLED`, and server cache storage and metadata required. Component policies are supported. | No preset cache mounts for commands. |
| Artifact collection | Local collection from the host workspace; needs configured artifact storage. | Trusted workspace helpers, `COYOTE_KUBERNETES_ARTIFACT_HELPER_ENABLED`, and server artifact storage required. See [artifact paths](#artifact-paths) for different relative bases. | Same local collection and path rules as Docker. |
| `timeout_seconds` | Deadline on the Docker step invocation; on expiry the runner attempts to stop the container and reports a timeout. | Requires the workspace helper image to install the command timeout wrapper. The command gets the requested timeout; a separate Kubernetes Job deadline adds 15 minutes for the wider lifecycle. | Deadline on the worker's command process; not a container-level limit. |
| External `image_build` | Not supported by the Docker runner. A command that calls Docker is a different workflow, with separate access requirements. | Requires a configured external Cloud Build controller, trusted repository source staging, external build metadata, a source bucket, an Artifact Registry repository, and provider credentials and permissions. A Kubernetes Job or an execution image alone cannot build and publish it. | No external image-build controller. |

Without trusted workspace helpers, Kubernetes command execution is limited to a single source-free step without a timeout, cache, or artifact declarations. Cache and artifact gates are checked separately; a cache declaration with `policy: 'off'` still requires the cache capability on Kubernetes. Missing required capabilities fail at launch rather than silently switching to another backend. See [Kubernetes execution](../../backend/docs/kubernetes-execution.md), [workspace helper capabilities](../workspace-helper-capabilities.md), and [backend configuration](../../backend/README.md#configuration) for operator setup.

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

Write exactly one YAML document. A start marker (`---`), an end marker (`...`), comments, and trailing whitespace are allowed. A second document is a parse error, even if it is empty; remove it rather than relying on Coyote to ignore it. Use the types below, omit optional fields you do not need, and use `[]` only where an empty list is intended. Unknown core fields and structures that cannot be decoded are parse errors. Validation rejects invalid declarations and dependency graphs before execution. A valid document does not prove that images, tools, directories, source credentials, or backend capabilities are available.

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

```yaml coyote-example=command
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

For the top-level declarations used to identify release outputs, see
[coordinated application releases](#coordinated-application-releases).

## Command resource profiles

Put `resource_profile` next to `run` on a command step, including a command inside a group. This fragment belongs in a `version: 1` pipeline. To run it, use a Kubernetes worker, a project granted `compute-large`, an image with `make`, and a workspace with a `Makefile` in the command directory:

```yaml coyote-example=resource-profile-step coyote-kind=fragment coyote-reason="Shows step settings without a pipeline version"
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

```yaml coyote-example=dependencies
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

```yaml coyote-example=forward-reference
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

```yaml coyote-example=cache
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

## Artifact declarations

At the pipeline root and on command steps, `artifacts` accepts a path string,
an object, or a sequence that may mix strings and objects. A string declares
only a path. You can wrap any of those forms once in `paths`, which must be the
only key in the wrapper. For example, `artifacts: ["dist/*.tgz"]` and
`artifacts: {paths: ["dist/*.tgz"]}` declare the same pattern. Put metadata on
the artifact object, not beside `paths`. Unknown artifact object fields are
rejected.

| Object field | Type | Required / default | Meaning |
| --- | --- | --- | --- |
| `path` | String | Required | Relative file path or glob; use `/`, never an absolute path or a `..` segment. Quote patterns such as `"**/*.xml"`. |
| `name` | String | Optional | Logical output label, separate from the package path. Use a unique, exact name for release and image input references. Named top-level entries must use exact paths. Prefer exact paths for named step outputs too. |
| `type` | String | Optional; inferred when omitted | `generic`, `npm_package`, `docker_image`, or `unknown`. Other values, including blank strings, are rejected. Use `unknown` to classify the artifact explicitly or omit `type` to let Coyote infer it. |
| `platform` | String | Optional; no platform by default | Target platform metadata such as `linux/amd64`. It does not select the command runner, cross-compile a file, or change its package identity. |
| `version` | Mapping | Optional; eligible outputs inherit the application version by default | See [artifact versioning](#artifact-versioning). |

Globs collect matching files, each at its own logical path. Use exact paths
when a consumer expects one file. Step declarations capture outputs from the
producing command; top-level declarations describe build-wide outputs and
identify named release artifacts. A top-level entry alone is not a substitute
for a producing step declaration on Kubernetes. Use matching declarations at
both levels for portable coordinated releases and follow the backend-specific
[artifact paths](#artifact-paths) above.

Local collection scans the host workspace at build termination, collecting
step scopes first and then build-wide paths not already collected. Kubernetes
uses the artifact helper after the command: a successful Pod collects its own
step scope, and the final eligible command Pod also checks build-wide paths.
On a command failure the helper can collect eligible scopes from what is
present in that Pod. It does not scan or merge all Pod workspaces.
A missing file or a glob with no matches does not itself require the command
to fail. Validate required files in `run` (for example, `test -s proof.txt`),
or require the output through an image input or coordinated release. Collection
errors are distinct from missing files: inspect build logs for local collection
errors and the Kubernetes artifact-helper diagnostics for helper failures. A
local post-completion error can leave the build's recorded terminal status
unchanged; do not use that status alone as proof of publication. A file on disk,
or bytes uploaded without committed metadata, is not a published artifact.

### Artifact versioning

An artifact **instance** is one concrete output from a producing build. Its
build and source revision tell you where the bytes came from. A **package**
groups instances by job and logical path, or by build and logical path for
jobless builds. An immutable version selects one instance within a package; a
channel is a moving alias. A new build can produce a new instance at the same
path, but cannot replace an existing version with that instance. Use a new
version for each intended publication. If a build reuses a version, the new
instance can still exist without that version. Check the publication diagnostics
and the package's version target. Automatic package assignment runs for
successful saved jobs with version tagging available.

| `version` field | Type | Behavior |
| --- | --- | --- |
| `template` | String | Resolves the artifact-local version at publication and takes precedence over the application version. |
| `channel` | String | Optional moving package channel; requires `template`. Coyote updates it after the generated version is assigned. Inheritance alone does not move a channel. |
| `inherit_application_version` | Boolean | Omit to inherit when there is a build application version and no local template. The only explicit setting supported is `false`, by itself. |

Unknown keys in `version` are rejected. Artifact version and channel labels do not have to be SemVer. After trimming,
they must be nonempty, at most 255 bytes, and contain no control characters.
Both version template kinds use single braces: `{build_number}` needs a build
number greater than zero, `{git_sha}` and `{git_short_sha}` need a commit SHA
(shortened to at most eight characters for the latter), and `{git_ref}` needs
a ref. These values come from build metadata, not command environment variables.
Unknown tokens, unmatched or doubled braces, and empty placeholders are
validation errors. A literal version can be written without braces. Missing
metadata fails resolution; do not assume a Git ref will be converted into a
SemVer-safe string.

### Versioned artifact example

Run this as a saved job with artifact collection enabled, using inline YAML or
the default `.coyote/pipeline.yml` at the repository root. No repository files
are needed. Each build publishes `proof.txt` under its own build-number version
within the job's artifact package.

```yaml coyote-example=versioned-artifact
version: 1
pipeline:
  image: alpine:3.20
steps:
  - name: Write proof
    run: printf '%s\n' 'artifact ready' > proof.txt
    artifacts:
      - name: proof
        path: proof.txt
        version:
          template: "1.0.{build_number}"
```

## Application version

`pipeline.application_version` is optional unless `pipeline.release` is set.
When configuring it, set exactly one non-empty string:

| Field | Meaning |
| --- | --- |
| `value` | Literal version, for example `"1.4.0-rc.1"`. |
| `template` | Version generated from [build metadata](#artifact-versioning), for example `"1.4.{build_number}"`. The result must be a valid application version. |
| `file` | Path relative to the prepared workspace root, not `working_dir` or a custom pipeline file's directory. Usually this is committed with the selected source; it may also come from an artifact handoff before execution. A step cannot generate it for the same build. No absolute paths, parent traversal, or symlink escapes. The file must be UTF-8, at most 4 KiB, and contain one nonempty version line after trimming. |

The version must be SemVer without `+` build metadata or a `v` prefix.
Prereleases are supported. Coyote resolves and persists the version after
source preparation and before executing steps; resolution failure prevents
execution. Commands receive the build-owned `COYOTE_APPLICATION_VERSION`, and
external image builds receive it as a build argument as well as using the
version as their registry tag. Dockerfiles must declare
`ARG COYOTE_APPLICATION_VERSION` to use it. Artifact declarations inherit the
version unless they override it or opt out as described above.

## External image builds

`pipeline.image` and `steps[].image` are **execution images** for commands.
`steps[].image_build` produces and publishes an **output image**. An image
build step does not set `run`, `command`, or a step execution `image`. Use the
step's `name`, `depends_on`, and `timeout_seconds` to identify, schedule, and
bound it. Shell environment and `working_dir` are not image build settings.

| `image_build` property | Type | Required / default | Constraint or behavior |
| --- | --- | --- | --- |
| `context` | String | Required | Normalized repository-relative context directory; `.` selects the root. |
| `dockerfile` | String | Required | Normalized repository-relative file path strictly inside `context`, e.g. `service/Dockerfile` with `context: service`. Use `/` separators. Absolute paths and parent traversal are rejected for both fields, even if the two paths otherwise match. |
| `image` | String | Required | Relative logical image name under the configured Artifact Registry repository. Starts with a lowercase letter or digit; remaining characters can include lowercase letters, digits, `.`, `_`, `/`, and `-`. No tag or digest. |
| `target` | String | Optional; Dockerfile's final stage | Docker stage name matching `[a-z0-9][a-z0-9_.-]*`. |
| `platforms` | List of strings | Optional; ordinary Cloud Build Docker build when omitted or empty | Unique `linux/amd64` and/or `linux/arm64`. Any nonempty list selects Buildx and requires versioned publication. |
| `build_args` | String-to-string map | Optional; no user arguments by default | Environment-style keys and nonblank values. Values are not shell substitutions. The persisted application version overrides the reserved `COYOTE_APPLICATION_VERSION` argument when configured. Do not put secrets here. |
| `artifacts` | List of mappings | Optional; no inputs by default | Stage published files into the context before submitting the build. See below. |

Each input requires a string `name` and a string `destination`. Use a unique
input name and a normalized build-context-relative file destination, not `.` or
a path outside the context. Optional string `platform` uses `os/arch` (for
example `linux/amd64`). The controller first finds exactly one artifact by
case-sensitive name among the same build's **direct dependency** steps. A
transitive dependency, a build-level artifact, or an artifact from another build
does not qualify. Two eligible instances with the same name are ambiguous even
if they have different platforms. Once the name is matched, platform metadata
must match exactly; omitting the input platform requires an unlabelled output.

Coyote checks SHA-256 and size while staging inputs from artifact storage.
Missing, ambiguous, incompatible, unreadable, or corrupt inputs prevent
submission. Use a destination that does not collide with a tracked source file
or another input, and make sure `.dockerignore` does not exclude it. The
Dockerfile can then `COPY` from that context-relative path.

This needs repository-backed source, trusted source staging, external build
metadata, and a Kubernetes deployment configured with the Cloud Build
controller. Operators must provide a source bucket, an Artifact Registry Docker
repository, and credentials and permissions for staging, running and observing
builds, and publishing and inspecting images. Neither local backend implements
`image_build`. With Helm, enable `cloudBuild.enabled` and set `project`,
`location`, `runtimeServiceAccount`, `artifactRegistryRepository`, and
`source.bucket` in the `cloudBuild` block. Versioned publication requires immutable registry tags and
refuses an already-published version tag rather than overwriting it. Use the
recorded digest reference to consume the exact image. Without an application
version, the ordinary provider path uses Docker's default tag; it is not an
immutable version or an application-release channel.

### Image build with an artifact input example

Run this in a saved, repository-backed job with the default pipeline path,
Kubernetes artifact collection, and the external Cloud Build setup above.
Commit this `Dockerfile` at the repository root; do not commit `inputs/proof.txt`
or exclude it with `.dockerignore`.

```dockerfile
FROM alpine:3.20
COPY inputs/proof.txt /proof.txt
CMD ["cat", "/proof.txt"]
```

```yaml coyote-example=image-build-artifact-input
version: 1
pipeline:
  image: alpine:3.20
  application_version:
    template: "1.1.{build_number}"
steps:
  - name: Write proof
    run: printf '%s\n' 'image input ready' > proof.txt
    artifacts:
      - name: proof
        path: proof.txt
  - name: Build proof image
    depends_on: [Write proof]
    image_build:
      context: .
      dockerfile: Dockerfile
      image: docs/proof
      artifacts:
        - name: proof
          destination: inputs/proof.txt
```

## Coordinated application releases

`pipeline.release` requires `pipeline.application_version` and at least one
expected output. `artifacts` and `images` are optional lists of strings.
`artifacts` references case-sensitive `name` values on exact-path top-level
artifact declarations. Declare each file on its producing step too. Leave
application version inheritance enabled for these outputs so the expected
version is published. Each expected artifact must match one instance from the
release build by name and logical path at the resolved application version.
`images` references case-sensitive **step names** of
`image_build` steps, not their logical registry names. Do not repeat output
references or use image step names that normalize to the same release output
key. The expected set is snapshotted before execution.

A release starts `pending`. It is `complete` only after the build succeeds and
every expected artifact version and image digest is durably recorded. A
successful command alone is not enough. A missing or unmatched output can
leave the release pending even after build success; a failed or canceled build
fails its pending release. Already published output versions and digests are
not rolled back when another output fails. Check for partial publication
before retrying with the same version.

`auto_channel` is an optional string; `latest` is the only supported value.
When enabled for a saved job, Coyote advances the application `latest` channel
on completion without moving it backward to an older build that completes
late. Omit it for no automatic movement. Promote a verified complete release
deliberately to `stable` with `coyote release promote RELEASE_ID --channel stable`.
Jobless builds can coordinate outputs but cannot move
application channels. These pointers are distinct from package channels and
from [Coyote software releases](../releases.md).

### Artifact-only release example

Use a saved job and the same collection prerequisites as the versioned artifact
example. No Dockerfile, registry, or external builder is needed.

```yaml coyote-example=artifact-only-release
version: 1
pipeline:
  image: alpine:3.20
  application_version:
    template: "1.4.{build_number}"
  release:
    artifacts: [api-version]
    auto_channel: latest
artifacts:
  - name: api-version
    path: dist/api-version.txt
steps:
  - name: Write version
    run: mkdir -p dist && printf '%s\n' "$COYOTE_APPLICATION_VERSION" > dist/api-version.txt
    artifacts:
      - name: api-version
        path: dist/api-version.txt
```

### Artifact and image release example

Use the `Dockerfile` and Cloud Build prerequisites from the
[artifact input example](#image-build-with-an-artifact-input-example). This
publishes both the versioned file and the image that embeds it. Use a separate
logical image name to avoid collisions with the preceding example.

```yaml coyote-example=artifact-and-image-release
version: 1
pipeline:
  image: alpine:3.20
  application_version:
    template: "2.0.{build_number}"
  release:
    artifacts: [release-proof]
    images: [Build release image]
    auto_channel: latest
artifacts:
  - name: release-proof
    path: proof.txt
steps:
  - name: Write release proof
    run: printf '%s\n' "$COYOTE_APPLICATION_VERSION" > proof.txt
    artifacts:
      - name: release-proof
        path: proof.txt
  - name: Build release image
    depends_on: [Write release proof]
    image_build:
      context: .
      dockerfile: Dockerfile
      image: docs/release-proof
      platforms: [linux/amd64, linux/arm64]
      artifacts:
        - name: release-proof
          destination: inputs/proof.txt
```

## Authoring compatibility

The [canonical pipeline JSON Schema](../../schemas/pipeline.schema.json) is a
self-contained JSON Schema Draft-07 authoring contract. It checks the shape of
one parsed document, including allowed fields, types, and local combinations.
Coyote's YAML parser, validator, and resolver remain authoritative.

Use the documented types and omit optional values instead of setting them to
`null`. The schema requires canonical types and enum spellings, and exactly
one of `run` and `command` on a command step. The parser can coerce scalars,
treat some nulls or blanks as omitted, and accept both command spellings. It
can also accept ineffective properties, such as an empty `env` on a group
wrapper or a `working_dir` on an image build. These are not supported authoring
forms. YAML aliases and merges are evaluated by the YAML reader, not the schema.

The schema requires `os/arch` when artifact platform metadata is supplied,
rejects control characters in artifact channels, and requires an application
version configuration when any image build selects platforms, including within
a group. Parse and resolution alone can accept inputs that fail these authoring
checks: input platform matching and artifact labels are checked during staging
or publication, and Buildx publication requires a resolved immutable tag.

Coyote validates dependency edges and cycles, normalized names, output
references, actual path containment, version template results, and resource
authorization. A schema-valid pipeline does not establish that its files,
images, credentials, or execution backend are available. The YAML reader also
owns syntax, duplicate mapping keys, and the single-document requirement; a
JSON Schema validator sees only the parsed value. For example, JSON Schema
cannot distinguish the YAML integer `1` from the numerically equal `1.0`.

### Choose the schema for your release

Use `schemas/pipeline.schema.json` from the source commit that built the Coyote
application you run. Look up the full source commit SHA in the release's source
or build provenance. The YAML field `version: 1` is the language version; it
does not identify the application release. Do not use a moving branch such as
`main` to validate pipelines for a pinned installation.

For offline use, copy that revision's schema to `schemas/pipeline.schema.json`
in the repository where you write pipelines. Alternatively, use the raw source
URL from the same commit. The pinned URL below is a working example from the
commit that introduced the schema, not a per-release download endpoint.
Replace its SHA with the one for your installed application. If that revision
predates the schema, use its language reference and Coyote's own validation
rather than assuming a newer schema describes it.

### VS Code

Install the [Red Hat YAML extension](https://marketplace.visualstudio.com/items?itemName=redhat.vscode-yaml)
and open the repository root as the workspace folder. Add one of these
`yaml.schemas` mappings to `.vscode/settings.json`, merging it with any
existing settings. Include `services/api/ci.yml` only if a Coyote job actually
uses that custom path; replace it with your own custom path as needed. Keep the
mapping limited to Coyote files, not generic `pipeline.yml` or `pipeline.yaml`
files elsewhere.

Repository-local schema:

```json
{
  "yaml.schemas": {
    "./schemas/pipeline.schema.json": [
      "/.coyote/pipeline.yml",
      "/.coyote/pipeline.yaml",
      "/services/api/ci.yml"
    ]
  }
}
```

Remote schema at an immutable application source revision:

```json
{
  "yaml.schemas": {
    "https://raw.githubusercontent.com/coyote-ci/coyote-ci/a4acc3b02e0fce14ba3cb3cd6f605c891ae62846/schemas/pipeline.schema.json": [
      "/.coyote/pipeline.yml",
      "/.coyote/pipeline.yaml",
      "/services/api/ci.yml"
    ]
  }
}
```

The leading `/` anchors a file mapping at the workspace root. In a VS Code
multi-root workspace, follow the extension's
[workspace-folder mapping syntax](https://github.com/redhat-developer/yaml-language-server#local-schemas)
or use a per-file modeline. Editor mappings do not change the pipeline path
configured on a Coyote job.

### JetBrains IDEs

Open the repository as a project. In **Settings > Languages & Frameworks >
Schemas and DTDs > JSON Schema Mappings**, add the following mapping. Use one
schema source, not both. For the remote URL, enable **Allow downloading JSON
schemas from remote sources** under **Remote JSON Schemas**.

| Setting | Value |
| --- | --- |
| Name | `Coyote CI pipeline` |
| Schema version | `JSON Schema Draft 7` |
| Schema file or URL (local) | `schemas/pipeline.schema.json` (select the file under the project root) |
| Schema file or URL (remote) | `https://raw.githubusercontent.com/coyote-ci/coyote-ci/a4acc3b02e0fce14ba3cb3cd6f605c891ae62846/schemas/pipeline.schema.json` |
| File mapping | `.coyote/pipeline.yml` |
| File mapping | `.coyote/pipeline.yaml` |
| File mapping (optional custom path) | `services/api/ci.yml` |

Add each file as a separate project-relative **File** entry. Open a mapped file
and check the active schema in the status bar.

### Neovim and other YAML language server clients

Send the same schema-to-path mappings as the VS Code example using your
client's `yaml.schemas` setting. Clients that take a nested LSP settings
object expect a `yaml` object containing a `schemas` map. Set the workspace
root to the repository root so relative schema paths resolve there.

For Neovim 0.11+ with `nvim-lspconfig` and `yaml-language-server` on `PATH`,
add this to `init.lua`. To use the remote schema instead, replace the local
schema key with the full pinned URL from the VS Code example.

```lua
vim.lsp.config("yamlls", {
  settings = {
    yaml = {
      schemas = {
        ["./schemas/pipeline.schema.json"] = {
          "/.coyote/pipeline.yml",
          "/.coyote/pipeline.yaml",
          "/services/api/ci.yml",
        },
      },
    },
  },
})
vim.lsp.enable("yamlls")
```

### Per-file modelines

In editors using the YAML language server, put a schema modeline on the first
line of the pipeline. Local paths are relative to the YAML file, not to the
editor workspace. For either `.coyote/pipeline.yml` or `.coyote/pipeline.yaml`:

```yaml coyote-example=editor-schema-local-modeline
# yaml-language-server: $schema=../schemas/pipeline.schema.json
version: 1
steps:
  - name: Check
    run: 'true'
```

For a custom pipeline at `services/api/ci.yml`, the same local schema is two
directories up:

```yaml coyote-example=editor-schema-custom-modeline
# yaml-language-server: $schema=../../schemas/pipeline.schema.json
version: 1
steps:
  - name: Check
    run: 'true'
```

A remote modeline works at either location:

```yaml coyote-example=editor-schema-remote-modeline
# yaml-language-server: $schema=https://raw.githubusercontent.com/coyote-ci/coyote-ci/a4acc3b02e0fce14ba3cb3cd6f605c891ae62846/schemas/pipeline.schema.json
version: 1
steps:
  - name: Check
    run: 'true'
```

A modeline is a YAML comment and does not change the pipeline. Do not put
`$schema:` in the YAML as a property: Coyote does not support it. To check the
association, request completion for a root key, hover over `version` for its
description, and temporarily add an unknown root key to check for a diagnostic.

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

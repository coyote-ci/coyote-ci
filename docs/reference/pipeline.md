# Pipeline language

A saved job can supply inline YAML or read a file such as `.coyote/pipeline.yml` at the build's Git ref. Both use the same language. For the steps to create and run a job, see [Jobs and pipelines](../guides/jobs-and-pipelines.md).

For a complete repository-backed example, see [Migrate a GitHub Actions workflow](../guides/migrate-from-github-actions.md).

## Commands and defaults

Use `version: 1` and a nonempty `steps` list. Optional `pipeline` metadata includes a name and a default container image. Put shared `env` at the **top level**, not under `pipeline`. A shell step has a name and a `run` command (`command` is an alias). A step can override the image and individual environment keys, set `working_dir` relative to the workspace, and bound its runtime with a positive `timeout_seconds`.

```yaml
version: 1
pipeline:
  name: proof
  image: alpine:3.20
env:
  GREETING: hello
steps:
  - name: write proof
    timeout_seconds: 30
    env: {GREETING: welcome}
    run: printf '%s\n' "$GREETING" > proof.txt
    artifacts: [{name: proof, path: proof.txt}]
```

Declare files to collect on their producing step. Artifact paths are workspace-relative; give a named output a concrete path rather than a wildcard. For top-level versioned declarations, `pipeline.application_version` and `pipeline.release`, see [application releases](../../backend/docs/application-releases.md). A step with `image_build` produces an image instead of executing a shell `run`; it is not how you select the container for a command. See [Kubernetes execution](../../backend/docs/kubernetes-execution.md) for backend requirements.

## Command resource profiles

Put `resource_profile` next to `run` on a command step, including a command inside a group:

```yaml
steps:
  - name: compile
    resource_profile: compute-large
    run: make
```

Omit the field for the normal backend defaults. An explicit selection never means "try this size, otherwise use the default". Names start with a lowercase ASCII letter, use lowercase letters, digits and single internal hyphens, and are at most 63 characters. Nulls, empty names, inline quantities, group-level selections and selections on `image_build` are invalid. Only Kubernetes command execution supports explicit profiles. This setting does not choose a Cloud Build machine, increase concurrency, reserve cluster capacity or measure consumption.

The operator must grant the profile to the build's project. Admission records the name and exact CPU and memory in the immutable job specification. Retry, partial rerun and full rerun are new admissions: they retain the original quantities only if today's grant permits both. If denied, request a fresh build to resolve the current profile. Removing a grant does not resize or revoke an already admitted attempt.

See [operator configuration](../../backend/docs/kubernetes-execution.md#execution-resource-profiles) for rollout and enforcement limits.

## Groups and dependencies

By default, top-level entries run in order. A `group` contains a `name` and a list of ordinary `steps`. Its children share the preceding dependencies and can run concurrently when capacity permits; the next entry normally waits for all of them. The **wrapper** groups steps: do not put `run`, `image`, `cache`, `depends_on`, or other execution settings on it. Put those on the **child**. Groups cannot nest.

```yaml
version: 1
pipeline: {image: alpine:3.20}
steps:
  - name: check source
    run: test -d .
  - group:
      name: checks
      steps:
        - name: verify files
          run: ls
        - name: verify environment
          run: uname -m
  - name: report
    depends_on: [verify files, verify environment]
    run: echo verified
```

Omitting `depends_on` retains the implicit ordering. `depends_on: []` makes a step a root; a nonempty list **replaces**, rather than extends, its implicit dependencies. Reference step names, not group names. Names match case-insensitively and can refer to later declarations. Use unique step names; unknown dependencies, self-dependencies and cycles are invalid. Dependencies require predecessor success; they are not a request to merge mutable sibling filesystems.

## Cache declarations

Supported presets are `go` (components `go-module` and `go-build`), `node` (component `node`) and `python-uv` (component `python-uv`). For example, `components: {go-build: pull}` on a Go cache restores compiler outputs without publishing them while leaving the module cache on the declaration's policy.

Use a preset to reuse dependencies or tool caches. A cache miss must still produce a correct build. Set `pipeline.cache` for a default; a child's `cache` declaration **replaces the whole default**, it does not merge with it. Set `preset` in each declaration. `policy` controls restore/save: `pull` restores, `push` saves, `pull-push` does both (default), and `off` does neither. `components` overrides policy for a named component of the selected preset.

```yaml
version: 1
pipeline:
  image: golang:1.27.5
  cache: {preset: go, policy: pull-push}
steps:
  - name: test
    run: go test ./...
  - name: vet
    cache: {preset: go, policy: pull}
    run: go vet ./...
```

Unknown presets, components, policies and unknown DSL fields are rejected. There are no author-defined `scope`, `paths` or `key.files` cache fields. Cache entries are not deliverable artifacts or workspace checkpoints. See [backend configuration](../../backend/README.md#configuration) for storage settings and [Kubernetes execution](../../backend/docs/kubernetes-execution.md) for helper requirements.

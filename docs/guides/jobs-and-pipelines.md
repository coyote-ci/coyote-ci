# Jobs and pipelines

A project groups jobs and controls who can work with them. A job saves the repository, default ref and pipeline definition. Each run creates a build with its own source revision, execution results and outputs. Start with the [Proof job](../getting-started.md) before adding triggers or caches.

For a complete before-and-after example and manual run, see [Migrate a GitHub Actions workflow](migrate-from-github-actions.md).

## Choose a repository

In **Create Job**, select your project and leave **Connected source control** selected to browse repositories. Project owners and maintainers can use enabled connections already granted to the project without opening Source Control settings. Choose a connection if more than one is available, then select a repository. **Filter loaded repositories** searches only the results already shown; use **Load more repositories** to fetch the next page.

**Default Ref** starts with the selected repository's default branch. You can keep it, enter another ref, or supply a ref when the provider does not report a default. Coyote registers previously unused repositories automatically when saving the job and reuses existing registrations. Choose **Manual URL** to enter a repository URL and ref instead.

## Put a pipeline under review

1. In your own repository, add the working Proof YAML to `.coyote/pipeline.yml`, commit it, and push the branch to a remote Coyote can read.
2. Under **Projects > All jobs**, create a job for that repository and branch. Choose **File in repository** instead of **Inline YAML** and enter `.coyote/pipeline.yml`. Use **Inline YAML** when the job itself should own the definition instead.
3. Keep the job enabled. Use **Run Now** and check the ref and commit on the resulting build. Enable push or pull request triggers only after the repository's event integration is configured; they aren't needed for manual runs.

Use the [pipeline language reference](../reference/pipeline.md) for command steps, artifacts, parallel groups, dependencies and defaults. Declare a file on the step that produces it; leaving it in the worktree does not make it downloadable.

## Speed up repeat builds

For a Go repository, start with `preset: go` under `pipeline.cache`. Run the same job twice and read the step logs: the first successful run can save a snapshot; the next matching run can restore it. A cache miss must still produce a correct build. Keep deliverables in artifacts, not in a cache. On Kubernetes, cache restore/save needs trusted cache helpers; artifact collection has a separate helper gate.

## Pin the execution environment

For a Kubernetes command that needs an operator-granted allocation, select a [command resource profile](../reference/pipeline.md#command-resource-profiles). Open the build's step details to compare the requested CPU and memory with the last observed Pod settings. An absent observation is not a zero allocation or a usage reading.

In **Create Job > Managed Build Image**, enable automation only for a repository-backed pipeline you can write back to. Configure its pipeline path, managed image and authorized write-back credential. The refresh uses a dependency fingerprint to look up an existing version or record an immutable image reference. Review the resulting pipeline change before using it. The local publisher resolves mutable image refs via Docker pull/inspect; this is not a dependency-image build service. Do not assume a socketless control plane can resolve mutable refs or expose the host socket to make this work.

A step that **produces** a container image via `image_build` is different from the image that **runs** a step. Kubernetes image production requires a configured external build controller, not just an ordinary Kubernetes Job. See [Kubernetes execution](../../backend/docs/kubernetes-execution.md) and [workspace helper capabilities](../workspace-helper-capabilities.md) before moving a Docker pipeline to Kubernetes.

# Generic application releases

`pipeline.release` is opt-in coordination for immutable application outputs. It
is separate from artifact-local version channels and Coyote product releases.

This artifact-only example runs in a saved job with artifact collection enabled.
Use inline YAML or the default `.coyote/pipeline.yml` so the step starts at the
workspace root. On Kubernetes, enable the artifact helper. This example does not
require an external image builder.

```yaml coyote-example=application-release-guide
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
  - name: write version
    run: mkdir -p dist && printf '%s\n' "$COYOTE_APPLICATION_VERSION" > dist/api-version.txt
    artifacts:
      - name: api-version
        path: dist/api-version.txt
```

Release artifact entries reference named, exact-path artifact declarations.
Declare the file at the top level for the release and on its producing step for
collection. Image entries reference `image_build` step names and require a
configured [external image builder](kubernetes-execution.md). The expected output set is
snapshotted after the Build application version resolves and before execution.

A release is `pending`, `complete`, or `failed`. The control plane marks it
complete only when every expected artifact/version or image digest is durable.
If configured, `latest` moves in that same database transaction and receives a
channel-history event. `stable` is never automatic; operators promote a
complete release through `POST /api/application-releases/{releaseID}/channels/stable`
or `coyote release promote <releaseID> --channel stable`.

Successful immutable artifacts and image digests remain available if another
output fails. Server-side recovery continuously reconciles pending releases
from the V2A artifact and V2B image publication records.

Jobless Builds may create coordinated releases without channels. Generic
`latest` and `stable` require a job-backed application stream: jobless Builds
must not configure `auto_channel`, and cannot be manually promoted.

## Coyote software distribution

Completing an application release does not publish Coyote itself or advance a product channel. The [Coyote software release guide](../../docs/releases.md) specifies the product manifest, its component images, and the separate publication and channel workflow.

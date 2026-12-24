# Coyote software releases

A Coyote application release has one immutable semantic version. Initially every
release builds all five images: `server`, `frontend`, `worker`, `mcp`, and
`migrate`. Each newly built component uses that application release version as
its component version. Images are recorded as immutable
`registry/repository@sha256:<digest>` references, not mutable tags.

The initial container platforms are `linux/amd64` and `linux/arm64`, configured
in the image-building system. Architectures do not require a separate release
assembly mechanism. Selective rebuilding and artifact reuse selection are
deferred to generic Coyote pipeline features, not a release-specific planner,
change classifier, predecessor resolver, assembly document, or `assemble` command.

`latest` and `stable` are mutable channel pointers; moving one never alters an
existing manifest. The pipeline and existing Go publisher now produce complete V3 releases.

To install a CLI from a published release without an existing binary, see
[Install and configure the Coyote CLI](guides/cli-installation.md).

## One Build, One Publication

### Build and Package

Run the repository pipeline from a pinned source commit with its Build-owned
`COYOTE_APPLICATION_VERSION`. It builds all five images for `linux/amd64` and
`linux/arm64` through Cloud Build's standard Docker Buildx path. No predecessor,
selective rebuild, reused image, or separate assembly workflow is involved.
GoReleaser runs from the repository root with its build directory set to the
`backend` module; no local `go.work` is required. It packages six CLI archives (Darwin, Linux, Windows; amd64 and arm64),
checksums and source/version metadata. Helm packages only the unified chart,
stamping both `version` and `appVersion` with the application version.

Go image builders run the compiler on Buildx's native `BUILDPLATFORM` and
cross-compile for `TARGETOS`/`TARGETARCH`. Frontend dependency installation and
static compilation also run on `BUILDPLATFORM`: Rolldown, Lightning CSS, and
TypeScript's native tooling are build-time dependencies, not runtime binaries.
Only `dist` is copied into target-platform Nginx; the frontend Docker context
excludes host dependencies and generated output.

Backend CA bundle generation runs in a native Debian stage. Only its generated,
architecture-independent certificate bundle crosses into the runtime. Git is
still required for source operations; Git and its libraries, MCP's curl, and
runtime account setup remain target-platform operations and may need emulation.
Cloud Build uses the unchanged pipeline step timeouts; measure an explicitly
approved cold build before changing deadlines or machine sizes. Local compilation
does not establish a Cloud Build time budget.

The CLI packaging step downloads GoReleaser v2.12.7's official Linux binary for
the execution host, verifies its checked-in SHA-256 before extraction, and removes
temporary tool files on exit. Updating that version requires updating both host
architecture checksums. This avoids compiling GoReleaser's own large dependency
graph inside the execution Pod. `--parallelism 1` bounds simultaneous cross-build
temporary files. Only this step disables shared cache restore/save; the Go cache
mounts remain available for reuse within the six-target run. Other pipeline cache
policies, output declarations, version stamping, and publication checks are unchanged.

No Kubernetes resource requests or limits are raised. The current pipeline schema
has no per-step resource override. A cold local packaging run with 2 CPUs and
4 GiB memory produced all six archives in 2m37s, with approximately 3.9 GiB of final
workspace/module/build-cache data. This is not a live Pod peak measurement: helper
volumes, temporary compilation files, and workspace publication overhead still
need headroom within the admitted Pod storage budget.

### Publish a Completed Build

Wait for the Build to have status `success` and its matching generic application
release to have status `complete`. Use the Build ID, not a manually chosen
version: the publisher derives the version and source commit from the Build.
From an authorized publication environment, run:

```sh
coyote --server "$COYOTE_API_URL" --output json release publish-coyote \
  --build "$BUILD_ID" \
  --release-source "$RELEASE_STORE" \
  --helm-repository "$HELM_REPOSITORY" \
  --immutable-chart-tags-confirmed \
  --public-cli-archives
```

Set `COYOTE_API_URL` to the producing instance's base URL (without `/api`),
`RELEASE_STORE` to `gs://BUCKET[/PREFIX]`, and `HELM_REPOSITORY` to an OCI
repository ending in `/coyote-ci` (for example, `oci://REGISTRY/charts/coyote-ci`).
See [Publication Prerequisites](#publication-prerequisites) for credentials and
registry policy. The command needs no Kubernetes access, site values, or
deployment tooling. Record the returned `release` and `manifest_digest`.

No channel moves by default. `--channel latest` advances the pointer only if the
release is newer; `--channel stable` explicitly selects this release. Both run
only after the manifest succeeds. To promote an already published version
separately, use `coyote release promote-channel --release "$VERSION" --release-source "$RELEASE_STORE" --channel stable`
(or explicitly select `latest` with that command). Promotion does not deploy.

`--public-cli-archives` requires a release store that supports immutable public
archive publication. GCS is currently the only such backend; use
it with this flag for a distribution that must be consumable without the
producing instance or Coyote API credentials. Without the flag, CLI URLs still
point to that instance's authenticated artifact API, even when the manifest is
stored in GCS. Public consumption also requires read access to the manifest,
chart, and images at their recorded locations.

Public mode verifies all six staged platform archives before the first upload.
Only those six files are copied to `releases/<version>/cli/<filename>` within
the configured store. Treat each object as public as soon as it is created:
the bucket/prefix must already have the intended read policy. The publisher
changes no IAM policy and grants no access to the build API or other artifacts.
GCS creates use `ifGenerationMatch=0`; stored bytes are streamed back and
checked against the build's size and SHA-256, including on an uncertain write
or an identical retry. A failure can leave public archives without a manifest.
Retry the same verified build; conflicting bytes stop publication and are never
overwritten or deleted. The manifest follows all six verifications, then any
explicitly requested channel promotion.

Publication guarantees:

- Versioned image submission requires verified Artifact Registry immutable-tag
  enforcement. Successful multi-platform builds are resolved from the registry
  tag, checked for OCI-index/manifest-list media type and both architecture
  children, and persisted with the index digest, not a child image digest.
- The publisher requires a successful Build, matching completed generic release,
  all five published image outputs, and all eleven declared package outputs.
  Archive bytes must match the artifact API size/SHA-256 and GoReleaser checksums;
  CLI metadata must match the Build's version and source commit.
- All five component versions equal the application version. Assembly, component
  and CLI provenance identify that actual Coyote Build and its pinned source.
  External Cloud Build execution IDs remain in the image-build records.
- The build records the canonical Goose target in `schema-target.txt`. It must
  match `target` run against both
  platforms of the exact digest-pinned migration image. These checks use no
  database credentials, no container network, and a read-only root filesystem.
- Chart name/version/appVersion are verified before publication. Helm pulls the
  published chart and compares its bytes with the build artifact. Docker Buildx
  resolves its OCI descriptor as JSON; Helm then pulls by that digest and the
  bytes are verified again before the digest is recorded. No Helm log parsing is
  required. An identical existing chart is retryable; different bytes conflict.
  Only `manifest unknown` or Helm 4's exact `<reference>: not found` response
  permits a push; authentication and ambiguous errors fail.
- The release manifest is written only after these checks. Existing conditional
  immutable-store writes, identical retry behavior, and conflicting-byte rejection
  remain intact. Channels are written only after the manifest succeeds. A failed
  channel write can be retried without rebuilding or replacing the manifest.

Image/chart uploads are not a cross-registry transaction: a failed publication
can leave verified images or a chart without a product manifest. It cannot create
a partial product manifest or advance a product channel before that manifest.
Retry the same completed Build, not a different Build with the same immutable tag.

### Publication Prerequisites

The running control plane must include this platform-aware image adapter and
pipeline contract. Cloud Build needs Docker daemon access, Buildx, privileged
binfmt registration for both architectures, shared Docker authentication, source
archive access and Artifact Registry writer/reader IAM. These assumptions require
an approved real-registry end-to-end run; local tests use fake cloud responses.

The publisher needs a Coyote API token with project viewer access and both
`build:read` and `artifact:read`. GCS publication uses Application Default
Credentials or workload identity with `storage.objects.create` and
`storage.objects.get` on the release prefix; replacing a channel pointer also
requires `storage.objects.delete`. Configure the intended public read policy
before publishing. The publisher does not grant access.

Helm needs push and pull access to the chart repository. Docker with Buildx
needs chart descriptor access and pull access to the migration image, and its
host must be able to run both `linux/amd64` and `linux/arm64` containers. Helm-only
login is insufficient. Verify the registry enforces immutable chart version tags
before supplying `--immutable-chart-tags-confirmed`: the flag acknowledges that
policy but does not check or configure it. Retain the manifest, chart, images,
and the archives at their recorded URLs for the release lifetime.

The build derives the target from Goose; adding a migration requires no separate
release declaration. A verified target does not certify online-safe DDL or
authorize deployment.

For the first build using this artifact contract, verify the completed Build's
source commit is the approved revision. From a clean checkout at that exact
commit, run `make cli-build` and use the resulting CLI for the normal publication
command with that Build ID. For the first-party wrapper, prepend the absolute
path of the built CLI's directory to `PATH` for that invocation. Complete the public Compose installer
update before publishing a manifest without `maintenance`, and use an updated
resolver for deployment. No additional publication or deployment arguments are
required.

Recovery of a pending [generic application release](../backend/docs/application-releases.md) can reconcile immutable output versions. It does not replay artifact channel movements, publish Coyote, promote a product channel or deploy a release.

### Verify and Consume a Published Release

Retrieve `releases/<version>.json` for the exact published version and compare
its SHA-256 with the digest reported by the publisher. Use the manifest's
digest-pinned component images and OCI chart. For the selected CLI platform,
download `cli_artifacts[platform].url` and verify the recorded byte count and
SHA-256 before extraction. For a public distribution, verify retrieval without
Coyote credentials or a product checkout. See the [CLI installation guide](guides/cli-installation.md)
and the [published Helm release walkthrough](../deploy/helm/README.md#install-a-published-release).

**0.0.34 is the exception:** its original manifest retains private URLs; the six verified
archives were mirrored without rebuilding or rewriting that manifest. Use the
recorded filename under `https://storage.googleapis.com/bryanchoate-coyote-ci-releases/releases/0.0.34/cli/` only for that version. Verify the original manifest SHA-256 (`7eec7bb245e817ad565cee910c6bc5c4b6f8cfec2908735df37b67d888a3c8c1`), then its platform-specific archive size and hash before extraction. Never apply this fallback to another release.

### Deploy a Selected Published Release

Deployment is a separate operation. Follow [Select a release](deployment.md#select-a-release)
for the exact version, manifest compatibility target, and topology-specific
acceptance. Review the [migration policy](../deploy/docs/database-migrations.md#automatic-helm-lifecycle)
for supported upgrades and the [native command contract](../deploy/docs/native-authentication.md#run-the-operator-commands)
for recovery initialization.

Use the standalone publisher above. The portable deployment wrapper accepts
an already-published version and an explicit site target; it does not publish releases.

After the published release passes a clean quickstart installation, update the [README quickstart](../README.md#try-coyote-on-one-host) in one change: pin the release version, its public manifest link, and the installer commit recorded in that manifest. Until acceptance passes, keep the previous pins.

## V3 application release manifest

Schema version 3 is an immutable application-release contract. `release` is the
public application version and is the release-store identity; the manifest does
not add a second release identifier. `assembly` identifies the build that
assembled that application release and the source revision it used. It is
separate from each component's original `build` provenance, so independently
built or reused components retain their own immutable identity and source.
This provenance field is not a separate assembly document or workflow.
The contract does not require a predecessor manifest or Git ancestry between
assembly and component source revisions. Its ability to represent independently
built components does not change the initial all-component build policy.

Every V3 manifest contains exactly the `server`, `frontend`, `worker`, `mcp`,
and `migrate` components. Each supplies an exact component version, a
digest-pinned image reference, and its original build id and source metadata.
V3 also contains one `helm` package named `coyote-ci`; its OCI repository and
digest are immutable and its version must equal `release`.

`cli_artifacts` is keyed by `os-arch` (for example `linux-amd64`). Every entry
contains the absolute HTTP(S) download `url`, archive `filename`, positive byte
`size`, lowercase hexadecimal `sha256` checksum of the distributed archive
bytes, and `build_id`. The manifest's `compatibility.schema_target` is the
nonzero decimal Goose migration version included in the digest-pinned `migrate`
component image (for example `"57"` for migration file `00057_*`); it declares
the target only, while Goose remains responsible for tracking and applying
migrations. New releases omit `compatibility.upgrade_from`. The updated CLI
still validates a legacy range and passes it to older digest-pinned charts.
Older CLIs require the range; update the publisher and resolver before using
a release without it. Do not rewrite an existing manifest or replace its chart.
New manifests omit `maintenance`. Readers accept the historical values `active`,
`maintenance`, or `end-of-life`; none authorizes downtime.

V3 Helm image overlays carry `compatibility.schema_target`. The updated chart
accepts forward upgrades without a source-version range; downgrades remain
unsupported. This is not approval to apply pending migrations. The migration hook
checks the declared target against the bundled migration files before database
writes and checks Goose history under an advisory lock. Publishers must verify
the target against the exact image digest (`docker run --rm "$COYOTE_MIGRATE_IMAGE"
target`); runtime verification does not replace publication validation or SQL
immutability. A forward version number does not certify online-safe DDL.
Online and maintenance approvals, missing source history, timeout/retry behavior,
and the application-only rollback boundary are documented in the
[migration runbook](../deploy/docs/database-migrations.md).

```json
{
  "schema_version": 3,
  "release": "3.0.0",
  "assembly": {
    "build_id": "assembly-build-300",
    "source": {"commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "created_at": "2026-11-13T12:00:00Z"}
  },
  "components": {
    "server": {"version": "3.0.0", "image": "registry.example/coyote-server@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "build": {"id": "server-build-300", "source": {"commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "created_at": "2026-11-13T12:00:00Z"}}},
    "frontend": {"version": "3.0.0", "image": "registry.example/coyote-frontend@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "build": {"id": "frontend-build-300", "source": {"commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "created_at": "2026-11-13T12:00:00Z"}}},
    "worker": {"version": "3.0.0", "image": "registry.example/coyote-worker@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "build": {"id": "worker-build-300", "source": {"commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "created_at": "2026-11-13T12:00:00Z"}}},
    "mcp": {"version": "3.0.0", "image": "registry.example/coyote-mcp@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", "build": {"id": "mcp-build-300", "source": {"commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "created_at": "2026-11-13T12:00:00Z"}}},
    "migrate": {"version": "3.0.0", "image": "registry.example/coyote-migrate@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "build": {"id": "migrate-build-300", "source": {"commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "created_at": "2026-11-13T12:00:00Z"}}}
  },
  "helm": {"name": "coyote-ci", "repository": "oci://registry.example/charts", "version": "3.0.0", "digest": "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"},
  "cli_artifacts": {"linux-amd64": {"url": "https://downloads.example/coyote_3.0.0_linux_amd64.tar.gz", "filename": "coyote_3.0.0_linux_amd64.tar.gz", "size": 12345, "sha256": "1111111111111111111111111111111111111111111111111111111111111111", "build_id": "cli-build-300"}},
  "compatibility": {"schema_target": "57", "maintenance": "active"}
}
```

## Legacy V1/V2 publication and recovery

The predecessor-based shell builder/planner and standalone Helm publisher have
been retired. New publications use one successful Build, not predecessor selection, a separate assembly plan or a worker-only chart. Historical releases remain readable; retirement does not change archive retention.

Use `coyote release promote-channel` with an explicit release, store and `latest` or `stable` channel. Repeating the same promotion is idempotent. Stores use filesystem locking or GCS generation preconditions. If an ambiguous GCS write can only be confirmed by reading back the requested target, the prior target and change flag are unknown. Promotion does not publish or deploy anything.

V1 and V2 manifests remain accepted as stored. Fetch and import preserve their
original bytes and digest; resolution does not synthesize V3 assembly,
component-build, Helm, CLI, or compatibility metadata. Channels remain in the
separate mutable `channels.json` index for all manifest versions.
Legacy readers continue to ignore V3-named extensions, including non-object
values and V2 component `build` fields; these extensions are not interpreted as
V3 metadata. V3 readers retain strict field validation.

The currently supported provider-neutral release source is a filesystem directory,
`file://` URL, or `gs://bucket[/prefix]` location. Each source stores
`releases/<version>.json` and `channels.json`; Google Cloud Storage uses
Application Default Credentials or workload identity. It does not require a
running Coyote server. OCI and mirrored HTTP sources can implement the same
release-source interface later.

GCS release publishers require `storage.objects.get`,
`storage.objects.create`, and `storage.objects.delete` on the release prefix.
Cloud Storage requires create and delete permission to replace the mutable
`channels.json` object, even when the replacement uses a generation-match
precondition. Immutable release manifests are still created only with a
does-not-exist precondition.

`coyote release fetch` exits with status `3` only when the requested manifest does
not exist. Status `1` covers storage, authentication, permission, and output
failures; status `2` indicates invalid command input. Fetch returns stored bytes
without parsing them, so commands that consume the manifest validate malformed
data. Release automation may treat status `3` as an absent target release, but
must treat every other nonzero status as a failure.

Resolve an overlay before Helm deployment:

```sh
coyote release resolve --release 2.5.1 --release-source ./release-store \
  --output resolved-release-values.yaml
```

Pass the generated file after the operator values file. Kubernetes then receives
only immutable image digest references.

## Local Release Checks

```sh
GOWORK=off COYOTE_APPLICATION_VERSION=0.0.41 make cli-snapshot cli-validate-release-matrix
make release-publish-test backend-architecture
make helm-package-validate
make pre-push-check
```

The Helm target runs the consolidated structural checks once and includes
package-integrity self-tests. It requires Helm and Ruby locally; Ruby is not
required by the Go release CLI or standard Helm deployment.
These checks do not publish to a registry or promote channels. Registry auth,
Cloud Build execution, index metadata visibility, immutable-tag conflicts and
Helm push/pull behavior still require an explicitly authorized integration run.

For a failed Build, check version reservations and existing immutable outputs
before starting a new Build from a commit containing the fixes. Editing the
repository does not update the pipeline captured by the failed Build. For a
failed publication of a completed Build, retry that same Build instead.

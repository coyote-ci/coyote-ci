# Coyote CI distributions

## Choose a topology

- [Docker Compose](https://coyote-ci.com/docs/install/docker-compose/) for a dedicated Docker host. Disabled-auth evaluation is loopback-only; for shared sites, use a supported authenticated mode and trusted ingress. The worker's access to the Docker socket is host-equivalent authority even when individual build steps do not mount it.
- [Kubernetes and Helm](https://github.com/coyote-ci/deployment-examples/tree/main/kubernetes) for an existing cluster. The [generic chart](../deploy/helm/README.md#portable-configuration-reference) does not provision the database, ingress, or provider infrastructure.
- [Contributor development](contributing/local-development.md) for development from source, not a production distribution.

## Select a release

Select an exact published version and use its [immutable V3 manifest](releases.md#v3-application-release-manifest). Keep the component image index digests, chart digest, CLI checksums, and migration schema target together; they identify different assets. A Git tag or branch is not proof of publication.

The manifest's `.assembly.source.commit` identifies the product distribution assets. For current Compose instructions and tooling, use a separate immutable examples revision from the [installation entry point](https://coyote-ci.com/docs/install/docker-compose/). Historical installer paths remain available at the product commits that shipped them. For Helm, `coyote release resolve` produces the release overlay; see the [release reference](releases.md) and [CLI compatibility guidance](guides/cli-installation.md#check-cli-and-server-compatibility).

## Installation acceptance

Use the acceptance procedure for the selected [public deployment example](https://github.com/coyote-ci/deployment-examples). Static configuration checks validate distributions, not a running site's database, storage, ingress, execution, or recovery. A process health response is not a saved-build or persistence proof.

### Authenticated checks

The current parser falls back to disabled auth for unrecognized modes. A shared site requires exactly `oidc` or `header`, a protected backend, and denial for anonymous access to `/api/me` through the intended ingress. Public `/api/readyz` is not an authentication check. See the [product authentication contract](guides/authentication.md) and [deployment examples](https://github.com/coyote-ci/deployment-examples) for topology-specific verification.

## What has been verified

[Historical 0.0.35 runtime evidence](https://github.com/coyote-ci/coyote-ci/pull/563) covers the specific ARM64 Compose and Helm cases recorded there, not later releases, AMD64 runtime, or native recovery. Public release 0.0.91 was checked offline against the successor installer; that does not establish live acceptance.
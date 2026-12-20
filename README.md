<img src="frontend/public/coyote-monogram.svg" alt="" width="64">

# Coyote CI

**Resilient CI. Agent-native workflows. First-class artifacts.**

[![CI](https://github.com/coyote-ci/coyote-ci/actions/workflows/ci.yml/badge.svg)](https://github.com/coyote-ci/coyote-ci/actions/workflows/ci.yml) [![License: Apache 2.0](https://img.shields.io/badge/license-Apache_2.0-blue.svg)](LICENSE)

Coyote CI is an open-source, self-hosted continuous integration server and artifact repository for engineering teams and autonomous coding agents. Run a saved job from the web or CLI, inspect the steps and logs, and trace a published artifact back to the build and source revision that produced it.

### Built to scale. Designed to recover.

Add workers when you need more execution capacity. PostgreSQL keeps build state independently of the workers running your steps. Leases let workers reclaim abandoned work and reject stale results. Use Docker on a dedicated host or run jobs on Kubernetes. These are [foundations for recovery](backend/docs/state-machine.md), not a promise that a single-host installation is highly available.

### Agent-native from the ground up.

A person and a coding agent can run the same saved job and inspect the same evidence. The native CLI and REST API offer scoped access to builds, logs and artifacts; read-only MCP tools let an agent investigate a failure or trace an output. No particular model or agent is required.

**Planned: validate before committing.** Submit uncommitted workspace changes, run the full CI cycle remotely, inspect failures, fix and retry before committing to Git. Today Coyote runs jobs against Git refs; it does not accept an agent's uncommitted working tree.

### Artifacts are first-class citizens.

Download the exact file a build produced. Give it an immutable package version, move a package channel to a tested result, or trigger a downstream job when a matching output is published. Coordinate several outputs in an [application release](backend/docs/application-releases.md). Jobs can also use [managed execution images](docs/guides/jobs-and-pipelines.md) to pin the environment that produced them.

![Demo project with saved jobs and recent builds](docs/images/project-activity.png)

![Successful Proof build showing the verify step and its recorded output](docs/images/build-proof.png)

## Deployment options

Start with [choosing and verifying a deployment](docs/deployment.md). Use packaged Docker Compose to evaluate Coyote locally or run an authenticated installation on a dedicated host. Choose Helm if you operate Kubernetes and want independently scalable execution. Neither topology is automatically highly available, and Kubernetes is not required.

For a Helm upgrade that requires downtime and stopped database consumers, follow the [coordinated maintenance runbook](deploy/docs/coordinated-maintenance.md).

<a id="try-coyote-on-one-host"></a>

## Quickstart: Docker Compose on one host

Follow the [packaged Compose evaluation](deploy/docs/single-host-compose.md#first-installation) to install the pinned **0.0.35** release without a checkout, prove a saved build and check persistence. This evaluation has bundled PostgreSQL and disabled authentication on loopback. Do not share, proxy or tunnel its port. Use the [authenticated Compose instructions](deploy/docs/single-host-compose.md#authenticated-deployment) for a shared site.

## Run your first pipeline

Follow [Your first Coyote build](docs/getting-started.md) to create the `Demo` project and `Proof` job, inspect its step log and download the exact bytes it produced.

## Run it from an agent

An agent can run that same check at an exact commit and use the build ID to follow it without scraping the UI. From a checkout of the job's source repository at an already-pushed `HEAD`, with the [CLI installed and configured](docs/guides/cli-installation.md) and jq installed:

```sh
sha=$(git rev-parse --verify 'HEAD^{commit}') || exit 1
run=$(coyote job run Proof --project demo --ref "$sha" --yes --json) || exit 1
build=$(printf '%s\n' "$run" | jq -er '.run.build_id') || exit 1
printf 'Build ID: %s\n' "$build"
status=$(coyote build status "$build" --json) || exit 1
printf '%s\n' "$status" | jq -e --arg sha "$sha" '.build.sha == $sha'
```

The [agent workflow guide](docs/guides/agent-workflows.md) covers SHA verification, bounded watch, failure logs, and artifact downloads. See the [CLI reference](docs/reference/cli.md) for commands and permissions.

## Where next?

<a id="identity-sessions-and-rbac-v1"></a>

For identity, sessions and role-based access, see [the backend identity guide](backend/README.md#identity-sessions-and-access).

- [Getting started](docs/getting-started.md) and [user guides](docs/README.md)
- [Deployment chooser and installation acceptance](docs/deployment.md)
- [Contributing](CONTRIBUTING.md) and [local development](docs/contributing/local-development.md)

Coyote CI is licensed under the [Apache License 2.0](LICENSE).

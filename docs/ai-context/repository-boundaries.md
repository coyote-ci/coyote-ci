# Repository Boundaries and Cloud Portability

## Architectural Principle

Coyote CI is a cloud-independent, self-hostable product that supports cloud-native integrations.

Cloud support belongs in the product. Cloud deployment belongs outside it.

Our first-party hosted environments are consumers of Coyote CI, not extensions of the product architecture. They must not receive privileged treatment or require product code changes to accommodate their infrastructure.

## Repository Responsibilities

### `coyote-ci/coyote-ci` — Product

Owns:

- Application source, CLI, MCP, and database migrations.
- Native storage, execution, authentication, and cloud integrations.
- Container image builds and packaging.
- Generic Helm charts and Docker Compose distributions.
- Release packaging, verification, and publishing capabilities.
- Unit, component, and self-contained product integration tests.
- Static configuration and distribution validation.
- Product architecture, configuration reference, API, and developer documentation.

Does not own:

- Deployment orchestration.
- Environment-specific infrastructure configuration.
- Cloud resource provisioning.
- Operational lifecycle scripts.
- Live deployment and acceptance tests.
- Platform-specific deployment examples.
- First-party deployment runbooks.
- First-party build or publication environment configuration.

### `coyote-ci/infrastructure` — Private Infrastructure

Owns:

- First-party build and publication environment configuration.
- Production and demo infrastructure.
- Environment-specific deployment configuration.
- Cloud provisioning and resource ownership.
- Release selection, promotion, and deployment.
- Backup, recovery, upgrade, uninstall, and destructive reset procedures.
- Hosted environment acceptance and smoke tests.
- First-party operator documentation.

### `coyote-ci/deployment-examples` — Public Deployment References

Owns:

- Portable, platform-specific reference deployments.
- Kubernetes and Docker Compose installation procedures.
- GKE, EKS, AKS, RKE2, and other platform-specific examples.
- Live deployment, upgrade, and installation acceptance tests.
- Local deployment harnesses such as Kind.
- External operator procedures.

Examples consume published product releases and must not depend on private infrastructure.

## Cloud Independence

Native cloud integrations are legitimate product functionality.

For example:

- GCS and S3 storage implementations belong in the product.
- Cloud Build integration belongs in the product.
- Kubernetes execution support belongs in the product.
- Cloud-specific configuration contracts and their regression tests belong in the product.

However:

- Provisioning buckets, IAM policies, databases, networks, and Kubernetes clusters belongs outside the product.
- First-party resource identifiers and environment-specific defaults must not be embedded in generic product code.
- No particular cloud provider should be mandatory for building, releasing, installing, or operating Coyote CI.
- Cloud integrations should be selected through explicit configuration.

## Testing Boundaries

Classify tests by responsibility, not by the tools they use.

Product tests verify product behavior, contracts, packaging, and configuration. Self-contained integration tests may use containers, databases, emulators, or other disposable dependencies.

Deployment tests verify installation, orchestration, environment compatibility, upgrades, operational recovery, and live deployment behavior. These belong in deployment repositories.

Relocating deployment tests must not unnecessarily discard meaningful regression coverage.

## Dependency Direction

Deployment repositories consume published product distributions.

The product repository must never depend on the private infrastructure repository or public deployment examples to build, test, package, or publish the product.

Provisioning and recovery must remain possible without a functioning Coyote CI instance.

## Decision Checklist

Before introducing a script, workflow, configuration file, or document, determine:

1. Does it implement or validate product functionality?
2. Does it build, package, verify, or publish a product release?
3. Does it instead describe how or where a product release is deployed or operated?
4. Does it introduce an unnecessary dependency on a cloud provider or hosted environment?
5. Can an external operator consume the same published product distribution independently?

If its primary responsibility is deployment or operations, it does not belong in the product repository.

Portability alone is not sufficient justification for retaining deployment tooling in the product repository.

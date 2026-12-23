# Contributing to Coyote CI

## Documentation review checklist

- Start at the [documentation index](docs/README.md). Keep user tasks in guides, deployment and recovery steps in topology runbooks, contributor setup here, and semantics in the linked references. Link rather than maintaining a second interface catalog.
- Update the owner of the changed contract: [pipeline syntax](docs/reference/pipeline.md), [lifecycle and locking](backend/docs/state-machine.md), [user identity](backend/README.md#identity-sessions-and-access), [helper authorization](docs/workspace-helper-capabilities.md), [deployment procedures](deploy/docs/production-architecture.md), or [Coyote release publication](docs/releases.md).
- Check examples against the parser and implementation tests, CLI commands against that release's help, MCP capabilities against registered tools, and coordinates against the hashed published manifest.
- When changing REST routes, authorization, or response contracts, verify affected examples and permissions against registered routes, generated Swagger, and runtime policy/handler tests. Update the [REST API guide](docs/guides/rest-api.md), linked identity docs, and [Swagger audit](backend/docs/swagger-known-gaps.md) where applicable. Do not infer access from Swagger alone.
- Check local links and GitHub fragments, packaged guide links, Markdown tables, fences and images. Render changed diagrams in light and dark themes. Preserve stable anchors when extracting sections.
- Change an installation pin only with clean, checkout-free evidence **for that topology**. Record version, source, manifest and chart digests, platform, schema, readiness and a real build/log/artifact check. State what was not exercised; a render is not an install, and a controller replacement is not a disaster restore.

### Pipeline YAML examples

When changing the pipeline authoring contract, update the [canonical JSON
Schema](schemas/pipeline.schema.json), the [pipeline language
reference](docs/reference/pipeline.md), the relevant parser and schema parity
tests in [the pipeline package](backend/internal/pipeline/), and any affected
executable documentation examples in the same PR.

Use top-level `yaml` fences in `README.md`, `docs/`, `backend/docs/`, `deploy/docs/`, and `deploy/helm/`. Discovery includes newly added Markdown files in those locations, excluding smoke reports, internal designs, contributor notes, AI context, and generated website docs. Classify each YAML fence in its opening line with a stable, repository-wide ID; keep metadata out of the copyable YAML body. Example fence info strings:

- `yaml coyote-example=forward-reference` for a complete pipeline.
- `yaml coyote-example=resource-profile-step coyote-kind=fragment coyote-reason="Shows step settings without a pipeline version"` for a fragment.
- `yaml coyote-example=bad-version coyote-kind=invalid coyote-expect="unsupported version"` for an intentionally invalid pipeline. Use a diagnostic substring, not the whole error.
- `yaml coyote-example=helm-values coyote-kind=non-pipeline` for YAML that is not a pipeline.

Run `make backend-docs-test`. It checks the schema against the offline [Draft-07 meta-schema](https://json-schema.org/draft-07/schema), runs the schema parity suite, and validates documentation examples with the real pipeline parser and resolver. It runs without PostgreSQL and does not execute example commands. For file-backed application versions, add a test-owned workspace fixture keyed by example ID. Command execution belongs in separately written regression tests with test-owned expected commands. Parsing and resolution are not evidence of live backend behavior, such as collecting an artifact, building an image, or publishing a release.

## Development workflow

Clone your fork or the upstream repository, then create a focused `feature/<topic>` branch. Start with the [local development guide](docs/contributing/local-development.md) to run the application, verify a build, or troubleshoot your environment. The [architecture guardrails](docs/architecture-guardrails.md) describe the package boundaries.

Run `make install-hooks` once per clone. Before requesting review, run the focused tests for your change and `make pre-push-check`. Cover at least 80% of new or materially changed executable application code (patch coverage, not whole-project coverage). Include the commands and results in the PR and identify anything not tested.

Use the [repository ownership policy](docs/ai-context/repository-boundaries.md) when adding validation. Run `make helm-package-validate` for static Helm schema and package checks and `bash scripts/test-prod-compose.sh` for static Compose distribution checks. Neither requires platform deployment examples or a running installation. Installer regression tests and live acceptance belong to [deployment-examples](https://github.com/coyote-ci/deployment-examples), not the product gates.

Update affected documentation and examples in the same PR when changing user-facing behavior, CLI commands, API contracts, configuration, or deployment workflows. For database changes add a new numbered migration; never rewrite applied migrations. See the [migration guide](deploy/docs/database-migrations.md).

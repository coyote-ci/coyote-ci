# Coyote CI Frontend Map

Use this file to locate the smallest frontend slice before opening many components.

Start with this file, `docs/ai-context/current-priorities.md`, `docs/ai-context/product-context.md`, and `.github/copilot-instructions.md`. Frontend code and tests remain authoritative.

## App shell and routing

- `frontend/src/App.tsx`: app bootstrap, readiness gate, auth provider, query client, and router mount.
- First-run installation uses `/api/setup/status` before mounting the ordinary app. The standalone `/setup` experience is owned by `frontend/src/pages/InstallationSetupPage.tsx`; its same-origin API calls are in `frontend/src/api/installationSetupClient.ts`. Storage remains deployment-configured, and provider callbacks remain backend-owned.
- `frontend/src/routes/router.tsx`: route-to-page map. Start here when a change is route-specific.
- `frontend/src/components/Layout.tsx`: owns auth-aware navigation. Overview uses `/dashboard`; Projects groups the project directory and All jobs; Activity groups Builds, Queue, and Workers; Artifacts keeps its existing browser; Settings opens Profile and filters its secondary links by identity. Anonymous navigation remains Projects only. Local recovery sessions see Session, Users, and Authentication Providers; the shell redirects denied routes before mounting them.
- `frontend/src/components/AppShell.tsx`: matches the current pathname to primary and secondary navigation without rewriting URLs. Changing the navigation hierarchy does not require moving the underlying routes.

## Pages and routes

- Job detail defaults to Activity: `frontend/src/pages/JobDetailPage.tsx` owns job-scoped execution history, successful outputs, and URL-backed Configuration (`?view=configuration`, also `#job-configuration`). `frontend/src/pages/JobDetailForm.tsx` retains a same-job draft and mounts credential-dependent inputs only in Configuration. `frontend/src/components/RunJobAction.tsx` runs the saved job from detail and All jobs.
- `frontend/src/pages`: page-level containers. Start here for user-visible behavior, data loading, and page-specific interactions.
- Authenticated build investigation: `frontend/src/pages/BuildDetailPage.tsx` resolves `?step=` or the default failed/running step. `BuildDetailPage.sections.tsx` owns the workspace layout and tabs, `frontend/src/components/StepList.tsx` renders execution groups and details, and `frontend/src/components/StepLogPanel.tsx` owns history and SSE for the selected build/step. The public detail page is separate.
- Artifact browser/release/lineage UI: `ArtifactsPage.tsx`, `ArtifactLogicalBrowserPage.tsx`, `ArtifactDetailPage.tsx`, plus `components/ArtifactBrowser.tsx` and `components/BuildArtifactsSection.tsx`.
- Queue operations UI: `QueuePage.tsx` and `WorkersPage.tsx`.
- Project/job/build navigation: `ProjectsListPage.tsx`, `ProjectDetailPage.tsx`, `JobsListPage.tsx`, `JobDetailPage.tsx`, `JobCreatePage.tsx`, `BuildsListPage.tsx`. Detail routes remain `/projects/:id` and `/jobs/:id`, which is the route shape the CLI now uses when it derives web links for discovery output.
- Authenticated project detail defaults to Overview (queue, recent results, jobs and artifact links). `?view=jobs` and `?view=builds` mount the project-scoped lists in `frontend/src/components/ProjectOperationsSections.tsx`; `?view=settings` owns membership and deletion. Anonymous project links retain the public build-history view.
- Auth/token/credentials UI: `APITokensPage.tsx` for `/settings/my-api-tokens`, `CredentialsPage.tsx`, token API helpers in `api/personalTokenClient.ts`, and auth state in `auth.tsx` and `auth-context.ts`; the personal token page shows persisted scopes and creates least-privilege scoped tokens.
- Human administration: `frontend/src/pages/UsersPage.tsx` owns `/settings/users`, status filters, dirty-field edits and lifecycle confirmations. `frontend/src/pages/UsersPage.sections.tsx` links retained grants to project settings. Human API helpers live in `frontend/src/api/client.ts`. Self-disable clears private query and mutation state through `frontend/src/auth.tsx`. Project settings consume status from the member list independently of the active-only directory suggestions.
- Service-account administration: `frontend/src/pages/ServiceAccountsPage.tsx` owns `/settings/service-accounts` and `/settings/service-accounts/:id`. Its Settings link and direct-route guard share `canManageServiceAccounts` in `frontend/src/auth-context.ts`. `frontend/src/pages/ServiceAccountsPage.sections.tsx` lists credential metadata and keeps one-time issuance results out of React Query. The machine identity API client and types are `frontend/src/api/serviceAccountClient.ts` and `frontend/src/types/serviceAccount.ts`, separate from Users and My API Tokens.
- Directory group administration: `frontend/src/pages/DirectoryGroupsPage.tsx` owns `/settings/directory-groups`. Its Settings link and page share the active native OIDC administrator guard in `frontend/src/auth-context.ts`. `frontend/src/api/directoryClient.ts` and `frontend/src/types/directory.ts` cover cursor-paginated mappings, revision-checked writes, and single-principal freshness and grant provenance. The inspection APIs do not determine effective access or enumerate directory membership.
- Authentication provider administration: `frontend/src/pages/AuthProvidersPage.tsx` owns `/settings/authentication-providers` and its opaque OAuth return fragment, using the same capability as its navigation link. Native OIDC administrators manage application catalogs; local recovery administrators can replace the full catalog and verify the exact intended external administrator. `frontend/src/pages/AuthProvidersPage.sections.tsx` renders catalog and candidate forms. `frontend/src/api/authProviderClient.ts` and `frontend/src/types/authProvider.ts` mirror the provider admin contract; credential-bearing requests bypass query and mutation caches.
- Audit logs: `frontend/src/pages/SystemAuditLogPage.tsx` owns `/settings/audit-log`; `frontend/src/pages/ProjectDetailPage.tsx` owns `?view=audit`. Both use `frontend/src/components/AuditLog.tsx`, the existing auth-cache retirement mechanism, and separate server projections from `frontend/src/api/auditClient.ts`.
- Global-admin Source Control UI: `frontend/src/pages/SourceControlPage.tsx` owns `/settings/source-control/{integrations,connections,repositories}`. GitHub-specific forms live in `frontend/src/components/SourceControlGitHubForms.tsx`, and `frontend/src/api/scmClient.ts` calls the existing SCM admin APIs. Cross-view links and selections use Coyote resource IDs, not provider IDs.
- Notification target/subscription admin UI: `NotificationsPage.tsx` as the composition owner, plus `NotificationsPage.helpers.ts`, `NotificationsPage.sections.tsx`, `api/notificationClient.ts`, and `types/notification.ts`; this page handles both email and Slack webhook targets and keeps webhook secrets masked during edits.
- Personal notification self-service UI: `MyNotificationsPage.tsx` as the composition owner, plus `MyNotificationsPage.helpers.ts`, `MyNotificationsPage.sections.tsx`, `api/notificationClient.ts`, and `types/notification.ts` for personal email targets, per-event email/Slack commit-author preferences, and personal Slack identity linking.

## Shared components and state

- For visual changes, follow [the frontend design guide](../frontend-design.md). The shared theme and responsive shell rules live in `frontend/src/styles.css`; Overview is the reference for unboxed operational sections.

- `frontend/src/components`: reusable visual sections and widgets. Inspect only the components rendered by the page you are changing.
- `frontend/src/api/client.ts`: shared API client export surface and common helpers.
- `frontend/src/api/personalTokenClient.ts`: personal API-token list/create/revoke helpers used by the self-service settings page.
- `frontend/src/api/notificationClient.ts`: notification-specific API functions for targets, subscriptions, defaults, Slack workspace integration, and personal Slack identity flows.
- `frontend/src/api/buildClient.ts`: build-focused API helpers.
- `frontend/src/queries`: shared query helpers for reused data-fetching logic.
- `frontend/src/types`: frontend API/domain types grouped by area such as builds, artifacts, jobs, projects, workers, and identity.
- `frontend/src/types/artifact.ts`: artifact browse/detail/lineage contracts, including logical artifact versions and channel labels.
- `frontend/src/types/build.ts`: shared `VersionTag` compatibility type still used by build and artifact responses.
- For frontend work that needs backend API details, check the generated OpenAPI docs in `backend/docs/swagger.yaml` or `backend/docs/swagger.json` and the existing frontend API client/types before scanning backend HTTP handlers.

## Common change areas

- Page or route behavior: start in `frontend/src/routes/router.tsx`, then the target page.
- Shared UI polish: start in the page, then the smallest component under `frontend/src/components` that owns the rendered section.
- API contract updates: start in `frontend/src/api/client.ts` and the matching file in `frontend/src/types` before editing pages.
- Build detail changes: start in `BuildDetailPage.tsx`, then `BuildDetailPage.sections.tsx`, `BuildDetailPage.helpers.ts`, and nearby components like `StepList.tsx` or `BuildArtifactsSection.tsx`.
- Artifact/release/lineage changes: start in artifact pages, `ArtifactBrowser.tsx`, `BuildArtifactsSection.tsx`, `frontend/src/api/client.ts`, `frontend/src/types/artifact.ts`, and `frontend/src/types/build.ts`.
- Queue operations changes: start in `QueuePage.tsx`, `WorkersPage.tsx`, and worker/build/job types.
- Auth, tokens, membership, or role-based UI: start in `auth.tsx`, `auth-context.ts`, `types/identity.ts`, `api/personalTokenClient.ts`, then the relevant settings or project page.
- Notification settings/admin changes: start in `pages/NotificationsPage.tsx`, then `pages/NotificationsPage.sections.tsx`, `pages/NotificationsPage.helpers.ts`, `api/notificationClient.ts`, `types/notification.ts`, and the colocated page test.
- Personal Slack identity or personal-notification changes: start in `pages/MyNotificationsPage.tsx`, then `pages/MyNotificationsPage.sections.tsx`, `pages/MyNotificationsPage.helpers.ts`, `api/notificationClient.ts`, `types/notification.ts`, and `pages/MyNotificationsPage.test.tsx`. This page owns cross-section state and mutation coordination for personal Slack linking plus the four independent failure/success x email/Slack preference controls.

## Tests and patterns

- Most frontend tests are colocated as `*.test.tsx` or `*.test.ts` next to pages, components, API modules, and theme/auth helpers.
- `frontend/src/api/client.test.ts` remains the main contract-level test surface for API client behavior, including notification client re-exports.
- Personal API-token UI coverage lives primarily in `frontend/src/pages/APITokensPage.test.tsx`, including one-time-secret dismissal and revoke confirmation behavior.
- Personal Slack identity UI coverage lives primarily in `frontend/src/pages/MyNotificationsPage.test.tsx`; admin Slack workspace coverage lives in `frontend/src/pages/NotificationsPage.test.tsx`.
- Extracted notification page helper coverage lives in `frontend/src/pages/NotificationsPage.helpers.test.ts` and `frontend/src/pages/MyNotificationsPage.helpers.test.ts`.
- For artifact lineage or version/channel contract work, check `frontend/src/api/client.test.ts` and the nearest artifact page/component test before scanning broader UI code.
- For page changes, start with the matching page test before scanning unrelated components.
- For shared UI changes, start with the nearest component test and only widen if the page composes behavior that the component test does not cover.
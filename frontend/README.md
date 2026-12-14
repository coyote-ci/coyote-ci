# Coyote CI Frontend

React + TypeScript + Vite UI for listing builds, viewing build details, browsing artifacts, and queueing new builds with a template.

## Artifact Repository UI V1

- The top-level Artifacts page provides search, type filtering, expandable logical artifact items, version history, and in-place immutable version tagging.
- V1 is intentionally read-focused: it does not add mutable alias tags, package-manager-specific publish flows, or a dedicated artifact detail route.

## Local development

See the [local development guide](../docs/contributing/local-development.md) for prerequisites, startup, Vite hot reload, and frontend quality gates. No frontend environment template is required.

## API configuration

- Vite dev proxy target: `VITE_API_BASE` (used by `vite.config.ts`)
  - Default: `http://localhost:8080`
- Browser API base path: `VITE_API_BASE_PATH` (used by `src/api/client.ts`)
  - Default: `/api`

Recommended local setup keeps `VITE_API_BASE_PATH=/api` and uses the Vite proxy.

## Human user administration

In **Settings > Users** (`/settings/users`), global administrators can filter humans by status, provision users, and edit display names and global roles. Provisioning email is immutable. Save sends only changed fields; clearing a display name sends `null`.

OIDC and trusted-header human administrators can confirm disablement or reactivation and inspect retained project memberships. Disable preserves the identity, roles, project grants, history, and attribution, but revokes existing PATs, invalidates the browser session, and suppresses pending private delivery. Already-authorized sends can still complete; open streams close at their next failed reauthorization. Self-disable clears the current UI session and private cache. Reactivation allows fresh authentication and does not restore old credentials, sessions, or canceled deliveries. The server prevents disablement or demotion of the last active human global administrator. Authentication-disabled mode supports provisioning and edits without lifecycle or inspection controls. There is no human delete action.

In project settings, inactive members remain visible and removable, but their roles cannot be changed and they are not suggested for assignment. Authorized project owners without directory access can still enter a known user ID. If the server rejects an inactive target, the UI shows the conflict and refreshes the membership list and directory suggestions.

Personal tokens remain available under **Settings > My API Tokens** (`/settings/my-api-tokens`). The plaintext is shown once and is not placed in the query cache or browser storage. See the [scope and workflow matrix](../backend/docs/api-tokens.md#scope-grants). Machine identities remain under **Settings > Service Accounts**.

## Commands

```bash
npm run dev
npm test -- --run
npm run build
npm run lint
```

import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  AuthContext,
  retireAuthCacheSession,
  type AuthContextValue,
} from "../auth-context";
import { appRoutes } from "../routes/router";
import { ThemeProvider } from "../theme";
import type { ProjectAuditEvent, SystemAuditEvent } from "../types/audit";

const systemURL = "/settings/audit-log";
const projectURL = "/projects/alpha?view=audit";
const timestamp = "2026-12-14T12:00:00Z";
const systemEvent: SystemAuditEvent = {
  id: "system-event",
  occurred_at: timestamp,
  operation: "human_user.disable",
  target: { kind: "principal", id: "target-principal" },
  actor: { kind: "human", origin: "oidc", principal_id: "actor-principal" },
  request_id: "system-request",
  audience: "system",
  outcome: "denied",
  metadata: { reason: "last_active_admin" },
};
const projectEvent: ProjectAuditEvent = {
  id: "project-event",
  occurred_at: timestamp,
  operation: "project_membership.change_role",
  target: {
    kind: "project_membership",
    id: "alpha",
    principal_id: "member-id",
  },
  project_id: "alpha",
  actor_principal_id: "owner-id",
  membership: { before_role: "viewer", after_role: "owner" },
};

const admin: AuthContextValue = {
  currentUser: {
    id: "actor-principal",
    email: "admin@example.test",
    global_role: "admin",
    status: "active",
  },
  authMode: "oidc",
  authMethod: "oidc",
  authStatus: "authenticated",
  isGlobalAdmin: true,
  error: null,
  loginAvailable: false,
  login: vi.fn(),
  logout: vi.fn(),
  refreshCurrentUser: vi.fn(),
};
const owner: AuthContextValue = {
  ...admin,
  isGlobalAdmin: false,
  currentUser: {
    id: "owner-id",
    email: "owner@example.test",
    global_role: "user",
    status: "active",
  },
};

function response(data: unknown) {
  return Response.json({ data });
}

function auditResponse(events: unknown[] = [], next_cursor?: string) {
  return response({ events, next_cursor });
}

const fetch = vi.fn<(url: string, options: RequestInit) => Promise<Response>>();
let readAudit: (url: URL) => Response | Promise<Response>;
let projectRole: string;
let membershipStatus: number;

beforeEach(() => {
  vi.stubGlobal(
    "matchMedia",
    vi.fn(() => ({
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })),
  );
  vi.stubGlobal("fetch", fetch);
  readAudit = () => auditResponse();
  projectRole = "owner";
  membershipStatus = 200;
  fetch.mockReset().mockImplementation(async (input) => {
    const url = new URL(input, "https://coyote.test");
    if (url.pathname.endsWith("/audit-events")) return readAudit(url);
    if (url.pathname.endsWith("/members")) {
      return membershipStatus === 200
        ? response({ members: [{ user_id: "owner-id", role: projectRole }] })
        : new Response(null, { status: membershipStatus });
    }
    if (url.pathname === "/api/public/projects")
      return response({ projects: [] });
    const id = url.pathname.split("/").at(-1);
    return response({
      id,
      name: id,
      slug: id,
      created_at: timestamp,
      updated_at: timestamp,
    });
  });
});

afterEach(() => vi.unstubAllGlobals());

function open(path: string, auth = admin) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const router = createMemoryRouter(appRoutes, { initialEntries: [path] });
  const tree = (identity: AuthContextValue) => (
    <QueryClientProvider client={client}>
      <AuthContext.Provider value={identity}>
        <ThemeProvider>
          <RouterProvider router={router} />
        </ThemeProvider>
      </AuthContext.Provider>
    </QueryClientProvider>
  );
  const rendered = render(tree(auth));
  return {
    client,
    router,
    changeIdentity: (identity: AuthContextValue) =>
      rendered.rerender(tree(identity)),
  };
}

function auditCalls() {
  return fetch.mock.calls.filter(([url]) => url.includes("/audit-events"));
}

function deferredResponse() {
  let resolve!: (result: Response) => void;
  const promise = new Promise<Response>((complete) => {
    resolve = complete;
  });
  return { promise, resolve };
}

it("redirects anonymous Settings requests without reading the system ledger", async () => {
  const { router } = open(systemURL, {
    ...admin,
    authStatus: "unauthenticated",
    currentUser: null,
  });
  await waitFor(() => expect(router.state.location.pathname).toBe("/projects"));
  expect(
    screen.queryByRole("link", { name: "Audit Log" }),
  ).not.toBeInTheDocument();
  expect(auditCalls()).toHaveLength(0);
});

it.each([
  ["OIDC", admin],
  [
    "trusted header",
    { ...admin, authMode: "header", authMethod: "header" } as const,
  ],
])(
  "opens the Settings audit log for an active %s administrator",
  async (_method, identity) => {
    open(systemURL, identity);
    expect(await screen.findByText("No audit events found.")).toBeVisible();
    expect(screen.getByRole("link", { name: "Audit Log" })).toHaveAttribute(
      "aria-current",
      "page",
    );
    expect(auditCalls()[0][0]).toBe("/api/admin/audit-events");
  },
);

it.each([
  ["non-admin", owner],
  [
    "inactive",
    {
      ...admin,
      currentUser: { ...admin.currentUser!, status: "inactive" },
    } as const,
  ],
  ["PAT", { ...admin, authMethod: "api_token" } as const],
  [
    "machine or missing interactive method",
    { ...admin, authMethod: undefined },
  ],
  ["authentication disabled", { ...admin, authMode: "disabled" } as const],
])(
  "hides navigation and blocks the direct Settings route for %s",
  async (_kind, identity) => {
    open(systemURL, identity);
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Audit log access denied",
    );
    expect(
      screen.queryByRole("link", { name: "Audit Log" }),
    ).not.toBeInTheDocument();
    expect(auditCalls()).toHaveLength(0);
  },
);

it.each(["viewer", "maintainer"])(
  "blocks the direct project route for a project %s",
  async (role) => {
    projectRole = role;
    open(projectURL, owner);
    expect(await screen.findByText("Audit log access denied.")).toBeVisible();
    expect(
      screen.queryByRole("link", { name: "Audit Log" }),
    ).not.toBeInTheDocument();
    expect(auditCalls()).toHaveLength(0);
  },
);

it.each([
  [403, "Audit log access denied."],
  [503, "The audit log is temporarily unavailable."],
])(
  "fails closed when project membership returns HTTP %s",
  async (status, message) => {
    membershipStatus = status;
    open(projectURL, owner);
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    expect(
      screen.queryByRole("link", { name: "Audit Log" }),
    ).not.toBeInTheDocument();
    expect(auditCalls()).toHaveLength(0);
  },
);

it.each([
  { ...admin, authMethod: "api_token" } as const,
  { ...admin, authMode: "disabled" } as const,
  { ...admin, authStatus: "unauthenticated", currentUser: null } as const,
])(
  "does not check ownership or fetch a project trail for an ineligible identity",
  async (identity) => {
    open(projectURL, identity);
    expect(await screen.findByText("Audit log access denied.")).toBeVisible();
    expect(
      screen.queryByRole("link", { name: "Audit Log" }),
    ).not.toBeInTheDocument();
    expect(fetch.mock.calls.some(([url]) => url.endsWith("/members"))).toBe(
      false,
    );
    expect(auditCalls()).toHaveLength(0);
  },
);

it("shows only project-safe details to a project owner", async () => {
  readAudit = () =>
    auditResponse([
      {
        ...projectEvent,
        metadata: { secret: "extra-metadata" },
        outcome: "denied",
        request_id: "extra-request",
      },
      {
        ...projectEvent,
        id: "old-event",
        actor_principal_id: undefined,
        membership: undefined,
        operation: "project.update",
        project_update: { name_changed: true, visibility_changed: true },
      },
    ]);
  open(projectURL, owner);
  const table = await screen.findByRole("table", {
    name: "Audit events, newest first",
  });
  expect(screen.getByRole("link", { name: "Audit Log" })).toHaveAttribute(
    "href",
    projectURL,
  );
  const [, first, second] = within(table).getAllByRole("row");
  expect(first).toHaveTextContent("Principal");
  expect(first).toHaveTextContent("Not provided");
  fireEvent.click(within(first).getByText("Project membership: change role"));
  expect(within(first).getByText("Viewer")).toBeVisible();
  expect(within(first).getByText("Owner")).toBeVisible();
  expect(first).not.toHaveTextContent(/extra-request|extra-metadata|Denied/);
  expect(second).toHaveTextContent("Attribution unavailable");
  fireEvent.click(within(second).getByText("Project: update"));
  expect(within(second).getByText("Name, Visibility")).toBeVisible();
});

it("presents historical and future system events without inventing attribution", async () => {
  readAudit = () =>
    auditResponse([
      systemEvent,
      ...[
        "trusted_header",
        "human_pat",
        "machine_credential",
        "system",
        "bootstrap",
        "auth_disabled",
        "legacy",
        "future-origin",
      ].map((origin) => ({
        ...systemEvent,
        id: origin,
        operation: "future_kind.future_action",
        request_id: "",
        metadata: null,
        actor: {
          origin,
          credential_id:
            origin === "machine_credential" ? "calling-credential" : undefined,
        },
        outcome: "success",
      })),
      {
        ...systemEvent,
        id: "old",
        operation: "historical_action",
        actor: { origin: "other", kind: "service_account" },
      },
    ]);
  open(systemURL);
  const table = await screen.findByRole("table");
  const [, first] = within(table).getAllByRole("row");
  expect(first).toHaveTextContent("Human (OIDC)");
  expect(first.querySelector("time")).toHaveAttribute("datetime", timestamp);
  fireEvent.click(within(first).getByText("Human user: disable"));
  expect(within(first).getByText("system-request")).toBeVisible();
  expect(within(first).getByText(/last_active_admin/)).toBeVisible();
  for (const attribution of [
    "Human (trusted header)",
    "Human (personal access token)",
    "Machine (service account)",
    "System",
    "Bootstrap",
    "Authentication disabled",
    "Legacy attribution",
    "Unknown actor (future-origin)",
    "Service account (other)",
  ]) {
    expect(
      within(table)
        .getAllByText(attribution)
        .some((node) => node.closest("td")?.cellIndex === 1),
    ).toBe(true);
  }
  const machineRow = screen
    .getByText("Machine (service account)")
    .closest("tr")!;
  fireEvent.click(within(machineRow).getByText("Future kind: future action"));
  expect(within(machineRow).getByText("calling-credential")).toBeVisible();
  expect(screen.getByText("Historical action")).toBeVisible();
});

it("applies documented filters, follows opaque cursors, and resets to the first page", async () => {
  readAudit = (url) =>
    auditResponse([], url.searchParams.has("cursor") ? undefined : "opaque+/=");
  open(systemURL);
  await screen.findByText("No audit events found.");
  fireEvent.change(screen.getByLabelText("From (local time)"), {
    target: { value: "2026-12-01T09:00" },
  });
  fireEvent.change(screen.getByLabelText("Until (local time)"), {
    target: { value: "2026-12-10T17:00" },
  });
  fireEvent.change(screen.getByLabelText("Operation"), {
    target: { value: " project.update " },
  });
  fireEvent.change(screen.getByLabelText("Outcome"), {
    target: { value: "success" },
  });
  fireEvent.change(screen.getByLabelText("Actor ID"), {
    target: { value: "actor-id" },
  });
  fireEvent.change(screen.getByLabelText("Target ID"), {
    target: { value: "target-id" },
  });
  fireEvent.change(screen.getByLabelText("Page size"), {
    target: { value: "25" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Apply filters" }));
  fireEvent.click(await screen.findByRole("button", { name: "Next" }));
  const params = () =>
    Object.fromEntries(
      new URL(auditCalls().at(-1)![0], "https://coyote.test").searchParams,
    );
  expect(params()).toEqual({
    from: new Date("2026-12-01T09:00").toISOString(),
    until: new Date("2026-12-10T17:00").toISOString(),
    operation: "project.update",
    outcome: "success",
    actor_id: "actor-id",
    target_id: "target-id",
    limit: "25",
    cursor: "opaque+/=",
  });
  fireEvent.click(await screen.findByRole("button", { name: "Previous" }));
  expect(params()).not.toHaveProperty("cursor");
  fireEvent.click(await screen.findByRole("button", { name: "Next" }));
  await screen.findByRole("button", { name: "Previous" });
  fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
  await waitFor(() => expect(params()).toEqual({}));
});

it.each([
  [503, "The audit log is temporarily unavailable."],
  [500, "Unable to load the audit log."],
  [400, "The audit filters or page cursor are invalid."],
])("shows a retryable HTTP %s state and recovers", async (status, message) => {
  const pending = deferredResponse();
  readAudit = () => pending.promise;
  open(systemURL);
  expect(await screen.findByText("Loading audit events...")).toBeVisible();
  await act(async () => pending.resolve(new Response(null, { status })));
  expect(await screen.findByRole("alert")).toHaveTextContent(message);
  readAudit = () => auditResponse();
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(await screen.findByText("No audit events found.")).toBeVisible();
});

it("hides earlier rows and cursors when the server revokes access on the next page", async () => {
  readAudit = (url) =>
    url.searchParams.has("cursor")
      ? new Response(null, { status: 403 })
      : auditResponse([projectEvent], "next");
  open(projectURL, owner);
  expect(
    await screen.findByText("Project membership: change role"),
  ).toBeVisible();
  projectRole = "viewer";
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Audit log access denied",
  );
  expect(screen.queryByRole("table")).not.toBeInTheDocument();
  expect(
    screen.queryByRole("navigation", { name: "Audit log pages" }),
  ).not.toBeInTheDocument();
  await waitFor(() =>
    expect(
      screen.queryByRole("link", { name: "Audit Log" }),
    ).not.toBeInTheDocument(),
  );
});

it("can restart from the first page after the server rejects a cursor", async () => {
  readAudit = (url) =>
    url.searchParams.has("cursor")
      ? new Response(null, { status: 400 })
      : auditResponse([systemEvent], "next");
  open(systemURL);
  fireEvent.click(await screen.findByRole("button", { name: "Next" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "The audit filters or page cursor are invalid.",
  );
  fireEvent.click(screen.getByRole("button", { name: "First page" }));
  expect(await screen.findByText("Human user: disable")).toBeVisible();
  expect(auditCalls().at(-1)?.[0]).toBe("/api/admin/audit-events");
});

it("aborts late project responses and isolates caches across projects and identities", async () => {
  const pending = deferredResponse();
  readAudit = (url) =>
    url.pathname.includes("alpha")
      ? pending.promise
      : auditResponse([{ ...projectEvent, operation: "job.create" }]);
  const { client, router, changeIdentity } = open(projectURL);
  await screen.findByText("Loading audit events...");
  const signal = auditCalls()[0][1].signal;
  await act(async () => router.navigate("/projects/beta?view=audit"));
  expect(await screen.findByText("Job: create")).toBeVisible();
  expect(signal?.aborted).toBe(true);
  await act(async () => pending.resolve(auditResponse([projectEvent])));
  expect(
    screen.queryByText("Project membership: change role"),
  ).not.toBeInTheDocument();
  expect(
    client
      .getQueriesData({ queryKey: ["audit-events"] })
      .some(([, page]) => JSON.stringify(page)?.includes("change_role")),
  ).toBe(false);
  readAudit = () => auditResponse();
  changeIdentity({
    ...admin,
    currentUser: { ...admin.currentUser!, id: "another-admin" },
  });
  expect(screen.queryByText("Job: create")).not.toBeInTheDocument();
  expect(await screen.findByText("No audit events found.")).toBeVisible();
});

it("does not cache a delayed result from a retired auth session even if fetch resolves", async () => {
  const pending = deferredResponse();
  readAudit = () => pending.promise;
  const { client } = open(systemURL);
  await screen.findByText("Loading audit events...");
  retireAuthCacheSession(client);
  await act(async () => pending.resolve(auditResponse([systemEvent])));
  await waitFor(() =>
    expect(client.isFetching({ queryKey: ["audit-events"] })).toBe(0),
  );
  expect(
    client
      .getQueriesData({ queryKey: ["audit-events"] })
      .every(([, data]) => data === undefined),
  ).toBe(true);
  expect(screen.queryByText("Human user: disable")).not.toBeInTheDocument();
});

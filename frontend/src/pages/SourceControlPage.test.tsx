import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type {
  GitHubAppRegistration,
  RegisteredRepository,
  SCMConnection,
  SCMProjectConnectionGrant,
} from "../api";
import { AuthContext, type AuthContextValue } from "../auth-context";
import { appRoutes } from "../routes/router";

vi.mock("../theme-context", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../theme-context")>()),
  useTheme: () => ({ theme: "light", toggleTheme: vi.fn() }),
}));

const root = "/settings/source-control";
const api = "/api/settings/scm";
const cloudGrants = `${api}/connections/conn-cloud/project-grants`;
const privateGrants = `${api}/connections/conn-private/project-grants`;
const cloudPath = `${root}/connections?connection=conn-cloud`;
const privatePath = `${root}/connections?connection=conn-private`;
const platform = { id: "project-platform", name: "Platform", slug: "platform" };
const web = { id: "project-web", name: "Product", slug: "web" };
const mobile = { id: "project-mobile", name: "Product", slug: "mobile" };

function makeGrant(
  connectionID: string,
  projectID: string,
): SCMProjectConnectionGrant {
  return {
    connection_id: connectionID,
    project_id: projectID,
    created_at: "2026-01-01T00:00:00Z",
  };
}

function deferredResponse() {
  let resolve!: (value: Response) => void;
  const promise = new Promise<Response>((complete) => {
    resolve = complete;
  });
  return { promise, resolve };
}
const admin: AuthContextValue = {
  currentUser: {
    id: "admin",
    email: "admin@example.test",
    global_role: "admin",
  },
  authMode: "header",
  authStatus: "authenticated",
  isGlobalAdmin: true,
  loginAvailable: false,
  error: null,
  login: vi.fn(),
  logout: vi.fn(),
  refreshCurrentUser: vi.fn(),
};

const cloudApp: GitHubAppRegistration = {
  id: "app-cloud",
  app_id: "27",
  display_name: "Cloud App",
  api_base_url: "https://api.github.com",
  web_base_url: "https://github.com",
  webhook_configured: true,
};
const privateApp: GitHubAppRegistration = {
  id: "app-private",
  app_id: "27",
  display_name: "Private App",
  api_base_url: "https://git.example.test/api/v3",
  web_base_url: "https://git.example.test",
  webhook_configured: false,
};

function makeConnection(
  id: string,
  app: GitHubAppRegistration,
  enabled: boolean,
): SCMConnection {
  return {
    id,
    display_name:
      id === "conn-cloud" ? "Cloud connection" : "Private connection",
    provider: "github",
    web_base_url: app.web_base_url,
    enabled,
    health_status: enabled ? "unhealthy" : "healthy",
    github_app: app,
    github_installation: {
      app_registration_id: app.id,
      installation_id: "190",
    },
  };
}

function makeRepository(
  id: string,
  connectionID: string,
): RegisteredRepository {
  return {
    id,
    connection_id: connectionID,
    provider_repository_id: "118",
    full_name: "team/pipeline",
    archived: false,
    disabled: false,
    default_branch: "main",
  };
}

function response(data: unknown, status = 200) {
  return Response.json(status < 400 ? { data } : { error: { message: data } }, {
    status,
  });
}

function show(path = root, auth = admin) {
  const router = createMemoryRouter(appRoutes, { initialEntries: [path] });
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return {
    router,
    client,
    ...render(
      <AuthContext.Provider value={auth}>
        <QueryClientProvider client={client}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      </AuthContext.Provider>,
    ),
  };
}

function setField(name: string, value: string) {
  fireEvent.change(screen.getByLabelText(name), { target: { value } });
}

describe("Source Control administration", () => {
  let apps: GitHubAppRegistration[];
  let connections: SCMConnection[];
  let repositories: RegisteredRepository[];
  let projects: (typeof platform)[];
  let grants: SCMProjectConnectionGrant[];
  let requests: { path: string; method: string; body: unknown }[];
  let rejectOperation:
    | ((
        method: string,
        path: string,
      ) => Response | Promise<Response> | undefined)
    | undefined;

  beforeEach(() => {
    apps = [cloudApp, privateApp];
    connections = [
      makeConnection("conn-cloud", cloudApp, true),
      makeConnection("conn-private", privateApp, false),
    ];
    repositories = [
      makeRepository("repo-cloud", "conn-cloud"),
      makeRepository("repo-private", "conn-private"),
    ];
    projects = [platform, web, mobile];
    grants = [makeGrant("conn-cloud", platform.id)];
    requests = [];
    rejectOperation = undefined;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (path: string, init?: RequestInit) => {
        const method = init?.method ?? "GET";
        const body: unknown = init?.body
          ? JSON.parse(String(init.body))
          : undefined;
        requests.push({ path, method, body });
        const rejection = rejectOperation?.(method, path);
        if (rejection) return rejection;
        if (method === "GET" && path === `${api}/github-apps`)
          return response({ github_apps: apps });
        if (method === "GET" && path === `${api}/connections`)
          return response({ connections });
        if (method === "GET" && path === `${api}/repositories`)
          return response({ repositories });
        if (method === "GET" && path === "/api/projects")
          return response({ projects });
        const grantRoute = path.match(
          /\/connections\/([^/]+)\/project-grants(?:\/([^/]+))?$/,
        );
        if (grantRoute) {
          const connectionID = decodeURIComponent(grantRoute[1]);
          if (method === "GET")
            return response({
              grants: grants.filter(
                (grant) => grant.connection_id === connectionID,
              ),
            });
          const projectID = decodeURIComponent(grantRoute[2]);
          const existing = grants.find(
            (grant) =>
              grant.connection_id === connectionID &&
              grant.project_id === projectID,
          );
          if (method === "PUT") {
            if (existing) return response(existing, 200);
            const grant = makeGrant(connectionID, projectID);
            grants.push(grant);
            return response(grant, 201);
          }
          if (method === "DELETE") {
            grants = grants.filter((grant) => grant !== existing);
            return new Response(null, { status: 204 });
          }
        }
        if (
          method === "POST" &&
          path === `${api}/connections/github-app-installations` &&
          typeof (body as { enabled?: unknown } | null | undefined)?.enabled !==
            "boolean"
        )
          return response("enabled is required", 400);
        if (method === "PATCH") {
          const connection = connections.find((item) =>
            path.endsWith(`/${item.id}`),
          );
          if (connection)
            connection.enabled = (body as { enabled: boolean }).enabled;
        }
        return response({});
      }),
    );
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  function writes() {
    return requests.filter(({ method }) => method !== "GET");
  }

  function projectAccess() {
    return within(screen.getByRole("region", { name: "Project access" }));
  }

  async function pickProject(id: string) {
    const picker = await projectAccess().findByRole("combobox", {
      name: "Project",
    });
    await waitFor(() => expect(picker).toBeEnabled());
    fireEvent.change(picker, { target: { value: id } });
  }

  it("loads access only for the selected connection and uses project names and disambiguating slugs", async () => {
    show(`${root}/connections`);
    const links = await screen.findAllByRole("link", {
      name: "Manage project access",
    });
    expect(links).toHaveLength(2);
    expect(requests.map(({ path }) => path)).not.toContain("/api/projects");
    expect(requests.some(({ path }) => path.includes("project-grants"))).toBe(
      false,
    );
    fireEvent.click(links[0]);
    const panel = within(
      await screen.findByRole("region", { name: "Project access" }),
    );
    expect(await panel.findByText("Platform")).toBeVisible();
    expect(panel.getByRole("option", { name: "Product (web)" })).toBeVisible();
    expect(
      panel.getByRole("option", { name: "Product (mobile)" }),
    ).toBeVisible();
    expect(
      panel.queryByRole("option", { name: "Platform" }),
    ).not.toBeInTheDocument();
    expect(
      panel.getByText(/before this connection can be deleted/),
    ).toBeVisible();
    expect(
      panel.queryByRole("button", { name: /delete/i }),
    ).not.toBeInTheDocument();
    expect(
      panel.getByText(/do not grant personal GitHub access/),
    ).toBeVisible();
    expect(
      panel.queryByText(/grants are not enforced for jobs or builds yet/i),
    ).not.toBeInTheDocument();
    expect(
      requests.filter(({ path }) => path.includes("project-grants")),
    ).toEqual([{ path: cloudGrants, method: "GET", body: undefined }]);
  });

  it("blocks direct access to a selected connection before any requests for a non-admin", async () => {
    show(cloudPath, { ...admin, isGlobalAdmin: false });
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Global administrator access is required",
    );
    expect(requests).toEqual([]);
  });

  it.each([cloudGrants, "/api/projects"])(
    "shows loading, safe read failure and retry for %s",
    async (failedPath) => {
      const delayed = deferredResponse();
      rejectOperation = (method, path) =>
        method === "GET" && path === failedPath ? delayed.promise : undefined;
      show(cloudPath);
      await waitFor(() =>
        expect(projectAccess().getByRole("status")).toHaveTextContent(
          "Loading project access",
        ),
      );
      await act(async () =>
        delayed.resolve(response("private response detail", 403)),
      );
      const alert = await projectAccess().findByRole("alert");
      expect(alert).toHaveTextContent("Sign in with a global administrator");
      expect(alert).not.toHaveTextContent("private response detail");
      expect(
        projectAccess().queryByText("No projects have access."),
      ).not.toBeInTheDocument();
      rejectOperation = undefined;
      fireEvent.click(projectAccess().getByRole("button", { name: "Retry" }));
      expect(await projectAccess().findByText("Platform")).toBeVisible();
      expect(writes()).toEqual([]);
    },
  );

  it.each([201, 200])(
    "stages a disabled connection grant via bodyless PUT (%s)",
    async (status) => {
      projects = [platform];
      show(privatePath);
      expect(
        await within(
          await screen.findByRole("region", { name: "Project access" }),
        ).findByText("No projects have access."),
      ).toBeVisible();
      expect(
        projectAccess().getByText(/staged without enabling/),
      ).toBeVisible();
      await pickProject(platform.id);
      const delayed = deferredResponse();
      rejectOperation = (method) =>
        method === "PUT" ? delayed.promise : undefined;
      fireEvent.click(
        projectAccess().getByRole("button", { name: "Grant access" }),
      );
      expect(
        projectAccess().getByRole("button", { name: "Grant access" }),
      ).toBeDisabled();
      expect(projectAccess().getByRole("combobox")).toBeDisabled();
      expect(
        projectAccess().getByText("No projects have access."),
      ).toBeVisible();
      const grant = makeGrant("conn-private", platform.id);
      grants.push(grant);
      await act(async () => delayed.resolve(response(grant, status)));
      expect(
        await projectAccess().findByText("No more projects to grant."),
      ).toBeVisible();
      expect(projectAccess().getByRole("status")).toHaveTextContent(
        "Access granted to Platform",
      );
      expect(
        screen.getByRole("button", { name: "Enable connection" }),
      ).toBeVisible();
      expect(writes()).toEqual([
        {
          path: `${privateGrants}/${platform.id}`,
          method: "PUT",
          body: undefined,
        },
      ]);
    },
  );

  it.each([false, true])(
    "confirms revocation and accepts an already-absent grant: %s",
    async (alreadyAbsent) => {
      const confirm = vi
        .spyOn(window, "confirm")
        .mockReturnValueOnce(false)
        .mockReturnValueOnce(true);
      show(cloudPath);
      const revoke = await within(
        await screen.findByRole("region", { name: "Project access" }),
      ).findByRole("button", { name: "Revoke access for Platform" });
      fireEvent.click(revoke);
      expect(confirm).toHaveBeenLastCalledWith(
        "Revoke access for Platform to Cloud connection?",
      );
      expect(writes()).toEqual([]);
      if (alreadyAbsent) grants = [];
      fireEvent.click(revoke);
      expect(
        await projectAccess().findByText("No projects have access."),
      ).toBeVisible();
      expect(
        projectAccess().getByRole("option", { name: "Platform" }),
      ).toBeVisible();
      expect(
        projectAccess().queryByText(/before this connection can be deleted/),
      ).not.toBeInTheDocument();
      expect(projectAccess().getByRole("status")).toHaveTextContent(
        "Access revoked for Platform",
      );
      expect(writes()).toEqual([
        {
          path: `${cloudGrants}/${platform.id}`,
          method: "DELETE",
          body: undefined,
        },
      ]);
    },
  );

  it.each([401, 403, 500])(
    "shows safe write guidance on HTTP %s and reconciles the grant list",
    async (status) => {
      show(cloudPath);
      await screen.findByRole("region", { name: "Project access" });
      await pickProject(web.id);
      rejectOperation = (method) =>
        method === "PUT"
          ? response("private response detail", status)
          : undefined;
      fireEvent.click(
        projectAccess().getByRole("button", { name: "Grant access" }),
      );
      const error = await projectAccess().findByRole("alert");
      expect(error).toHaveTextContent(
        status === 500
          ? "Check the connection configuration"
          : "Sign in with a global administrator",
      );
      expect(error).not.toHaveTextContent("private response detail");
      await waitFor(() =>
        expect(
          projectAccess().getByRole("button", { name: "Grant access" }),
        ).toBeEnabled(),
      );
      expect(requests.filter(({ path }) => path === cloudGrants)).toHaveLength(
        2,
      );
    },
  );

  it("refreshes the grants and both parent resources when a selected project disappears", async () => {
    show(cloudPath);
    await screen.findByRole("region", { name: "Project access" });
    await pickProject(web.id);
    projects = [platform, mobile];
    rejectOperation = (method) =>
      method === "PUT" ? response("internal details", 404) : undefined;
    fireEvent.click(
      projectAccess().getByRole("button", { name: "Grant access" }),
    );
    expect(await projectAccess().findByRole("alert")).toHaveTextContent(
      "The connection or project no longer exists",
    );
    await waitFor(() =>
      expect(
        projectAccess().queryByRole("option", { name: "Product (web)" }),
      ).not.toBeInTheDocument(),
    );
    expect(projectAccess().getByRole("combobox")).toHaveValue("");
    expect(
      projectAccess().getByRole("button", { name: "Grant access" }),
    ).toBeDisabled();
    for (const resource of [
      cloudGrants,
      "/api/projects",
      `${api}/connections`,
    ]) {
      await waitFor(() =>
        expect(requests.filter(({ path }) => path === resource)).toHaveLength(
          2,
        ),
      );
    }
  });

  it("reconciles a selected connection removed before its grant read completes", async () => {
    const delayed = deferredResponse();
    rejectOperation = (method, path) =>
      method === "GET" && path === cloudGrants ? delayed.promise : undefined;
    show(cloudPath);
    await waitFor(() =>
      expect(requests.some(({ path }) => path === cloudGrants)).toBe(true),
    );
    connections = connections.filter(({ id }) => id !== "conn-cloud");
    await act(async () => delayed.resolve(response("missing connection", 404)));
    expect(
      await screen.findByText(
        "No installation connections for this selection.",
      ),
    ).toBeVisible();
    expect(
      screen.queryByRole("region", { name: "Project access" }),
    ).not.toBeInTheDocument();
  });

  it("ignores a grant read that completes after switching connections", async () => {
    const delayed = deferredResponse();
    rejectOperation = (method, path) =>
      method === "GET" && path === cloudGrants ? delayed.promise : undefined;
    const { router } = show(cloudPath);
    await waitFor(() =>
      expect(requests.some(({ path }) => path === cloudGrants)).toBe(true),
    );
    await act(async () => router.navigate(privatePath));
    await pickProject(platform.id);
    await act(async () => delayed.resolve(response({ grants })));
    expect(projectAccess().getByText("No projects have access.")).toBeVisible();
    expect(projectAccess().getByRole("combobox")).toHaveValue(platform.id);
    expect(projectAccess().queryByRole("alert")).not.toBeInTheDocument();
  });

  it.each([201, 404])(
    "isolates pending writes and stale HTTP %s results after switching connections",
    async (status) => {
      const delayed = deferredResponse();
      rejectOperation = (method, path) =>
        method === "PUT" && path.startsWith(cloudGrants)
          ? delayed.promise
          : undefined;
      const { router, client } = show(cloudPath);
      await screen.findByRole("region", { name: "Project access" });
      await pickProject(web.id);
      fireEvent.click(
        projectAccess().getByRole("button", { name: "Grant access" }),
      );
      await act(async () => router.navigate(privatePath));
      await pickProject(mobile.id);
      const grant = makeGrant("conn-cloud", web.id);
      if (status === 201) grants.push(grant);
      await act(async () =>
        delayed.resolve(
          response(status === 201 ? grant : "stale parent", status),
        ),
      );
      await waitFor(() =>
        expect(
          client.getQueryState([
            "source-control",
            "connections",
            "conn-cloud",
            "project-grants",
          ])?.isInvalidated,
        ).toBe(true),
      );
      expect(
        projectAccess().getByText("No projects have access."),
      ).toBeVisible();
      expect(projectAccess().getByRole("combobox")).toHaveValue(mobile.id);
      expect(
        projectAccess().getByRole("button", { name: "Grant access" }),
      ).toBeEnabled();
      expect(projectAccess().queryByRole("alert")).not.toBeInTheDocument();
      expect(projectAccess().queryByRole("status")).not.toBeInTheDocument();
      expect(
        requests.filter(({ path }) => path === privateGrants),
      ).toHaveLength(1);
      expect(
        requests.filter(({ path }) => path === `${api}/connections`),
      ).toHaveLength(1);
    },
  );

  it.each(["integrations", "connections", "repositories"])(
    "blocks non-admin access to %s before making any requests",
    async (view) => {
      show(`${root}/${view}`, { ...admin, isGlobalAdmin: false });
      expect(await screen.findByRole("alert")).toHaveTextContent(
        "Global administrator access is required",
      );
      expect(
        screen.queryByRole("link", { name: "Source Control" }),
      ).not.toBeInTheDocument();
      expect(requests).toEqual([]);
    },
  );

  it("shows separate webhook URLs and flags a registration with no installations", async () => {
    connections = connections.slice(0, 1);
    const clipboard = { writeText: vi.fn().mockResolvedValue(undefined) };
    vi.stubGlobal(
      "navigator",
      Object.create(navigator, { clipboard: { value: clipboard } }),
    );
    show();
    expect(await screen.findByText("Private App")).toBeInTheDocument();
    expect(
      screen.getByRole("link", { name: "Source Control" }),
    ).toHaveAttribute("href", root);
    expect(
      screen.getAllByText("git.example.test", { selector: "dd" }),
    ).toHaveLength(2);
    expect(
      screen.getByText(
        `${window.location.origin}/api/webhooks/github/apps/app-cloud`,
      ),
    ).toBeInTheDocument();
    expect(
      screen.getByText(
        `${window.location.origin}/api/webhooks/github/apps/app-private`,
      ),
    ).toBeInTheDocument();
    fireEvent.click(
      screen.getAllByRole("button", { name: "Copy webhook endpoint" })[1],
    );
    expect(
      await screen.findByText("Webhook endpoint copied."),
    ).toBeInTheDocument();
    expect(clipboard.writeText).toHaveBeenCalledWith(
      `${window.location.origin}/api/webhooks/github/apps/app-private`,
    );
    clipboard.writeText.mockRejectedValueOnce(new Error());
    fireEvent.click(
      screen.getAllByRole("button", { name: "Copy webhook endpoint" })[0],
    );
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "copy the address manually",
    );
    const missing = screen.getByRole("link", {
      name: "No installation connections",
    });
    expect(missing).toHaveAttribute(
      "href",
      `${root}/connections?integration=app-private`,
    );
    fireEvent.click(missing);
    expect(
      await screen.findByText(
        "No installation connections for this integration.",
      ),
    ).toBeInTheDocument();
    expect(screen.getByLabelText("GitHub App registration")).toHaveValue(
      "app-private",
    );
    expect(writes()).toEqual([]);
  });

  it("creates GitHub App registrations and does not disclose secret references or raw errors", async () => {
    apps = [];
    show(`${root}/integrations`);
    expect(
      await screen.findByText("No GitHub App registrations yet."),
    ).toBeInTheDocument();
    setField("GitHub App ID", "97");
    setField("Display name", "Another integration");
    setField("Private key secret reference", "PRIVATE_KEY_REF");
    setField("Webhook secret reference", "WEBHOOK_REF");
    setField("Web base URL", "https://user:secret@git.example.test");
    fireEvent.click(
      screen.getByRole("button", { name: "Create GitHub App registration" }),
    );
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "without credentials",
    );
    expect(writes()).toEqual([]);
    setField("Web base URL", "https://git.example.test");
    setField("API base URL", "https://git.example.test/api/v3");
    rejectOperation = (method) =>
      method === "POST" ? response("PRIVATE_KEY_REF", 409) : undefined;
    fireEvent.click(
      screen.getByRole("button", { name: "Create GitHub App registration" }),
    );
    expect(
      await screen.findByText(/A matching record already exists/),
    ).toBeInTheDocument();
    expect(screen.getByLabelText("Private key secret reference")).toHaveValue(
      "",
    );
    expect(screen.getByLabelText("Webhook secret reference")).toHaveValue("");
    expect(document.body).not.toHaveTextContent(/PRIVATE_KEY_REF|WEBHOOK_REF/);
    expect(localStorage.getItem("PRIVATE_KEY_REF")).toBeNull();
    rejectOperation = undefined;
    setField("Private key secret reference", "PRIVATE_KEY_REF");
    setField("Webhook secret reference", "WEBHOOK_REF");
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Create GitHub App registration" }),
      ).toBeEnabled(),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Create GitHub App registration" }),
    );
    expect(
      await screen.findByText("GitHub App registration created."),
    ).toBeInTheDocument();
    expect(writes()).toHaveLength(2);
    expect(writes()[1]).toEqual({
      path: `${api}/github-apps`,
      method: "POST",
      body: {
        app_id: "97",
        display_name: "Another integration",
        api_base_url: "https://git.example.test/api/v3",
        web_base_url: "https://git.example.test",
        private_key_secret_ref: "PRIVATE_KEY_REF",
        webhook_secret_ref: "WEBHOOK_REF",
      },
    });
    expect(location.href).not.toMatch(/PRIVATE_KEY_REF|WEBHOOK_REF/);
  });

  it("creates a connection for the selected registration and explicitly tests and toggles by internal UUID", async () => {
    show(`${root}/connections`);
    const list = within(
      await screen.findByRole("region", { name: "Connections" }),
    );
    const [cloud, privateConnection] = list
      .getAllByRole("listitem")
      .map((item) => within(item));
    expect(cloud.getByText("unhealthy")).toBeInTheDocument();
    expect(privateConnection.getByText("Disabled")).toBeInTheDocument();
    expect(privateConnection.getByText("healthy")).toBeInTheDocument();
    expect(
      privateConnection.getByRole("button", { name: "Test connection" }),
    ).toBeDisabled();
    expect(
      privateConnection.getByRole("link", { name: "View repositories" }),
    ).toHaveAttribute("href", `${root}/repositories?connection=conn-private`);
    expect(writes()).toEqual([]);
    setField("GitHub App registration", "app-private");
    setField("Connection display name", "New installation");
    setField("Installation ID", "191");
    setField("Account login", "other-team");
    setField("Account type", "Organization");
    setField("Target account ID", "5");
    fireEvent.click(
      screen.getByRole("button", { name: "Create installation connection" }),
    );
    expect(
      await screen.findByText("Installation connection created."),
    ).toBeInTheDocument();
    await waitFor(() =>
      expect(
        privateConnection.getByRole("button", { name: "Enable connection" }),
      ).toBeEnabled(),
    );
    fireEvent.click(
      privateConnection.getByRole("button", { name: "Enable connection" }),
    );
    expect(await screen.findByText("Connection enabled.")).toBeInTheDocument();
    await waitFor(() =>
      expect(
        privateConnection.getByRole("button", { name: "Test connection" }),
      ).toBeEnabled(),
    );
    fireEvent.click(
      privateConnection.getByRole("button", { name: "Test connection" }),
    );
    expect(
      await screen.findByText("Connectivity test passed."),
    ).toBeInTheDocument();
    await waitFor(() =>
      expect(
        privateConnection.getByRole("button", { name: "Disable connection" }),
      ).toBeEnabled(),
    );
    fireEvent.click(
      privateConnection.getByRole("button", { name: "Disable connection" }),
    );
    expect(await screen.findByText("Connection disabled.")).toBeInTheDocument();
    await waitFor(() =>
      expect(
        privateConnection.getByRole("button", { name: "Test connection" }),
      ).toBeDisabled(),
    );
    expect(writes()).toEqual([
      {
        path: `${api}/connections/github-app-installations`,
        method: "POST",
        body: {
          app_registration_id: "app-private",
          display_name: "New installation",
          installation_id: "191",
          account_login: "other-team",
          account_type: "Organization",
          target_id: "5",
          enabled: true,
        },
      },
      {
        path: `${api}/connections/conn-private`,
        method: "PATCH",
        body: { enabled: true },
      },
      {
        path: `${api}/connections/conn-private/test`,
        method: "POST",
        body: undefined,
      },
      {
        path: `${api}/connections/conn-private`,
        method: "PATCH",
        body: { enabled: false },
      },
    ]);
  });

  it("disambiguates overlapping repository IDs and refreshes only the selected internal repository", async () => {
    repositories[0].archived = true;
    show(`${root}/repositories`);
    const list = within(
      await screen.findByRole("region", { name: "Repositories" }),
    );
    const [cloud, privateRepository] = list
      .getAllByRole("listitem")
      .map((item) => within(item));
    expect(cloud.getByText("118")).toBeInTheDocument();
    expect(privateRepository.getByText("118")).toBeInTheDocument();
    expect(privateRepository.getByText("git.example.test")).toBeInTheDocument();
    expect(
      privateRepository.getByText("Connection disabled"),
    ).toBeInTheDocument();
    expect(
      privateRepository.getByRole("button", { name: "Refresh metadata" }),
    ).toBeDisabled();
    expect(
      privateRepository.getByRole("link", { name: "View connection" }),
    ).toHaveAttribute("href", `${root}/connections?connection=conn-private`);
    expect(cloud.getByText("Archived at the provider.")).toBeInTheDocument();
    const link = cloud.getByRole("link", { name: "team/pipeline" });
    expect(link).toHaveAttribute(
      "href",
      `${root}/repositories?repository=repo-cloud`,
    );
    fireEvent.click(link);
    expect(list.getAllByRole("listitem")).toHaveLength(1);
    expect(writes()).toEqual([]);
    fireEvent.click(list.getByRole("button", { name: "Refresh metadata" }));
    expect(
      await screen.findByText("Repository metadata refreshed."),
    ).toBeInTheDocument();
    expect(writes()).toEqual([
      {
        path: `${api}/repositories/repo-cloud/refresh`,
        method: "POST",
        body: undefined,
      },
    ]);
  });

  it("registers repositories by external ID or owner/name under the explicitly selected connection", async () => {
    repositories = [];
    show(`${root}/repositories?connection=conn-cloud`);
    expect(
      await screen.findByText("No registered repositories for this selection."),
    ).toBeInTheDocument();
    expect(screen.getByLabelText("Connection")).toHaveValue("conn-cloud");
    setField("Identify repository by", "id");
    setField("External repository ID", "77");
    fireEvent.click(
      screen.getByRole("button", { name: "Register repository" }),
    );
    expect(
      await screen.findByText("Repository registered."),
    ).toBeInTheDocument();
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Register repository" }),
      ).toBeEnabled(),
    );
    setField("Identify repository by", "name");
    setField("Repository owner", "team");
    setField("Repository name", "another");
    fireEvent.click(
      screen.getByRole("button", { name: "Register repository" }),
    );
    await waitFor(() =>
      expect(writes()).toEqual([
        {
          path: `${api}/repositories`,
          method: "POST",
          body: { connection_id: "conn-cloud", provider_repository_id: "77" },
        },
        {
          path: `${api}/repositories`,
          method: "POST",
          body: { connection_id: "conn-cloud", owner: "team", name: "another" },
        },
      ]),
    );
  });

  it("shows loading and actionable read failure and retries without writes", async () => {
    rejectOperation = (method, path) =>
      method === "GET" && path.endsWith("/repositories")
        ? response("internal", 403)
        : undefined;
    show(`${root}/repositories`);
    expect(await screen.findByRole("status")).toHaveTextContent(
      "Loading source control",
    );
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Sign in with a global administrator",
    );
    rejectOperation = undefined;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(
      await screen.findByRole("region", { name: "Repositories" }),
    ).toBeInTheDocument();
    expect(writes()).toEqual([]);
  });
});

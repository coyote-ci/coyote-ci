import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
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
} from "../api";
import { AuthContext, type AuthContextValue } from "../auth-context";
import { appRoutes } from "../routes/router";

vi.mock("../theme-context", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../theme-context")>()),
  useTheme: () => ({ theme: "light", toggleTheme: vi.fn() }),
}));

const root = "/settings/source-control";
const api = "/api/settings/scm";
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
  return render(
    <AuthContext.Provider value={auth}>
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    </AuthContext.Provider>,
  );
}

function setField(name: string, value: string) {
  fireEvent.change(screen.getByLabelText(name), { target: { value } });
}

describe("Source Control administration", () => {
  let apps: GitHubAppRegistration[];
  let connections: SCMConnection[];
  let repositories: RegisteredRepository[];
  let requests: { path: string; method: string; body: unknown }[];
  let rejectOperation:
    ((method: string, path: string) => Response | undefined) | undefined;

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
    vi.unstubAllGlobals();
  });

  function writes() {
    return requests.filter(({ method }) => method !== "GET");
  }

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

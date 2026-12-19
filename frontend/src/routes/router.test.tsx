import { beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider, createMemoryRouter } from "react-router-dom";
import { ThemeProvider } from "../theme";
import { AuthProvider } from "../auth";
import { appRoutes } from "./router";
import {
  APIError,
  getAuthProviderCatalog,
  getAuthProviderHistory,
  getAuthProviderVerification,
  getCommitAuthorFailureNotificationPreference,
  getCommitAuthorSuccessNotificationPreference,
  getAuthConfig,
  getMe,
  getMyEmailNotificationTarget,
  getServiceAccount,
  listBuilds,
  listProjects,
  listPublicProjects,
  listQueue,
  listServiceAccountCredentials,
  listServiceAccounts,
  listWorkers,
} from "../api";
import { installMockLocalStorage } from "../test/browserMocks";
import { listDirectoryMappings } from "../api/directoryClient";

vi.mock("../api/directoryClient", () => ({ listDirectoryMappings: vi.fn() }));

vi.mock("../api", async () => {
  const actual = await vi.importActual<typeof import("../api")>("../api");
  return {
    ...actual,
    getAuthProviderCatalog: vi.fn(),
    getAuthProviderHistory: vi.fn(),
    getAuthProviderVerification: vi.fn(),
    getCommitAuthorFailureNotificationPreference: vi.fn(),
    getCommitAuthorSuccessNotificationPreference: vi.fn(),
    getAuthConfig: vi.fn(),
    getMe: vi.fn(),
    getMyEmailNotificationTarget: vi.fn(),
    getServiceAccount: vi.fn(),
    listProjects: vi.fn(),
    listPublicProjects: vi.fn(),
    listQueue: vi.fn(),
    listBuilds: vi.fn(),
    listServiceAccountCredentials: vi.fn(),
    listServiceAccounts: vi.fn(),
    listWorkers: vi.fn(),
  };
});

function installMatchMedia(initialMatches: boolean) {
  Object.defineProperty(window, "matchMedia", {
    configurable: true,
    writable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      matches: initialMatches,
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  });
}

function renderRouter(initialEntries: string[]) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  });
  const router = createMemoryRouter(appRoutes, {
    initialEntries,
  });

  render(
    <QueryClientProvider client={queryClient}>
      <ThemeProvider>
        <AuthProvider>
          <RouterProvider router={router} />
        </AuthProvider>
      </ThemeProvider>
    </QueryClientProvider>,
  );
  return router;
}

describe("router dashboard home", () => {
  const mockedGetAuthConfig = vi.mocked(getAuthConfig);
  const mockedGetCommitAuthorFailureNotificationPreference = vi.mocked(
    getCommitAuthorFailureNotificationPreference,
  );
  const mockedGetCommitAuthorSuccessNotificationPreference = vi.mocked(
    getCommitAuthorSuccessNotificationPreference,
  );
  const mockedGetMe = vi.mocked(getMe);
  const mockedGetMyEmailNotificationTarget = vi.mocked(
    getMyEmailNotificationTarget,
  );
  const mockedListProjects = vi.mocked(listProjects);
  const mockedListQueue = vi.mocked(listQueue);
  const mockedListBuilds = vi.mocked(listBuilds);

  beforeEach(() => {
    installMockLocalStorage();
    window.localStorage.clear();
    document.documentElement.removeAttribute("data-theme");
    document.documentElement.style.colorScheme = "";
    installMatchMedia(false);
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "disabled",
      login_url: null,
    });
    mockedGetMe.mockResolvedValue({
      auth_mode: "disabled",
      email_verified: null,
      user: {
        id: "disabled-mode-user",
        email: "dev@local.coyote-ci",
        global_role: "admin",
      },
    });
    mockedGetMyEmailNotificationTarget.mockResolvedValue(null);
    mockedGetCommitAuthorFailureNotificationPreference.mockResolvedValue({
      enabled: false,
      eligible: false,
      delivery_active: false,
      target: null,
      unavailable_reason: "personal_target_required",
    });
    mockedGetCommitAuthorSuccessNotificationPreference.mockResolvedValue({
      enabled: false,
      eligible: false,
      delivery_active: false,
      target: null,
      unavailable_reason: "personal_target_required",
    });
    mockedListProjects.mockResolvedValue([]);
    mockedListQueue.mockResolvedValue([]);
    mockedListBuilds.mockResolvedValue([]);
    vi.mocked(listWorkers).mockResolvedValue([]);
  });

  it("redirects the home route to the dashboard", async () => {
    renderRouter(["/"]);

    expect(
      await screen.findByRole("heading", { name: "Overview" }),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Overview" })).toHaveClass(
      "is-active",
    );
  });

  it("redirects anonymous Overview visits without requesting dashboard data", async () => {
    vi.clearAllMocks();
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
    });
    mockedGetMe.mockRejectedValue(new APIError(401, "unauthenticated"));
    const router = renderRouter(["/dashboard"]);
    await screen.findByRole("link", { name: "Projects" });
    expect(router.state.location.pathname).toBe("/projects");
    expect(mockedListQueue).not.toHaveBeenCalled();
    expect(mockedListBuilds).not.toHaveBeenCalled();
    expect(listWorkers).not.toHaveBeenCalled();
  });

  it("restores the filtered Activity view and fragment on Back", async () => {
    const router = renderRouter(["/builds?project_id=p1#recent"]);
    fireEvent.click(await screen.findByRole("link", { name: "Overview" }));
    expect(
      await screen.findByRole("heading", { name: "Overview" }),
    ).toBeTruthy();
    await act(() => router.navigate(-1));
    expect(
      await screen.findByRole("navigation", { name: "Activity views" }),
    ).toBeTruthy();
    expect(router.state.location).toMatchObject({
      pathname: "/builds",
      search: "?project_id=p1",
      hash: "#recent",
    });
    expect(
      screen.getByRole("link", { name: "Builds", current: "page" }),
    ).toBeTruthy();
  });

  it("renders the projects route inside the shared shell", async () => {
    renderRouter(["/projects"]);

    expect(
      await screen.findByRole("heading", { name: "Projects" }),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Projects" })).toHaveClass(
      "is-active",
    );
    expect(
      screen.getByRole("complementary", {
        name: "Application navigation",
      }),
    ).toBeTruthy();
  });

  it("renders the profile settings route", async () => {
    renderRouter(["/settings/profile"]);

    expect(
      await screen.findByRole("heading", { name: "Profile" }),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Profile" })).toHaveClass(
      "is-active",
    );
  });

  it("renders the my notifications settings route", async () => {
    renderRouter(["/settings/my-notifications"]);

    expect(
      await screen.findByRole("heading", { name: "My notifications" }),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "My notifications" })).toHaveClass(
      "is-active",
    );
  });

  it.each([
    "/settings/tokens",
    "/settings/api-tokens",
    "/settings/my-api-tokens",
  ])("resolves %s in Settings", async (path) => {
    const router = renderRouter([path]);

    expect(
      await screen.findByRole("heading", { name: "My API Tokens" }),
    ).toBeTruthy();
    expect(screen.queryByRole("link", { name: "My API Tokens" })).toBeNull();
    expect(router.state.location.pathname).toBe("/settings/my-api-tokens");
    expect(
      screen.getByRole("link", { name: "Settings", current: "location" }),
    ).toBeTruthy();
  });
});

describe("service account routes", () => {
  const accountID = "58d23cd2-18c0-4ccc-872d-0a68939c8e51";

  beforeEach(() => {
    vi.clearAllMocks();
    installMockLocalStorage();
    installMatchMedia(false);
    vi.mocked(getAuthConfig).mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
    });
    vi.mocked(listProjects).mockResolvedValue([]);
    vi.mocked(listPublicProjects).mockResolvedValue([]);
    vi.mocked(listServiceAccountCredentials).mockResolvedValue([]);
    vi.mocked(listServiceAccounts).mockResolvedValue([]);
    vi.mocked(getServiceAccount).mockResolvedValue({
      id: accountID,
      slug: "publisher",
      display_name: "Publisher",
      description: null,
      status: "active",
      created_by_principal_id: "admin-id",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
      project_grants: [],
    });
  });

  it("opens both routes for a session-authenticated OIDC admin", async () => {
    vi.mocked(getMe).mockResolvedValue({
      auth_mode: "oidc",
      auth_method: "oidc",
      email_verified: true,
      user: {
        id: "admin-id",
        email: "admin@example.com",
        global_role: "admin",
      },
    });
    const router = renderRouter([`/settings/service-accounts/${accountID}`]);
    expect(
      await screen.findByRole("heading", { name: "Publisher" }),
    ).toBeTruthy();
    expect(getServiceAccount).toHaveBeenCalledExactlyOnceWith(accountID);
    expect(listServiceAccountCredentials).toHaveBeenCalledExactlyOnceWith(
      accountID,
    );
    expect(
      screen.getByRole("link", {
        name: "Service Accounts",
        current: "location",
      }),
    ).toBeTruthy();
    fireEvent.click(screen.getByRole("link", { name: "All service accounts" }));
    expect(await screen.findByText("No service accounts yet.")).toBeTruthy();
    expect(listServiceAccounts).toHaveBeenCalledTimes(1);
    expect(router.state.location.pathname).toBe("/settings/service-accounts");
  });

  it.each([
    ["oidc", "oidc", "user"],
    ["oidc", "api_token", "admin"],
    ["oidc", "header", "admin"],
    ["oidc", undefined, "admin"],
    ["header", "header", "admin"],
    ["disabled", undefined, "admin"],
  ] as const)(
    "denies direct entry without fetching (%s, %s, %s)",
    async (mode, method, role) => {
      vi.mocked(getMe).mockResolvedValue({
        auth_mode: mode,
        auth_method: method,
        email_verified: null,
        user: { id: "user-id", email: "user@example.com", global_role: role },
      });
      renderRouter([`/settings/service-accounts/${accountID}`]);
      expect(await screen.findByRole("alert")).toHaveTextContent(
        "An active OIDC global administrator session is required.",
      );
      expect(
        screen.queryByRole("link", { name: "Service Accounts" }),
      ).toBeNull();
      expect(getServiceAccount).not.toHaveBeenCalled();
      expect(listServiceAccounts).not.toHaveBeenCalled();
      expect(listServiceAccountCredentials).not.toHaveBeenCalled();
      expect(listProjects).not.toHaveBeenCalled();
    },
  );

  it("uses the public redirect for anonymous direct entry without fetching account data", async () => {
    vi.mocked(getMe).mockRejectedValue(
      new APIError(401, "authentication required"),
    );
    const router = renderRouter(["/settings/service-accounts"]);
    await screen.findByRole("heading", { name: "Public Projects" });
    expect(router.state.location.pathname).toBe("/projects");
    expect(listServiceAccounts).not.toHaveBeenCalled();
    expect(getServiceAccount).not.toHaveBeenCalled();
  });
});

describe("directory group settings route", () => {
  const path = "/settings/directory-groups";

  beforeEach(() => {
    vi.clearAllMocks();
    installMockLocalStorage();
    installMatchMedia(false);
    vi.mocked(getAuthConfig).mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
    });
    vi.mocked(listProjects).mockResolvedValue([]);
    vi.mocked(listPublicProjects).mockResolvedValue([]);
    vi.mocked(listDirectoryMappings).mockResolvedValue({
      enabled: true,
      mappings: [],
    });
  });

  it.each([
    ["oidc", "oidc", "admin", "active", true],
    ["oidc", "oidc", "admin", "inactive", false],
    ["oidc", "oidc", "admin", undefined, false],
    ["oidc", "oidc", "user", "active", false],
    ["oidc", "api_token", "admin", "active", false],
    ["oidc", undefined, "admin", "active", false],
    ["header", "header", "admin", "active", false],
    ["disabled", undefined, "admin", "active", false],
  ] as const)(
    "guards Settings navigation and direct entry (%s, %s, %s, %s)",
    async (mode, method, role, status, allowed) => {
      vi.mocked(getMe).mockResolvedValue({
        auth_mode: mode,
        auth_method: method,
        email_verified: null,
        user: {
          id: "admin-id",
          email: "admin@example.com",
          global_role: role,
          status,
        },
      });
      renderRouter([path]);
      await screen.findByRole("heading", { name: "Directory Groups" });
      if (allowed) {
        expect(
          await screen.findByText("No directory mappings on this page."),
        ).toBeVisible();
        expect(
          screen.getByRole("link", {
            name: "Directory Groups",
            current: "page",
          }),
        ).toHaveAttribute("href", path);
        expect(listDirectoryMappings).toHaveBeenCalledOnce();
      } else {
        expect(
          screen.queryByRole("link", { name: "Directory Groups" }),
        ).toBeNull();
        expect(screen.getByRole("alert")).toHaveTextContent(
          "An active native OIDC global administrator session is required.",
        );
        expect(listDirectoryMappings).not.toHaveBeenCalled();
        expect(listProjects).not.toHaveBeenCalled();
      }
    },
  );

  it("does not query private data on anonymous direct entry", async () => {
    vi.mocked(getMe).mockRejectedValue(
      new APIError(401, "authentication required"),
    );
    const router = renderRouter([path]);
    await screen.findByRole("heading", { name: "Public Projects" });
    expect(router.state.location.pathname).toBe("/projects");
    expect(listDirectoryMappings).not.toHaveBeenCalled();
  });
});

describe("authentication provider settings route", () => {
  const path = "/settings/authentication-providers";

  beforeEach(() => {
    vi.clearAllMocks();
    installMockLocalStorage();
    installMatchMedia(false);
    vi.mocked(getAuthConfig).mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
    });
    vi.mocked(listPublicProjects).mockResolvedValue([]);
    vi.mocked(getAuthProviderCatalog).mockResolvedValue({
      providers: [],
      owner: "deployment",
      mode: "deployment",
      revision: null,
      can_write: false,
      activation_only: false,
    });
    vi.mocked(getAuthProviderHistory).mockResolvedValue([]);
  });

  it.each([
    ["oidc", "oidc", "admin", "active", true],
    ["oidc", "local_recovery", "admin", "active", true],
    ["oidc", "oidc", "admin", "inactive", false],
    ["oidc", "oidc", "user", "active", false],
    ["oidc", "api_token", "admin", "active", false],
    ["header", "header", "admin", "active", false],
    ["disabled", undefined, "admin", "active", false],
  ] as const)(
    "guards Settings and direct entry (%s, %s, %s, %s)",
    async (mode, method, role, status, allowed) => {
      vi.mocked(getMe).mockResolvedValue({
        auth_mode: mode,
        auth_method: method,
        email_verified: null,
        user: {
          id: "admin",
          email: "admin@example.test",
          global_role: role,
          status,
        },
      });
      renderRouter([path]);
      await screen.findByRole("heading", { name: "Authentication Providers" });
      if (allowed) {
        expect(
          await screen.findByText("No historical revisions on this page."),
        ).toBeVisible();
        expect(
          screen.getByRole("link", {
            name: "Authentication Providers",
            current: "page",
          }),
        ).toHaveAttribute("href", path);
      } else {
        expect(screen.getByRole("alert")).toHaveTextContent(
          "active native OIDC global administrator",
        );
        expect(
          screen.queryByRole("link", { name: "Authentication Providers" }),
        ).not.toBeInTheDocument();
        expect(getAuthProviderCatalog).not.toHaveBeenCalled();
        expect(getAuthProviderHistory).not.toHaveBeenCalled();
        expect(getAuthProviderVerification).not.toHaveBeenCalled();
      }
    },
  );

  it.each([
    "/dashboard",
    "/settings/my-api-tokens",
    "/settings/credentials",
    "/settings/directory-groups",
    "/settings/source-control",
  ])(
    "does not mount unrelated recovery destination %s or request its data",
    async (destination) => {
      vi.mocked(getMe).mockResolvedValue({
        auth_mode: "oidc",
        auth_method: "local_recovery",
        email_verified: null,
        user: {
          id: "local",
          email: "local@example.test",
          global_role: "admin",
          status: "active",
        },
      });
      const unexpectedRequest = vi
        .spyOn(globalThis, "fetch")
        .mockRejectedValue(new Error("Unexpected private request"));
      try {
        const router = renderRouter([destination]);
        expect(
          await screen.findByRole("heading", { name: "Recovery session" }),
        ).toBeVisible();
        expect(router.state.location.pathname).toBe("/settings/profile");
        expect(screen.getByText("Local recovery session")).toBeVisible();
        expect(
          screen.queryByRole("heading", { name: "My notifications" }),
        ).not.toBeInTheDocument();
        expect(screen.getByRole("link", { name: "Users" })).toBeVisible();
        expect(
          screen.getByRole("link", { name: "Authentication Providers" }),
        ).toBeVisible();
        expect(listProjects).not.toHaveBeenCalled();
        expect(listBuilds).not.toHaveBeenCalled();
        expect(listDirectoryMappings).not.toHaveBeenCalled();
        expect(getMyEmailNotificationTarget).not.toHaveBeenCalled();
        expect(getAuthProviderCatalog).not.toHaveBeenCalled();
        expect(unexpectedRequest).not.toHaveBeenCalled();
      } finally {
        unexpectedRequest.mockRestore();
      }
    },
  );

  it("does not load private data for anonymous callback entry", async () => {
    vi.mocked(getMe).mockRejectedValue(
      new APIError(401, "authentication required"),
    );
    const router = renderRouter([
      `${path}#verification=43cc7570-f4fe-4ba1-a04a-bf9560288481`,
    ]);
    await screen.findByRole("heading", { name: "Public Projects" });
    expect(router.state.location.pathname).toBe("/projects");
    expect(getAuthProviderCatalog).not.toHaveBeenCalled();
    expect(getAuthProviderHistory).not.toHaveBeenCalled();
    expect(getAuthProviderVerification).not.toHaveBeenCalled();
  });
});

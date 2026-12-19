import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { Layout } from "./Layout";
import { APIError, getAuthConfig, getMe } from "../api";
import { AuthProvider } from "../auth";
import { ThemeProvider } from "../theme";
import { installMockLocalStorage } from "../test/browserMocks";
import { THEME_STORAGE_KEY } from "../theme-context";

declare const __COYOTE_VERSION__: string;

vi.mock("../api", async () => {
  const actual = await vi.importActual<typeof import("../api")>("../api");
  return {
    ...actual,
    getAuthConfig: vi.fn(),
    getMe: vi.fn(),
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

function renderLayout(initialEntry = "/artifacts", navigate = vi.fn()) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  });

  render(
    <QueryClientProvider client={queryClient}>
      <ThemeProvider>
        <AuthProvider navigate={navigate}>
          <MemoryRouter initialEntries={[initialEntry]}>
            <Routes>
              <Route element={<Layout />}>
                <Route path="/artifacts" element={<div>Artifacts page</div>} />
                <Route path="/projects" element={<div>Projects page</div>} />
                <Route path="*" element={<div>Destination</div>} />
              </Route>
            </Routes>
          </MemoryRouter>
        </AuthProvider>
      </ThemeProvider>
    </QueryClientProvider>,
  );

  return { navigate };
}

describe("Layout", () => {
  const mockedGetAuthConfig = vi.mocked(getAuthConfig);
  const mockedGetMe = vi.mocked(getMe);

  it("opens the configured local recovery sign-in without treating it as an OAuth provider", async () => {
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/recovery/login",
    });
    mockedGetMe.mockRejectedValue(new APIError(401, "authentication required"));
    const { navigate } = renderLayout("/projects");
    fireEvent.click(await screen.findByRole("button", { name: "Sign in" }));
    expect(navigate).toHaveBeenCalledExactlyOnceWith("/auth/recovery/login");
    expect(
      screen.queryByText("Choose a sign-in provider"),
    ).not.toBeInTheDocument();
  });

  it("routes local recovery sessions away from unrelated pages without mounting them", async () => {
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: null,
    });
    mockedGetMe.mockResolvedValue({
      auth_mode: "oidc",
      auth_method: "local_recovery",
      email_verified: null,
      user: {
        id: "recovery",
        email: "recovery@example.test",
        global_role: "admin",
        status: "active",
      },
    });

    renderLayout("/artifacts");

    expect(await screen.findByText("Destination")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Session" })).toHaveAttribute(
      "aria-current",
      "page",
    );
    expect(screen.getByRole("link", { name: "Users" })).toBeInTheDocument();
    expect(
      screen.getByRole("link", { name: "Authentication Providers" }),
    ).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Logout" })).toBeInTheDocument();
    expect(screen.queryByText("Artifacts page")).not.toBeInTheDocument();
    expect(
      screen.queryByRole("link", { name: "My API Tokens" }),
    ).not.toBeInTheDocument();
  });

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
  });

  it("renders a persistent theme toggle and updates the preference", async () => {
    renderLayout();

    const toggle = await screen.findByRole("button", {
      name: "Switch to dark theme",
    });

    expect(toggle).toBeTruthy();
    const home = screen.getByRole("link", { name: "Coyote CI home" });
    expect(home).toHaveAttribute("href", "/");
    expect(home).toHaveTextContent(/^$/);
    expect(home.querySelector('img[alt=""]')).toHaveAttribute(
      "src",
      "/coyote-wordmark.svg",
    );
    await waitFor(() => {
      expect(screen.getByRole("link", { name: "Artifacts" })).toHaveClass(
        "is-active",
      );
      expect(screen.getByLabelText("Application version")).toHaveTextContent(
        `Coyote CI ${__COYOTE_VERSION__}`,
      );
      expect(
        screen.queryByRole("navigation", { name: "Settings views" }),
      ).toBeNull();
    });

    fireEvent.click(toggle);

    await waitFor(() => {
      expect(document.documentElement).toHaveAttribute("data-theme", "dark");
      expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("dark");
      expect(
        screen.getByRole("button", { name: "Switch to light theme" }),
      ).toBeTruthy();
    });
  });

  it("hides the Users nav link for non-admin header-mode identities", async () => {
    mockedGetMe.mockResolvedValue({
      auth_mode: "header",
      email_verified: null,
      user: {
        id: "user-1",
        email: "user@example.com",
        global_role: "user",
      },
    });
    renderLayout("/settings/profile");

    await waitFor(() => {
      expect(
        screen.getByRole("link", { name: "My notifications" }),
      ).toBeTruthy();
      expect(screen.queryByRole("link", { name: "Notifications" })).toBeNull();
      expect(screen.queryByRole("link", { name: "Source Control" })).toBeNull();
      expect(screen.queryByRole("link", { name: "Users" })).toBeNull();
      expect(screen.getByRole("link", { name: "My API Tokens" })).toBeTruthy();
    });
  });

  it.each([
    ["active", true],
    ["inactive", false],
    [undefined, false],
  ] as const)(
    "only shows Authentication Providers for active native administrators (%s)",
    async (status, visible) => {
      mockedGetMe.mockResolvedValue({
        auth_mode: "oidc",
        auth_method: "oidc",
        email_verified: null,
        user: {
          id: "admin",
          email: "admin@example.test",
          global_role: "admin",
          status,
        },
      });
      renderLayout("/settings/authentication-providers");
      const settings = within(
        await screen.findByRole("navigation", { name: "Settings views" }),
      );
      const link = settings.queryByRole("link", {
        name: "Authentication Providers",
      });
      if (visible) expect(link).toHaveAttribute("aria-current", "page");
      else expect(link).toBeNull();
    },
  );

  it.each([
    ["oidc", "oidc", "admin", true],
    ["oidc", "oidc", "user", false],
    ["oidc", "api_token", "admin", false],
    ["oidc", undefined, "admin", false],
    ["header", "header", "admin", false],
    ["disabled", undefined, "admin", false],
  ] as const)(
    "shows Service Accounts only for eligible sessions (%s, %s, %s)",
    async (mode, method, role, visible) => {
      mockedGetMe.mockResolvedValue({
        auth_mode: mode,
        auth_method: method,
        email_verified: null,
        user: { id: "user-1", email: "user@example.com", global_role: role },
      });
      renderLayout("/settings/service-accounts/account-id");
      const settings = within(
        await screen.findByRole("navigation", { name: "Settings views" }),
      );
      const link = settings.queryByRole("link", { name: "Service Accounts" });
      if (visible) {
        expect(link).toHaveAttribute("href", "/settings/service-accounts");
        expect(link).toHaveAttribute("aria-current", "location");
      } else {
        expect(link).toBeNull();
      }
    },
  );

  it.each([
    ["/builds", "Activity", "Builds", "page"],
    ["/builds/run-1?step=0#step-0", "Activity", "Builds", "location"],
    ["/queue?project_id=1", "Activity", "Queue", "page"],
    ["/workers", "Activity", "Workers", "page"],
    ["/projects/p1", "Projects", "Project directory", "location"],
    ["/projects/public/builds/b1", "Projects", "Project directory", "location"],
    ["/jobs/new", "Projects", "All jobs", "location"],
    ["/jobs/j1", "Projects", "All jobs", "location"],
    ["/settings/users", "Settings", "Users", "page"],
    [
      "/settings/source-control/repositories",
      "Settings",
      "Source Control",
      "location",
    ],
  ])(
    "resolves navigation on direct entry to %s",
    async (url, section, view, marker) => {
      renderLayout(url);
      const primary = within(
        await screen.findByRole("navigation", { name: "Primary" }),
      );
      expect(
        primary
          .getAllByRole("link")
          .map((link) => [link.textContent, link.getAttribute("href")]),
      ).toEqual([
        ["Overview", "/dashboard"],
        ["Projects", "/projects"],
        ["Activity", "/builds"],
        ["Artifacts", "/artifacts"],
        ["Settings", "/settings/profile"],
      ]);
      expect(
        primary.getByRole("link", { name: section, current: "location" }),
      ).toBeTruthy();
      const secondary = within(
        screen.getByRole("navigation", { name: `${section} views` }),
      );
      const names =
        section === "Activity"
          ? ["Builds", "Queue", "Workers"]
          : section === "Projects"
            ? ["Project directory", "All jobs"]
            : [
                "Profile",
                "My notifications",
                "Credentials",
                "Source Control",
                "Notifications",
                "Users",
              ];
      expect(
        secondary.getAllByRole("link").map((link) => link.textContent),
      ).toEqual(names);
      const link = secondary.getByRole("link", { name: view });
      expect(link).toHaveAttribute("aria-current", marker);
      link.focus();
      expect(link).toHaveFocus();
      expect(link.tabIndex).toBe(0);
    },
  );

  it("allows anonymous visitors through the public shell and shows sign-in", async () => {
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
    });
    mockedGetMe.mockRejectedValue(
      new APIError(401, "missing user email header"),
    );

    const { navigate } = renderLayout();

    await waitFor(() => {
      expect(screen.getByRole("link", { name: "Projects" })).toBeTruthy();
    });

    expect(screen.queryByRole("link", { name: "Artifacts" })).toBeNull();
    expect(screen.queryByRole("link", { name: "Queue" })).toBeNull();
    expect(screen.queryByRole("link", { name: "Workers" })).toBeNull();
    expect(screen.queryByRole("link", { name: "Users" })).toBeNull();

    expect(screen.getAllByRole("navigation")).toHaveLength(1);
    expect(screen.queryByRole("link", { name: "All jobs" })).toBeNull();

    const signIn = screen.getByRole("button", { name: "Sign in" });
    expect(signIn.querySelector('img[alt=""]')).toHaveAttribute(
      "src",
      "/coyote-emblem.svg",
    );
    fireEvent.click(signIn);
    expect(navigate).toHaveBeenCalledWith("/auth/login");
  });

  it("shows loading state while auth config is still loading", () => {
    mockedGetAuthConfig.mockImplementation(
      () => new Promise(() => undefined) as Promise<never>,
    );

    renderLayout();

    expect(screen.getByText("Loading session")).toBeTruthy();
    expect(screen.getByText("Checking your Coyote CI session.")).toBeTruthy();
  });

  it("selects a generic configured provider without following external destinations", async () => {
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
      providers: [
        {
          id: "custom",
          label: "Acme Research SSO",
          login_url: "/auth/login/custom",
        },
        { id: "lab", label: "Lab Accounts", login_url: "/auth/login/lab" },
        {
          id: "external",
          label: "External",
          login_url: "//external.example/auth/login",
        },
        {
          id: "mismatch",
          label: "Mismatched registration",
          login_url: "/auth/login/lab",
        },
      ],
    });
    mockedGetMe.mockRejectedValue(new APIError(401, "no session"));
    const { navigate } = renderLayout();
    const signIn = await screen.findByRole("button", { name: "Sign in" });
    fireEvent.click(signIn);
    expect(
      screen.getByRole("heading", { name: "Choose a sign-in provider" }),
    ).toBeVisible();
    expect(screen.queryByRole("button", { name: "External" })).toBeNull();
    expect(
      screen.queryByRole("button", { name: "Mismatched registration" }),
    ).toBeNull();
    expect(navigate).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Acme Research SSO" }));
    expect(navigate).toHaveBeenCalledWith("/auth/login/custom");
    fireEvent.click(signIn);
    expect(screen.queryByRole("button", { name: "Lab Accounts" })).toBeNull();
  });

  it("keeps one-click sign-in for a sole registration and allows retry when navigation fails", async () => {
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
      providers: [
        {
          id: "custom",
          label: "Single Provider",
          login_url: "/auth/login/custom",
        },
      ],
    });
    mockedGetMe.mockRejectedValue(new APIError(401, "no session"));
    const navigate = vi.fn().mockImplementationOnce(() => {
      throw new Error("navigation failed");
    });
    renderLayout("/projects", navigate);
    const signIn = await screen.findByRole("button", { name: "Sign in" });
    fireEvent.click(signIn);
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Unable to start sign-in",
    );
    expect(
      screen.queryByRole("button", { name: "Single Provider" }),
    ).toBeNull();
    fireEvent.click(signIn);
    expect(navigate).toHaveBeenLastCalledWith("/auth/login/custom");
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("offers Google and GitHub alongside generic OIDC using configured labels and URLs", async () => {
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
      providers: [
        {
          id: "google",
          label: "Google Workspace",
          login_url: "/auth/login/google",
        },
        {
          id: "research",
          label: "Research SSO",
          login_url: "/auth/login/research",
        },
        {
          id: "contributors",
          label: "GitHub Contributors",
          login_url: "/auth/login/contributors",
        },
      ],
    });
    mockedGetMe.mockRejectedValue(new APIError(401, "no session"));
    const { navigate } = renderLayout();
    fireEvent.click(await screen.findByRole("button", { name: "Sign in" }));
    expect(
      screen.getByRole("button", { name: "Google Workspace" }),
    ).toBeVisible();
    expect(screen.getByRole("button", { name: "Research SSO" })).toBeVisible();
    fireEvent.click(
      screen.getByRole("button", { name: "GitHub Contributors" }),
    );
    expect(navigate).toHaveBeenCalledWith("/auth/login/contributors");
  });

  it("offers retry when no safe OIDC login path is available", async () => {
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: "https://external.example/auth/login",
    });
    mockedGetMe.mockRejectedValue(new APIError(401, "no session"));
    const { navigate } = renderLayout();
    expect(await screen.findByText("Sign-in unavailable")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Sign in" })).toBeNull();
    expect(navigate).not.toHaveBeenCalled();
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "oidc",
      login_url: "/auth/login",
    });
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(
      await screen.findByRole("button", { name: "Sign in" }),
    ).toBeVisible();
  });

  it("does not offer sign-in when authentication configuration fails", async () => {
    mockedGetAuthConfig.mockRejectedValue(
      new APIError(503, "configuration unavailable"),
    );
    renderLayout();
    expect(await screen.findByText("Unable to load session")).toBeVisible();
    expect(
      screen.getByText("Authentication configuration is unavailable."),
    ).toBeVisible();
    expect(screen.queryByRole("button", { name: "Sign in" })).toBeNull();
  });

  it("keeps the public shell available without sign-in for header-mode 401", async () => {
    mockedGetAuthConfig.mockResolvedValue({
      auth_mode: "header",
      login_url: null,
    });
    mockedGetMe.mockRejectedValue(
      new APIError(401, "missing user email header"),
    );

    renderLayout();

    await waitFor(() => {
      expect(screen.getByRole("link", { name: "Projects" })).toBeTruthy();
    });

    expect(screen.queryByRole("button", { name: "Sign in" })).toBeNull();
  });

  it("shows retry UI when the current session cannot be loaded", async () => {
    mockedGetMe.mockRejectedValue(new APIError(500, "session backend failed"));

    renderLayout();

    await waitFor(() => {
      expect(screen.getByText("Unable to load session")).toBeTruthy();
      expect(screen.getByText("API 500: session backend failed")).toBeTruthy();
    });

    const initialCalls = mockedGetMe.mock.calls.length;

    fireEvent.click(screen.getByRole("button", { name: "Retry" }));

    await waitFor(() => {
      expect(mockedGetMe.mock.calls.length).toBeGreaterThan(initialCalls);
    });
  });

  it("shows the logout control for authenticated oidc users", async () => {
    mockedGetMe.mockResolvedValue({
      auth_mode: "oidc",
      email_verified: null,
      user: {
        id: "user-1",
        email: "user@example.com",
        display_name: "User Example",
        global_role: "admin",
      },
    });

    renderLayout();

    await waitFor(() => {
      expect(screen.getByText("User Example")).toBeTruthy();
      expect(screen.getByRole("button", { name: "Logout" })).toBeTruthy();
    });
  });
});

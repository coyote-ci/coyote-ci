import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { UsersPage } from "./UsersPage";
import { AuthProvider } from "../auth";
import { useAuth } from "../auth-context";
import type { User } from "../types/identity";
import {
  APIError,
  createUser,
  disableUser,
  getAuthConfig,
  getMe,
  getUser,
  listProjects,
  listUserMemberships,
  listUsers,
  reactivateUser,
  updateUser,
  type OIDCApproval,
} from "../api";

vi.mock("../api", async () => {
  const actual = await vi.importActual<typeof import("../api")>("../api");
  return {
    ...actual,
    createUser: vi.fn(),
    disableUser: vi.fn(),
    getAuthConfig: vi.fn(),
    getMe: vi.fn(),
    getUser: vi.fn(),
    listProjects: vi.fn(),
    listUserMemberships: vi.fn(),
    listUsers: vi.fn(),
    reactivateUser: vi.fn(),
    updateUser: vi.fn(),
  };
});

const admin: User = {
  id: "user-1",
  email: "admin@example.com",
  display_name: "Admin",
  global_role: "admin",
  status: "active",
};
const inactive: User = {
  id: "inactive",
  email: "inactive@example.com",
  global_role: "user",
  status: "inactive",
};

function deferred<Value>() {
  let resolve!: (value: Value) => void;
  const promise = new Promise<Value>((finish) => {
    resolve = finish;
  });
  return { promise, resolve };
}

function AuthState() {
  const { currentUser, authStatus, refreshCurrentUser } = useAuth();
  return (
    <>
      <output aria-label="Session">{currentUser?.id ?? authStatus}</output>
      <button onClick={() => void refreshCurrentUser()}>
        Refresh test session
      </button>
    </>
  );
}

function renderPage(
  mode: "oidc" | "header" | "disabled" = "oidc",
  recovery = false,
) {
  vi.mocked(getAuthConfig).mockResolvedValue({
    auth_mode: mode,
    login_url: mode === "oidc" ? "/auth/login" : null,
  });
  vi.mocked(getMe).mockResolvedValue({
    auth_mode: mode,
    auth_method: recovery
      ? "local_recovery"
      : mode === "disabled"
        ? undefined
        : mode,
    email_verified: null,
    user: { ...admin, id: "current-admin" },
  });
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });

  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter>
        <AuthProvider>
          <AuthState />
          <UsersPage />
        </AuthProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return queryClient;
}

describe("UsersPage", () => {
  const mockedCreateUser = vi.mocked(createUser);
  const mockedListUsers = vi.mocked(listUsers);
  const mockedUpdateUser = vi.mocked(updateUser);

  it("creates and promotes separate administrators without editing the recovery principal or loading memberships", async () => {
    const local = {
      ...admin,
      id: "current-admin",
      email: "local@example.test",
    };
    const separate = {
      ...inactive,
      id: "human",
      email: "separate@example.test",
      status: "active",
    } as const;
    mockedListUsers.mockResolvedValue([local, separate]);
    mockedUpdateUser.mockResolvedValue({ ...separate, global_role: "admin" });
    renderPage("oidc", true);
    const localRow = await screen.findByRole("row", {
      name: /local@example.test/,
    });
    const separateRow = screen.getByRole("row", {
      name: /separate@example.test/,
    });
    expect(within(localRow).getByRole("textbox")).toBeDisabled();
    expect(within(localRow).getByRole("combobox")).toBeDisabled();
    expect(within(localRow).queryByRole("button")).not.toBeInTheDocument();
    expect(
      within(separateRow).queryByRole("button", { name: "Sign-in approval" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Memberships" }),
    ).not.toBeInTheDocument();
    expect(listUserMemberships).not.toHaveBeenCalled();
    expect(listProjects).not.toHaveBeenCalled();

    const createRole = screen.getByLabelText("Global Role", { exact: true });
    expect(createRole).toHaveValue("admin");
    expect(createRole).toBeDisabled();
    fireEvent.change(screen.getByLabelText("Email", { exact: true }), {
      target: { value: "dev@example.com" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create User" }));
    await waitFor(() =>
      expect(mockedCreateUser).toHaveBeenCalledWith(
        expect.objectContaining({
          email: "dev@example.com",
          global_role: "admin",
        }),
      ),
    );

    fireEvent.change(within(separateRow).getByRole("textbox"), {
      target: { value: "Separate admin" },
    });
    const save = within(separateRow).getByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    fireEvent.change(within(separateRow).getByRole("combobox"), {
      target: { value: "admin" },
    });
    fireEvent.click(save);
    await waitFor(() =>
      expect(mockedUpdateUser).toHaveBeenCalledWith(separate.id, {
        global_role: "admin",
        display_name: "Separate admin",
      }),
    );
  });

  it("allows reactivation of an inactive separate administrator but not an ordinary user", async () => {
    const inactiveAdmin = { ...admin, status: "inactive" } as const;
    mockedListUsers.mockResolvedValue([inactiveAdmin, inactive]);
    vi.mocked(reactivateUser).mockResolvedValue(admin);
    renderPage("oidc", true);
    await screen.findByRole("row", { name: /inactive@example.com/ });
    fireEvent.click(screen.getByRole("button", { name: "Reactivate" }));
    fireEvent.click(
      screen.getByRole("button", { name: "Confirm reactivation" }),
    );
    await waitFor(() => expect(reactivateUser).toHaveBeenCalledWith(admin.id));
  });

  beforeEach(() => {
    vi.clearAllMocks();
    mockedListUsers.mockResolvedValue([admin]);
    mockedCreateUser.mockResolvedValue({
      id: "user-2",
      email: "dev@example.com",
      global_role: "user",
      status: "active",
    });
    mockedUpdateUser.mockResolvedValue({
      id: "user-1",
      email: "admin@example.com",
      global_role: "user",
      status: "active",
    });
  });

  it("renders users", async () => {
    renderPage();

    await waitFor(() => {
      expect(screen.getByText("Users")).toBeTruthy();
      expect(screen.getByRole("table", { name: "User accounts" })).toBeTruthy();
      expect(screen.getByText("admin@example.com")).toBeTruthy();
      expect(screen.getByDisplayValue("Admin")).toBeTruthy();
    });
  });

  it("creates and edits users without a delete action", async () => {
    renderPage();

    await waitFor(() => {
      expect(screen.getByText("admin@example.com")).toBeTruthy();
    });

    fireEvent.change(screen.getByLabelText("Email"), {
      target: { value: "dev@example.com" },
    });
    fireEvent.change(screen.getByLabelText("Display Name"), {
      target: { value: "Dev" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create User" }));

    await waitFor(() => {
      expect(mockedCreateUser).toHaveBeenCalledWith({
        email: "dev@example.com",
        display_name: "Dev",
        global_role: "user",
      });
    });

    fireEvent.change(
      screen.getByLabelText("Global role for admin@example.com"),
      {
        target: { value: "user" },
      },
    );
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(mockedUpdateUser).toHaveBeenCalledWith("user-1", {
        global_role: "user",
      });
    });

    expect(screen.queryByRole("button", { name: "Delete" })).toBeNull();
  });

  it("keeps a profile draft without sending a role changed by another admin", async () => {
    const queryClient = renderPage();
    const displayName = await screen.findByLabelText(
      "Display name for admin@example.com",
    );
    expect(screen.queryByDisplayValue("admin@example.com")).toBeNull();
    fireEvent.change(displayName, { target: { value: "Renamed" } });

    const refreshed = {
      id: "user-1",
      email: "admin@example.com",
      display_name: "Admin",
      global_role: "user" as const,
      status: "active" as const,
    };
    mockedListUsers.mockResolvedValue([refreshed]);
    act(() => queryClient.setQueryData(["users", "all"], [refreshed]));
    await waitFor(() => {
      expect(
        (
          screen.getByLabelText(
            "Global role for admin@example.com",
          ) as HTMLSelectElement
        ).value,
      ).toBe("user");
    });
    expect(screen.getByDisplayValue("Renamed")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(mockedUpdateUser).toHaveBeenCalledExactlyOnceWith("user-1", {
        display_name: "Renamed",
      });
    });
  });

  it("shows a friendly forbidden message for non-admin access", async () => {
    mockedListUsers.mockRejectedValue(
      new APIError(403, "global admin is required"),
    );

    renderPage();

    await waitFor(() => {
      expect(
        screen.getByText("You do not have permission to manage users."),
      ).toBeTruthy();
    });
  });

  it("keeps a load prefix for generic user list failures", async () => {
    mockedListUsers.mockRejectedValue(new Error("backend unavailable"));

    renderPage();

    await waitFor(() => {
      expect(
        screen.getByText("Failed to load users: backend unavailable"),
      ).toBeTruthy();
    });
  });

  it("shows friendly provisioning and update errors", async () => {
    mockedCreateUser.mockRejectedValueOnce(
      new APIError(403, "global admin is required"),
    );
    mockedUpdateUser.mockRejectedValueOnce(
      new APIError(401, "missing user email header"),
    );

    renderPage();

    await waitFor(() => {
      expect(screen.getByText("admin@example.com")).toBeTruthy();
    });

    fireEvent.change(screen.getByLabelText("Email"), {
      target: { value: "dev@example.com" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create User" }));

    await waitFor(() => {
      expect(
        screen.getByText("You do not have permission to manage users."),
      ).toBeTruthy();
    });

    fireEvent.change(
      screen.getByLabelText("Display name for admin@example.com"),
      {
        target: { value: "New name" },
      },
    );
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(mockedUpdateUser).toHaveBeenCalledWith("user-1", {
        display_name: "New name",
      });
      expect(
        screen.getByText(
          "Coyote is configured for external authentication. Sign in through the configured gateway or proxy, then retry.",
        ),
      ).toBeTruthy();
    });
  });

  it("lists inactive users, filters by server status, and preserves local provisioning without lifecycle controls", async () => {
    mockedListUsers.mockImplementation(async (status) =>
      [admin, inactive].filter((user) => !status || user.status === status),
    );
    renderPage("disabled");
    const row = (email: string) =>
      screen.getByRole("row", { name: new RegExp(email) });
    await screen.findByText(inactive.email);
    expect(within(row(inactive.email)).getByText("Inactive")).toBeVisible();
    expect(within(row(admin.email)).getByText("Active")).toBeVisible();
    expect(screen.getByRole("button", { name: "Create User" })).toBeVisible();
    expect(
      screen.queryByRole("button", { name: /Disable|Reactivate|Memberships/ }),
    ).toBeNull();
    for (const status of ["active", "inactive"] as const) {
      fireEvent.change(screen.getByLabelText("Status"), {
        target: { value: status },
      });
      await screen.findByText(
        status === "active" ? admin.email : inactive.email,
      );
      expect(mockedListUsers).toHaveBeenLastCalledWith(status);
      expect(
        screen.queryByText(status === "active" ? inactive.email : admin.email),
      ).toBeNull();
    }
  });

  it("cancels both confirmations and uses the returned lifecycle status without optimistic changes", async () => {
    mockedListUsers.mockResolvedValue([admin, inactive]);
    let finish!: (user: User) => void;
    vi.mocked(disableUser).mockReturnValueOnce(
      new Promise((resolve) => {
        finish = resolve;
      }),
    );
    vi.mocked(reactivateUser).mockResolvedValueOnce({
      ...inactive,
      status: "active",
    });
    renderPage();
    await screen.findByText(inactive.email);
    for (const action of ["Disable", "Reactivate"]) {
      fireEvent.click(screen.getByRole("button", { name: action }));
      expect(
        screen.getByRole("heading", { name: new RegExp(action) }),
      ).toBeVisible();
      fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    }
    expect(disableUser).not.toHaveBeenCalled();
    expect(reactivateUser).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Disable" }));
    expect(screen.getByText(/permanently revokes/)).toBeVisible();
    const confirm = screen.getByRole("button", { name: "Confirm disable" });
    fireEvent.click(confirm);
    fireEvent.click(confirm);
    await waitFor(() => expect(confirm).toBeDisabled());
    expect(disableUser).toHaveBeenCalledTimes(1);
    expect(
      within(screen.getByRole("row", { name: /admin@example.com/ })).getByText(
        "Active",
      ),
    ).toBeVisible();
    mockedListUsers.mockResolvedValue([
      inactive,
      { ...admin, status: "inactive" },
    ]);
    await act(async () => finish({ ...admin, status: "inactive" }));
    expect(
      await screen.findByText(`${admin.email} is inactive.`),
    ).toBeVisible();
    fireEvent.click(
      within(
        screen.getByRole("row", { name: /inactive@example.com/ }),
      ).getByRole("button", { name: "Reactivate" }),
    );
    expect(screen.getByText(/fresh Coyote authentication/)).toBeVisible();
    fireEvent.click(
      screen.getByRole("button", { name: "Confirm reactivation" }),
    );
    expect(
      await screen.findByText(`${inactive.email} is active.`),
    ).toBeVisible();
  });

  it("keeps the confirmation open after a last-administrator conflict", async () => {
    vi.mocked(disableUser).mockRejectedValueOnce(
      new APIError(
        409,
        "cannot remove the last active human global administrator",
        "conflict",
      ),
    );
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Disable" }));
    fireEvent.click(screen.getByRole("button", { name: "Confirm disable" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "last active human global administrator",
    );
    expect(
      screen.getByRole("button", { name: "Confirm disable" }),
    ).toBeEnabled();
  });

  it("clears a display name explicitly and leaves the immutable email and untouched role out of the patch", async () => {
    mockedUpdateUser.mockResolvedValueOnce({
      ...admin,
      display_name: undefined,
    });
    renderPage();
    const name = await screen.findByLabelText(
      "Display name for admin@example.com",
    );
    fireEvent.change(name, { target: { value: "" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(mockedUpdateUser).toHaveBeenCalledWith(admin.id, {
        display_name: null,
      }),
    );
  });

  it("surfaces the last-administrator conflict when saving a demotion", async () => {
    mockedUpdateUser.mockRejectedValueOnce(
      new APIError(
        409,
        "cannot remove the last active human global administrator",
        "conflict",
      ),
    );
    renderPage();
    fireEvent.change(
      await screen.findByLabelText("Global role for admin@example.com"),
      { target: { value: "user" } },
    );
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(
      await screen.findByText(/last active human global administrator/),
    ).toBeVisible();
    expect(mockedUpdateUser).toHaveBeenCalledWith(admin.id, {
      global_role: "user",
    });
  });

  it("does not present a successful reactivation after a server error", async () => {
    mockedListUsers.mockResolvedValueOnce([inactive]);
    vi.mocked(reactivateUser).mockRejectedValueOnce(
      new APIError(503, "try again later"),
    );
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Reactivate" }));
    fireEvent.click(
      screen.getByRole("button", { name: "Confirm reactivation" }),
    );
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "try again later",
    );
    expect(screen.getByRole("cell", { name: "Inactive" })).toBeVisible();
  });

  it("does not offer lifecycle actions when status is unrecognized", async () => {
    mockedListUsers.mockResolvedValueOnce([
      { ...admin, status: undefined } as unknown as User,
    ]);
    renderPage();
    expect(await screen.findByRole("cell", { name: "Unknown" })).toBeVisible();
    expect(
      screen.queryByRole("button", { name: /disable|reactivate/i }),
    ).toBeNull();
  });

  it.each(["oidc", "header"] as const)(
    "clears %s identity and privileged cache after self-disable",
    async (mode) => {
      const current = { ...admin, id: "current-admin" };
      mockedListUsers.mockResolvedValueOnce([current]);
      vi.mocked(disableUser).mockResolvedValueOnce({
        ...current,
        status: "inactive",
      });
      const client = renderPage(mode);
      client.setQueryData(
        ["api-tokens", current.id],
        [{ id: "private-token-metadata" }],
      );
      client.setQueryData(
        ["projectMembers", "project-1"],
        [{ id: "private-member" }],
      );
      fireEvent.click(await screen.findByRole("button", { name: "Disable" }));
      expect(screen.getByText(/This is your account/)).toBeVisible();
      fireEvent.click(screen.getByRole("button", { name: "Confirm disable" }));
      await waitFor(() =>
        expect(screen.getByLabelText("Session")).toHaveTextContent(
          "unauthenticated",
        ),
      );
      expect(screen.queryByRole("table", { name: "User accounts" })).toBeNull();
      expect(client.getQueryData(["users", "all"])).toBeUndefined();
      expect(client.getQueryData(["api-tokens", current.id])).toBeUndefined();
      expect(
        client.getQueryData(["projectMembers", "project-1"]),
      ).toBeUndefined();
    },
  );

  it("discards delayed private results across self-disable and fresh authentication", async () => {
    const current = { ...admin, id: "current-admin" };
    const fresh = { ...admin, id: "fresh-admin", email: "fresh@example.com" };
    const created = { ...inactive, id: "late-user", status: "active" } as const;
    const pendingCreate = deferred<User>();
    const pendingQuery = deferred<string>();
    const queryKey = ["projectMembers", "pending-project"];
    mockedListUsers.mockResolvedValueOnce([current]).mockResolvedValue([fresh]);
    mockedCreateUser.mockReturnValueOnce(pendingCreate.promise);
    vi.mocked(disableUser).mockResolvedValueOnce({
      ...current,
      status: "inactive",
    });
    const client = renderPage();
    const disable = await screen.findByRole("button", { name: "Disable" });

    const privateQuery = client.fetchQuery({
      queryKey,
      queryFn: () => pendingQuery.promise,
    });
    const canceled = expect(privateQuery).rejects.toMatchObject({
      name: "Error",
    });
    fireEvent.change(screen.getByLabelText("Email"), {
      target: { value: created.email },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create User" }));
    await waitFor(() => expect(mockedCreateUser).toHaveBeenCalled());
    const oldMutation = client.getMutationCache().getAll()[0];
    expect(oldMutation.state.status).toBe("pending");
    fireEvent.click(disable);
    fireEvent.click(screen.getByRole("button", { name: "Confirm disable" }));

    await waitFor(() =>
      expect(screen.getByLabelText("Session")).toHaveTextContent(
        "unauthenticated",
      ),
    );
    await canceled;
    expect(screen.queryByRole("table", { name: "User accounts" })).toBeNull();
    expect(client.getMutationCache().getAll()).toHaveLength(0);
    expect(client.getQueryState(queryKey)).toBeUndefined();
    await act(async () => pendingQuery.resolve("retired project membership"));
    expect(client.getQueryState(queryKey)).toBeUndefined();

    vi.mocked(getMe).mockResolvedValue({
      auth_mode: "oidc",
      auth_method: "oidc",
      email_verified: null,
      user: fresh,
    });
    await act(async () =>
      client.invalidateQueries({ queryKey: ["me", "auth-provider"] }),
    );
    expect(await screen.findByText(fresh.email)).toBeVisible();
    const listCount = mockedListUsers.mock.calls.length;
    await act(async () => pendingCreate.resolve(created));
    await waitFor(() => expect(oldMutation.state.status).toBe("success"));
    expect(client.getQueryData(["user", created.id])).toBeUndefined();
    expect(mockedListUsers).toHaveBeenCalledTimes(listCount);
  });

  it("inspects retained inactive memberships and links available projects", async () => {
    mockedListUsers.mockResolvedValueOnce([inactive]);
    vi.mocked(getUser).mockResolvedValueOnce(inactive);
    vi.mocked(listProjects).mockResolvedValueOnce([
      { id: "engine", name: "Engine" } as Awaited<
        ReturnType<typeof listProjects>
      >[number],
    ]);
    vi.mocked(listUserMemberships).mockResolvedValueOnce(
      ["engine", "retired"].map((project_id) => ({
        project_id,
        user_id: inactive.id,
        role: "viewer",
        created_at: "",
        updated_at: "",
      })),
    );
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Memberships" }));
    expect(await screen.findByRole("link", { name: "Engine" })).toHaveAttribute(
      "href",
      "/projects/engine?view=settings",
    );
    expect(
      screen.getByText("retired (project details unavailable)"),
    ).toBeVisible();
    expect(listUserMemberships).toHaveBeenCalledWith(inactive.id);
  });

  it.each([false, true])(
    "handles retained membership results without grants (forbidden: %s)",
    async (denied) => {
      mockedListUsers.mockResolvedValueOnce([inactive]);
      vi.mocked(getUser).mockResolvedValueOnce(inactive);
      if (denied) {
        vi.mocked(listUserMemberships).mockRejectedValueOnce(
          new APIError(403, "forbidden"),
        );
      } else {
        vi.mocked(listUserMemberships).mockResolvedValueOnce([]);
      }
      renderPage();
      fireEvent.click(
        await screen.findByRole("button", { name: "Memberships" }),
      );
      expect(
        await screen.findByText(
          denied
            ? "You do not have permission to inspect retained project memberships."
            : "No project memberships.",
        ),
      ).toBeVisible();
      expect(listProjects).not.toHaveBeenCalled();
    },
  );
});

describe("OIDC first-binding approvals", () => {
  const path = `/api/users/${admin.id}/oidc-approval`;
  const registration = {
    id: "research",
    label: "Research SSO",
    issuer: "https://id.example",
    tenant: "research-scope",
    approval_methods: ["verified_email", "exact_subject"],
  };
  const emailApproval: OIDCApproval = {
    registration_id: registration.id,
    tenant: registration.tenant,
    method: "verified_email",
  };

  function mockApprovalAPI(initial: OIDCApproval | null = null) {
    let approval = initial;
    const state = {
      registrations: [registration],
      readError: 0,
      registrationsError: 0,
      writeError: 0,
      writeMessage: "invalid OIDC approval for the active registration",
      delayedWrite: undefined as Promise<Response> | undefined,
      delayedRead: undefined as Promise<Response> | undefined,
    };
    const fail = (status: number, message: string) =>
      Response.json(
        {
          error: {
            code: status === 409 ? "conflict" : "invalid_request",
            message,
          },
        },
        { status },
      );
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockImplementation(async (url, init) => {
        if (url === "/api/admin/oidc/registrations") {
          return state.registrationsError
            ? fail(state.registrationsError, "registrations unavailable")
            : Response.json({ data: state.registrations });
        }
        if (url !== path) throw new Error(`Unexpected request: ${String(url)}`);
        if (init?.method === "PUT" || init?.method === "DELETE") {
          if (state.delayedWrite) return state.delayedWrite;
          if (state.writeError)
            return fail(state.writeError, state.writeMessage);
          approval =
            init.method === "DELETE" ? null : JSON.parse(String(init.body));
          return new Response(null, { status: 204 });
        }
        if (state.delayedRead) return state.delayedRead;
        return state.readError
          ? fail(state.readError, "approval unavailable")
          : Response.json({ data: { approval } });
      });
    return { state, fetchMock };
  }

  async function openApprovals() {
    fireEvent.click(
      await screen.findByRole("button", { name: "Sign-in approval" }),
    );
    return within(
      await screen.findByRole("region", {
        name: `Sign-in approval for ${admin.email}`,
      }),
    );
  }

  function selectRegistration(panel: ReturnType<typeof within>) {
    fireEvent.change(
      panel.getByLabelText("Registration and onboarding scope"),
      { target: { value: registration.id } },
    );
  }

  function submitEmail(panel: ReturnType<typeof within>) {
    selectRegistration(panel);
    fireEvent.change(panel.getByLabelText("Approval method"), {
      target: { value: "verified_email" },
    });
    fireEvent.click(panel.getByRole("button", { name: "Create approval" }));
  }

  beforeEach(() => vi.mocked(listUsers).mockResolvedValue([admin]));
  afterEach(() => vi.restoreAllMocks());

  it("allows recovery to create and revoke only exact approvals against durable pins", async () => {
    const { fetchMock } = mockApprovalAPI();
    renderPage("oidc", true);
    const panel = await openApprovals();
    await panel.findByRole("option", { name: /Research SSO/ });
    selectRegistration(panel);
    expect(panel.getByText("Approval method: Exact subject")).toBeVisible();
    expect(
      panel.queryByRole("option", { name: "Verified email" }),
    ).not.toBeInTheDocument();
    expect(panel.getByLabelText("Exact issuer")).toHaveAttribute("readonly");
    fireEvent.change(panel.getByLabelText("Exact subject"), {
      target: { value: "fixed-subject" },
    });
    fireEvent.click(panel.getByRole("checkbox"));
    fireEvent.click(panel.getByRole("button", { name: "Create approval" }));
    expect(await panel.findByText("fixed-subject")).toBeVisible();
    expect(fetchMock).toHaveBeenCalledWith(
      path,
      expect.objectContaining({
        method: "PUT",
        body: JSON.stringify({
          registration_id: registration.id,
          tenant: registration.tenant,
          method: "exact_subject",
          issuer: registration.issuer,
          subject: "fixed-subject",
        }),
      }),
    );
    fireEvent.click(panel.getByRole("button", { name: "Revoke approval" }));
    fireEvent.click(panel.getByRole("button", { name: "Confirm revoke" }));
    expect(await panel.findByText("No pending approval")).toBeVisible();
    expect(fetchMock).toHaveBeenCalledWith(
      path,
      expect.objectContaining({ method: "DELETE" }),
    );
  });

  it("does not offer recovery revocation of an existing verified-email approval", async () => {
    const { fetchMock } = mockApprovalAPI(emailApproval);
    renderPage("oidc", true);
    const panel = await openApprovals();
    expect(
      await panel.findByText(
        "This approval cannot be revoked from a local recovery session.",
      ),
    ).toBeVisible();
    expect(
      panel.queryByRole("button", { name: "Revoke approval" }),
    ).not.toBeInTheDocument();
    expect(fetchMock.mock.calls.every(([, init]) => !init?.method)).toBe(true);
  });

  it.each(["header", "disabled"] as const)(
    "keeps manual Users access without approval administration in %s mode",
    async (mode) => {
      const { fetchMock } = mockApprovalAPI();
      renderPage(mode);
      expect(
        await screen.findByRole("table", { name: "User accounts" }),
      ).toBeVisible();
      expect(
        screen.queryByRole("button", { name: "Sign-in approval" }),
      ).toBeNull();
      expect(fetchMock).not.toHaveBeenCalled();
    },
  );

  it("creates a verified-email approval, revokes it, and replaces it with an independently verified exact subject", async () => {
    const { fetchMock } = mockApprovalAPI();
    renderPage();
    const panel = await openApprovals();
    expect(await panel.findByText("No pending approval")).toBeVisible();
    expect(panel.getByText(/does not indicate whether/)).toBeVisible();
    expect(
      await panel.findByRole("option", {
        name: /Research SSO.*research-scope/,
      }),
    ).toBeVisible();
    submitEmail(panel);
    expect(await panel.findByText("Awaiting first binding")).toBeVisible();
    expect(fetchMock).toHaveBeenCalledWith(
      path,
      expect.objectContaining({
        method: "PUT",
        credentials: "include",
        body: JSON.stringify(emailApproval),
      }),
    );

    fireEvent.click(panel.getByRole("button", { name: "Revoke approval" }));
    fireEvent.click(panel.getByRole("button", { name: "Cancel revoke" }));
    expect(panel.queryByRole("button", { name: "Confirm revoke" })).toBeNull();
    fireEvent.click(panel.getByRole("button", { name: "Revoke approval" }));
    fireEvent.click(panel.getByRole("button", { name: "Confirm revoke" }));
    expect(await panel.findByText("No pending approval")).toBeVisible();
    expect(fetchMock).toHaveBeenCalledWith(path, {
      method: "DELETE",
      credentials: "include",
    });

    selectRegistration(panel);
    fireEvent.change(panel.getByLabelText("Exact subject"), {
      target: { value: "Case-Sensitive-Subject" },
    });
    const create = panel.getByRole("button", { name: "Create approval" });
    const verified = panel.getByRole("checkbox", {
      name: /independently verified/,
    });
    expect(create).toBeDisabled();
    fireEvent.click(verified);
    fireEvent.change(panel.getByLabelText("Exact issuer"), {
      target: { value: "https://other.example" },
    });
    expect(create).toBeDisabled();
    fireEvent.change(panel.getByLabelText("Exact issuer"), {
      target: { value: registration.issuer },
    });
    fireEvent.click(verified);
    fireEvent.click(create);
    expect(await panel.findByText("Case-Sensitive-Subject")).toBeVisible();
    expect(fetchMock).toHaveBeenCalledWith(
      path,
      expect.objectContaining({
        method: "PUT",
        body: JSON.stringify({
          registration_id: registration.id,
          tenant: registration.tenant,
          method: "exact_subject",
          issuer: registration.issuer,
          subject: "Case-Sensitive-Subject",
        }),
      }),
    );
    fireEvent.click(panel.getByRole("button", { name: "Close approval" }));
    expect(
      screen.queryByRole("region", { name: /Sign-in approval for/ }),
    ).toBeNull();
  });

  it("approves only a verified canonical GitHub ID without rounding or inheriting OIDC form state", async () => {
    const { state, fetchMock } = mockApprovalAPI();
    const namespace = "urn:coyote:identity:github.com";
    state.registrations = [
      registration,
      {
        ...registration,
        id: "google",
        label: "Google",
        issuer: "https://accounts.google.com",
      },
      {
        id: "github",
        label: "GitHub",
        issuer: namespace,
        tenant: namespace,
        approval_methods: ["exact_subject", "verified_email"],
        ...{ kind: "github" },
      },
    ];
    renderPage();
    const panel = await openApprovals();
    await panel.findByRole("option", { name: /GitHub/ });
    expect(panel.getByRole("option", { name: /Research SSO/ })).toBeVisible();
    expect(panel.getByRole("option", { name: /Google/ })).toBeVisible();
    const provider = panel.getByLabelText("Registration and onboarding scope");
    fireEvent.change(provider, { target: { value: "google" } });
    fireEvent.change(panel.getByLabelText("Exact issuer"), {
      target: { value: "https://override.example" },
    });
    fireEvent.change(panel.getByLabelText("Exact subject"), {
      target: { value: "not-a-github-id" },
    });
    fireEvent.click(panel.getByRole("checkbox"));
    fireEvent.change(provider, { target: { value: "github" } });
    expect(panel.getByLabelText("GitHub user ID")).toHaveValue("");
    expect(panel.queryByLabelText("Exact issuer")).toBeNull();
    expect(panel.queryByRole("option", { name: "Verified email" })).toBeNull();
    expect(panel.getByRole("checkbox")).not.toBeChecked();
    const create = panel.getByRole("button", { name: "Create approval" });
    for (const invalid of [
      "0",
      "-1",
      "01",
      " 123",
      "123 ",
      "1e4",
      "1.5",
      "octocat",
      "9223372036854775808",
    ]) {
      fireEvent.change(panel.getByLabelText("GitHub user ID"), {
        target: { value: invalid },
      });
      fireEvent.click(panel.getByRole("checkbox"));
      expect(create).toBeDisabled();
    }
    fireEvent.change(panel.getByLabelText("GitHub user ID"), {
      target: { value: "9007199254740993" },
    });
    fireEvent.click(panel.getByRole("checkbox"));
    expect(create).toBeEnabled();
    fireEvent.change(provider, { target: { value: "google" } });
    expect(panel.getByLabelText("Exact issuer")).toHaveValue(
      "https://accounts.google.com",
    );
    expect(panel.getByLabelText("Exact subject")).toHaveValue("");
    expect(panel.getByRole("option", { name: "Verified email" })).toBeVisible();
    fireEvent.change(provider, { target: { value: "github" } });
    const subject = "9223372036854775807";
    fireEvent.change(panel.getByLabelText("GitHub user ID"), {
      target: { value: subject },
    });
    expect(create).toBeDisabled();
    fireEvent.click(panel.getByRole("checkbox"));
    fireEvent.click(create);
    expect(await panel.findByText(subject)).toBeVisible();
    expect(panel.getByText("GitHub user ID")).toBeVisible();
    expect(fetchMock).toHaveBeenCalledWith(
      path,
      expect.objectContaining({
        method: "PUT",
        body: JSON.stringify({
          registration_id: "github",
          tenant: namespace,
          method: "exact_subject",
          issuer: namespace,
          subject,
        }),
      }),
    );
    fireEvent.click(panel.getByRole("button", { name: "Revoke approval" }));
    fireEvent.click(panel.getByRole("button", { name: "Confirm revoke" }));
    expect(await panel.findByText("No pending approval")).toBeVisible();
  });

  it("keeps retired approvals revocable even when registration discovery fails", async () => {
    const { state } = mockApprovalAPI(emailApproval);
    state.registrations = [];
    state.registrationsError = 503;
    renderPage();
    const panel = await openApprovals();
    expect(await panel.findByText("Awaiting first binding")).toBeVisible();
    state.registrationsError = 0;
    fireEvent.click(
      await panel.findByRole("button", { name: "Retry registrations" }),
    );
    expect(
      await panel.findByText(/scope, or method is no longer available/),
    ).toBeVisible();
    fireEvent.click(panel.getByRole("button", { name: "Revoke approval" }));
    fireEvent.click(panel.getByRole("button", { name: "Confirm revoke" }));
    expect(
      await panel.findByText(
        "No sign-in registrations are available for onboarding.",
      ),
    ).toBeVisible();
  });

  it("does not offer first-binding approval for a disabled user when GitHub is available", async () => {
    const { state, fetchMock } = mockApprovalAPI();
    state.registrations = [
      {
        ...registration,
        id: "github",
        label: "GitHub",
        ...{ kind: "github" },
        issuer: "urn:coyote:identity:github.com",
        tenant: "urn:coyote:identity:github.com",
        approval_methods: ["exact_subject"],
      },
    ];
    vi.mocked(listUsers).mockResolvedValue([{ ...admin, status: "inactive" }]);
    renderPage();
    fireEvent.change(await screen.findByRole("combobox", { name: /status/i }), {
      target: { value: "inactive" },
    });
    const panel = await openApprovals();
    expect(
      await panel.findByText("Only active users can receive an approval."),
    ).toBeVisible();
    expect(panel.queryByRole("button", { name: "Create approval" })).toBeNull();
    expect(
      fetchMock.mock.calls.some(([, init]) => init?.method === "PUT"),
    ).toBe(false);
  });

  it("only offers backend-supported methods regardless of provider labels", async () => {
    const { state } = mockApprovalAPI();
    state.registrations = [
      {
        ...registration,
        label: "Verified email corporate SSO",
        approval_methods: ["exact_subject", "future_method"],
      },
    ];
    renderPage();
    const panel = await openApprovals();
    await panel.findByRole("option", { name: /Verified email corporate SSO/ });
    selectRegistration(panel);
    expect(panel.queryByRole("option", { name: "Verified email" })).toBeNull();
    expect(panel.getByLabelText("Exact issuer")).toHaveValue(
      registration.issuer,
    );
  });

  it.each([
    [400, "invalid OIDC approval for the active registration"],
    [409, "human already has an OIDC binding"],
  ] as const)(
    "shows the backend's %s decision and refreshes the approval without claiming a pending binding",
    async (status, message) => {
      const { state, fetchMock } = mockApprovalAPI();
      state.writeError = status;
      state.writeMessage = message;
      renderPage();
      const panel = await openApprovals();
      await panel.findByRole("option", { name: /Research SSO/ });
      submitEmail(panel);
      expect(await panel.findByRole("alert")).toHaveTextContent(message);
      expect(panel.queryByText("Awaiting first binding")).toBeNull();
      await waitFor(() =>
        expect(
          fetchMock.mock.calls.filter(
            ([url, init]) => url === path && !init?.method,
          ),
        ).toHaveLength(2),
      );
    },
  );

  it("hides private approval details when the backend denies a write", async () => {
    const { state } = mockApprovalAPI(emailApproval);
    state.writeError = 403;
    renderPage();
    const panel = await openApprovals();
    await panel.findByText("Awaiting first binding");
    fireEvent.click(panel.getByRole("button", { name: "Revoke approval" }));
    fireEvent.click(panel.getByRole("button", { name: "Confirm revoke" }));
    expect(await panel.findByRole("alert")).toHaveTextContent(
      "An active native administrator session is required.",
    );
    expect(panel.queryByText("Awaiting first binding")).toBeNull();
    expect(screen.getByRole("table", { name: "User accounts" })).toBeVisible();
  });

  it("aborts a private read when the administrator loses permission", async () => {
    const { state, fetchMock } = mockApprovalAPI();
    const lateRead = deferred<Response>();
    state.delayedRead = lateRead.promise;
    const client = renderPage();
    await openApprovals();
    await waitFor(() =>
      expect(fetchMock).toHaveBeenCalledWith(
        path,
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      ),
    );
    vi.mocked(getMe).mockResolvedValue({
      auth_mode: "oidc",
      auth_method: "oidc",
      email_verified: null,
      user: { ...admin, id: "current-admin", global_role: "user" },
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Refresh test session" }),
    );
    expect(
      await screen.findByText("Global administrator access is required."),
    ).toBeVisible();
    const signal = fetchMock.mock.calls.find(([url]) => url === path)?.[1]
      ?.signal;
    expect(signal?.aborted).toBe(true);
    await act(async () =>
      lateRead.resolve(Response.json({ data: { approval: emailApproval } })),
    );
    expect(
      client.getQueryData(["oidc-approval", "current-admin", admin.id]),
    ).toBeUndefined();
  });

  it("does not refetch or restore private approvals after a pending mutation outlives its session", async () => {
    const { state, fetchMock } = mockApprovalAPI();
    const lateWrite = deferred<Response>();
    state.delayedWrite = lateWrite.promise;
    const client = renderPage();
    const panel = await openApprovals();
    await panel.findByRole("option", { name: /Research SSO/ });
    submitEmail(panel);
    await waitFor(() =>
      expect(fetchMock).toHaveBeenCalledWith(
        path,
        expect.objectContaining({ method: "PUT" }),
      ),
    );
    vi.mocked(getMe).mockRejectedValue(
      new APIError(401, "authentication required"),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Refresh test session" }),
    );
    await waitFor(() =>
      expect(screen.getByLabelText("Session")).toHaveTextContent(
        "unauthenticated",
      ),
    );
    const calls = fetchMock.mock.calls.length;
    await act(async () =>
      lateWrite.resolve(new Response(null, { status: 204 })),
    );
    expect(fetchMock).toHaveBeenCalledTimes(calls);
    expect(client.getQueriesData({ queryKey: ["oidc-approval"] })).toEqual([]);
    expect(client.getQueriesData({ queryKey: ["oidc-registrations"] })).toEqual(
      [],
    );
  });
});

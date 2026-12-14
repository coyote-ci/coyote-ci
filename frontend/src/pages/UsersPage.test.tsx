import { beforeEach, describe, expect, it, vi } from "vitest";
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
  const { currentUser, authStatus } = useAuth();
  return <output aria-label="Session">{currentUser?.id ?? authStatus}</output>;
}

function renderPage(mode: "oidc" | "header" | "disabled" = "oidc") {
  vi.mocked(getAuthConfig).mockResolvedValue({
    auth_mode: mode,
    login_url: mode === "oidc" ? "/auth/login" : null,
  });
  vi.mocked(getMe).mockResolvedValue({
    auth_mode: mode,
    auth_method: mode === "disabled" ? undefined : mode,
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

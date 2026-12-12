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
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import {
  APIError,
  createServiceAccount,
  disableServiceAccount,
  getServiceAccount,
  grantServiceAccountProject,
  issueServiceAccountCredential,
  listProjects,
  listServiceAccountCredentials,
  listServiceAccounts,
  reactivateServiceAccount,
  removeServiceAccountProject,
  revokeServiceAccountCredential,
  updateServiceAccount,
} from "../api";
import { AuthContext, type AuthContextValue } from "../auth-context";
import type { Project } from "../types/project";
import type {
  IssuedServiceAccountCredential,
  ServiceAccount,
  ServiceAccountCredential,
  ServiceAccountDetail,
  ServiceAccountProjectGrant,
} from "../types/serviceAccount";
import { formatTime } from "../utils/time";
import { ServiceAccountsPage } from "./ServiceAccountsPage";

vi.mock("../api", async () => ({
  ...(await vi.importActual<typeof import("../api")>("../api")),
  createServiceAccount: vi.fn(),
  disableServiceAccount: vi.fn(),
  getServiceAccount: vi.fn(),
  grantServiceAccountProject: vi.fn(),
  issueServiceAccountCredential: vi.fn(),
  listProjects: vi.fn(),
  listServiceAccountCredentials: vi.fn(),
  listServiceAccounts: vi.fn(),
  reactivateServiceAccount: vi.fn(),
  removeServiceAccountProject: vi.fn(),
  revokeServiceAccountCredential: vi.fn(),
  updateServiceAccount: vi.fn(),
}));

const root = "/settings/service-accounts";
const createdAt = "2025-01-01T00:00:00Z";
const lastUsedAt = "2025-01-03T00:00:00Z";
const expiredAt = "2025-01-04T00:00:00Z";
const expiresAt = "2099-01-01T00:00:00Z";
const publisher: ServiceAccount = {
  id: "3bdbd3aa-6a2e-4d60-a894-6505c1b1dde1",
  slug: "publisher",
  display_name: "Publisher",
  description: "Automation for artifacts",
  status: "active",
  created_by_principal_id: "admin-id",
  created_at: createdAt,
  updated_at: createdAt,
};
const inactive: ServiceAccount = {
  ...publisher,
  id: "e9825127-776d-46d0-9fe4-c4acdc8d72cb",
  slug: "archiver",
  display_name: "Archiver",
  status: "inactive",
};
const project: Project = {
  id: "platform-id",
  name: "Platform",
  slug: "platform",
  created_at: createdAt,
  updated_at: createdAt,
};
const available: Project = {
  ...project,
  id: "delivery-id",
  name: "Delivery",
  slug: "shipping-tools",
};
const grant: ServiceAccountProjectGrant = {
  project_id: project.id,
  role: "viewer",
  created_at: createdAt,
  updated_at: createdAt,
};
const detail: ServiceAccountDetail = { ...publisher, project_grants: [grant] };
const oldCredential: ServiceAccountCredential = {
  id: "old-credential",
  service_account_id: publisher.id,
  name: "Old credential",
  display_prefix: "coyote_sa_oldtest",
  scopes: ["artifact:read"],
  issued_by_principal_id: "admin-id",
  created_at: createdAt,
  expires_at: expiresAt,
  last_used_at: lastUsedAt,
  revoked_at: null,
};
const expiredCredential = {
  ...oldCredential,
  id: "expired",
  name: "Expired credential",
  expires_at: expiredAt,
  last_used_at: null,
};
const revokedCredential = {
  ...expiredCredential,
  id: "revoked",
  name: "Revoked credential",
  revoked_at: lastUsedAt,
};
const oneTimeSecret = "coyote_sa_single_use_fixture_not_in_metadata";
const issued: IssuedServiceAccountCredential = {
  credential: {
    ...oldCredential,
    id: "new-credential",
    name: "Replacement",
    display_prefix: "coyote_sa_fixture",
    last_used_at: null,
  },
  secret: oneTimeSecret,
};
const admin: AuthContextValue = {
  currentUser: {
    id: "admin-id",
    email: "admin@example.com",
    global_role: "admin",
  },
  authMode: "oidc",
  authMethod: "oidc",
  authStatus: "authenticated",
  error: null,
  isGlobalAdmin: true,
  loginAvailable: true,
  login: vi.fn(),
  logout: vi.fn(),
  refreshCurrentUser: vi.fn(),
};

function renderPage(path = `${root}/${publisher.id}`) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const router = createMemoryRouter(
    [
      { path: root, element: <ServiceAccountsPage /> },
      { path: `${root}/:id`, element: <ServiceAccountsPage /> },
    ],
    { initialEntries: [path] },
  );
  const view = render(
    <QueryClientProvider client={client}>
      <AuthContext.Provider value={admin}>
        <RouterProvider router={router} />
      </AuthContext.Provider>
    </QueryClientProvider>,
  );
  return { ...view, client, router };
}

function fill(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

function button(name: string) {
  return screen.getByRole("button", { name });
}

function click(name: string) {
  fireEvent.click(button(name));
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((resolvePromise, rejectPromise) => {
    resolve = resolvePromise;
    reject = rejectPromise;
  });
  return { promise, resolve, reject };
}

async function fillIssueForm() {
  await screen.findByLabelText("Credential name");
  fill("Credential name", "  Replacement  ");
  fireEvent.click(screen.getByRole("checkbox", { name: "build:read" }));
}

const copy = vi.fn();

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(listServiceAccounts).mockResolvedValue([publisher, inactive]);
  vi.mocked(getServiceAccount).mockImplementation(async (id) =>
    id === inactive.id ? { ...inactive, project_grants: [] } : detail,
  );
  vi.mocked(listProjects).mockResolvedValue([project, available]);
  vi.mocked(listServiceAccountCredentials).mockResolvedValue([]);
  vi.mocked(issueServiceAccountCredential).mockResolvedValue(issued);
  copy.mockResolvedValue(undefined);
  Object.defineProperty(navigator, "clipboard", {
    configurable: true,
    value: { writeText: copy },
  });
});

afterEach(() => vi.restoreAllMocks());

describe("service account directory and details", () => {
  it("shows account identities and status and links to the UUID details", async () => {
    const { router } = renderPage(root);
    const table = await screen.findByRole("table", {
      name: "Service accounts",
    });
    expect(
      within(table).getByRole("row", { name: /Publisher/ }),
    ).toHaveTextContent("Active");
    expect(
      within(table).getByRole("row", { name: /Archiver/ }),
    ).toHaveTextContent("Inactive");
    fireEvent.click(within(table).getByRole("link", { name: "Publisher" }));
    expect(
      await screen.findByRole("heading", { name: "Publisher" }),
    ).toBeTruthy();
    expect(router.state.location.pathname).toBe(`${root}/${publisher.id}`);
    expect(getServiceAccount).toHaveBeenCalledExactlyOnceWith(publisher.id);
  });

  it("shows loading and then an empty account directory", async () => {
    const response = deferred<ServiceAccount[]>();
    vi.mocked(listServiceAccounts).mockReturnValue(response.promise);
    renderPage(root);
    expect(await screen.findByText("Loading service accounts...")).toBeTruthy();
    await act(async () => response.resolve([]));
    expect(await screen.findByText("No service accounts yet.")).toBeTruthy();
  });

  it.each([
    [
      new APIError(401, "authentication required", "unauthorized"),
      /sign in with an OIDC global administrator/i,
    ],
    [
      new APIError(
        403,
        "an OIDC administrator session is required",
        "forbidden",
      ),
      /active OIDC global administrator session/i,
    ],
    [new Error("offline"), /failed to load service accounts/i],
  ])("renders an actionable directory error for %s", async (error, message) => {
    vi.mocked(listServiceAccounts).mockRejectedValue(error);
    renderPage(root);
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    expect(screen.queryByText("No service accounts yet.")).toBeNull();
  });

  it("validates account input, creates once, and navigates to the returned UUID", async () => {
    const response = deferred<ServiceAccount>();
    vi.mocked(createServiceAccount).mockReturnValue(response.promise);
    const { router } = renderPage(root);
    fill("Slug", "Bad--Slug");
    click("Create service account");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Slug must contain 1 to 63",
    );
    fill("Slug", "artifact-publisher");
    fill("Display name", " ");
    click("Create service account");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Display name must contain 1 to 120",
    );
    fill("Display name", "  Publisher  ");
    fill("Description", "x".repeat(1001));
    click("Create service account");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "at most 1,000 characters",
    );
    expect(createServiceAccount).not.toHaveBeenCalled();
    fill("Description", "Automation");
    const form = button("Create service account").closest("form")!;
    act(() => {
      fireEvent.submit(form);
      fireEvent.submit(form);
    });
    expect(button("Creating...")).toBeDisabled();
    expect(createServiceAccount).toHaveBeenCalledExactlyOnceWith({
      slug: "artifact-publisher",
      display_name: "Publisher",
      description: "Automation",
    });
    await act(async () => response.resolve(publisher));
    expect(
      await screen.findByRole("heading", { name: "Publisher" }),
    ).toBeTruthy();
    expect(router.state.location.pathname).toBe(`${root}/${publisher.id}`);
  });

  it("preserves a create draft and surfaces the server's slug conflict", async () => {
    vi.mocked(createServiceAccount).mockRejectedValue(
      new APIError(409, "service account slug already exists", "conflict"),
    );
    renderPage(root);
    fill("Slug", publisher.slug);
    fill("Display name", publisher.display_name);
    click("Create service account");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "service account slug already exists",
    );
    expect(screen.getByLabelText("Slug")).toHaveValue(publisher.slug);
    expect(createServiceAccount).toHaveBeenCalledExactlyOnceWith({
      slug: publisher.slug,
      display_name: publisher.display_name,
    });
  });

  it("loads detail and does not mount secondary queries when detail fails", async () => {
    const response = deferred<ServiceAccountDetail>();
    vi.mocked(getServiceAccount).mockReturnValue(response.promise);
    renderPage();
    expect(await screen.findByText("Loading service account...")).toBeTruthy();
    await act(async () =>
      response.reject(
        new APIError(404, "service account was not found", "not_found"),
      ),
    );
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "service account was not found",
    );
    expect(listProjects).not.toHaveBeenCalled();
    expect(listServiceAccountCredentials).not.toHaveBeenCalled();
  });

  it("keeps slug read-only and patches only changed metadata, including null to clear", async () => {
    let account = detail;
    vi.mocked(getServiceAccount).mockImplementation(async () => account);
    vi.mocked(updateServiceAccount).mockImplementation(async (_id, patch) => {
      account = { ...account, ...patch };
      return account;
    });
    renderPage();
    const slug = await screen.findByLabelText("Slug");
    expect(slug).toHaveValue(publisher.slug);
    expect(slug).toHaveAttribute("readonly");
    click("Save details");
    expect(updateServiceAccount).not.toHaveBeenCalled();
    fill("Description", "");
    click("Save details");
    await waitFor(() =>
      expect(updateServiceAccount).toHaveBeenNthCalledWith(1, publisher.id, {
        description: null,
      }),
    );
    await waitFor(() => expect(button("Save details")).toBeEnabled());
    expect(screen.getByLabelText("Description")).toHaveValue("");
    click("Save details");
    expect(updateServiceAccount).toHaveBeenCalledTimes(1);
    fill("Display name", "  Revised  ");
    click("Save details");
    expect(
      await screen.findByRole("heading", { name: "Revised" }),
    ).toBeTruthy();
    expect(updateServiceAccount).toHaveBeenNthCalledWith(2, publisher.id, {
      display_name: "Revised",
    });
  });

  it("filters projects by name or slug, excludes existing grants, and confirms removal", async () => {
    const addedGrant = { ...grant, project_id: available.id };
    vi.mocked(getServiceAccount)
      .mockResolvedValueOnce(detail)
      .mockResolvedValueOnce({ ...detail, project_grants: [grant, addedGrant] })
      .mockResolvedValueOnce({ ...detail, project_grants: [grant] });
    vi.mocked(grantServiceAccountProject).mockResolvedValue(addedGrant);
    renderPage();
    const select = await screen.findByRole("combobox", { name: "Project" });
    expect(
      within(select).queryByRole("option", { name: /platform/i }),
    ).toBeNull();
    fill("Find a project", "no match");
    expect(select).toBeDisabled();
    fill("Find a project", "delivery");
    expect(
      within(select).getByRole("option", { name: "Delivery (shipping-tools)" }),
    ).toBeTruthy();
    fill("Find a project", "shipping-tools");
    fill("Project", available.id);
    click("Grant viewer access");
    expect(await screen.findByRole("link", { name: "Delivery" })).toBeTruthy();
    expect(grantServiceAccountProject).toHaveBeenCalledExactlyOnceWith(
      publisher.id,
      available.id,
      { role: "viewer" },
    );
    click("Remove viewer grant for Delivery");
    expect(screen.getByText("Remove viewer access to Delivery?")).toBeTruthy();
    click("Cancel");
    expect(removeServiceAccountProject).not.toHaveBeenCalled();
    click("Remove viewer grant for Delivery");
    click("Confirm removal");
    await waitFor(() =>
      expect(screen.queryByRole("link", { name: "Delivery" })).toBeNull(),
    );
    expect(removeServiceAccountProject).toHaveBeenCalledExactlyOnceWith(
      publisher.id,
      available.id,
    );
  });

  it("can inspect and remove grants by project ID when the directory fails", async () => {
    vi.mocked(listProjects).mockRejectedValue(new Error("offline"));
    vi.mocked(getServiceAccount)
      .mockResolvedValueOnce(detail)
      .mockResolvedValueOnce({ ...detail, project_grants: [] });
    renderPage();
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Project directory unavailable",
    );
    expect(screen.getByText(project.id)).toBeTruthy();
    expect(screen.queryByRole("combobox", { name: "Project" })).toBeNull();
    click(`Remove viewer grant for ${project.id}`);
    click("Confirm removal");
    expect(await screen.findByText("No project grants yet.")).toBeTruthy();
    expect(removeServiceAccountProject).toHaveBeenCalledExactlyOnceWith(
      publisher.id,
      project.id,
    );
  });

  it("confirms both lifecycle actions and refreshes account and credential metadata", async () => {
    let account = detail;
    let credentials = [oldCredential];
    vi.mocked(getServiceAccount).mockImplementation(async () => account);
    vi.mocked(disableServiceAccount).mockImplementation(async () => {
      account = { ...account, status: "inactive" };
      credentials = [{ ...oldCredential, revoked_at: lastUsedAt }];
      return account;
    });
    vi.mocked(reactivateServiceAccount).mockImplementation(async () => {
      account = { ...account, status: "active" };
      return account;
    });
    vi.mocked(listServiceAccountCredentials).mockImplementation(
      async () => credentials,
    );
    renderPage();
    await screen.findByText("Unexpired");
    click("Disable account");
    expect(
      screen.getByText(
        /permanently revokes all existing credentials and retains project grants/i,
      ),
    ).toHaveTextContent("Reactivation will not restore previous credentials.");
    click("Cancel");
    expect(disableServiceAccount).not.toHaveBeenCalled();
    click("Disable account");
    vi.mocked(getServiceAccount).mockClear();
    vi.mocked(listServiceAccountCredentials).mockClear();
    click("Confirm disable");
    expect(await screen.findByText("Inactive")).toBeTruthy();
    expect(await screen.findByText("Revoked", { selector: "td" })).toBeTruthy();
    expect(getServiceAccount).toHaveBeenCalledWith(publisher.id);
    expect(listServiceAccountCredentials).toHaveBeenCalledWith(publisher.id);
    expect(screen.getByRole("link", { name: project.name })).toBeTruthy();
    expect(
      screen.queryByRole("button", { name: "Issue credential" }),
    ).toBeNull();
    click("Reactivate account");
    expect(
      screen.getByText(
        /issue new credentials before this account can authenticate again/i,
      ),
    ).toHaveTextContent("Reactivation will not restore previous credentials.");
    vi.mocked(getServiceAccount).mockClear();
    vi.mocked(listServiceAccountCredentials).mockClear();
    click("Confirm reactivation");
    expect(await screen.findByText("Active")).toBeTruthy();
    expect(button("Issue credential")).toBeEnabled();
    expect(screen.getByText("Revoked", { selector: "td" })).toBeTruthy();
    expect(disableServiceAccount).toHaveBeenCalledExactlyOnceWith(publisher.id);
    expect(reactivateServiceAccount).toHaveBeenCalledExactlyOnceWith(
      publisher.id,
    );
    expect(getServiceAccount).toHaveBeenCalledWith(publisher.id);
    expect(listServiceAccountCredentials).toHaveBeenCalledWith(publisher.id);
  });
});

describe("service account credentials", () => {
  it("derives status in order and can revoke an expired credential on an inactive account", async () => {
    const confirm = vi
      .spyOn(window, "confirm")
      .mockReturnValueOnce(false)
      .mockReturnValue(true);
    vi.mocked(listServiceAccountCredentials)
      .mockResolvedValueOnce([
        oldCredential,
        expiredCredential,
        revokedCredential,
      ])
      .mockResolvedValue([
        oldCredential,
        { ...expiredCredential, revoked_at: lastUsedAt },
        revokedCredential,
      ]);
    renderPage(`${root}/${inactive.id}`);
    const table = await screen.findByRole("table", {
      name: "Service account credentials",
    });
    const old = within(table).getByRole("row", { name: /Old credential/ });
    expect(old).toHaveTextContent("Unexpired");
    expect(old).toHaveTextContent(oldCredential.display_prefix);
    expect(old).toHaveTextContent("artifact:read");
    for (const timestamp of [createdAt, expiresAt, lastUsedAt])
      expect(old).toHaveTextContent(formatTime(timestamp));
    const expired = within(table).getByRole("row", {
      name: /Expired credential/,
    });
    expect(expired).toHaveTextContent("Expired");
    expect(expired).toHaveTextContent("Never");
    const revoked = within(table).getByRole("row", {
      name: /Revoked credential/,
    });
    expect(revoked).toHaveTextContent(formatTime(lastUsedAt));
    expect(within(revoked).queryByRole("button")).toBeNull();
    expect(
      screen.queryByRole("button", { name: "Issue credential" }),
    ).toBeNull();
    click("Revoke Expired credential");
    expect(confirm).toHaveBeenCalledWith(
      expect.stringContaining("Expired credential"),
    );
    expect(revokeServiceAccountCredential).not.toHaveBeenCalled();
    click("Revoke Expired credential");
    await waitFor(() =>
      expect(within(expired).queryByRole("button")).toBeNull(),
    );
    expect(revokeServiceAccountCredential).toHaveBeenCalledExactlyOnceWith(
      inactive.id,
      expiredCredential.id,
    );
  });

  it("shows credential loading, empty and fetch failure states", async () => {
    const response = deferred<ServiceAccountCredential[]>();
    vi.mocked(listServiceAccountCredentials).mockReturnValue(response.promise);
    const { client } = renderPage();
    expect(await screen.findByText("Loading credentials...")).toBeTruthy();
    await act(async () => response.resolve([]));
    expect(await screen.findByText("No credentials yet.")).toBeTruthy();
    vi.mocked(listServiceAccountCredentials).mockRejectedValue(
      new Error("offline"),
    );
    await act(async () => {
      await client.invalidateQueries({
        queryKey: ["service-accounts", publisher.id, "credentials"],
      });
    });
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Failed to load credentials.",
    );
  });

  it("issues once with server defaults, supports overlap, and reveals only outside caches", async () => {
    const response = deferred<IssuedServiceAccountCredential>();
    vi.mocked(issueServiceAccountCredential).mockReturnValue(response.promise);
    vi.mocked(listServiceAccountCredentials)
      .mockResolvedValueOnce([oldCredential])
      .mockResolvedValue([oldCredential, issued.credential]);
    const { client } = renderPage();
    await fillIssueForm();
    expect(screen.getByLabelText("Expiration")).toHaveDisplayValue(
      "Use server default",
    );
    const form = button("Issue credential").closest("form")!;
    act(() => {
      fireEvent.submit(form);
      fireEvent.submit(form);
    });
    expect(button("Issuing...")).toBeDisabled();
    expect(issueServiceAccountCredential).toHaveBeenCalledExactlyOnceWith(
      publisher.id,
      { name: "Replacement", scopes: ["build:read"] },
    );
    expect(screen.queryByDisplayValue(oneTimeSecret)).toBeNull();
    await act(async () => response.resolve(issued));
    const secret = await screen.findByDisplayValue(oneTimeSecret);
    expect(secret).toHaveAttribute("readonly");
    expect(screen.getByText(`Expires ${formatTime(expiresAt)}.`)).toBeTruthy();
    expect(
      screen.getByText(
        /cannot be recovered after you dismiss this panel or navigate away/,
      ),
    ).toBeTruthy();
    const credentials = await screen.findByRole("table", {
      name: "Service account credentials",
    });
    expect(await within(credentials).findAllByText("Unexpired")).toHaveLength(
      2,
    );
    expect(revokeServiceAccountCredential).not.toHaveBeenCalled();
    expect(
      JSON.stringify(
        client
          .getQueryCache()
          .getAll()
          .map((query) => query.state),
      ),
    ).not.toContain(oneTimeSecret);
    expect(client.getMutationCache().getAll()).toHaveLength(0);
    expect(JSON.stringify(localStorage)).not.toContain(oneTimeSecret);
    expect(JSON.stringify(sessionStorage)).not.toContain(oneTimeSecret);
    click("Copy credential");
    expect(await screen.findByText("Credential copied.")).toBeTruthy();
    expect(copy).toHaveBeenCalledExactlyOnceWith(oneTimeSecret);
    click("Done");
    expect(screen.queryByDisplayValue(oneTimeSecret)).toBeNull();
    expect(button("Issue credential")).toBeEnabled();
  });

  it("validates credential inputs, sends explicit local time as RFC 3339, and preserves server validation", async () => {
    vi.mocked(issueServiceAccountCredential).mockRejectedValueOnce(
      new APIError(
        400,
        "credential expiration must be in the future and within the configured maximum lifetime",
        "invalid_request",
      ),
    );
    renderPage();
    await screen.findByLabelText("Credential name");
    fill("Credential name", "x".repeat(121));
    click("Issue credential");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Credential name must contain 1 to 120",
    );
    fill("Credential name", "Replacement");
    click("Issue credential");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Select at least one credential scope.",
    );
    fireEvent.click(screen.getByRole("checkbox", { name: "build:read" }));
    fireEvent.click(screen.getByRole("checkbox", { name: "artifact:read" }));
    fill("Expiration", "explicit");
    click("Issue credential");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "valid, unambiguous local date and time",
    );
    fill("Expiration (local time)", "2000-01-01T12:45");
    click("Issue credential");
    expect(screen.getByRole("alert")).toHaveTextContent("in the future");
    expect(issueServiceAccountCredential).not.toHaveBeenCalled();
    const explicit = "2098-08-01T12:45";
    fill("Expiration (local time)", explicit);
    click("Issue credential");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "within the configured maximum lifetime",
    );
    expect(issueServiceAccountCredential).toHaveBeenCalledExactlyOnceWith(
      publisher.id,
      {
        name: "Replacement",
        scopes: ["build:read", "artifact:read"],
        expires_at: new Date(explicit).toISOString(),
      },
    );
  });

  it("allows manual selection when the clipboard rejects and clears the reveal on account change", async () => {
    copy.mockRejectedValue(new Error("clipboard denied"));
    const { router } = renderPage();
    await fillIssueForm();
    click("Issue credential");
    const secret =
      await screen.findByDisplayValue<HTMLTextAreaElement>(oneTimeSecret);
    click("Copy credential");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Select and copy the secret manually.",
    );
    expect(secret).toHaveFocus();
    expect(secret.selectionStart).toBe(0);
    expect(secret.selectionEnd).toBe(oneTimeSecret.length);
    await act(() => router.navigate(`${root}/${inactive.id}`));
    expect(
      await screen.findByRole("heading", { name: "Archiver" }),
    ).toBeTruthy();
    expect(screen.queryByDisplayValue(oneTimeSecret)).toBeNull();
  });

  it.each(["unmount", "account change"])(
    "ignores a late issuance response after %s",
    async (departure) => {
      const response = deferred<IssuedServiceAccountCredential>();
      vi.mocked(issueServiceAccountCredential).mockReturnValue(
        response.promise,
      );
      const { client, router, unmount } = renderPage();
      await fillIssueForm();
      click("Issue credential");
      expect(issueServiceAccountCredential).toHaveBeenCalledTimes(1);
      if (departure === "unmount") unmount();
      else await act(() => router.navigate(`${root}/${inactive.id}`));
      await act(async () => response.resolve(issued));
      expect(screen.queryByDisplayValue(oneTimeSecret)).toBeNull();
      expect(
        JSON.stringify(
          client
            .getQueryCache()
            .getAll()
            .map((query) => query.state),
        ),
      ).not.toContain(oneTimeSecret);
      expect(client.getMutationCache().getAll()).toHaveLength(0);
    },
  );

  it("refreshes metadata on an ambiguous failure without leaking the failure body or retrying", async () => {
    vi.mocked(issueServiceAccountCredential).mockRejectedValue(
      new Error(oneTimeSecret),
    );
    vi.mocked(listServiceAccountCredentials)
      .mockResolvedValueOnce([])
      .mockResolvedValue([issued.credential]);
    renderPage();
    await fillIssueForm();
    click("Issue credential");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "revoke any unexpected new credential before retrying",
    );
    expect(
      await screen.findByText(issued.credential.display_prefix),
    ).toBeTruthy();
    expect(screen.queryByDisplayValue(oneTimeSecret)).toBeNull();
    expect(screen.queryByText(oneTimeSecret)).toBeNull();
    expect(issueServiceAccountCredential).toHaveBeenCalledTimes(1);
  });

  it("treats only the specific configuration conflict as instance-wide issuance unavailable", async () => {
    vi.mocked(issueServiceAccountCredential)
      .mockRejectedValueOnce(
        new APIError(409, "service account is inactive", "conflict"),
      )
      .mockRejectedValueOnce(
        new APIError(
          409,
          "service account credential issuance is disabled",
          "conflict",
        ),
      );
    vi.mocked(listServiceAccountCredentials)
      .mockResolvedValueOnce([oldCredential])
      .mockResolvedValue([]);
    vi.spyOn(window, "confirm").mockReturnValue(true);
    renderPage();
    await fillIssueForm();
    click("Issue credential");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "service account is inactive",
    );
    expect(button("Issue credential")).toBeEnabled();
    click("Issue credential");
    expect(
      await screen.findByText(
        "Machine credential issuance is disabled by instance configuration.",
      ),
    ).toBeTruthy();
    expect(
      screen.queryByRole("button", { name: "Issue credential" }),
    ).toBeNull();
    expect(button("Save details")).toBeEnabled();
    expect(button("Disable account")).toBeEnabled();
    expect(
      screen.getByRole("table", { name: "Project viewer grants" }),
    ).toBeTruthy();
    click("Revoke Old credential");
    expect(await screen.findByText("No credentials yet.")).toBeTruthy();
    expect(revokeServiceAccountCredential).toHaveBeenCalledExactlyOnceWith(
      publisher.id,
      oldCredential.id,
    );
    click("Retry issuance");
    expect(button("Issue credential")).toBeEnabled();
    expect(issueServiceAccountCredential).toHaveBeenCalledTimes(2);
    await fillIssueForm();
    click("Issue credential");
    expect(await screen.findByDisplayValue(oneTimeSecret)).toBeTruthy();
  });

  it("gives origin-specific guidance on authorization failure without revealing a secret", async () => {
    vi.mocked(issueServiceAccountCredential).mockRejectedValue(
      new APIError(403, "same-origin request required", "forbidden"),
    );
    renderPage();
    await fillIssueForm();
    click("Issue credential");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "configured OIDC browser origin",
    );
    expect(screen.queryByDisplayValue(oneTimeSecret)).toBeNull();
  });
});

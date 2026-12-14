import { Fragment, StrictMode } from "react";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { APIError, listProjects } from "../api";
import * as directory from "../api/directoryClient";
import {
  AuthContext,
  retireAuthCacheSession,
  type AuthContextValue,
} from "../auth-context";
import type { DirectoryMapping, DirectoryMappings } from "../types/directory";
import { formatTime } from "../utils/time";
import { DirectoryGroupsPage } from "./DirectoryGroupsPage";

vi.mock("../api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api")>()),
  listProjects: vi.fn(),
}));
vi.mock("../api/directoryClient", () => ({
  listDirectoryMappings: vi.fn(),
  createDirectoryMapping: vi.fn(),
  updateDirectoryMapping: vi.fn(),
  deleteDirectoryMapping: vi.fn(),
  getDirectoryProvenance: vi.fn(),
  getDirectoryStatus: vi.fn(),
}));

const principal = "58d23cd2-18c0-4ccc-872d-0a68939c8e51";
const otherPrincipal = "58d23cd2-18c0-4ccc-872d-0a68939c8e52";
const project = {
  id: "project-1",
  slug: "atlas",
  name: "Atlas",
  created_at: "",
  updated_at: "",
};
const mapping: DirectoryMapping = {
  id: "mapping-1",
  project_id: project.id,
  group_id: "external-group",
  role: "viewer",
  revision: 3,
};
const list = vi.mocked(directory.listDirectoryMappings);
const provenance = vi.mocked(directory.getDirectoryProvenance);
const status = vi.mocked(directory.getDirectoryStatus);
const create = vi.mocked(directory.createDirectoryMapping);
const update = vi.mocked(directory.updateDirectoryMapping);
const remove = vi.mocked(directory.deleteDirectoryMapping);
const auth: AuthContextValue = {
  authMode: "oidc",
  authMethod: "oidc",
  authStatus: "authenticated",
  currentUser: {
    id: "first-admin",
    email: "admin@example.com",
    global_role: "admin",
    status: "active",
  },
  isGlobalAdmin: true,
  loginAvailable: true,
  error: null,
  login: vi.fn(),
  logout: vi.fn(),
  refreshCurrentUser: vi.fn(),
};

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(listProjects).mockResolvedValue([project]);
  list.mockResolvedValue({ enabled: true, mappings: [mapping] });
  provenance.mockResolvedValue({ enabled: true });
  status.mockResolvedValue({ state: "unconfirmed", in_progress: false });
});

afterEach(() => vi.restoreAllMocks());

function renderPage(initial = auth, strict = false) {
  const client = new QueryClient();
  const Mode = strict ? StrictMode : Fragment;
  function tree(value: AuthContextValue) {
    return (
      <Mode>
        <QueryClientProvider client={client}>
          <AuthContext.Provider value={value}>
            <DirectoryGroupsPage />
          </AuthContext.Provider>
        </QueryClientProvider>
      </Mode>
    );
  }
  const view = render(tree(initial));
  return {
    client,
    setAuth: (value: AuthContextValue) => view.rerender(tree(value)),
  };
}

function deferred<Result>() {
  let resolve!: (value: Result) => void;
  const promise = new Promise<Result>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

function changeField(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

function click(name: string) {
  fireEvent.click(screen.getByRole("button", { name }));
}

async function fillMapping() {
  await screen.findByRole("button", { name: "Create mapping" });
  changeField("Immutable external group ID", "new-group");
  changeField("Mapping project", project.id);
}

async function inspect(id = principal, mappingID = "") {
  await screen.findByRole("button", { name: "Inspect permissions" });
  changeField("Inspection project", project.id);
  changeField("Local principal ID", id);
  if (mappingID) changeField("Mapping on this page (optional)", mappingID);
  click("Inspect permissions");
}

it("loads the directory under Strict Mode effect replay", async () => {
  renderPage(auth, true);
  expect(await screen.findByText(mapping.group_id)).toBeVisible();
});

it("shows loading, then creates, updates, and confirms deletion using authoritative revisions", async () => {
  const created = {
    ...mapping,
    id: "mapping-2",
    group_id: "new-group",
    revision: 1,
  };
  const updated = { ...created, role: "maintainer", revision: 2 } as const;
  let page: DirectoryMappings = { enabled: true, mappings: [] };
  list.mockImplementation(async () => page);
  create.mockImplementation(async () => {
    page = { ...page, mappings: [created] };
    return created;
  });
  update.mockImplementation(async () => {
    page = { ...page, mappings: [updated] };
    return updated;
  });
  remove.mockImplementation(async () => {
    page = { ...page, mappings: [] };
  });
  const confirm = vi
    .spyOn(window, "confirm")
    .mockReturnValueOnce(false)
    .mockReturnValueOnce(true);
  renderPage();
  expect(screen.getByText("Loading directory mappings...")).toBeVisible();
  await fillMapping();
  const roles = within(screen.getByLabelText("New mapping role")).getAllByRole(
    "option",
  );
  expect(roles.map((option) => option.textContent)).toEqual([
    "Viewer",
    "Maintainer",
  ]);
  click("Create mapping");
  const control = await screen.findByLabelText("Mapped role for new-group");
  expect(create).toHaveBeenCalledExactlyOnceWith({
    group_id: "new-group",
    project_id: project.id,
    role: "viewer",
  });
  expect(
    within(control).queryByRole("option", { name: /owner|administrator/i }),
  ).toBeNull();
  click("Save role for new-group");
  expect(update).not.toHaveBeenCalled();
  changeField("Mapped role for new-group", "maintainer");
  click("Save role for new-group");
  await waitFor(() =>
    expect(screen.getByLabelText("Mapped role for new-group")).not.toBe(
      control,
    ),
  );
  expect(update).toHaveBeenCalledExactlyOnceWith(created.id, {
    role: "maintainer",
    revision: 1,
  });
  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: "Remove mapping for new-group" }),
    ).toBeEnabled(),
  );
  click("Remove mapping for new-group");
  expect(remove).not.toHaveBeenCalled();
  click("Remove mapping for new-group");
  expect(confirm).toHaveBeenLastCalledWith(
    expect.stringContaining("does not remove independent manual grants"),
  );
  expect(remove).toHaveBeenCalledExactlyOnceWith(created.id, 2);
  expect(
    await screen.findByText("No directory mappings on this page."),
  ).toBeVisible();
});

it("uses only the server cursor, keeps one mapping page visible, and goes back", async () => {
  list.mockImplementation(async (after) =>
    after
      ? {
          enabled: true,
          mappings: [{ ...mapping, id: "second", group_id: "second-group" }],
        }
      : { enabled: true, mappings: [mapping], next_after: "cursor" },
  );
  renderPage();
  await screen.findByText(mapping.group_id);
  expect(screen.getByRole("button", { name: "Previous page" })).toBeDisabled();
  click("Next page");
  expect(await screen.findByText("second-group")).toBeVisible();
  expect(screen.queryByText(mapping.group_id)).toBeNull();
  expect(list).toHaveBeenLastCalledWith("cursor", expect.any(AbortSignal));
  expect(screen.getByRole("button", { name: "Next page" })).toBeDisabled();
  click("Previous page");
  await screen.findByText(mapping.group_id);
  expect(list).toHaveBeenLastCalledWith("", expect.any(AbortSignal));
});

it.each(["update", "delete"])(
  "refreshes on a %s revision conflict without replaying it",
  async (operation) => {
    const conflict = async () => {
      list.mockResolvedValue({
        enabled: true,
        mappings: [{ ...mapping, revision: 9 }],
      });
      throw new APIError(409, "conflict", "mapping_conflict");
    };
    update.mockImplementationOnce(conflict);
    remove
      .mockImplementationOnce(conflict)
      .mockImplementationOnce(async () => undefined);
    vi.spyOn(window, "confirm").mockReturnValue(true);
    renderPage();
    await screen.findByText(mapping.group_id);
    const control = screen.getByLabelText("Mapped role for external-group");
    if (operation === "update") {
      changeField("Mapped role for external-group", "maintainer");
      click("Save role for external-group");
    } else {
      click("Remove mapping for external-group");
    }
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "mapping changed or was removed",
    );
    await waitFor(() =>
      expect(screen.getByLabelText("Mapped role for external-group")).not.toBe(
        control,
      ),
    );
    expect(update).toHaveBeenCalledTimes(operation === "update" ? 1 : 0);
    expect(remove).toHaveBeenCalledTimes(operation === "delete" ? 1 : 0);
    if (operation === "update") remove.mockResolvedValueOnce(undefined);
    await waitFor(() =>
      expect(
        screen.getByRole("button", {
          name: "Remove mapping for external-group",
        }),
      ).toBeEnabled(),
    );
    click("Remove mapping for external-group");
    expect(remove).toHaveBeenLastCalledWith(mapping.id, 9);
  },
);

it("refreshes duplicate creation conflicts and hides edits when integration becomes disabled", async () => {
  create.mockRejectedValueOnce(
    new APIError(409, "duplicate", "mapping_conflict"),
  );
  create.mockImplementationOnce(async () => {
    list.mockResolvedValue({ enabled: false, mappings: [] });
    throw new APIError(503, "disabled", "directory_disabled");
  });
  renderPage();
  await fillMapping();
  click("Create mapping");
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "already have a mapping",
  );
  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: "Create mapping" }),
    ).toBeEnabled(),
  );
  click("Create mapping");
  await waitFor(() =>
    expect(screen.queryByRole("button", { name: "Create mapping" })).toBeNull(),
  );
  expect(screen.getByRole("status")).toHaveTextContent(
    "Directory integration is disabled",
  );
  provenance.mockResolvedValue({ enabled: false, manual_role: "owner" });
  await inspect();
  expect(
    await screen.findByText("Unavailable: directory integration is disabled."),
  ).toBeVisible();
  expect(screen.getByText("owner")).toBeVisible();
  expect(status).not.toHaveBeenCalled();
});

it("shows current grant sources and marks missing evidence as unconfirmed, not absent", async () => {
  const timestamp = "2026-12-14T12:01:00Z";
  provenance.mockResolvedValueOnce({
    enabled: true,
    manual_role: "viewer",
    directory_role: "maintainer",
  });
  status.mockResolvedValueOnce({
    state: "stale",
    observed_at: timestamp,
    expires_at: timestamp,
    next_attempt_at: timestamp,
    in_progress: true,
  });
  renderPage();
  await screen.findByText(mapping.group_id);
  await inspect("bad-id");
  expect(screen.getByRole("alert")).toHaveTextContent("canonical UUID");
  expect(provenance).not.toHaveBeenCalled();
  await inspect(principal, mapping.id);
  expect(
    await screen.findByText("Evidence is stale; it has not yet expired."),
  ).toBeVisible();
  expect(screen.getAllByText(formatTime(timestamp))).toHaveLength(3);
  expect(screen.getByText("In progress")).toBeVisible();
  expect(screen.getByText("Manual role").nextElementSibling).toHaveTextContent(
    "viewer",
  );
  expect(
    screen.getByText("Directory-derived role").nextElementSibling,
  ).toHaveTextContent("maintainer");
  expect(screen.getByText(/Not determined here/)).toBeVisible();
  expect(status).toHaveBeenLastCalledWith(
    mapping.id,
    principal,
    expect.any(AbortSignal),
  );
  await inspect(otherPrincipal, mapping.id);
  expect(
    await screen.findByText("Membership evidence has not been confirmed."),
  ).toBeVisible();
  expect(screen.getAllByText("Not reported")).toHaveLength(2);
  expect(screen.getByText(/membership may be unconfirmed/)).toBeVisible();
  expect(provenance).toHaveBeenLastCalledWith(
    project.id,
    otherPrincipal,
    expect.any(AbortSignal),
  );
});

it("reports read failures without showing old evidence, and can retry each read", async () => {
  list.mockRejectedValueOnce(new APIError(503, "unavailable"));
  vi.mocked(listProjects).mockRejectedValueOnce(new Error("offline"));
  provenance.mockRejectedValueOnce(new Error("offline"));
  status.mockRejectedValueOnce(new APIError(404, "not found"));
  renderPage();
  expect(
    await screen.findByText(
      "The directory service is temporarily unavailable.",
    ),
  ).toBeVisible();
  expect(await screen.findByText("Could not load projects.")).toBeVisible();
  click("Retry mappings");
  click("Retry projects");
  await screen.findByText(mapping.group_id);
  await inspect(principal, mapping.id);
  expect(
    await screen.findByText("Could not inspect project grant sources."),
  ).toBeVisible();
  expect(
    await screen.findByText("The mapping or project is no longer available."),
  ).toBeVisible();
  expect(screen.queryByText(/No directory role reported/)).toBeNull();
  click("Inspect permissions");
  expect(
    await screen.findByText("Membership evidence has not been confirmed."),
  ).toBeVisible();
});

it("removes all private UI and cache data on server permission loss", async () => {
  provenance.mockRejectedValueOnce(new APIError(403, "forbidden"));
  const { client } = renderPage();
  await screen.findByText(mapping.group_id);
  await inspect();
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "active native OIDC global administrator",
  );
  expect(screen.queryByText(mapping.group_id)).toBeNull();
  expect(screen.queryByRole("button", { name: "Create mapping" })).toBeNull();
  expect(client.getQueriesData({ queryKey: ["directory-admin"] })).toEqual([]);
});

it("does not refresh or repopulate private data when a retired session's mutation completes", async () => {
  const completion = deferred<DirectoryMapping>();
  create.mockReturnValueOnce(completion.promise);
  const { client, setAuth } = renderPage();
  await fillMapping();
  click("Create mapping");
  expect(create).toHaveBeenCalledOnce();
  retireAuthCacheSession(client);
  client.removeQueries({ queryKey: ["directory-admin"] });
  list.mockResolvedValue({
    enabled: true,
    mappings: [{ ...mapping, group_id: "second-admin-group" }],
  });
  setAuth({
    ...auth,
    currentUser: { ...auth.currentUser!, id: "second-admin" },
  });
  await screen.findByText("second-admin-group");
  const requests = list.mock.calls.length;
  await act(async () => completion.resolve(mapping));
  expect(list).toHaveBeenCalledTimes(requests);
  expect(
    client.getQueriesData({ queryKey: ["directory-admin", "first-admin"] }),
  ).toEqual([]);
  expect(screen.queryByText(mapping.group_id)).toBeNull();
});

it("ignores late private reads and purges the scoped cache when permission is lost locally", async () => {
  const completion = deferred<DirectoryMappings>();
  list.mockReturnValue(completion.promise);
  const { client, setAuth } = renderPage();
  await waitFor(() => expect(list).toHaveBeenCalled());
  setAuth({ ...auth, isGlobalAdmin: false });
  await act(async () =>
    completion.resolve({ enabled: true, mappings: [mapping] }),
  );
  expect(screen.getByRole("alert")).toHaveTextContent(
    "active native OIDC global administrator",
  );
  expect(screen.queryByText(mapping.group_id)).toBeNull();
  expect(client.getQueriesData({ queryKey: ["directory-admin"] })).toEqual([]);
});

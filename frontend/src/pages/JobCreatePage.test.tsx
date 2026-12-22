import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { JobCreatePage } from "./JobCreatePage";
import {
  APIError,
  createJob,
  discoverProjectSCMRepositories,
  listProjects,
  listProjectSCMConnections,
  listSourceCredentials,
} from "../api";
import { retireAuthCacheSession } from "../auth-context";

const connection = {
  connection_id: "connection-1",
  display_name: "Platform GitHub",
  provider: "github",
  web_base_url: "https://github.com",
};
const secondConnection = {
  ...connection,
  connection_id: "connection-2",
  display_name: "Release GitHub",
};
const privateRepository = {
  connection_id: connection.connection_id,
  provider_repository_id: "101",
  full_name: "example/backend",
  name: "backend",
  owner: "example",
  web_url: "https://github.com/example/backend",
  default_branch: "trunk",
  private: true,
  archived: true,
  disabled: false,
};
const disabledRepository = {
  ...privateRepository,
  provider_repository_id: "102",
  full_name: "example/disabled",
  disabled: true,
};
const repositoryWithoutDefault = {
  ...privateRepository,
  provider_repository_id: "103",
  full_name: "example/no-default",
  default_branch: null,
};

const navigateMock = vi.fn();

vi.mock("react-router-dom", async () => {
  const actual =
    await vi.importActual<typeof import("react-router-dom")>(
      "react-router-dom",
    );
  return {
    ...actual,
    useNavigate: () => navigateMock,
  };
});

vi.mock("../auth-context", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../auth-context")>()),
  useAuth: () => ({
    authStatus: "authenticated",
    currentUser: { id: "maintainer" },
  }),
}));

vi.mock("../api", async (importOriginal) => ({
  APIError: (await importOriginal<typeof import("../api")>()).APIError,
  createJob: vi.fn(),
  discoverProjectSCMRepositories: vi.fn(),
  listProjects: vi.fn(),
  listProjectSCMConnections: vi.fn(),
  listSourceCredentials: vi.fn(),
}));

function renderPage(initialEntries: string[] = ["/"]) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });

  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={initialEntries}>
        <JobCreatePage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return queryClient;
}

function changeField(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

function clickButton(name: string) {
  fireEvent.click(screen.getByRole("button", { name }));
}

function deferred<Value>() {
  let resolve!: (value: Value) => void;
  const promise = new Promise<Value>((complete) => {
    resolve = complete;
  });
  return { promise, resolve };
}

describe("JobCreatePage", () => {
  const mockedCreateJob = vi.mocked(createJob);
  const mockedListProjects = vi.mocked(listProjects);
  const mockedConnections = vi.mocked(listProjectSCMConnections);
  const mockedRepositories = vi.mocked(discoverProjectSCMRepositories);
  const mockedListSourceCredentials = vi.mocked(listSourceCredentials);

  beforeEach(() => {
    vi.resetAllMocks();
    mockedConnections.mockResolvedValue({
      items: [connection],
      next_page: null,
    });
    mockedRepositories.mockResolvedValue({
      items: [privateRepository],
      next_page: null,
    });
    mockedListProjects.mockResolvedValue([
      {
        id: "project-1",
        name: "Platform",
        slug: "platform",
        description: "Core platform pipelines",
        created_at: "2026-03-30T00:00:00Z",
        updated_at: "2026-03-30T00:00:00Z",
      },
    ]);
    mockedListSourceCredentials.mockResolvedValue([
      {
        id: "cred-1",
        name: "github-bot",
        kind: "https_token",
        username: "x-access-token",
        secret_ref: "COYOTE_TOKEN",
        created_at: "2026-03-30T00:00:00Z",
        updated_at: "2026-03-30T00:00:00Z",
      },
    ]);
    mockedCreateJob.mockResolvedValue({
      id: "job-1",
      project_id: "project-1",
      name: "backend-ci",
      priority: 5,
      repository_url: "https://github.com/example/backend.git",
      default_ref: "main",
      push_enabled: false,
      pull_request_enabled: false,
      push_branch: null,
      pipeline_yaml:
        "version: 1\nsteps:\n  - name: test\n    run: go test ./...\n",
      managed_image: null,
      enabled: true,
      created_at: "2026-03-30T00:00:00Z",
      updated_at: "2026-03-30T00:00:00Z",
    });
  });

  it("submits expected create payload and navigates to detail", async () => {
    renderPage();

    await screen.findByLabelText("Enable managed build image automation");
    fireEvent.click(screen.getByLabelText("Manual URL"));

    fireEvent.change(screen.getByLabelText("Name"), {
      target: { value: " backend-ci " },
    });
    fireEvent.change(screen.getByLabelText("Priority"), {
      target: { value: "8" },
    });
    fireEvent.change(screen.getByLabelText("Repository URL"), {
      target: { value: " https://github.com/example/backend.git " },
    });
    fireEvent.change(screen.getByLabelText("Default Ref"), {
      target: { value: " main " },
    });
    fireEvent.change(screen.getByLabelText("Pipeline YAML"), {
      target: {
        value: "version: 1\nsteps:\n  - name: test\n    run: go test ./...\n",
      },
    });
    fireEvent.click(
      screen.getByLabelText("Enable managed build image automation"),
    );
    fireEvent.click(screen.getByLabelText("Enable pull request trigger"));
    await screen.findByText("github-bot (https_token)");
    fireEvent.change(screen.getByLabelText("Write Credential"), {
      target: { value: "cred-1" },
    });

    fireEvent.click(screen.getByRole("button", { name: "Create Job" }));

    await waitFor(() => {
      expect(mockedCreateJob).toHaveBeenCalledTimes(1);
      expect(mockedCreateJob.mock.calls[0][0]).toEqual({
        project_id: "project-1",
        name: "backend-ci",
        priority: 8,
        repository_url: "https://github.com/example/backend.git",
        default_ref: "main",
        push_enabled: false,
        pull_request_enabled: true,
        push_branch: "",
        pipeline_yaml:
          "version: 1\nsteps:\n  - name: test\n    run: go test ./...",
        managed_image: {
          enabled: true,
          managed_image_name: "go",
          pipeline_path: ".coyote/pipeline.yml",
          write_credential_id: "cred-1",
          bot_branch_prefix: "coyote/managed-image-refresh",
          commit_author_name: "Coyote CI Bot",
          commit_author_email: "bot@coyote-ci.local",
        },
        enabled: true,
      });
      expect(navigateMock).toHaveBeenCalledWith("/jobs/job-1");
    });

    expect(screen.getByText("Platform (platform)")).toBeTruthy();
  });

  it("prefers project_id from the query string when present", async () => {
    mockedListProjects.mockResolvedValueOnce([
      {
        id: "project-1",
        name: "Platform",
        slug: "platform",
        description: "Core platform pipelines",
        created_at: "2026-03-30T00:00:00Z",
        updated_at: "2026-03-30T00:00:00Z",
      },
      {
        id: "project-2",
        name: "Release",
        slug: "release",
        description: "Release automation",
        created_at: "2026-03-30T00:00:00Z",
        updated_at: "2026-03-30T00:00:00Z",
      },
    ]);

    renderPage(["/jobs/new?project_id=project-2"]);

    await waitFor(() => {
      expect(screen.getByLabelText("Project")).toHaveValue("project-2");
    });
    expect(screen.getByText("Release (release)")).toBeTruthy();
    expect(
      screen.getByRole("link", { name: /back to project/i }),
    ).toHaveAttribute("href", "/projects/project-2");
  });

  it("auto-selects a sole connection and accepts an archived private repository without overwriting a custom ref", async () => {
    mockedRepositories.mockResolvedValueOnce({
      items: [privateRepository, disabledRepository],
      next_page: 2,
    });
    mockedRepositories.mockResolvedValueOnce({
      items: [repositoryWithoutDefault],
      next_page: null,
    });
    const queryClient = renderPage();

    expect(await screen.findByLabelText("SCM connection")).toHaveValue(
      connection.connection_id,
    );
    expect(screen.getByLabelText("Connected source control")).toBeChecked();
    expect(
      await screen.findByRole("option", {
        name: "example/backend | Default: trunk | Private | Archived",
      }),
    ).toBeEnabled();
    expect(
      screen.getByRole("option", { name: /Provider disabled/ }),
    ).toBeDisabled();
    changeField("Repository", disabledRepository.provider_repository_id);
    expect(screen.getByLabelText("Default Ref")).toBeDisabled();
    changeField("Repository", privateRepository.provider_repository_id);
    expect(screen.getByLabelText("Default Ref")).toHaveValue("trunk");
    changeField("Default Ref", " release/custom ");
    changeField("Filter loaded repositories", "NO-DEFAULT");
    expect(
      screen.getByText("No loaded repositories match this filter."),
    ).toBeVisible();
    clickButton("Load more repositories");
    await screen.findByRole("option", { name: /example\/no-default/ });
    expect(mockedRepositories).toHaveBeenLastCalledWith(
      "project-1",
      connection.connection_id,
      2,
      expect.any(AbortSignal),
    );
    expect(screen.getByLabelText("Default Ref")).toHaveValue(
      " release/custom ",
    );
    mockedRepositories.mockImplementation(
      async (_project, _connection, page) =>
        page === 1
          ? {
              items: [{ ...privateRepository, default_branch: "renamed" }],
              next_page: 2,
            }
          : { items: [repositoryWithoutDefault], next_page: null },
    );
    await act(() =>
      queryClient.invalidateQueries({ queryKey: ["job-scm-discovery"] }),
    );
    expect(screen.getByLabelText("Default Ref")).toHaveValue(
      " release/custom ",
    );
    mockedConnections.mockRejectedValueOnce(
      new APIError(503, "temporarily unavailable"),
    );
    await act(() =>
      queryClient.invalidateQueries({
        queryKey: ["job-scm-discovery"],
        predicate: ({ queryKey }) => queryKey.at(-1) === "connections",
      }),
    );
    expect(
      await screen.findByText("Unable to load SCM connections."),
    ).toBeVisible();
    expect(screen.getByLabelText("Default Ref")).toHaveValue(
      " release/custom ",
    );

    changeField("Name", "connected job");
    changeField("Priority", "7");
    fireEvent.click(screen.getByLabelText("Enable push trigger"));
    changeField("Push Branch", "stable");
    fireEvent.click(screen.getByLabelText("File in repository"));
    changeField("Pipeline File Path", " .ci/pipeline.yml ");
    clickButton("Create Job");
    await waitFor(() =>
      expect(navigateMock).toHaveBeenCalledExactlyOnceWith("/jobs/job-1"),
    );
    expect(mockedCreateJob.mock.calls.map(([input]) => input)).toEqual([
      {
        project_id: "project-1",
        name: "connected job",
        priority: 7,
        scm_repository: {
          connection_id: connection.connection_id,
          provider_repository_id: privateRepository.provider_repository_id,
        },
        default_ref: "release/custom",
        push_enabled: true,
        pull_request_enabled: false,
        push_branch: "stable",
        pipeline_path: ".ci/pipeline.yml",
        managed_image: undefined,
        enabled: true,
      },
    ]);
  });

  it("paginates connections without assuming the first page is complete and resets dependent fields when switching", async () => {
    mockedConnections.mockResolvedValueOnce({
      items: [connection],
      next_page: 2,
    });
    mockedConnections.mockResolvedValueOnce({
      items: [secondConnection],
      next_page: null,
    });
    mockedRepositories.mockImplementation(async (_project, connectionID) => ({
      items:
        connectionID === connection.connection_id
          ? [privateRepository]
          : [repositoryWithoutDefault],
      next_page: null,
    }));
    renderPage();
    expect(await screen.findByLabelText("SCM connection")).toHaveValue("");
    expect(mockedRepositories).not.toHaveBeenCalled();
    clickButton("Load more connections");
    await screen.findByRole("option", { name: secondConnection.display_name });
    expect(mockedConnections).toHaveBeenLastCalledWith(
      "project-1",
      2,
      expect.any(AbortSignal),
    );
    changeField("SCM connection", connection.connection_id);
    await screen.findByRole("option", { name: /example\/backend/ });
    changeField("Repository", privateRepository.provider_repository_id);
    changeField("Default Ref", "custom");
    changeField("Filter loaded repositories", "backend");
    changeField("SCM connection", secondConnection.connection_id);
    await screen.findByRole("option", { name: /example\/no-default/ });
    expect(screen.getByLabelText("Filter loaded repositories")).toHaveValue("");
    expect(screen.getByLabelText("Repository")).toHaveValue("");
    expect(screen.getByLabelText("Default Ref")).toHaveValue("");
    changeField("Name", "explicit-ref job");
    clickButton("Create Job");
    expect(screen.getByText("Select a connected repository.")).toBeVisible();
    changeField("Repository", repositoryWithoutDefault.provider_repository_id);
    clickButton("Create Job");
    expect(screen.getByText("Default ref is required.")).toBeVisible();
    expect(mockedCreateJob).not.toHaveBeenCalled();
    changeField("Default Ref", "refs/tags/v1");
    clickButton("Create Job");
    await waitFor(() => expect(mockedCreateJob).toHaveBeenCalledTimes(1));
    expect(mockedCreateJob.mock.calls[0][0]).toMatchObject({
      default_ref: "refs/tags/v1",
      pipeline_yaml: expect.any(String),
      scm_repository: {
        connection_id: secondConnection.connection_id,
        provider_repository_id: "103",
      },
    });
    expect(mockedCreateJob.mock.calls[0][0]).not.toHaveProperty(
      "repository_url",
    );
  });

  it("preserves a manual source draft and unrelated fields when changing modes", async () => {
    renderPage();
    await screen.findByRole("option", { name: /example\/backend/ });
    changeField("Repository", privateRepository.provider_repository_id);
    changeField("Name", "manual job");
    fireEvent.click(screen.getByLabelText("Manual URL"));
    clickButton("Create Job");
    expect(screen.getByText("Repository URL is required.")).toBeVisible();
    changeField("Repository URL", "https://example.com/manual.git");
    changeField("Default Ref", "manual-ref");
    fireEvent.click(screen.getByLabelText("File in repository"));
    changeField("Pipeline File Path", "ci/manual.yml");
    fireEvent.click(screen.getByLabelText("Connected source control"));
    expect(await screen.findByLabelText("Repository")).toHaveValue("");
    expect(screen.getByLabelText("Default Ref")).toHaveValue("");
    fireEvent.click(screen.getByLabelText("Manual URL"));
    expect(screen.getByLabelText("Default Ref")).toHaveValue("manual-ref");
    clickButton("Create Job");
    await waitFor(() => expect(mockedCreateJob).toHaveBeenCalledTimes(1));
    expect(mockedCreateJob.mock.calls[0][0]).toMatchObject({
      name: "manual job",
      repository_url: "https://example.com/manual.git",
      default_ref: "manual-ref",
      pipeline_path: "ci/manual.yml",
    });
    expect(mockedCreateJob.mock.calls[0][0]).not.toHaveProperty(
      "scm_repository",
    );
  });

  it("ignores a late repository page after changing projects and resets source state", async () => {
    const [project] = await listProjects();
    mockedListProjects.mockResolvedValue([
      project,
      { ...project, id: "project-2", name: "Release" },
    ]);
    mockedRepositories.mockResolvedValueOnce({
      items: [privateRepository],
      next_page: 2,
    });
    const latePage =
      deferred<Awaited<ReturnType<typeof discoverProjectSCMRepositories>>>();
    mockedRepositories.mockReturnValueOnce(latePage.promise);
    mockedRepositories.mockResolvedValueOnce({ items: [], next_page: null });
    renderPage();
    await screen.findByRole("option", { name: /example\/backend/ });
    changeField("Repository", privateRepository.provider_repository_id);
    clickButton("Load more repositories");
    await waitFor(() => expect(mockedRepositories).toHaveBeenCalledTimes(2));
    const oldSignal = mockedRepositories.mock.calls[1][3];
    changeField("Project", "project-2");
    await screen.findByText("No accessible repositories found.");
    expect(oldSignal?.aborted).toBe(true);
    await act(async () =>
      latePage.resolve({ items: [repositoryWithoutDefault], next_page: null }),
    );
    expect(screen.queryByLabelText("Repository")).not.toBeInTheDocument();
    expect(screen.getByLabelText("Default Ref")).toHaveValue("");
  });

  it("does not display discovery results from a retired auth session", async () => {
    const request =
      deferred<Awaited<ReturnType<typeof listProjectSCMConnections>>>();
    mockedConnections.mockReturnValueOnce(request.promise);
    const queryClient = renderPage();
    await screen.findByText("Loading SCM connections...");
    retireAuthCacheSession(queryClient);
    await act(async () =>
      request.resolve({ items: [connection], next_page: null }),
    );
    await screen.findByText("Unable to load SCM connections.");
    expect(screen.queryByLabelText("SCM connection")).not.toBeInTheDocument();
    expect(mockedRepositories).not.toHaveBeenCalled();
  });

  it("shows an empty connection list without silently switching to Manual URL", async () => {
    mockedConnections.mockResolvedValueOnce({ items: [], next_page: null });
    renderPage();
    await screen.findByText(/No enabled SCM connections/);
    expect(screen.getByLabelText("Connected source control")).toBeChecked();
    expect(screen.queryByLabelText("Repository URL")).not.toBeInTheDocument();
    expect(mockedRepositories).not.toHaveBeenCalled();
  });

  it("retries provider failures on the first and subsequent pages without dropping loaded repositories", async () => {
    mockedRepositories
      .mockRejectedValueOnce(new APIError(429, "rate limited"))
      .mockResolvedValueOnce({ items: [privateRepository], next_page: 2 })
      .mockRejectedValueOnce(new APIError(503, "temporarily unavailable"))
      .mockResolvedValueOnce({
        items: [repositoryWithoutDefault],
        next_page: null,
      });
    renderPage();
    await screen.findByText(/provider rate limit/);
    clickButton("Retry loading repositories");
    await screen.findByRole("option", { name: /example\/backend/ });
    clickButton("Load more repositories");
    await screen.findByText("Unable to load SCM repositories.");
    expect(
      screen.getByRole("option", { name: /example\/backend/ }),
    ).toBeVisible();
    clickButton("Retry loading repositories");
    await screen.findByRole("option", { name: /example\/no-default/ });
    expect(mockedRepositories.mock.calls.map(([, , page]) => page)).toEqual([
      1, 1, 2, 2,
    ]);
  });

  it("hides cached repositories and invalidates the selection when a later discovery page is denied", async () => {
    mockedRepositories
      .mockResolvedValueOnce({ items: [privateRepository], next_page: 2 })
      .mockRejectedValueOnce(new APIError(403, "revoked", "scm_access_denied"));
    renderPage();
    await screen.findByRole("option", { name: /example\/backend/ });
    changeField("Name", "denied job");
    changeField("Repository", privateRepository.provider_repository_id);
    clickButton("Load more repositories");
    await screen.findByText("Access denied for these SCM repositories.");
    expect(
      screen.queryByRole("option", { name: /example\/backend/ }),
    ).not.toBeInTheDocument();
    expect(screen.getByLabelText("Default Ref")).toBeDisabled();
    clickButton("Create Job");
    expect(mockedCreateJob).not.toHaveBeenCalled();
  });

  it.each(["revoked access", "locally disabled registration"])(
    "handles create denial: %s",
    async (reason) => {
      mockedCreateJob.mockRejectedValueOnce(
        new APIError(403, "denied", "scm_access_denied"),
      );
      mockedConnections.mockResolvedValueOnce({
        items: [connection],
        next_page: null,
      });
      if (reason === "revoked access")
        mockedConnections.mockResolvedValue({ items: [], next_page: null });
      renderPage();
      await screen.findByRole("option", { name: /example\/backend/ });
      changeField("Name", "denied job");
      changeField("Repository", privateRepository.provider_repository_id);
      clickButton("Create Job");
      await screen.findByText(/Project access may have changed/);
      if (reason === "revoked access")
        await screen.findByText(/No enabled SCM connections/);
      expect(screen.getByLabelText("Default Ref")).toBeDisabled();
      expect(screen.getByLabelText("Connected source control")).toBeChecked();
      expect(screen.getByLabelText("Name")).toHaveValue("denied job");
      expect(navigateMock).not.toHaveBeenCalled();
    },
  );
});

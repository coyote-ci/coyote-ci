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
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  vi,
  type MockInstance,
} from "vitest";
import {
  AuthContext,
  retireAuthCacheSession,
  type AuthContextValue,
} from "../auth-context";
import type {
  AuthProviderVerification,
  ManagedAuthProvider,
  ManagedAuthProviderCatalog,
  ManagedAuthProviderRevision,
} from "../types/authProvider";
import { AuthProvidersPage } from "./AuthProvidersPage";

const path = "/settings/authentication-providers";
const root = "/api/admin/auth/providers";
const operationID = "43cc7570-f4fe-4ba1-a04a-bf9560288481";
const verificationPath = `${root}/verifications/${operationID}`;
const google: ManagedAuthProvider = {
  id: "google",
  label: "Google Workspace",
  kind: "oidc",
  issuer: "https://accounts.google.com",
  client_id: "google-client",
  callback_url: "https://coyote.example.test/auth/callback/google",
};
const github: ManagedAuthProvider = {
  id: "github",
  label: "GitHub",
  kind: "github",
  client_id: "github-client",
  callback_url: "https://coyote.example.test/auth/callback/github",
};
const catalog: ManagedAuthProviderCatalog = {
  providers: [google, github],
  default_provider_id: "google",
  owner: "application",
  mode: "application",
  revision: 25,
  can_write: true,
  activation_only: false,
  recovery: { configured: true, provider_id: "recovery" },
};
const verification: AuthProviderVerification = {
  id: operationID,
  expected_revision: 25,
  state: "verified",
  expires_at: "2030-01-01T00:00:00Z",
  publication_eligible: true,
  admin_match_required: false,
  admin_match_satisfied: true,
  providers: {},
};
const administrator: AuthContextValue = {
  currentUser: {
    id: "admin",
    email: "admin@example.test",
    global_role: "admin",
    status: "active",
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

function data(value: unknown, status = 200) {
  return Response.json({ data: value }, { status });
}
function failure(status: number, code: string) {
  return Response.json(
    { error: { code, message: "raw provider error with synthetic-secret" } },
    { status },
  );
}
type Endpoint = (
  url: string,
  options: RequestInit,
) => Response | Promise<Response> | undefined;
let endpoint: Endpoint;
let effective: ManagedAuthProviderCatalog;
let proof: AuthProviderVerification;
let confirm: MockInstance<(message?: string) => boolean>;
const fetch = vi.fn<(url: string, options: RequestInit) => Promise<Response>>();

beforeEach(() => {
  effective = catalog;
  proof = verification;
  endpoint = () => undefined;
  fetch.mockReset().mockImplementation(async (url, options) => {
    const override = endpoint(url, options);
    if (override) return override;
    if (url === root) return data(effective);
    if (url.startsWith(`${root}/revisions`)) return data([]);
    if (url === `${root}/verifications`) return data(proof, 201);
    if (url === verificationPath) return data(proof);
    if (url.endsWith("/authorize"))
      return data({
        authorization_url: "https://issuer.example.test/oauth?state=opaque",
      });
    throw new Error(`Unexpected test URL ${url}`);
  });
  vi.stubGlobal("fetch", fetch);
  confirm = vi.spyOn(window, "confirm").mockReturnValue(true);
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function mount(entry = path) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const router = createMemoryRouter(
    [{ path, element: <AuthProvidersPage /> }],
    { initialEntries: [entry] },
  );
  function tree(auth: AuthContextValue) {
    return (
      <QueryClientProvider client={client}>
        <AuthContext.Provider value={auth}>
          <RouterProvider router={router} />
        </AuthContext.Provider>
      </QueryClientProvider>
    );
  }
  const view = render(tree(administrator));
  return {
    client,
    router,
    identity: (auth: AuthContextValue) => view.rerender(tree(auth)),
  };
}

const button = (name: string) => screen.getByRole("button", { name });
const click = (name: string) => fireEvent.click(button(name));
const field = (name: string) => screen.getByLabelText(name, { exact: true });
function fill(
  name: string,
  value: string,
  scope: Pick<typeof screen, "getByLabelText"> = screen,
) {
  fireEvent.change(scope.getByLabelText(name, { exact: true }), {
    target: { value },
  });
}
function registration(
  id: string,
  label: string,
  scope: Pick<typeof screen, "getByLabelText"> = screen,
) {
  fill("Registration ID", id, scope);
  fill("Display label", label, scope);
  fill("Client ID", `${id}-client`, scope);
  fill("Client secret", "synthetic-secret", scope);
}

function bodies(method: string) {
  return fetch.mock.calls
    .filter(
      ([, options]) =>
        options.method === method && typeof options.body === "string",
    )
    .map(([, options]) => JSON.parse(String(options.body)) as unknown);
}

async function loaded() {
  await screen.findByText("No historical revisions on this page.");
}

describe("authentication provider management", () => {
  it("retires verification on a catalog revision change, including a late refresh", async () => {
    const { client } = mount(`${path}#verification=${operationID}`);
    await screen.findByText("Eligible for publication.");
    let finishStatus: ((value: Response) => void) | undefined;
    endpoint = (url) =>
      url === verificationPath
        ? new Promise((resolve) => {
            finishStatus = resolve;
          })
        : undefined;
    click("Publish candidate");
    effective = { ...catalog, revision: 26 };
    await act(() =>
      client.invalidateQueries({
        queryKey: ["auth-provider-admin", "admin", "catalog"],
      }),
    );
    expect(await screen.findByText("26")).toBeVisible();
    expect(screen.getByRole("alert")).toHaveTextContent("retry explicitly");
    expect(
      screen.queryByRole("button", { name: "Publish candidate" }),
    ).not.toBeInTheDocument();
    await act(() => finishStatus?.(data(proof)));
    expect(bodies("PATCH")).toEqual([]);

    effective = catalog;
    await act(() =>
      client.invalidateQueries({
        queryKey: ["auth-provider-admin", "admin", "catalog"],
      }),
    );
    expect(await screen.findByText("25")).toBeVisible();
    expect(
      screen.queryByRole("button", { name: "Publish candidate" }),
    ).not.toBeInTheDocument();
  });

  it("does not infer credential status from registration metadata", async () => {
    mount();
    await loaded();
    const row = screen.getByRole("row", { name: /Google Workspace/ });
    expect(within(row).getByText(google.client_id)).toBeVisible();
    expect(within(row).getByText(google.callback_url!)).toBeVisible();
    expect(
      within(row).getByRole("cell", { name: "Not reported" }),
    ).toBeVisible();
  });

  it("does not publish when a fresh read no longer permits publication", async () => {
    mount(`${path}#verification=${operationID}`);
    await screen.findByText("Eligible for publication.");
    proof = {
      ...verification,
      state: "pending",
      publication_eligible: false,
      providers: { google: "expired" },
    };
    click("Publish candidate");
    expect(
      await screen.findByText("Not eligible for publication."),
    ).toBeVisible();
    expect(button("Verify again google")).toBeEnabled();
    expect(button("Publish candidate")).toBeDisabled();
    expect(bodies("PATCH")).toEqual([]);
    click("Edit google");
    expect(
      screen.queryByRole("region", { name: "Candidate verification" }),
    ).not.toBeInTheDocument();
  });

  it("clears private state if the server rejects an existing administrator session", async () => {
    const { client, router } = mount(`${path}#verification=${operationID}`);
    await screen.findByText("Eligible for publication.");
    endpoint = (url) =>
      url === verificationPath ? failure(403, "forbidden") : undefined;
    click("Refresh verification");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "active native OIDC global administrator",
    );
    expect(screen.queryByRole("table")).not.toBeInTheDocument();
    expect(client.getQueryCache().getAll()).toEqual([]);
    expect(router.state.location.hash).toBe("");
  });

  it.each(["deployment", "recovery"] as const)(
    "shows %s configuration as read-only without inventing legacy details",
    async (mode) => {
      effective = {
        ...catalog,
        owner: "deployment",
        mode,
        can_write: false,
        providers: [{ ...google, client_id: "", callback_url: undefined }],
      };
      mount();
      await loaded();
      expect(screen.getByText("This catalog is read-only.")).toBeVisible();
      expect(screen.getByText("Configured (recovery)")).toBeVisible();
      expect(screen.getAllByText("Not reported")).toHaveLength(2);
      expect(screen.queryByText(google.callback_url!)).not.toBeInTheDocument();
      expect(
        screen.queryByRole("button", { name: "Edit google" }),
      ).not.toBeInTheDocument();
    },
  );

  it("shows an unavailable catalog instead of an empty list and retries authoritatively", async () => {
    endpoint = (url) =>
      url === root ? failure(503, "unavailable") : undefined;
    mount();
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "catalog is unavailable",
    );
    expect(
      screen.queryByText("No provider registrations."),
    ).not.toBeInTheDocument();
    expect(fetch.mock.calls.some(([url]) => url.includes("revisions"))).toBe(
      false,
    );
    endpoint = () => undefined;
    click("Retry catalog");
    await loaded();
    expect(button("Add provider")).toBeEnabled();
  });

  it("stages a separate ordered activation catalog at the stored revision with all three provider forms", async () => {
    effective = {
      ...catalog,
      owner: "deployment",
      activation_only: true,
      providers: [google],
    };
    proof = {
      ...verification,
      state: "pending",
      publication_eligible: false,
      admin_match_required: true,
      admin_match_satisfied: false,
      providers: { google: "pending", github: "pending", company: "pending" },
    };
    const storage = vi.spyOn(Storage.prototype, "setItem");
    const { client, router } = mount();
    await loaded();
    expect(
      screen.queryByRole("button", { name: "Edit google" }),
    ).not.toBeInTheDocument();
    click("Activate application catalog");
    registration("google", "Google Workspace");
    fill("Workspace hosted domain", "example.test");
    fill("Workspace customer ID", "C01234");
    expect(field("Issuer")).toHaveValue(google.issuer);
    click("Add another provider");
    const second = within(
      screen.getAllByRole("group", { name: "Provider registration" })[1],
    );
    fill("Client secret", "old-provider-secret", second);
    fill("Provider type", "github", second);
    expect(second.getByLabelText("Client secret")).toHaveValue("");
    registration("github", "GitHub.com", second);
    expect(second.queryByLabelText("Issuer")).not.toBeInTheDocument();
    click("Add another provider");
    const third = within(
      screen.getAllByRole("group", { name: "Provider registration" })[2],
    );
    fill("Provider type", "oidc", third);
    registration("company", "Company IdP", third);
    fill("Issuer", "https://issuer.example.test/tenant", third);
    fill("Scopes", "openid email", third);
    expect(
      third.getByText("https://coyote.example.test/auth/callback/company"),
    ).toBeVisible();
    click("Stage candidate");
    await screen.findByRole("button", { name: "Verify company" });
    expect(screen.queryByLabelText("Client secret")).not.toBeInTheDocument();
    expect(bodies("POST")).toEqual([
      {
        kind: "activate_catalog",
        expected_revision: 25,
        providers: [
          {
            id: "google",
            label: "Google Workspace",
            client_id: "google-client",
            kind: "oidc",
            issuer: google.issuer,
            google_hosted_domain: "example.test",
            directory_tenant_id: "C01234",
          },
          {
            id: "github",
            label: "GitHub.com",
            client_id: "github-client",
            kind: "github",
          },
          {
            id: "company",
            label: "Company IdP",
            client_id: "company-client",
            kind: "oidc",
            issuer: "https://issuer.example.test/tenant",
            scopes: ["openid", "email"],
          },
        ],
        credentials: Object.fromEntries(
          ["google", "github", "company"].map((id) => [
            id,
            { action: "replace", client_secret: "synthetic-secret" },
          ]),
        ),
      },
    ]);
    expect(client.getMutationCache().getAll()).toEqual([]);
    expect(
      JSON.stringify(
        client
          .getQueryCache()
          .getAll()
          .map((query) => [query.queryKey, query.state.data]),
      ),
    ).not.toContain("synthetic-secret");
    expect(JSON.stringify(router.state.location)).not.toContain(
      "synthetic-secret",
    );
    expect(storage).not.toHaveBeenCalled();
  });

  it("sends zero only for an unpublished activation and clears secret fields on failure and dismissal", async () => {
    effective = {
      ...catalog,
      revision: null,
      owner: "deployment",
      activation_only: true,
      providers: [google],
    };
    endpoint = (url) =>
      url === `${root}/verifications`
        ? failure(400, "invalid_request")
        : undefined;
    mount();
    await loaded();
    click("Activate application catalog");
    fill("Client secret", "synthetic-secret");
    click("Stage candidate");
    expect(field("Client secret")).toHaveValue("");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Enter a valid registration ID",
    );
    registration("new-google", "Google");
    click("Stage candidate");
    expect(field("Client secret")).toHaveValue("");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "server rejected the operation",
    );
    expect(screen.queryByText(/raw provider error/)).not.toBeInTheDocument();
    expect(bodies("POST")[0]).toMatchObject({ expected_revision: 0 });
    fill("Client secret", "synthetic-secret");
    click("Cancel");
    click("Activate application catalog");
    expect(field("Client secret")).toHaveValue("");
  });

  it("stages a label edit without a secret and publishes only after fresh eligibility and confirmation", async () => {
    let finishStatus: ((value: Response) => void) | undefined;
    endpoint = (url, options) => {
      if (url === verificationPath)
        return new Promise((resolve) => {
          finishStatus = resolve;
        });
      if (url === root && options.method === "PATCH") {
        effective = { ...catalog, revision: 26 };
        return data(effective);
      }
    };
    mount();
    await loaded();
    click("Edit google");
    expect(field("Registration ID")).toHaveAttribute("readonly");
    expect(field("Issuer")).toHaveAttribute("readonly");
    expect(screen.queryByLabelText("Client secret")).not.toBeInTheDocument();
    fill("Display label", "Corporate Google");
    click("Stage candidate");
    await screen.findByText("No OAuth tests required for this candidate.");
    expect(bodies("POST")[0]).toMatchObject({
      kind: "upsert_provider",
      credentials: { google: { action: "keep" } },
    });
    expect(bodies("PATCH")).toEqual([]);
    confirm.mockReturnValueOnce(false);
    click("Publish candidate");
    expect(bodies("PATCH")).toEqual([]);
    click("Publish candidate");
    expect(button("Publish candidate")).toBeDisabled();
    click("Publish candidate");
    expect(
      fetch.mock.calls.filter(([url]) => url === verificationPath),
    ).toHaveLength(1);
    await act(() => finishStatus?.(data(proof)));
    expect(
      await screen.findByText("Authentication provider catalog published."),
    ).toBeVisible();
    expect(await screen.findByText("26")).toBeVisible();
    expect(bodies("PATCH")).toEqual([
      {
        kind: "publish_verified",
        expected_revision: 25,
        verification_id: operationID,
      },
    ]);
    expect(
      fetch.mock.calls.filter(([url]) => url === `${root}/revisions`).length,
    ).toBeGreaterThan(1);
  });

  it("navigates in the same tab to retry provider proof and resumes from only the opaque ID", async () => {
    proof = {
      ...verification,
      state: "pending",
      publication_eligible: false,
      admin_match_required: true,
      admin_match_satisfied: false,
      providers: { google: "verified", github: "expired", company: "failed" },
    };
    const assign = vi.fn();
    vi.stubGlobal("location", { assign });
    const { router } = mount(`${path}#verification=${operationID}`);
    expect(await screen.findByText(/google: verified/)).toBeVisible();
    expect(screen.getByText(/github: expired/)).toBeVisible();
    expect(screen.getByText(/company: failed/)).toBeVisible();
    expect(
      screen.getByText(
        "A successful test must also match your existing administrator identity.",
      ),
    ).toBeVisible();
    expect(button("Publish candidate")).toBeDisabled();
    expect(router.state.location.hash).toBe("");
    expect(bodies("POST")).toEqual([]);
    click("Verify again github");
    await waitFor(() =>
      expect(assign).toHaveBeenCalledWith(
        "https://issuer.example.test/oauth?state=opaque",
      ),
    );
    expect(fetch.mock.calls).toContainEqual([
      `${verificationPath}/providers/github/authorize`,
      expect.objectContaining({ method: "POST", credentials: "include" }),
    ]);
    expect(screen.queryByLabelText("Client secret")).not.toBeInTheDocument();
  });

  it.each(["expired", "stale", "missing"] as const)(
    "blocks %s returned verification",
    async (state) => {
      endpoint = (url) =>
        url === verificationPath
          ? state === "missing"
            ? failure(404, "not_found")
            : data({
                ...proof,
                state,
                publication_eligible: false,
                providers: { google: "verified" },
              })
          : undefined;
      mount(`${path}#verification=${operationID}`);
      if (state === "expired") {
        expect(
          await screen.findByText("Stage a new candidate to continue."),
        ).toBeVisible();
        expect(button("Publish candidate")).toBeDisabled();
        expect(button("Verify again google")).toBeDisabled();
        click("Discard candidate");
      } else
        expect(await screen.findByRole("alert")).toHaveTextContent(
          state === "stale"
            ? "Review the reloaded catalog"
            : "no longer available",
        );
      expect(
        screen.queryByRole("button", { name: "Publish candidate" }),
      ).not.toBeInTheDocument();
    },
  );

  it("discards proof on publish conflict and never copies it onto the reloaded revision", async () => {
    endpoint = (url, options) => {
      if (url === root && options.method === "PATCH") {
        effective = { ...catalog, revision: 26 };
        return failure(409, "auth_provider_conflict");
      }
    };
    const { router } = mount(`${path}#verification=${operationID}`);
    await screen.findByRole("button", { name: "Publish candidate" });
    click("Publish candidate");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "retry explicitly",
    );
    expect(await screen.findByText("26")).toBeVisible();
    expect(
      screen.queryByRole("button", { name: "Publish candidate" }),
    ).not.toBeInTheDocument();
    expect(router.state.location.hash).toBe("");
    expect(bodies("PATCH")).toHaveLength(1);
  });

  it("saves the exact order to select the default and confirms retirement with its replacement default", async () => {
    endpoint = (url, options) => {
      if (url !== root || options.method !== "PATCH") return;
      const body = JSON.parse(String(options.body));
      effective =
        body.kind === "reorder"
          ? {
              ...catalog,
              default_provider_id: "github",
              providers: [github, google],
              revision: 26,
            }
          : { ...catalog, providers: [google], revision: 27 };
      return data(effective);
    };
    mount();
    await loaded();
    click("Move google down");
    expect(screen.getByText("(Proposed default)")).toBeVisible();
    click("Cancel reordering");
    click("Make github default");
    click("Save order");
    expect(await screen.findByText("26")).toBeVisible();
    confirm.mockReturnValueOnce(false);
    click("Retire github");
    expect(confirm).toHaveBeenLastCalledWith(
      expect.stringContaining("Google Workspace will become the default"),
    );
    expect(bodies("PATCH")).toHaveLength(1);
    click("Retire github");
    expect(await screen.findByText("27")).toBeVisible();
    expect(button("Retire google")).toBeDisabled();
    expect(bodies("PATCH")).toEqual([
      {
        kind: "reorder",
        expected_revision: 25,
        provider_ids: ["github", "google"],
      },
      { kind: "retire", expected_revision: 26, provider_id: "github" },
    ]);
  });

  it("pages history and previews restore with only current or replacement credentials", async () => {
    const prior: ManagedAuthProviderRevision = {
      revision: 4,
      created_at: "2026-01-01T00:00:00Z",
      providers: [
        { ...github, id: "retired-github" },
        {
          ...google,
          scopes: ["openid"],
          google_hosted_domain: "example.test",
          directory_tenant_id: "C123",
        },
      ],
    };
    endpoint = (url) => {
      if (url === `${root}/revisions`)
        return data(
          Array.from({ length: 20 }, (_, index) => ({
            ...prior,
            revision: 24 - index,
          })),
        );
      if (url === `${root}/revisions?before=5`) return data([prior]);
    };
    mount();
    await screen.findByRole("button", { name: "Older revisions" });
    click("Older revisions");
    await screen.findByRole("button", {
      name: "Preview restore of revision 4",
    });
    click("Latest history");
    await screen.findByRole("button", { name: "Older revisions" });
    click("Older revisions");
    await screen.findByRole("button", {
      name: "Preview restore of revision 4",
    });
    click("Preview restore of revision 4");
    const preview = screen.getByRole("region", {
      name: "Preview restore of revision 4",
    });
    expect(preview).toHaveTextContent("never restores historical secrets");
    expect(preview).toHaveTextContent("retired-github) · Default");
    expect(preview).toHaveTextContent(
      "Replacement credential required for retired-github",
    );
    click("Stage candidate");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Enter a valid client secret for retired-github",
    );
    fireEvent.click(field("Replace current credential for google"));
    expect(field("Client secret for google")).toHaveValue("");
    fireEvent.click(field("Replace current credential for google"));
    fill("Client secret for retired-github", "synthetic-secret");
    click("Stage candidate");
    await screen.findByRole("button", { name: "Publish candidate" });
    expect(bodies("POST")).toEqual([
      {
        kind: "restore_revision",
        expected_revision: 25,
        historical_revision: 4,
        credentials: {
          google: { action: "keep" },
          "retired-github": {
            action: "replace",
            client_secret: "synthetic-secret",
          },
        },
      },
    ]);
  });

  it("retires identity-scoped data and ignores an old staging response after an account change", async () => {
    let finishStage: ((value: Response) => void) | undefined;
    endpoint = (url) =>
      url === `${root}/verifications`
        ? new Promise((resolve) => {
            finishStage = resolve;
          })
        : undefined;
    const view = mount();
    await loaded();
    click("Edit google");
    fireEvent.click(field("Replace client secret"));
    expect(field("Client secret")).toHaveValue("");
    fill("Client secret", "synthetic-secret");
    click("Stage candidate");
    retireAuthCacheSession(view.client);
    view.client.clear();
    view.identity({
      ...administrator,
      currentUser: { ...administrator.currentUser!, id: "new-admin" },
    });
    await loaded();
    await act(() => finishStage?.(data(verification, 201)));
    expect(
      screen.queryByRole("button", { name: "Publish candidate" }),
    ).not.toBeInTheDocument();
    expect(
      view.client
        .getQueryCache()
        .getAll()
        .map((query) => query.queryKey[1]),
    ).toEqual(["new-admin", "new-admin"]);
    view.identity({ ...administrator, isGlobalAdmin: false });
    expect(screen.getByRole("alert")).toHaveTextContent(
      "active native OIDC global administrator",
    );
    expect(view.client.getQueryCache().getAll()).toEqual([]);
  });
});

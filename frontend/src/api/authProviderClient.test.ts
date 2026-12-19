import { afterEach, expect, it, vi } from "vitest";
import {
  authorizeAuthProvider,
  changeAuthProviderCatalog,
  getAuthProviderCatalog,
  getAuthProviderHistory,
  getAuthProviderVerification,
  stageAuthProviderCandidate,
} from "./authProviderClient";

afterEach(() => vi.unstubAllGlobals());

it("uses the six administrative operations with cookies and encoded parameters", async () => {
  const fetch = vi
    .fn()
    .mockImplementation(() =>
      Promise.resolve(Response.json({ data: { id: "returned" } })),
    );
  vi.stubGlobal("fetch", fetch);
  const root = "/api/admin/auth/providers";
  const command = {
    kind: "reorder",
    expected_revision: 7,
    provider_ids: ["github", "google"],
  } as const;
  const candidate = {
    kind: "restore_revision" as const,
    expected_revision: 7,
    historical_revision: 3,
    credentials: {
      google: { action: "keep" as const },
      github: { action: "replace" as const, client_secret: "synthetic" },
    },
  };
  for (const result of await Promise.all([
    getAuthProviderCatalog(),
    getAuthProviderHistory(),
    getAuthProviderHistory(7),
    stageAuthProviderCandidate(candidate),
    getAuthProviderVerification("test/id"),
    authorizeAuthProvider("test/id", "a/b"),
    changeAuthProviderCatalog({
      ...command,
      provider_ids: [...command.provider_ids],
    }),
  ]))
    expect(result).toEqual({ id: "returned" });
  expect(
    fetch.mock.calls.map(([path, options]) => [
      path,
      options.method ?? "GET",
      options.credentials,
    ]),
  ).toEqual([
    [root, "GET", "include"],
    [`${root}/revisions`, "GET", "include"],
    [`${root}/revisions?before=7`, "GET", "include"],
    [`${root}/verifications`, "POST", "include"],
    [`${root}/verifications/test%2Fid`, "GET", "include"],
    [
      `${root}/verifications/test%2Fid/providers/a%2Fb/authorize`,
      "POST",
      "include",
    ],
    [root, "PATCH", "include"],
  ]);
  expect(JSON.parse(fetch.mock.calls[3][1].body)).toEqual(candidate);
  expect(fetch.mock.calls[5][1].body).toBeUndefined();
  expect(JSON.parse(fetch.mock.calls[6][1].body)).toEqual(command);
});

it("preserves the structured API error code for the page to interpret", async () => {
  vi.stubGlobal(
    "fetch",
    vi
      .fn()
      .mockResolvedValue(
        Response.json(
          { error: { code: "auth_provider_conflict", message: "changed" } },
          { status: 409 },
        ),
      ),
  );
  await expect(getAuthProviderCatalog()).rejects.toMatchObject({
    status: 409,
    code: "auth_provider_conflict",
  });
});

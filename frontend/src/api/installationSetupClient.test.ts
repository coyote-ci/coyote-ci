import { afterEach, expect, it, vi } from "vitest";
import * as setup from "./installationSetupClient";

afterEach(() => vi.unstubAllGlobals());

it("uses direct JSON for reads and revision writes and handles empty successes", async () => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(Response.json({ status: "ready" }))
    .mockResolvedValueOnce(Response.json({ expires_at: "tomorrow" }))
    .mockResolvedValueOnce(
      Response.json({ revision: 0, storage_validated: false }),
    )
    .mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockResolvedValueOnce(Response.json({ revision: 1 }))
    .mockResolvedValueOnce(
      Response.json({ authorization_url: "https://id.example" }),
    )
    .mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", fetcher);
  const provider = {
    id: "github",
    label: "GitHub",
    kind: "github" as const,
    client_id: "client",
  };
  expect(await setup.getInstallationStatus()).toBe("ready");
  expect(await setup.getSetupSession()).toEqual({ expires_at: "tomorrow" });
  expect(await setup.getSetupProgress()).toEqual({
    revision: 0,
    storage_validated: false,
  });
  await setup.validateSetupStorage();
  expect(await setup.saveSetupProvider(0, provider, "secret")).toEqual({
    revision: 1,
  });
  await setup.authorizeSetupProvider(1);
  await setup.completeSetup(1, { email: "admin@example.test" });
  await setup.redeemSetupCode("one-time");
  expect(
    fetcher.mock.calls.map(([url, init]) => [
      url,
      init.method,
      init.body && JSON.parse(init.body),
    ]),
  ).toEqual([
    ["/api/setup/status", undefined, undefined],
    ["/api/setup/session", undefined, undefined],
    ["/api/setup/progress", undefined, undefined],
    ["/api/setup/storage/validate", "POST", undefined],
    [
      "/api/setup/provider",
      "PUT",
      { revision: 0, provider, credential: "secret" },
    ],
    ["/api/setup/provider/authorize", "POST", { revision: 1 }],
    [
      "/api/setup/complete",
      "POST",
      { revision: 1, email: "admin@example.test" },
    ],
    ["/api/setup/session", "POST", { code: "one-time" }],
  ]);
  expect(
    fetcher.mock.calls.every(
      ([, init]) =>
        init.credentials === "same-origin" &&
        init.mode === "same-origin" &&
        init.cache === "no-store",
    ),
  ).toBe(true);
});

it("rejects unknown status and exposes retry timing without echoing the response body", async () => {
  vi.stubGlobal(
    "fetch",
    vi
      .fn()
      .mockResolvedValueOnce(Response.json({ status: "unknown" }))
      .mockResolvedValueOnce(
        new Response("sensitive", {
          status: 429,
          headers: { "Retry-After": "12" },
        }),
      ),
  );
  await expect(setup.getInstallationStatus()).rejects.toThrow(
    "Invalid installation status",
  );
  await expect(setup.redeemSetupCode("code")).rejects.toMatchObject({
    status: 429,
    retryAfter: 12,
    message: "API 429: Setup code redemption failed",
  });
});

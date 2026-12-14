import { afterEach, expect, it, vi } from "vitest";
import { listProjectAuditEvents, listSystemAuditEvents } from "./auditClient";

afterEach(() => vi.unstubAllGlobals());

it("forwards the system filters and opaque cursor through the system endpoint", async () => {
  const data = {
    events: [
      { actor: { origin: "system" }, request_id: "request", metadata: {} },
    ],
    next_cursor: "next",
  };
  const fetch = vi.fn().mockResolvedValue(Response.json({ data }));
  vi.stubGlobal("fetch", fetch);
  const { signal } = new AbortController();
  const request = {
    from: "2026-01-01T00:00:00Z",
    until: "2026-02-01T00:00:00Z",
    operation: "project.update",
    outcome: "success",
    actor_id: "actor",
    target_id: "target",
    limit: 25,
    cursor: "opaque+/=",
  };
  expect(await listSystemAuditEvents(request, signal)).toEqual(data);
  const [url, init] = fetch.mock.calls[0];
  const parsed = new URL(url, "https://coyote.test");
  expect(parsed.pathname).toBe("/api/admin/audit-events");
  expect(Object.fromEntries(parsed.searchParams)).toEqual({
    ...request,
    limit: "25",
  });
  expect(init).toEqual({ credentials: "include", cache: "no-store", signal });
});

it("preserves the project-safe projection and leaves omitted inputs off the URL", async () => {
  const data = {
    events: [
      { actor_principal_id: "actor", membership: { after_role: "owner" } },
    ],
  };
  const fetch = vi.fn().mockResolvedValue(Response.json({ data }));
  vi.stubGlobal("fetch", fetch);
  expect(
    await listProjectAuditEvents("project/id", {
      operation: "",
      cursor: undefined,
    }),
  ).toEqual(data);
  expect(fetch).toHaveBeenCalledWith(
    "/api/projects/project%2Fid/audit-events",
    expect.anything(),
  );
});

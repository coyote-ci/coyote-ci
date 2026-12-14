import { afterEach, expect, it, vi } from "vitest";
import {
  createDirectoryMapping,
  deleteDirectoryMapping,
  getDirectoryProvenance,
  getDirectoryStatus,
  listDirectoryMappings,
  updateDirectoryMapping,
} from "./directoryClient";

afterEach(() => vi.unstubAllGlobals());

it("uses the directory wire contracts, including cursor and expected revisions", async () => {
  const root = "/api/admin/directory";
  const input = {
    group_id: "external",
    project_id: "project",
    role: "viewer",
  } as const;
  const mapping = { ...input, id: "mapping", revision: 3 };
  const page = { enabled: true, mappings: [mapping], next_after: "next" };
  const status = { state: "stale", in_progress: false };
  const provenance = { enabled: true, manual_role: "owner" };
  const fetch = vi
    .fn()
    .mockResolvedValueOnce(Response.json(page))
    .mockResolvedValueOnce(Response.json(page))
    .mockResolvedValueOnce(Response.json({ data: mapping }))
    .mockResolvedValueOnce(Response.json({ data: mapping }))
    .mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockResolvedValueOnce(Response.json(status))
    .mockResolvedValueOnce(Response.json(provenance));
  vi.stubGlobal("fetch", fetch);

  expect(await listDirectoryMappings("")).toEqual(page);
  expect(await listDirectoryMappings("next")).toEqual(page);
  expect(await createDirectoryMapping(input)).toEqual(mapping);
  const update = { role: "maintainer", revision: 3 } as const;
  expect(await updateDirectoryMapping("mapping", update)).toEqual(mapping);
  await deleteDirectoryMapping("mapping", 3);
  expect(await getDirectoryStatus("mapping", "person")).toEqual(status);
  expect(await getDirectoryProvenance("project", "person")).toEqual(provenance);

  expect(
    fetch.mock.calls.map(([url, init]) => [
      url,
      init.method,
      init.body,
      init.credentials,
    ]),
  ).toEqual([
    [`${root}/mappings`, undefined, undefined, "include"],
    [`${root}/mappings?after=next`, undefined, undefined, "include"],
    [`${root}/mappings`, "POST", JSON.stringify(input), "include"],
    [`${root}/mappings/mapping`, "PATCH", JSON.stringify(update), "include"],
    [`${root}/mappings/mapping?revision=3`, "DELETE", undefined, "include"],
    [
      `${root}/mappings/mapping/status?principal_id=person`,
      undefined,
      undefined,
      "include",
    ],
    [
      `${root}/provenance?project_id=project&principal_id=person`,
      undefined,
      undefined,
      "include",
    ],
  ]);
});

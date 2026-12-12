import { afterEach, describe, expect, it, vi } from "vitest";
import {
  createServiceAccount,
  disableServiceAccount,
  getServiceAccount,
  grantServiceAccountProject,
  issueServiceAccountCredential,
  listServiceAccountCredentials,
  listServiceAccounts,
  reactivateServiceAccount,
  removeServiceAccountProject,
  revokeServiceAccountCredential,
  updateServiceAccount,
} from "./serviceAccountClient";

const account = { id: "account/id", slug: "example" };
const grant = { project_id: "project/id", role: "viewer" };
const detail = { ...account, project_grants: [grant] };
const credential = { id: "credential/id", display_prefix: "coyote_sa_example" };
const issuance = { credential, secret: "coyote_sa_fixture_secret" };
const create = { slug: "example", display_name: "Example" };
const update = { description: null };
const viewer = { role: "viewer" } as const;
const issue = { name: "Consumer", scopes: ["build:read" as const] };

afterEach(() => vi.unstubAllGlobals());

describe("service account API", () => {
  it.each([
    {
      method: "GET",
      path: "",
      data: { service_accounts: [account] },
      expected: [account],
      call: listServiceAccounts,
    },
    {
      method: "POST",
      path: "",
      body: create,
      data: account,
      expected: account,
      status: 201,
      call: () => createServiceAccount(create),
    },
    {
      method: "GET",
      path: "/account%2Fid",
      data: detail,
      expected: detail,
      call: () => getServiceAccount(account.id),
    },
    {
      method: "PATCH",
      path: "/account%2Fid",
      body: update,
      data: account,
      expected: account,
      call: () => updateServiceAccount(account.id, update),
    },
    {
      method: "PUT",
      path: "/account%2Fid/projects/project%2Fid",
      body: viewer,
      data: grant,
      expected: grant,
      call: () =>
        grantServiceAccountProject(account.id, grant.project_id, viewer),
    },
    {
      method: "DELETE",
      path: "/account%2Fid/projects/project%2Fid",
      status: 204,
      call: () => removeServiceAccountProject(account.id, grant.project_id),
    },
    {
      method: "POST",
      path: "/account%2Fid/disable",
      data: account,
      expected: account,
      call: () => disableServiceAccount(account.id),
    },
    {
      method: "POST",
      path: "/account%2Fid/reactivate",
      data: account,
      expected: account,
      call: () => reactivateServiceAccount(account.id),
    },
    {
      method: "GET",
      path: "/account%2Fid/credentials",
      data: { credentials: [credential] },
      expected: [credential],
      call: () => listServiceAccountCredentials(account.id),
    },
    {
      method: "POST",
      path: "/account%2Fid/credentials",
      body: issue,
      data: issuance,
      expected: issuance,
      status: 201,
      call: () => issueServiceAccountCredential(account.id, issue),
    },
    {
      method: "DELETE",
      path: "/account%2Fid/credentials/credential%2Fid",
      status: 204,
      call: () => revokeServiceAccountCredential(account.id, credential.id),
    },
  ])(
    "uses $method $path with a browser session",
    async ({ method, path, body, data, expected, status, call }) => {
      const fetchMock = vi
        .fn()
        .mockResolvedValue(
          status === 204
            ? new Response(null, { status })
            : Response.json({ data }, { status }),
        );
      vi.stubGlobal("fetch", fetchMock);

      expect(await call()).toEqual(expected);
      expect(fetchMock).toHaveBeenCalledExactlyOnceWith(
        `/api/admin/service-accounts${path}`,
        {
          credentials: "include",
          ...(method === "GET" ? {} : { method }),
          ...(body
            ? {
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify(body),
              }
            : {}),
        },
      );
    },
  );

  it("propagates structured errors from JSON and no-content helpers", async () => {
    const error = {
      code: "forbidden",
      message: "same-origin request required",
    };
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockImplementation(() =>
          Promise.resolve(Response.json({ error }, { status: 403 })),
        ),
    );

    for (const call of [
      () => disableServiceAccount(account.id),
      () => revokeServiceAccountCredential(account.id, credential.id),
    ]) {
      await expect(call()).rejects.toMatchObject({
        status: 403,
        code: "forbidden",
        message: "API 403: same-origin request required",
      });
    }
  });
});

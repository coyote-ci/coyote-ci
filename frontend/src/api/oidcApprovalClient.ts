import { deleteNoContent, fetchJSON, requestNoContent } from "./request";

export type ApprovalMethod = "verified_email" | "exact_subject";

export interface OIDCRegistration {
  kind?: "oidc" | "github" | "google";
  id: string;
  label: string;
  tenant: string;
  issuer: string;
  approval_methods: string[];
}

export type OIDCApproval = { registration_id: string; tenant: string } & (
  | { method: "verified_email" }
  | { method: "exact_subject"; issuer: string; subject: string }
);

function approvalPath(userID: string) {
  return `/users/${encodeURIComponent(userID)}/oidc-approval`;
}

export async function readOIDCApproval(userID: string, signal: AbortSignal) {
  const { data } = await fetchJSON<{ data: { approval: OIDCApproval | null } }>(
    approvalPath(userID),
    { signal },
  );
  return data.approval;
}

export async function listOIDCRegistrations(signal: AbortSignal) {
  const { data } = await fetchJSON<{ data: OIDCRegistration[] }>(
    "/admin/oidc/registrations",
    { signal },
  );
  return data;
}

export function writeOIDCApproval(
  userID: string,
  approval: OIDCApproval | null,
) {
  return approval === null
    ? deleteNoContent(approvalPath(userID))
    : requestNoContent(approvalPath(userID), {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(approval),
      });
}

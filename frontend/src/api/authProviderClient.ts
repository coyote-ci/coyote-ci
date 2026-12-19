import type {
  AuthProviderCandidate,
  AuthProviderCommand,
  AuthProviderVerification,
  ManagedAuthProviderCatalog,
  ManagedAuthProviderRevision,
} from "../types/authProvider";
import { fetchJSON, postJSON, postNoBodyJSON } from "./request";

type Envelope<Result> = { data: Result };
const root = "/admin/auth/providers";
const verifications = `${root}/verifications`;

export async function getAuthProviderCatalog(signal?: AbortSignal) {
  return (
    await fetchJSON<Envelope<ManagedAuthProviderCatalog>>(root, { signal })
  ).data;
}

export async function getAuthProviderHistory(
  before?: number,
  signal?: AbortSignal,
) {
  const query =
    before === undefined
      ? ""
      : `?${new URLSearchParams({ before: String(before) })}`;
  return (
    await fetchJSON<Envelope<ManagedAuthProviderRevision[]>>(
      `${root}/revisions${query}`,
      { signal },
    )
  ).data;
}

export function stageAuthProviderCandidate(candidate: AuthProviderCandidate) {
  return postJSON<Envelope<AuthProviderVerification>, AuthProviderCandidate>(
    verifications,
    candidate,
  ).then(({ data }) => data);
}

export async function getAuthProviderVerification(
  id: string,
  signal?: AbortSignal,
) {
  return (
    await fetchJSON<Envelope<AuthProviderVerification>>(
      `${verifications}/${encodeURIComponent(id)}`,
      { signal },
    )
  ).data;
}

export async function authorizeAuthProvider(id: string, providerID: string) {
  return (
    await postNoBodyJSON<Envelope<{ authorization_url: string }>>(
      `${verifications}/${encodeURIComponent(id)}/providers/${encodeURIComponent(providerID)}/authorize`,
    )
  ).data;
}

export async function changeAuthProviderCatalog(command: AuthProviderCommand) {
  return (
    await fetchJSON<Envelope<ManagedAuthProviderCatalog>>(root, {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(command),
    })
  ).data;
}

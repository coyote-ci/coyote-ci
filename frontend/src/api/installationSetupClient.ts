import type { AuthProviderSettings } from "../types/authProvider";
import type {
  InstallationStatus,
  SetupProfile,
  SetupProgress,
} from "../types/installationSetup";
import { APIError, BASE, fetchJSON, requestNoContent } from "./request";

const root = "/setup";
const readOptions = {
  cache: "no-store",
  credentials: "same-origin",
  mode: "same-origin",
} as const;

function write(method: "POST" | "PUT", payload?: object): RequestInit {
  return {
    ...readOptions,
    method,
    ...(payload && {
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    }),
  };
}

export async function getInstallationStatus(signal?: AbortSignal) {
  const result = await fetchJSON<{ status: InstallationStatus }>(
    `${root}/status`,
    { ...readOptions, signal },
  );
  if (
    result?.status !== "setup_required" &&
    result?.status !== "starting" &&
    result?.status !== "ready"
  ) {
    throw new Error("Invalid installation status");
  }
  return result.status;
}

export async function redeemSetupCode(code: string) {
  const response = await fetch(
    `${BASE}${root}/session`,
    write("POST", { code }),
  );
  if (response.ok) return;
  const seconds = Number(response.headers.get("Retry-After"));
  throw new SetupCodeError(
    response.status,
    Number.isFinite(seconds) && seconds > 0 ? seconds : 10,
  );
}

export class SetupCodeError extends APIError {
  retryAfter: number;

  constructor(status: number, retryAfter: number) {
    super(status, "Setup code redemption failed");
    this.retryAfter = retryAfter;
  }
}

export function getSetupSession(signal?: AbortSignal) {
  return fetchJSON<{ expires_at: string }>(`${root}/session`, {
    ...readOptions,
    signal,
  });
}

export function getSetupProgress(signal?: AbortSignal) {
  return fetchJSON<SetupProgress>(`${root}/progress`, {
    ...readOptions,
    signal,
  });
}

export function validateSetupStorage() {
  return requestNoContent(`${root}/storage/validate`, write("POST"));
}

export function saveSetupProvider(
  revision: number,
  provider: AuthProviderSettings,
  credential: string,
) {
  return fetchJSON<{ revision: number }>(
    `${root}/provider`,
    write("PUT", { revision, provider, credential }),
  );
}

export function authorizeSetupProvider(revision: number) {
  return fetchJSON<{ authorization_url: string }>(
    `${root}/provider/authorize`,
    write("POST", { revision }),
  );
}

export function completeSetup(revision: number, profile: SetupProfile) {
  return requestNoContent(
    `${root}/complete`,
    write("POST", { revision, ...profile }),
  );
}

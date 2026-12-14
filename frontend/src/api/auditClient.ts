import type {
  AuditFilters,
  AuditPage,
  ProjectAuditEvent,
  SystemAuditEvent,
} from "../types/audit";
import type { DataEnvelope } from "../types/build";
import { fetchJSON } from "./request";

type AuditRequest = AuditFilters & { cursor?: string };

async function listAuditEvents<Event>(
  path: string,
  request: AuditRequest,
  signal?: AbortSignal,
): Promise<AuditPage<Event>> {
  const params = new URLSearchParams();
  for (const [name, value] of Object.entries(request)) {
    if (value !== undefined && value !== "") params.set(name, String(value));
  }
  const { data } = await fetchJSON<DataEnvelope<AuditPage<Event>>>(
    params.size ? `${path}?${params}` : path,
    { signal, cache: "no-store" },
  );
  return data;
}

export function listSystemAuditEvents(
  request: AuditRequest,
  signal?: AbortSignal,
) {
  return listAuditEvents<SystemAuditEvent>(
    "/admin/audit-events",
    request,
    signal,
  );
}

export function listProjectAuditEvents(
  projectID: string,
  request: AuditRequest,
  signal?: AbortSignal,
) {
  return listAuditEvents<ProjectAuditEvent>(
    `/projects/${encodeURIComponent(projectID)}/audit-events`,
    request,
    signal,
  );
}

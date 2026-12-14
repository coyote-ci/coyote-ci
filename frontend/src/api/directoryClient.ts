import type {
  CreateDirectoryMapping,
  DirectoryMapping,
  DirectoryMappings,
  DirectoryProvenance,
  DirectoryStatus,
  UpdateDirectoryMapping,
} from "../types/directory";
import { deleteNoContent, fetchJSON, postJSON } from "./request";

const root = "/admin/directory";
const mappings = `${root}/mappings`;
type MappingEnvelope = { data: DirectoryMapping };

function mappingPath(id: string) {
  return `${mappings}/${encodeURIComponent(id)}`;
}

export function listDirectoryMappings(after: string, signal?: AbortSignal) {
  const query = after ? `?${new URLSearchParams({ after })}` : "";
  return fetchJSON<DirectoryMappings>(`${mappings}${query}`, { signal });
}

export async function createDirectoryMapping(input: CreateDirectoryMapping) {
  const { data } = await postJSON<MappingEnvelope, CreateDirectoryMapping>(
    mappings,
    input,
  );
  return data;
}

export async function updateDirectoryMapping(
  id: string,
  input: UpdateDirectoryMapping,
) {
  const { data } = await fetchJSON<MappingEnvelope>(mappingPath(id), {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
  return data;
}

export function deleteDirectoryMapping(id: string, revision: number) {
  return deleteNoContent(
    `${mappingPath(id)}?${new URLSearchParams({ revision: String(revision) })}`,
  );
}

export function getDirectoryStatus(
  id: string,
  principalID: string,
  signal?: AbortSignal,
) {
  const query = new URLSearchParams({ principal_id: principalID });
  return fetchJSON<DirectoryStatus>(`${mappingPath(id)}/status?${query}`, {
    signal,
  });
}

export function getDirectoryProvenance(
  projectID: string,
  principalID: string,
  signal?: AbortSignal,
) {
  const query = new URLSearchParams({
    project_id: projectID,
    principal_id: principalID,
  });
  return fetchJSON<DirectoryProvenance>(`${root}/provenance?${query}`, {
    signal,
  });
}

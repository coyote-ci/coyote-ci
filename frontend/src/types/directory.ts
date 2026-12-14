import type { ProjectMemberRole } from "./identity";

export type DirectoryRole = Extract<ProjectMemberRole, "viewer" | "maintainer">;

export interface CreateDirectoryMapping {
  project_id: string;
  group_id: string;
  role: DirectoryRole;
}

export interface DirectoryMapping extends CreateDirectoryMapping {
  id: string;
  revision: number;
}

export interface DirectoryMappings {
  enabled: boolean;
  mappings: DirectoryMapping[];
  next_after?: string;
}

export interface UpdateDirectoryMapping {
  role: DirectoryRole;
  revision: number;
}

export interface DirectoryStatus {
  state:
    | "disabled"
    | "ineligible"
    | "unconfirmed"
    | "invalidated"
    | "expired"
    | "stale"
    | "fresh";
  observed_at?: string;
  expires_at?: string;
  next_attempt_at?: string;
  in_progress: boolean;
}

export interface DirectoryProvenance {
  enabled: boolean;
  manual_role?: ProjectMemberRole;
  directory_role?: DirectoryRole;
}

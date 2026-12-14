import type { ProjectMemberRole } from "./identity";

export interface AuditFilters {
  from?: string;
  until?: string;
  operation?: string;
  outcome?: string;
  actor_id?: string;
  target_id?: string;
  limit?: number;
}

type AuditEvent = {
  id: string;
  occurred_at: string;
  operation: string;
  target: { kind: string; id: string; principal_id?: string };
};

export type SystemAuditEvent = AuditEvent & {
  project_id?: string;
  actor: {
    kind?: string;
    origin: string;
    principal_id?: string;
    credential_id?: string;
  };
  request_id: string;
  outcome: string;
  audience: string;
  metadata: unknown;
};

export type ProjectAuditEvent = AuditEvent & {
  project_id: string;
  actor_principal_id?: string;
  membership?: {
    before_role?: ProjectMemberRole;
    after_role?: ProjectMemberRole;
  };
  project_update?: {
    name_changed?: boolean;
    slug_changed?: boolean;
    description_changed?: boolean;
    visibility_changed?: boolean;
  };
};

export interface AuditPage<Event> {
  events: Event[];
  next_cursor?: string;
}

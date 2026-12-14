import {
  CancelledError,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";
import { listProjectMembers } from "../api";
import {
  canReadAudit,
  captureAuthCacheSession,
  useAuth,
  type AuthContextValue,
} from "../auth-context";

export function auditIdentity(auth: AuthContextValue) {
  return JSON.stringify([auth.authMode, auth.authMethod, auth.currentUser?.id]);
}

export function readForAuditSession<Result>(
  client: QueryClient,
  signal: AbortSignal,
  read: () => Promise<Result>,
): Promise<Result> {
  const isCurrent = captureAuthCacheSession(client);
  return read().finally(() => {
    if (signal.aborted || !isCurrent()) throw new CancelledError();
  });
}

export function projectAuditAccessKey(projectID: string, identity: string) {
  return ["projectMembers", projectID, "audit-access", identity] as const;
}

export function useProjectAuditAccess(projectID: string) {
  const auth = useAuth();
  const client = useQueryClient();
  const interactive = canReadAudit(auth);
  const needsMembership = interactive && !auth.isGlobalAdmin;
  const membership = useQuery({
    queryKey: projectAuditAccessKey(projectID, auditIdentity(auth)),
    queryFn: ({ signal }) =>
      readForAuditSession(client, signal, async () => {
        const members = await listProjectMembers(projectID, signal);
        return members.some(
          (member) =>
            member.user_id === auth.currentUser?.id && member.role === "owner",
        );
      }),
    enabled: needsMembership,
    retry: false,
    staleTime: 0,
    gcTime: 0,
  });
  return {
    allowed:
      interactive &&
      (auth.isGlobalAdmin || (membership.isSuccess && membership.data)),
    loading: needsMembership && membership.isPending,
    error: needsMembership ? membership.error : null,
  };
}

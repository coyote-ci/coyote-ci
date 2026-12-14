import { useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  APIError,
  listProjectAuditEvents,
  listSystemAuditEvents,
} from "../api";
import { useAuth } from "../auth-context";
import {
  auditIdentity,
  projectAuditAccessKey,
  readForAuditSession,
} from "./useAuditAccess";
import type {
  AuditFilters,
  AuditPage,
  ProjectAuditEvent,
  SystemAuditEvent,
} from "../types/audit";
import { AuditEventTable, AuditFilterForm } from "./AuditLog.sections";

type Scope =
  { audience: "system" } | { audience: "project"; projectID: string };

export function AuditAccessDenied() {
  return (
    <p role="alert" className="error-text">
      Audit log access denied.
    </p>
  );
}

export function AuditLoadError({ error }: { error: unknown }) {
  const status = error instanceof APIError ? error.status : undefined;
  return (
    <p role="alert" className="error-text">
      {status === 503
        ? "The audit log is temporarily unavailable."
        : status === 400
          ? "The audit filters or page cursor are invalid."
          : "Unable to load the audit log."}
    </p>
  );
}

export function AuditLog({ scope }: { scope: Scope }) {
  const identity = auditIdentity(useAuth());
  const projectID = scope.audience === "project" ? scope.projectID : undefined;
  return (
    <AuditLogFeed
      key={JSON.stringify([identity, scope.audience, projectID])}
      identity={identity}
      scope={scope}
    />
  );
}

function AuditLogFeed({ identity, scope }: { identity: string; scope: Scope }) {
  const client = useQueryClient();
  const [filters, setFilters] = useState<AuditFilters>({});
  const [history, setHistory] = useState<string[]>([]);
  const cursor = history.at(-1);
  const projectID = scope.audience === "project" ? scope.projectID : undefined;
  const query = useQuery({
    queryKey: [
      "audit-events",
      identity,
      scope.audience,
      projectID,
      filters,
      cursor,
    ],
    queryFn: ({
      signal,
    }): Promise<AuditPage<SystemAuditEvent | ProjectAuditEvent>> =>
      readForAuditSession<AuditPage<SystemAuditEvent | ProjectAuditEvent>>(
        client,
        signal,
        () =>
          scope.audience === "system"
            ? listSystemAuditEvents({ ...filters, cursor }, signal)
            : listProjectAuditEvents(
                scope.projectID,
                { ...filters, cursor },
                signal,
              ),
      ),
    retry: false,
    staleTime: 0,
    gcTime: 0,
  });
  const page = query.isSuccess ? query.data : undefined;
  const next = page?.next_cursor;
  const denied =
    query.error instanceof APIError &&
    [401, 403, 404].includes(query.error.status);
  useEffect(() => {
    if (denied && projectID) {
      void client.invalidateQueries({
        queryKey: projectAuditAccessKey(projectID, identity),
        exact: true,
      });
    }
  }, [client, denied, identity, projectID]);
  if (denied) return <AuditAccessDenied />;

  return (
    <section
      className="ci-workspace"
      aria-label={`${scope.audience === "system" ? "System" : "Project"} audit log`}
    >
      <AuditFilterForm
        onApply={(value) => {
          setFilters(value);
          setHistory([]);
        }}
      />
      {query.isFetching || query.isPending ? (
        <p role="status">Loading audit events...</p>
      ) : query.isError ? (
        <div>
          <AuditLoadError error={query.error} />
          <div className="detail-actions-row">
            <button type="button" onClick={() => void query.refetch()}>
              Retry
            </button>
            {cursor && (
              <button type="button" onClick={() => setHistory([])}>
                First page
              </button>
            )}
          </div>
        </div>
      ) : page?.events.length ? (
        <AuditEventTable
          key={cursor ?? "first"}
          audience={scope.audience}
          events={page.events}
        />
      ) : (
        <p className="empty" role="status">
          No audit events found.
        </p>
      )}
      {page && !query.isFetching && (cursor || next) && (
        <nav className="detail-actions-row" aria-label="Audit log pages">
          <button
            type="button"
            disabled={!cursor}
            onClick={() => setHistory((current) => current.slice(0, -1))}
          >
            Previous
          </button>
          <button
            type="button"
            disabled={!next}
            onClick={() => {
              if (next) setHistory((current) => [...current, next]);
            }}
          >
            Next
          </button>
        </nav>
      )}
    </section>
  );
}

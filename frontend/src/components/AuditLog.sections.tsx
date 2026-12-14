import type { FormEvent } from "react";
import type {
  AuditFilters,
  ProjectAuditEvent,
  SystemAuditEvent,
} from "../types/audit";
import { formatTime } from "../utils/time";

const origins: ReadonlyMap<string, string> = new Map([
  ["oidc", "Human (OIDC)"],
  ["trusted_header", "Human (trusted header)"],
  ["human_pat", "Human (personal access token)"],
  ["machine_credential", "Machine (service account)"],
  ["system", "System"],
  ["bootstrap", "Bootstrap"],
  ["auth_disabled", "Authentication disabled"],
  ["legacy", "Legacy attribution"],
]);

function label(value: string): string {
  const words = value.replace(/[._-]+/g, " ");
  return words.charAt(0).toUpperCase() + words.slice(1);
}

function describeOperation(operation: string): string {
  const separator = operation.lastIndexOf(".");
  if (separator < 1) return label(operation);
  return `${label(operation.slice(0, separator))}: ${operation.slice(separator + 1).replaceAll("_", " ")}`;
}

function describeActor(actor: SystemAuditEvent["actor"]): string {
  return (
    origins.get(actor.origin) ??
    `${actor.kind ? label(actor.kind) : "Unknown actor"} (${actor.origin})`
  );
}

function timeFilter(value: FormDataEntryValue | null) {
  return value ? new Date(String(value)).toISOString() : undefined;
}

export function AuditFilterForm({
  onApply,
}: {
  onApply: (filters: AuditFilters) => void;
}) {
  function apply(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const limit = form.get("limit");
    onApply({
      from: timeFilter(form.get("from")),
      until: timeFilter(form.get("until")),
      operation: String(form.get("operation")).trim() || undefined,
      outcome: String(form.get("outcome")) || undefined,
      actor_id: String(form.get("actor_id")).trim() || undefined,
      target_id: String(form.get("target_id")).trim() || undefined,
      limit: limit ? Number(limit) : undefined,
    });
  }

  return (
    <form
      className="audit-filters"
      aria-label="Audit log filters"
      onSubmit={apply}
      onReset={() => onApply({})}
    >
      <div className="detail-actions-row">
        <label>
          From (local time)
          <input name="from" type="datetime-local" />
        </label>
        <label>
          Until (local time)
          <input name="until" type="datetime-local" />
        </label>
        <label>
          Operation
          <input name="operation" placeholder="project.update" />
        </label>
        <label>
          Outcome
          <select name="outcome" defaultValue="">
            <option value="">Any outcome</option>
            <option value="success">Success</option>
            <option value="denied">Denied</option>
          </select>
        </label>
        <label>
          Actor ID
          <input name="actor_id" />
        </label>
        <label>
          Target ID
          <input name="target_id" />
        </label>
        <label>
          Page size
          <input
            name="limit"
            type="number"
            min={1}
            max={100}
            placeholder="50"
          />
        </label>
      </div>
      <div className="detail-actions-row">
        <button type="submit">Apply filters</button>
        <button type="reset">Clear filters</button>
      </div>
    </form>
  );
}

type Event = SystemAuditEvent | ProjectAuditEvent;

export function AuditEventTable({
  audience,
  events,
}: {
  audience: "system" | "project";
  events: Event[];
}) {
  return (
    <div
      className="audit-table-scroll"
      tabIndex={0}
      role="region"
      aria-label="Audit events table"
    >
      <table className="table" aria-label="Audit events, newest first">
        <thead>
          <tr>
            <th scope="col">Timestamp</th>
            <th scope="col">Actor</th>
            <th scope="col">Action</th>
            <th scope="col">Resource target</th>
            <th scope="col">Outcome</th>
          </tr>
        </thead>
        <tbody>
          {events.map((event) => {
            const system =
              audience === "system" && "actor" in event ? event : undefined;
            const project =
              audience === "project" && !("actor" in event) ? event : undefined;
            const actorID =
              system?.actor.principal_id ?? project?.actor_principal_id;
            return (
              <tr key={event.id}>
                <td>
                  <time dateTime={event.occurred_at}>
                    {formatTime(event.occurred_at)}
                  </time>
                </td>
                <td>
                  <div>
                    {system
                      ? describeActor(system.actor)
                      : actorID
                        ? "Principal"
                        : "Attribution unavailable"}
                  </div>
                  {actorID && <code>{actorID}</code>}
                </td>
                <td>
                  <details>
                    <summary>{describeOperation(event.operation)}</summary>
                    <dl>
                      <dt>Event ID</dt>
                      <dd>
                        <code>{event.id}</code>
                      </dd>
                      <dt>Operation</dt>
                      <dd>
                        <code>{event.operation}</code>
                      </dd>
                      {event.project_id && (
                        <>
                          <dt>Project ID</dt>
                          <dd>
                            <code>{event.project_id}</code>
                          </dd>
                        </>
                      )}
                      {event.target.principal_id && (
                        <>
                          <dt>Target principal ID</dt>
                          <dd>
                            <code>{event.target.principal_id}</code>
                          </dd>
                        </>
                      )}
                      {system && (
                        <>
                          <dt>Audience</dt>
                          <dd>{label(system.audience)}</dd>
                          {system.request_id && (
                            <>
                              <dt>Request ID</dt>
                              <dd>
                                <code>{system.request_id}</code>
                              </dd>
                            </>
                          )}
                          {system.actor.credential_id && (
                            <>
                              <dt>Calling credential ID</dt>
                              <dd>
                                <code>{system.actor.credential_id}</code>
                              </dd>
                            </>
                          )}
                          {system.metadata != null && (
                            <>
                              <dt>Metadata</dt>
                              <dd>
                                <pre>
                                  {JSON.stringify(system.metadata, null, 2)}
                                </pre>
                              </dd>
                            </>
                          )}
                        </>
                      )}
                      {project && <ProjectEventDetails event={project} />}
                    </dl>
                  </details>
                </td>
                <td>
                  <div>{label(event.target.kind)}</div>
                  {event.target.id && <code>{event.target.id}</code>}
                </td>
                <td>{system ? label(system.outcome) : "Not provided"}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

function ProjectEventDetails({ event }: { event: ProjectAuditEvent }) {
  const update = event.project_update;
  const changed = [
    update?.name_changed && "Name",
    update?.slug_changed && "Slug",
    update?.description_changed && "Description",
    update?.visibility_changed && "Visibility",
  ].filter(Boolean);
  return (
    <>
      {event.membership?.before_role && (
        <>
          <dt>Previous role</dt>
          <dd>{label(event.membership.before_role)}</dd>
        </>
      )}
      {event.membership?.after_role && (
        <>
          <dt>New role</dt>
          <dd>{label(event.membership.after_role)}</dd>
        </>
      )}
      {changed.length > 0 && (
        <>
          <dt>Changed fields</dt>
          <dd>{changed.join(", ")}</dd>
        </>
      )}
    </>
  );
}

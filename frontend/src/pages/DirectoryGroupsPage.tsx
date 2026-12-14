import { useLayoutEffect, useRef, useState, type FormEvent } from "react";
import {
  CancelledError,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import {
  APIError,
  createDirectoryMapping,
  deleteDirectoryMapping,
  getDirectoryProvenance,
  getDirectoryStatus,
  listDirectoryMappings,
  listProjects,
  updateDirectoryMapping,
} from "../api";
import {
  canManageDirectoryGroups,
  captureAuthCacheSession,
  useAuth,
} from "../auth-context";
import { PageHeader } from "../components/PageHeader";
import type {
  DirectoryMapping,
  DirectoryRole,
  DirectoryStatus,
} from "../types/directory";
import type { Project } from "../types/project";
import { formatTime } from "../utils/time";

const denied =
  "An active native OIDC global administrator session is required.";
const manualGrants =
  "Removing a mapping does not remove independent manual grants.";

function isDenied(error: unknown) {
  return (
    error instanceof APIError && (error.status === 401 || error.status === 403)
  );
}

function errorMessage(error: unknown, fallback: string) {
  if (!(error instanceof APIError)) return fallback;
  if (error.code === "directory_disabled")
    return "Directory integration is disabled.";
  switch (error.status) {
    case 400:
      return "Check the project, principal ID, or mapping details and try again.";
    case 404:
      return "The mapping or project is no longer available.";
    case 503:
      return "The directory service is temporarily unavailable.";
    default:
      return fallback;
  }
}

function ErrorNotice({ message }: { message: string }) {
  return (
    <p className="error-text" role="alert">
      {message}
    </p>
  );
}

function readField(form: FormData, field: string) {
  return String(form.get(field) ?? "").trim();
}

function readRole(form: FormData): DirectoryRole | undefined {
  const role = form.get("role");
  if (role === "viewer" || role === "maintainer") return role;
}

function RoleSelect({
  role = "viewer",
  label,
}: {
  role?: DirectoryRole;
  label: string;
}) {
  return (
    <select name="role" aria-label={label} defaultValue={role}>
      <option value="viewer">Viewer</option>
      <option value="maintainer">Maintainer</option>
    </select>
  );
}

function ProjectSelect({
  projects,
  label,
  onSelect,
}: {
  projects: Project[];
  label: string;
  onSelect?: (id: string) => void;
}) {
  return (
    <label>
      {label}
      <select
        name="project"
        required
        defaultValue=""
        onChange={(event) => onSelect?.(event.target.value)}
      >
        <option value="" disabled>
          Select a project
        </option>
        {projects.map((project) => (
          <option key={project.id} value={project.id}>
            {project.name} ({project.slug})
          </option>
        ))}
      </select>
    </label>
  );
}

export function DirectoryGroupsPage() {
  const auth = useAuth();
  if (auth.authStatus === "loading")
    return <p role="status">Loading authorization...</p>;
  const identity = canManageDirectoryGroups(auth) && auth.currentUser?.id;
  return (
    <div className="ci-workspace">
      <PageHeader title="Directory Groups" />
      {identity ? (
        <DirectorySession key={identity} identity={identity} />
      ) : (
        <ErrorNotice message={denied} />
      )}
    </div>
  );
}

type DirectoryScope = readonly ["directory-admin", string];
type DirectoryRead = <Result>(
  signal: AbortSignal,
  request: () => Promise<Result>,
) => Promise<Result>;

function DirectorySession({ identity }: { identity: string }) {
  const client = useQueryClient();
  const { refreshCurrentUser } = useAuth();
  const [scope] = useState<DirectoryScope>(() => ["directory-admin", identity]);
  const [currentSession] = useState(() => captureAuthCacheSession(client));
  const [accessError, setAccessError] = useState<string>();
  const mounted = useRef(false);
  const blocked = useRef(false);

  useLayoutEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      if (currentSession()) client.removeQueries({ queryKey: scope });
    };
  }, [client, currentSession, scope]);

  function isCurrent() {
    return mounted.current && !blocked.current && currentSession();
  }

  function blockAccess(error: unknown) {
    if (!isDenied(error)) return false;
    blocked.current = true;
    client.removeQueries({ queryKey: scope });
    const wrongOrigin =
      error instanceof APIError &&
      error.message === "API 403: same-origin request required";
    setAccessError(
      wrongOrigin
        ? "Open Coyote through its configured OIDC browser origin and try again."
        : denied,
    );
    if (!wrongOrigin) void refreshCurrentUser();
    return true;
  }

  const read: DirectoryRead = async (signal, request) => {
    if (!isCurrent() || signal.aborted)
      throw new CancelledError({ silent: true });
    try {
      const result = await request();
      if (!isCurrent() || signal.aborted)
        throw new CancelledError({ silent: true });
      return result;
    } catch (error) {
      if (isCurrent() && !signal.aborted) blockAccess(error);
      throw error;
    }
  };

  return accessError ? (
    <ErrorNotice message={accessError} />
  ) : (
    <DirectoryWorkspace
      scope={scope}
      read={read}
      isCurrent={isCurrent}
      blockAccess={blockAccess}
    />
  );
}

function DirectoryWorkspace({
  scope,
  read,
  isCurrent,
  blockAccess,
}: {
  scope: DirectoryScope;
  read: DirectoryRead;
  isCurrent: () => boolean;
  blockAccess: (error: unknown) => boolean;
}) {
  const client = useQueryClient();
  const [cursors, setCursors] = useState([""]);
  const [message, setMessage] = useState<string>();
  const [pending, setPending] = useState(false);
  const inFlight = useRef(false);
  const cursor = cursors[cursors.length - 1];
  const page = useQuery({
    queryKey: [...scope, "mappings", cursor],
    queryFn: ({ signal }) =>
      read(signal, () => listDirectoryMappings(cursor, signal)),
    retry: false,
    gcTime: 0,
  });
  const projects = useQuery({
    queryKey: [...scope, "projects"],
    queryFn: ({ signal }) => read(signal, listProjects),
    retry: false,
  });

  async function change(
    operation: () => Promise<unknown>,
    conflict: string,
    onSuccess?: () => void,
  ) {
    if (!isCurrent() || inFlight.current || page.isFetching) return;
    inFlight.current = true;
    setPending(true);
    setMessage(undefined);
    try {
      await operation();
      if (!isCurrent()) return;
      onSuccess?.();
      await refresh();
    } catch (error) {
      if (!isCurrent() || blockAccess(error)) return;
      if (error instanceof APIError && error.status === 409) {
        setMessage(conflict);
        await refresh();
      } else {
        setMessage(
          errorMessage(error, "Could not save the directory mapping."),
        );
        if (error instanceof APIError && error.status === 503) await refresh();
      }
    } finally {
      inFlight.current = false;
      if (isCurrent()) setPending(false);
    }
  }

  function refresh() {
    return client.invalidateQueries({
      queryKey: scope,
      predicate: ({ queryKey }) => queryKey[2] !== "projects",
    });
  }

  function create(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = event.currentTarget;
    const values = new FormData(form);
    const role = readRole(values);
    const groupID = readField(values, "group");
    const projectID = readField(values, "project");
    if (!role || !groupID || !projectID) return;
    void change(
      () =>
        createDirectoryMapping({
          group_id: groupID,
          project_id: projectID,
          role,
        }),
      "This project and group already have a mapping. Review the refreshed mappings before retrying.",
      () => form.reset(),
    );
  }

  function update(
    event: FormEvent<HTMLFormElement>,
    mapping: DirectoryMapping,
  ) {
    event.preventDefault();
    const role = readRole(new FormData(event.currentTarget));
    if (!role || role === mapping.role) return;
    void change(
      () =>
        updateDirectoryMapping(mapping.id, {
          role,
          revision: mapping.revision,
        }),
      revisionConflict,
    );
  }

  function remove(mapping: DirectoryMapping) {
    if (
      !window.confirm(
        `Remove the mapping for external group ID ${mapping.group_id}? ${manualGrants}`,
      )
    )
      return;
    void change(
      () => deleteDirectoryMapping(mapping.id, mapping.revision),
      revisionConflict,
    );
  }

  const mappings = page.data?.mappings ?? [];
  const projectOptions = projects.isError ? [] : (projects.data ?? []);
  const locked = pending || page.isFetching;
  return (
    <>
      <section className="settings-panel" aria-label="Directory mappings">
        <h2>Directory mappings</h2>
        <p className="subtle-text">
          A mapping does not grant access on its own. Directory grants require
          valid membership evidence. {manualGrants}
        </p>
        {message && <ErrorNotice message={message} />}
        {page.isPending ? (
          <p role="status">Loading directory mappings...</p>
        ) : page.isError ? (
          <>
            <ErrorNotice
              message={errorMessage(
                page.error,
                "Could not load directory mappings.",
              )}
            />
            <button
              type="button"
              disabled={locked}
              onClick={() => void page.refetch()}
            >
              Retry mappings
            </button>
          </>
        ) : !page.data.enabled ? (
          <p role="status">Directory integration is disabled.</p>
        ) : (
          <>
            {projectOptions.length > 0 && (
              <form
                className="job-form"
                onSubmit={create}
                aria-label="Create mapping"
              >
                <fieldset className="job-form-fieldset" disabled={locked}>
                  <label>
                    Immutable external group ID
                    <input
                      name="group"
                      required
                      maxLength={256}
                      pattern="[A-Za-z0-9_\-]+"
                    />
                  </label>
                  <ProjectSelect
                    projects={projectOptions}
                    label="Mapping project"
                  />
                  <label>
                    Mapped role
                    <RoleSelect label="New mapping role" />
                  </label>
                  <button type="submit">Create mapping</button>
                </fieldset>
              </form>
            )}
            {mappings.length === 0 ? (
              <p>No directory mappings on this page.</p>
            ) : (
              <div className="users-table-scroll">
                <table className="table" aria-label="Directory group mappings">
                  <thead>
                    <tr>
                      <th scope="col">External group ID</th>
                      <th scope="col">Project</th>
                      <th scope="col">Mapped role</th>
                      <th scope="col">Actions</th>
                    </tr>
                  </thead>
                  <tbody>
                    {mappings.map((mapping) => (
                      <tr key={mapping.id}>
                        <td>{mapping.group_id}</td>
                        <td>
                          {projectOptions.find(
                            (project) => project.id === mapping.project_id,
                          )?.name ?? mapping.project_id}
                        </td>
                        <td>
                          <form
                            key={mapping.revision}
                            onSubmit={(event) => update(event, mapping)}
                          >
                            <fieldset
                              className="job-form-fieldset"
                              disabled={locked}
                            >
                              <RoleSelect
                                role={mapping.role}
                                label={`Mapped role for ${mapping.group_id}`}
                              />
                              <button
                                type="submit"
                                aria-label={`Save role for ${mapping.group_id}`}
                              >
                                Save role
                              </button>
                            </fieldset>
                          </form>
                        </td>
                        <td>
                          <button
                            type="button"
                            disabled={locked}
                            aria-label={`Remove mapping for ${mapping.group_id}`}
                            onClick={() => remove(mapping)}
                          >
                            Remove
                          </button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </>
        )}
        {(page.data?.enabled || cursors.length > 1) && (
          <nav aria-label="Mapping pages">
            <button
              type="button"
              disabled={locked || cursors.length === 1}
              onClick={() => setCursors(cursors.slice(0, -1))}
            >
              Previous page
            </button>{" "}
            <button
              type="button"
              disabled={locked || page.isError || !page.data?.next_after}
              onClick={() => {
                if (page.data?.next_after)
                  setCursors([...cursors, page.data.next_after]);
              }}
            >
              Next page
            </button>
          </nav>
        )}
      </section>
      <section className="settings-panel" aria-label="Permission inspection">
        <h2>Permission inspection</h2>
        {projects.isPending ? (
          <p role="status">Loading projects...</p>
        ) : projects.isError ? (
          <>
            <ErrorNotice
              message={errorMessage(projects.error, "Could not load projects.")}
            />
            <button type="button" onClick={() => void projects.refetch()}>
              Retry projects
            </button>
          </>
        ) : projectOptions.length === 0 ? (
          <p>No projects available.</p>
        ) : (
          <DirectoryInspection
            scope={scope}
            read={read}
            projects={projectOptions}
            mappings={page.isError ? [] : mappings}
          />
        )}
      </section>
    </>
  );
}

const revisionConflict =
  "The mapping changed or was removed. Review the refreshed mappings before retrying.";

type Inspection = {
  projectID: string;
  principalID: string;
  mappingID?: string;
};

function DirectoryInspection({
  scope,
  read,
  projects,
  mappings,
}: {
  scope: DirectoryScope;
  read: DirectoryRead;
  projects: Project[];
  mappings: DirectoryMapping[];
}) {
  const [inspection, setInspection] = useState<Inspection>();
  const [projectID, setProjectID] = useState("");
  const [message, setMessage] = useState<string>();
  const provenance = useQuery({
    queryKey: [
      ...scope,
      "provenance",
      inspection?.projectID,
      inspection?.principalID,
    ],
    queryFn: ({ signal }) =>
      read(signal, () =>
        getDirectoryProvenance(
          inspection!.projectID,
          inspection!.principalID,
          signal,
        ),
      ),
    enabled: Boolean(inspection),
    retry: false,
    gcTime: 0,
  });
  const status = useQuery({
    queryKey: [
      ...scope,
      "status",
      inspection?.mappingID,
      inspection?.principalID,
    ],
    queryFn: ({ signal }) =>
      read(signal, () =>
        getDirectoryStatus(
          inspection!.mappingID!,
          inspection!.principalID,
          signal,
        ),
      ),
    enabled: Boolean(inspection?.mappingID),
    retry: false,
    gcTime: 0,
  });

  function inspect(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const principalID = readField(form, "principal");
    if (!/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(principalID)) {
      setInspection(undefined);
      setMessage("Enter a local principal ID in canonical UUID format.");
      return;
    }
    setMessage(undefined);
    const mappingID = readField(form, "mapping") || undefined;
    if (
      inspection?.principalID === principalID &&
      inspection.projectID === projectID &&
      inspection.mappingID === mappingID
    ) {
      void provenance.refetch();
      if (mappingID) void status.refetch();
    } else {
      setInspection({ projectID, principalID, mappingID });
    }
  }

  return (
    <>
      <form
        className="job-form"
        onSubmit={inspect}
        aria-label="Inspect permissions"
      >
        <ProjectSelect
          projects={projects}
          label="Inspection project"
          onSelect={setProjectID}
        />
        <label>
          Local principal ID
          <input name="principal" required />
        </label>
        <label>
          Mapping on this page (optional)
          <select key={projectID} name="mapping" defaultValue="">
            <option value="">Project grants only</option>
            {mappings
              .filter((mapping) => mapping.project_id === projectID)
              .map((mapping) => (
                <option key={mapping.id} value={mapping.id}>
                  {mapping.group_id}
                </option>
              ))}
          </select>
        </label>
        <button type="submit">Inspect permissions</button>
      </form>
      {message && <ErrorNotice message={message} />}
      {inspection && (
        <div aria-label="Inspection results">
          <h3>Project grant sources</h3>
          <p className="subtle-text">
            Principal {inspection.principalID} ·{" "}
            {projects.find((project) => project.id === inspection.projectID)
              ?.name ?? inspection.projectID}
          </p>
          {provenance.isFetching ? (
            <p role="status">Loading grant sources...</p>
          ) : provenance.isError ? (
            <ErrorNotice
              message={errorMessage(
                provenance.error,
                "Could not inspect project grant sources.",
              )}
            />
          ) : (
            provenance.data && (
              <dl>
                <dt>Manual role</dt>
                <dd>
                  {provenance.data.manual_role ?? "No manual role reported"}
                </dd>
                <dt>Directory-derived role</dt>
                <dd>
                  {provenance.data.enabled
                    ? (provenance.data.directory_role ??
                      "No directory role reported; membership may be unconfirmed.")
                    : "Unavailable: directory integration is disabled."}
                </dd>
                <dt>Effective access</dt>
                <dd>
                  Not determined here. Directory roles apply to native OIDC
                  sessions, and this check does not include global administrator
                  access or public visibility.
                </dd>
              </dl>
            )
          )}
          {inspection.mappingID && (
            <>
              <h3>Mapping reconciliation</h3>
              <p className="subtle-text">Mapping {inspection.mappingID}</p>
              {status.isFetching ? (
                <p role="status">Loading reconciliation evidence...</p>
              ) : status.isError ? (
                <ErrorNotice
                  message={errorMessage(
                    status.error,
                    "Could not inspect reconciliation evidence.",
                  )}
                />
              ) : (
                status.data && <Freshness status={status.data} />
              )}
            </>
          )}
        </div>
      )}
    </>
  );
}

const freshness: Record<DirectoryStatus["state"], string> = {
  disabled: "Directory integration is disabled.",
  ineligible: "The principal is not eligible for directory evidence.",
  unconfirmed: "Membership evidence has not been confirmed.",
  invalidated: "Evidence was invalidated by a mapping or identity change.",
  expired: "Membership evidence has expired.",
  stale: "Evidence is stale; it has not yet expired.",
  fresh: "Membership evidence was fresh at the time of inspection.",
};

function Freshness({ status }: { status: DirectoryStatus }) {
  return (
    <dl>
      <dt>Freshness at last check</dt>
      <dd>{freshness[status.state]}</dd>
      <dt>Observed at</dt>
      <dd>
        {status.observed_at ? formatTime(status.observed_at) : "Not reported"}
      </dd>
      <dt>Expires at</dt>
      <dd>
        {status.expires_at ? formatTime(status.expires_at) : "Not reported"}
      </dd>
      {status.next_attempt_at && (
        <>
          <dt>Next attempt</dt>
          <dd>{formatTime(status.next_attempt_at)}</dd>
        </>
      )}
      {status.in_progress && (
        <>
          <dt>Reconciliation</dt>
          <dd>In progress</dd>
        </>
      )}
    </dl>
  );
}

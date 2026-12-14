import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import {
  formatAPIErrorMessage,
  getUser,
  listProjects,
  listUserMemberships,
} from "../api";

export function UserMemberships({
  userID,
  onClose,
}: {
  userID: string;
  onClose: () => void;
}) {
  const user = useQuery({
    queryKey: ["user", userID],
    queryFn: () => getUser(userID),
  });
  const memberships = useQuery({
    queryKey: ["userMemberships", userID],
    queryFn: () => listUserMemberships(userID),
    retry: false,
  });
  const projects = useQuery({
    queryKey: ["projects"],
    queryFn: listProjects,
    enabled: Boolean(memberships.data?.length),
  });
  const names = new Map(
    projects.data?.map((project) => [project.id, project.name]),
  );

  return (
    <section className="settings-panel" aria-labelledby="human-memberships">
      <div className="page-header-row">
        <h3 id="human-memberships">
          Project memberships{user.data ? ` for ${user.data.email}` : ""}
        </h3>
        <button type="button" onClick={onClose}>
          Close memberships
        </button>
      </div>
      <p>
        Disabling a user retains these grants. Manage grants in each
        project&apos;s settings.
      </p>
      {memberships.isPending && <p role="status">Loading memberships…</p>}
      {memberships.error && (
        <p className="error-text" role="alert">
          {formatAPIErrorMessage(
            memberships.error,
            "You do not have permission to inspect retained project memberships.",
            "Failed to load memberships",
          )}
        </p>
      )}
      {memberships.data?.length === 0 && <p>No project memberships.</p>}
      {!!memberships.data?.length && (
        <div className="users-table-scroll">
          <table className="table" aria-label="Retained project memberships">
            <thead>
              <tr>
                <th>Project</th>
                <th>Role</th>
              </tr>
            </thead>
            <tbody>
              {memberships.data.map((member) => (
                <tr key={member.project_id}>
                  <td>
                    {names.has(member.project_id) ? (
                      <Link
                        to={`/projects/${encodeURIComponent(member.project_id)}?view=settings`}
                      >
                        {names.get(member.project_id)}
                      </Link>
                    ) : (
                      <>
                        {member.project_id}
                        {!projects.isPending &&
                          " (project details unavailable)"}
                      </>
                    )}
                  </td>
                  <td>{member.role}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}

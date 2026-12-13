import { useState, type FormEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  createUser,
  deleteUser,
  formatAPIErrorMessage,
  listUsers,
  updateUser,
} from "../api";
import type { GlobalRole, User } from "../types/identity";
import { formatTime } from "../utils/time";

export function UsersPage() {
  const queryClient = useQueryClient();
  const [email, setEmail] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [globalRole, setGlobalRole] = useState<GlobalRole>("user");
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  const {
    data: users,
    isLoading,
    error,
  } = useQuery({
    queryKey: ["users"],
    queryFn: listUsers,
  });

  const createMutation = useMutation({
    mutationFn: (input: Parameters<typeof createUser>[0]) => createUser(input),
    onMutate: () => setErrorMessage(null),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ["users"] });
      setEmail("");
      setDisplayName("");
      setGlobalRole("user");
    },
    onError: (mutationError) =>
      setErrorMessage(
        formatAPIErrorMessage(
          mutationError,
          "You do not have permission to manage users.",
        ),
      ),
  });

  const updateMutation = useMutation({
    mutationFn: ({
      user,
      input,
    }: {
      user: User;
      input: Parameters<typeof updateUser>[1];
    }) => updateUser(user.id, input),
    onMutate: () => setErrorMessage(null),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ["users"] });
    },
    onError: (mutationError) =>
      setErrorMessage(
        formatAPIErrorMessage(
          mutationError,
          "You do not have permission to manage users.",
        ),
      ),
  });

  const deleteMutation = useMutation({
    mutationFn: (id: string) => deleteUser(id),
    onMutate: () => setErrorMessage(null),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ["users"] });
    },
    onError: (mutationError) =>
      setErrorMessage(
        formatAPIErrorMessage(
          mutationError,
          "You do not have permission to manage users.",
        ),
      ),
  });

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const trimmedEmail = email.trim();
    if (!trimmedEmail) {
      setErrorMessage("Email is required.");
      return;
    }
    createMutation.mutate({
      email: trimmedEmail,
      display_name: displayName.trim() || undefined,
      global_role: globalRole,
    });
  };

  return (
    <>
      <div className="page-header-row">
        <div>
          <h2>Users</h2>
          <p className="subtle-text">
            Internal identities for trusted-header auth and project membership
            boundaries.
          </p>
        </div>
      </div>

      <section className="settings-panel" style={{ marginTop: 14 }}>
        <h3>Create User</h3>
        <form className="job-form" onSubmit={onSubmit}>
          <label htmlFor="user-email">Email</label>
          <input
            id="user-email"
            type="email"
            value={email}
            onChange={(event) => setEmail(event.target.value)}
            disabled={createMutation.isPending}
            placeholder="engineer@example.com"
          />

          <label htmlFor="user-display-name">Display Name</label>
          <input
            id="user-display-name"
            value={displayName}
            onChange={(event) => setDisplayName(event.target.value)}
            disabled={createMutation.isPending}
            placeholder="Optional"
          />

          <label htmlFor="user-global-role">Global Role</label>
          <select
            id="user-global-role"
            value={globalRole}
            onChange={(event) =>
              setGlobalRole(event.target.value as GlobalRole)
            }
            disabled={createMutation.isPending}
          >
            <option value="user">user</option>
            <option value="admin">admin</option>
          </select>

          <div className="job-form-actions">
            <button type="submit" disabled={createMutation.isPending}>
              {createMutation.isPending ? "Creating…" : "Create User"}
            </button>
          </div>
        </form>
      </section>

      {errorMessage && <p className="error-text">{errorMessage}</p>}
      {isLoading && <p>Loading users…</p>}
      {error && (
        <p className="error-text">
          {formatAPIErrorMessage(
            error,
            "You do not have permission to manage users.",
            "Failed to load users",
          )}
        </p>
      )}
      {users && users.length === 0 && (
        <p className="subtle-text">No users have been created yet.</p>
      )}

      {users && users.length > 0 && (
        <div className="users-table-scroll">
          <table className="table" aria-label="User accounts">
            <thead>
              <tr>
                <th>Email</th>
                <th>Display Name</th>
                <th>Global Role</th>
                <th>Updated</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {users.map((user) => (
                <UserRow
                  key={user.id}
                  user={user}
                  onSave={(input, onSaved) =>
                    updateMutation.mutate(
                      { user, input },
                      { onSuccess: onSaved },
                    )
                  }
                  onDelete={() => deleteMutation.mutate(user.id)}
                  disabled={
                    updateMutation.isPending || deleteMutation.isPending
                  }
                />
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

function UserRow({
  user,
  onSave,
  onDelete,
  disabled,
}: {
  user: User;
  onSave: (
    input: Parameters<typeof updateUser>[1],
    onSaved: () => void,
  ) => void;
  onDelete: () => void;
  disabled: boolean;
}) {
  const [displayName, setDisplayName] = useState<string>();
  const [globalRole, setGlobalRole] = useState<GlobalRole>();
  const patch: Parameters<typeof updateUser>[1] = {};
  if (
    displayName !== undefined &&
    (displayName.trim() || null) !== (user.display_name ?? null)
  ) {
    patch.display_name = displayName.trim() || null;
  }
  if (globalRole !== undefined && globalRole !== user.global_role) {
    patch.global_role = globalRole;
  }

  return (
    <tr>
      <td>{user.email}</td>
      <td>
        <input
          aria-label={`Display name for ${user.email}`}
          value={displayName ?? user.display_name ?? ""}
          onChange={(event) => setDisplayName(event.target.value)}
          disabled={disabled}
        />
      </td>
      <td>
        <select
          aria-label={`Global role for ${user.email}`}
          value={globalRole ?? user.global_role}
          onChange={(event) => setGlobalRole(event.target.value as GlobalRole)}
          disabled={disabled}
        >
          <option value="user">user</option>
          <option value="admin">admin</option>
        </select>
      </td>
      <td>{user.updated_at ? formatTime(user.updated_at) : "—"}</td>
      <td>
        <div className="table-actions">
          <button
            type="button"
            className="table-action-button"
            onClick={() =>
              onSave(patch, () => {
                setDisplayName(undefined);
                setGlobalRole(undefined);
              })
            }
            disabled={disabled || Object.keys(patch).length === 0}
          >
            Save
          </button>
          <button
            type="button"
            className="table-action-button"
            onClick={onDelete}
            disabled={disabled}
          >
            Delete
          </button>
        </div>
      </td>
    </tr>
  );
}

import { useRef, useState, type FormEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  createUser,
  disableUser,
  formatAPIErrorMessage,
  listUsers,
  reactivateUser,
  updateUser,
} from "../api";
import {
  canAdministerLocalRecovery,
  canAdministerNativeOIDC,
  captureAuthCacheSession,
  isLocalRecoverySession,
  useAuth,
} from "../auth-context";
import type { GlobalRole, HumanStatus, User } from "../types/identity";
import { formatTime } from "../utils/time";
import { UserMemberships } from "./UsersPage.sections";
import { UserOIDCApproval } from "./UsersPage.oidc.sections";

const forbidden = "You do not have permission to manage users.";
type LifecycleAction = { user: User; action: "disable" | "reactivate" };

export function UsersPage() {
  const auth = useAuth();
  if (
    auth.authStatus !== "authenticated" ||
    (isLocalRecoverySession(auth)
      ? !canAdministerLocalRecovery(auth)
      : auth.authMode !== "disabled" && !auth.isGlobalAdmin)
  ) {
    return <p role="alert">Global administrator access is required.</p>;
  }
  return (
    <UsersAdministration
      key={JSON.stringify([
        auth.currentUser?.id,
        auth.authMode,
        auth.authMethod,
      ])}
    />
  );
}

function UsersAdministration() {
  const auth = useAuth();
  const queryClient = useQueryClient();
  const [email, setEmail] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [globalRole, setGlobalRole] = useState<GlobalRole>("user");
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [notice, setNotice] = useState<string>();
  const [status, setStatus] = useState<HumanStatus | "all">("all");
  const [confirmation, setConfirmation] = useState<LifecycleAction>();
  const [selectedID, setSelectedID] = useState<string>();
  const [approvalUserID, setApprovalUserID] = useState<string>();
  const submitting = useRef(false);
  const lifecycleAvailable =
    auth.currentUser !== null &&
    ((auth.authMode === "oidc" && auth.authMethod === "oidc") ||
      (auth.authMode === "header" && auth.authMethod === "header"));
  const recovery = canAdministerLocalRecovery(auth);
  const approvalsAvailable = recovery || canAdministerNativeOIDC(auth);
  const usersKey = recovery
    ? ["users", "local_recovery", auth.currentUser?.id]
    : ["users"];

  async function refreshUserData(user: User) {
    if (recovery) {
      await queryClient.invalidateQueries({ queryKey: usersKey });
      return;
    }
    queryClient.setQueryData(["user", user.id], user);
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: usersKey }),
      queryClient.invalidateQueries({ queryKey: ["projectMembers"] }),
      queryClient.invalidateQueries({ queryKey: ["userMemberships", user.id] }),
    ]);
  }

  const {
    data: users,
    isLoading,
    error,
  } = useQuery({
    queryKey: [...usersKey, status],
    queryFn: () => listUsers(status === "all" ? undefined : status),
    gcTime: recovery ? 0 : undefined,
  });
  const approvalUser =
    approvalsAvailable && users?.find(({ id }) => id === approvalUserID);

  function startProfileMutation() {
    setErrorMessage(null);
    return captureAuthCacheSession(queryClient);
  }

  const createMutation = useMutation({
    mutationFn: (input: Parameters<typeof createUser>[0]) => createUser(input),
    onMutate: startProfileMutation,
    onSuccess: async (created, _input, sessionIsCurrent) => {
      if (!sessionIsCurrent?.()) return;
      await refreshUserData(created);
      setEmail("");
      setDisplayName("");
      setGlobalRole("user");
      setNotice(`Created ${created.email}.`);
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
    onMutate: startProfileMutation,
    onSuccess: async (updated, _input, sessionIsCurrent) => {
      if (!sessionIsCurrent?.()) return;
      await refreshUserData(updated);
      if (sessionIsCurrent() && updated.id === auth.currentUser?.id) {
        await auth.refreshCurrentUser();
      }
      setNotice(`Updated ${updated.email}.`);
    },
    onError: (mutationError) =>
      setErrorMessage(
        formatAPIErrorMessage(
          mutationError,
          "You do not have permission to manage users.",
        ),
      ),
  });

  const lifecycleMutation = useMutation({
    mutationFn: ({ user, action }: LifecycleAction) =>
      action === "disable" ? disableUser(user.id) : reactivateUser(user.id),
    onMutate: () => captureAuthCacheSession(queryClient),
    onSuccess: async (updated, _action, sessionIsCurrent) => {
      if (!sessionIsCurrent?.()) return;
      if (
        updated.id === auth.currentUser?.id &&
        updated.status === "inactive"
      ) {
        await auth.refreshCurrentUser({ sessionInvalidated: true });
        return;
      }
      await refreshUserData(updated);
      setNotice(`${updated.email} is ${updated.status}.`);
      setConfirmation(undefined);
    },
    onSettled: () => {
      submitting.current = false;
    },
  });

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    setNotice(undefined);
    const trimmedEmail = email.trim();
    if (!trimmedEmail) {
      setErrorMessage("Email is required.");
      return;
    }
    createMutation.mutate({
      email: trimmedEmail,
      display_name: displayName.trim() || undefined,
      global_role: recovery ? "admin" : globalRole,
    });
  };

  return (
    <>
      <div className="page-header-row">
        <div>
          <h2>Users</h2>
          <p className="subtle-text">
            {recovery
              ? "Create or repair a separate human administrator for external sign-in."
              : "Human identities and their access to Coyote CI."}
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
            value={recovery ? "admin" : globalRole}
            onChange={(event) =>
              setGlobalRole(event.target.value as GlobalRole)
            }
            disabled={recovery || createMutation.isPending}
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
      {errorMessage && (
        <p className="error-text" role="alert">
          {errorMessage}
        </p>
      )}
      {notice && <p role="status">{notice}</p>}
      <label htmlFor="user-status-filter">Status</label>{" "}
      <select
        id="user-status-filter"
        value={status}
        onChange={(event) =>
          setStatus(event.target.value as HumanStatus | "all")
        }
      >
        <option value="all">All</option>
        <option value="active">Active</option>
        <option value="inactive">Inactive</option>
      </select>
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
        <p className="subtle-text">
          {status === "all"
            ? "No users have been created yet."
            : `No ${status} users.`}
        </p>
      )}
      {confirmation && (
        <section
          className="settings-panel"
          aria-labelledby="human-lifecycle-confirmation"
        >
          <h3 id="human-lifecycle-confirmation">
            {confirmation.action === "disable" ? "Disable" : "Reactivate"}{" "}
            {confirmation.user.email}?
          </h3>
          {confirmation.action === "disable" ? (
            <>
              <p>
                Disabling blocks sign-in and authorized access, permanently
                revokes all previously unrevoked personal API tokens (PATs), and
                invalidates existing Coyote browser sessions. Authenticated log
                streams close within the reauthorization interval.
              </p>
              <p>
                Private personal notifications are suppressed, but requests or
                notifications already authorized or in progress may still
                finish. The identity, project memberships, roles, configuration,
                and historical attribution are retained. Reactivation does not
                restore old credentials or sessions.
              </p>
              {confirmation.user.id === auth.currentUser?.id && (
                <p>
                  <strong>
                    This is your account. You will lose access and leave
                    administration if disable succeeds.
                  </strong>
                </p>
              )}
            </>
          ) : (
            <p>
              Reactivation allows this user to sign in again with fresh Coyote
              authentication. Access follows their retained roles and project
              memberships. It does not restore revoked PATs, previous browser
              sessions, or suppressed private notifications.
            </p>
          )}
          {lifecycleMutation.error && (
            <p className="error-text" role="alert">
              {formatAPIErrorMessage(lifecycleMutation.error, forbidden)}
            </p>
          )}
          <div className="table-actions">
            <button
              type="button"
              className={
                confirmation.action === "disable"
                  ? "destructive-action"
                  : undefined
              }
              disabled={lifecycleMutation.isPending}
              onClick={() => {
                if (submitting.current) return;
                submitting.current = true;
                setNotice(undefined);
                lifecycleMutation.mutate(confirmation);
              }}
            >
              {lifecycleMutation.isPending
                ? "Updating…"
                : confirmation.action === "disable"
                  ? "Confirm disable"
                  : "Confirm reactivation"}
            </button>
            <button
              type="button"
              disabled={lifecycleMutation.isPending}
              onClick={() => {
                setConfirmation(undefined);
                lifecycleMutation.reset();
              }}
            >
              Cancel
            </button>
          </div>
        </section>
      )}
      {!recovery && selectedID && (
        <UserMemberships
          key={selectedID}
          userID={selectedID}
          onClose={() => setSelectedID(undefined)}
        />
      )}
      {approvalUser && (
        <UserOIDCApproval
          key={approvalUser.id}
          user={approvalUser}
          administratorID={auth.currentUser?.id}
          recovery={recovery}
          onClose={() => setApprovalUserID(undefined)}
        />
      )}
      {users && users.length > 0 && (
        <div className="users-table-scroll">
          <table className="table" aria-label="User accounts">
            <thead>
              <tr>
                <th>Email</th>
                <th>Display Name</th>
                <th>Global Role</th>
                <th>Status</th>
                <th>Updated</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {users.map((user) => {
                const localPrincipal =
                  recovery && user.id === auth.currentUser?.id;
                const recoveryAdmin =
                  recovery && !localPrincipal && user.global_role === "admin";
                return (
                  <UserRow
                    key={user.id}
                    user={user}
                    recovery={recovery}
                    readOnly={localPrincipal}
                    onSave={(input, onSaved) =>
                      updateMutation.mutate(
                        { user, input },
                        { onSuccess: onSaved },
                      )
                    }
                    onLifecycle={
                      (lifecycleAvailable || recoveryAdmin) &&
                      (user.status === "active" || user.status === "inactive")
                        ? () => {
                            lifecycleMutation.reset();
                            setConfirmation({
                              user,
                              action:
                                user.status === "active"
                                  ? "disable"
                                  : "reactivate",
                            });
                          }
                        : undefined
                    }
                    onInspect={
                      lifecycleAvailable
                        ? () => setSelectedID(user.id)
                        : undefined
                    }
                    onApproval={
                      approvalsAvailable && (!recovery || recoveryAdmin)
                        ? () => setApprovalUserID(user.id)
                        : undefined
                    }
                    disabled={updateMutation.isPending || Boolean(confirmation)}
                  />
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

function UserRow({
  user,
  recovery,
  readOnly,
  onApproval,
  onSave,
  onLifecycle,
  onInspect,
  disabled,
}: {
  user: User;
  recovery: boolean;
  readOnly: boolean;
  onSave: (
    input: Parameters<typeof updateUser>[1],
    onSaved: () => void,
  ) => void;
  onLifecycle?: () => void;
  onInspect?: () => void;
  onApproval?: () => void;
  disabled: boolean;
}) {
  const [displayName, setDisplayName] = useState<string>();
  const [roleEdit, setRoleEdit] = useState<{
    value: GlobalRole;
    original: GlobalRole;
  }>();
  const roleChangedOnServer =
    roleEdit !== undefined && roleEdit.original !== user.global_role;
  const patch: Parameters<typeof updateUser>[1] = {};
  if (
    displayName !== undefined &&
    (displayName.trim() || null) !== (user.display_name ?? null)
  ) {
    patch.display_name = displayName.trim() || null;
  }
  if (roleEdit && !roleChangedOnServer && roleEdit.value !== user.global_role) {
    patch.global_role = roleEdit.value;
  }
  const canSave =
    !readOnly &&
    (!recovery ||
      user.global_role === "admin" ||
      patch.global_role === "admin");

  return (
    <tr>
      <td>{user.email}</td>
      <td>
        <input
          aria-label={`Display name for ${user.email}`}
          value={displayName ?? user.display_name ?? ""}
          onChange={(event) => setDisplayName(event.target.value)}
          disabled={disabled || readOnly}
        />
      </td>
      <td>
        <select
          aria-label={`Global role for ${user.email}`}
          value={
            !roleChangedOnServer && roleEdit ? roleEdit.value : user.global_role
          }
          onChange={(event) =>
            setRoleEdit({
              value: event.target.value as GlobalRole,
              original: user.global_role,
            })
          }
          disabled={
            disabled || readOnly || (recovery && user.global_role === "admin")
          }
        >
          <option value="user" disabled={recovery}>
            user
          </option>
          <option value="admin">admin</option>
        </select>
        {roleChangedOnServer && (
          <p className="subtle-text" role="status">
            Role changed on the server. Select a role again to edit it.
          </p>
        )}
      </td>
      <td>
        {user.status === "active"
          ? "Active"
          : user.status === "inactive"
            ? "Inactive"
            : "Unknown"}
      </td>
      <td>{user.updated_at ? formatTime(user.updated_at) : "—"}</td>
      <td>
        <div className="table-actions">
          {!readOnly && (
            <button
              type="button"
              className="table-action-button"
              onClick={() =>
                onSave(patch, () => {
                  setDisplayName(undefined);
                  setRoleEdit(undefined);
                })
              }
              disabled={disabled || !canSave || Object.keys(patch).length === 0}
            >
              Save
            </button>
          )}
          {onInspect && (
            <button
              type="button"
              className="table-action-button"
              onClick={onInspect}
            >
              Memberships
            </button>
          )}
          {onApproval && (
            <button
              type="button"
              className="table-action-button"
              onClick={onApproval}
            >
              Sign-in approval
            </button>
          )}
          {onLifecycle && (
            <button
              type="button"
              className="table-action-button"
              onClick={onLifecycle}
              disabled={disabled}
            >
              {user.status === "active" ? "Disable" : "Reactivate"}
            </button>
          )}
        </div>
      </td>
    </tr>
  );
}

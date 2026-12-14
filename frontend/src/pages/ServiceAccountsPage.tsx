import { useRef, useState, type FormEvent } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "react-router-dom";
import {
  APIError,
  createServiceAccount,
  disableServiceAccount,
  getServiceAccount,
  grantServiceAccountProject,
  listProjects,
  listServiceAccounts,
  reactivateServiceAccount,
  removeServiceAccountProject,
  updateServiceAccount,
} from "../api";
import {
  canManageServiceAccounts,
  captureAuthCacheSession,
  useAuth,
} from "../auth-context";
import { PageHeader } from "../components/PageHeader";
import type {
  ServiceAccount,
  ServiceAccountDetail,
  UpdateServiceAccountRequest,
} from "../types/serviceAccount";
import { formatTime } from "../utils/time";
import { ServiceAccountCredentials } from "./ServiceAccountsPage.sections";

const root = "/settings/service-accounts";
const accountListKey = ["service-accounts"] as const;

function serviceAccountError(error: unknown, fallback: string): string {
  if (!(error instanceof APIError)) return fallback;
  if (error.status === 401) {
    return "Sign in with an OIDC global administrator account and retry.";
  }
  if (error.status === 403) {
    return error.message === "API 403: same-origin request required"
      ? "Open Coyote through its configured OIDC browser origin and retry."
      : "An active OIDC global administrator session is required.";
  }
  if (error.code && [400, 404, 409, 503].includes(error.status)) {
    return error.message.replace(/^API \d+: /, "");
  }
  return fallback;
}

function useAccountAction() {
  const inFlight = useRef(false);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string>();

  async function run(operation: () => Promise<void>, fallback: string) {
    if (inFlight.current) return;
    inFlight.current = true;
    setError(undefined);
    setPending(true);
    try {
      await operation();
    } catch (failure) {
      setError(serviceAccountError(failure, fallback));
    } finally {
      inFlight.current = false;
      setPending(false);
    }
  }

  return { pending, error, setError, run };
}

function validateMetadata(
  name: string,
  description: string,
): string | undefined {
  if (!name || [...name].length > 120 || name.includes("\0")) {
    return "Display name must contain 1 to 120 characters.";
  }
  if ([...description].length > 1000 || description.includes("\0")) {
    return "Description must contain at most 1,000 characters and no null characters.";
  }
}

function ErrorNotice({ message }: { message?: string }) {
  return message ? (
    <p role="alert" className="error-text">
      {message}
    </p>
  ) : null;
}

function AccountStatus({ status }: { status: ServiceAccount["status"] }) {
  return (
    <span
      className={`status-badge ${status === "active" ? "status-success" : "status-canceled"}`}
    >
      {status === "active" ? "Active" : "Inactive"}
    </span>
  );
}

export function ServiceAccountsPage() {
  const auth = useAuth();
  const { id } = useParams();
  if (auth.authStatus === "loading")
    return <p role="status">Loading authorization...</p>;
  if (!canManageServiceAccounts(auth)) {
    return (
      <>
        <PageHeader title="Service Accounts" />
        <ErrorNotice message="An active OIDC global administrator session is required." />
      </>
    );
  }
  return id ? <AccountDetail key={id} id={id} /> : <AccountDirectory />;
}

function AccountDirectory() {
  const navigate = useNavigate();
  const client = useQueryClient();
  const accounts = useQuery({
    queryKey: accountListKey,
    queryFn: listServiceAccounts,
  });
  const action = useAccountAction();

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const slug = String(form.get("slug") ?? "");
    const displayName = String(form.get("display_name") ?? "").trim();
    const description = String(form.get("description") ?? "");
    if (slug.length > 63 || !/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(slug)) {
      action.setError(
        "Slug must contain 1 to 63 lowercase letters, digits or single hyphens between words.",
      );
      return;
    }
    const validationError = validateMetadata(displayName, description);
    if (validationError) {
      action.setError(validationError);
      return;
    }
    void action.run(async () => {
      const account = await createServiceAccount({
        slug,
        display_name: displayName,
        ...(description ? { description } : {}),
      });
      void client.invalidateQueries({ queryKey: accountListKey, exact: true });
      void navigate(`${root}/${encodeURIComponent(account.id)}`);
    }, "Failed to create service account. Check the list before retrying.");
  }

  return (
    <div className="ci-workspace">
      <PageHeader
        title="Service Accounts"
        description="Machine identities with project viewer access."
      />
      <section className="settings-panel">
        <h3>Create service account</h3>
        <form className="job-form" onSubmit={submit} noValidate>
          <fieldset className="job-form-fieldset" disabled={action.pending}>
            <label htmlFor="service-account-slug">Slug</label>
            <input
              id="service-account-slug"
              name="slug"
              required
              aria-describedby="service-account-slug-hint"
            />
            <p id="service-account-slug-hint" className="subtle-text">
              The slug cannot be changed after creation.
            </p>
            <MetadataFields />
          </fieldset>
          <ErrorNotice message={action.error} />
          <button type="submit" disabled={action.pending}>
            {action.pending ? "Creating..." : "Create service account"}
          </button>
        </form>
      </section>
      <section
        className="settings-panel"
        aria-label="Service account directory"
      >
        {accounts.isPending && <p role="status">Loading service accounts...</p>}
        {accounts.isError && (
          <ErrorNotice
            message={serviceAccountError(
              accounts.error,
              "Failed to load service accounts.",
            )}
          />
        )}
        {accounts.data?.length === 0 && (
          <p className="subtle-text">No service accounts yet.</p>
        )}
        {Boolean(accounts.data?.length) && (
          <div className="users-table-scroll">
            <table className="table" aria-label="Service accounts">
              <thead>
                <tr>
                  <th>Name</th>
                  <th>Slug</th>
                  <th>Status</th>
                  <th>Updated</th>
                </tr>
              </thead>
              <tbody>
                {accounts.data?.map((account) => (
                  <tr key={account.id}>
                    <td>
                      <Link to={`${root}/${encodeURIComponent(account.id)}`}>
                        {account.display_name}
                      </Link>
                    </td>
                    <td>{account.slug}</td>
                    <td>
                      <AccountStatus status={account.status} />
                    </td>
                    <td>{formatTime(account.updated_at)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </div>
  );
}

function AccountDetail({ id }: { id: string }) {
  const client = useQueryClient();
  const sessionIsCurrent = captureAuthCacheSession(client);
  const detailKey = [...accountListKey, id] as const;
  const credentialKey = [...detailKey, "credentials"] as const;
  const detail = useQuery({
    queryKey: detailKey,
    queryFn: () => getServiceAccount(id),
  });
  const account = detail.data;

  function acceptAccount(updated: ServiceAccount) {
    if (!sessionIsCurrent()) return Promise.resolve();
    client.setQueryData<ServiceAccountDetail>(
      detailKey,
      (current) => current && { ...current, ...updated },
    );
    return Promise.all([
      client.invalidateQueries({ queryKey: accountListKey, exact: true }),
      client.invalidateQueries({ queryKey: detailKey, exact: true }),
    ]).then(() => undefined);
  }

  return (
    <div className="ci-workspace">
      <PageHeader
        title={account?.display_name ?? "Service account"}
        eyebrow="Service Accounts"
        description={account && <AccountStatus status={account.status} />}
        actions={<Link to={root}>All service accounts</Link>}
      />
      {detail.isPending && <p role="status">Loading service account...</p>}
      {detail.isError && (
        <ErrorNotice
          message={serviceAccountError(
            detail.error,
            "Failed to load service account.",
          )}
        />
      )}
      {account && (
        <>
          <AccountMetadata
            key={JSON.stringify([account.display_name, account.description])}
            account={account}
            onUpdated={acceptAccount}
          />
          <AccountGrants
            account={account}
            onUpdated={() =>
              client.invalidateQueries({ queryKey: detailKey, exact: true })
            }
          />
          <AccountLifecycle
            account={account}
            onUpdated={async (updated) => {
              await Promise.all([
                acceptAccount(updated),
                client.invalidateQueries({ queryKey: credentialKey }),
                client.invalidateQueries({ queryKey: detailKey, exact: true }),
              ]);
            }}
          />
          <ServiceAccountCredentials
            account={account}
            queryKey={credentialKey}
            formatError={serviceAccountError}
          />
        </>
      )}
    </div>
  );
}

function MetadataFields({ account }: { account?: ServiceAccount }) {
  return (
    <>
      <label htmlFor="service-account-name">Display name</label>
      <input
        id="service-account-name"
        name="display_name"
        defaultValue={account?.display_name}
        required
      />
      <label htmlFor="service-account-description">Description</label>
      <textarea
        id="service-account-description"
        name="description"
        defaultValue={account?.description ?? ""}
        rows={3}
      />
    </>
  );
}

function AccountMetadata({
  account,
  onUpdated,
}: {
  account: ServiceAccount;
  onUpdated: (account: ServiceAccount) => Promise<void>;
}) {
  const action = useAccountAction();

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const displayName = String(form.get("display_name") ?? "").trim();
    const description = String(form.get("description") ?? "");
    const validationError = validateMetadata(displayName, description);
    action.setError(validationError);
    if (validationError) return;
    const patch: UpdateServiceAccountRequest = {};
    if (displayName !== account.display_name) patch.display_name = displayName;
    if (description !== (account.description ?? ""))
      patch.description = description || null;
    if (Object.keys(patch).length === 0) return;
    void action.run(async () => {
      await onUpdated(await updateServiceAccount(account.id, patch));
    }, "Failed to save service account metadata.");
  }

  return (
    <section className="settings-panel">
      <h3>Account details</h3>
      <form className="job-form" onSubmit={submit} noValidate>
        <fieldset className="job-form-fieldset" disabled={action.pending}>
          <label htmlFor="service-account-slug">Slug</label>
          <input id="service-account-slug" value={account.slug} readOnly />
          <MetadataFields account={account} />
        </fieldset>
        <ErrorNotice message={action.error} />
        <button type="submit" disabled={action.pending}>
          {action.pending ? "Saving..." : "Save details"}
        </button>
      </form>
      <p className="subtle-text">
        Created {formatTime(account.created_at)}. Updated{" "}
        {formatTime(account.updated_at)}.
      </p>
    </section>
  );
}

function AccountGrants({
  account,
  onUpdated,
}: {
  account: ServiceAccountDetail;
  onUpdated: () => Promise<void>;
}) {
  const projects = useQuery({ queryKey: ["projects"], queryFn: listProjects });
  const action = useAccountAction();
  const [filter, setFilter] = useState("");
  const [selected, setSelected] = useState("");
  const [confirmRemoval, setConfirmRemoval] = useState<string>();
  const granted = new Set(
    account.project_grants.map((grant) => grant.project_id),
  );
  const projectByID = new Map(
    projects.data?.map((project) => [project.id, project]),
  );
  const available = (projects.data ?? []).filter(
    (project) => !granted.has(project.id),
  );
  const matching = available.filter((project) =>
    `${project.name} ${project.slug}`
      .toLowerCase()
      .includes(filter.trim().toLowerCase()),
  );

  function grantViewer(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!matching.some((project) => project.id === selected)) return;
    void action.run(async () => {
      await grantServiceAccountProject(account.id, selected, {
        role: "viewer",
      });
      setSelected("");
      setFilter("");
      await onUpdated();
    }, "Failed to grant project viewer access.");
  }

  function removeGrant(projectID: string) {
    void action.run(async () => {
      await removeServiceAccountProject(account.id, projectID);
      setConfirmRemoval(undefined);
      await onUpdated();
    }, "Failed to remove project viewer access.");
  }

  return (
    <section className="settings-panel">
      <h3>Project viewer grants</h3>
      {projects.isPending && <p role="status">Loading project directory...</p>}
      {projects.isError && (
        <ErrorNotice
          message={serviceAccountError(
            projects.error,
            "Project directory unavailable. Existing grants can still be removed.",
          )}
        />
      )}
      {!projects.isError && available.length > 0 && (
        <form className="job-form" onSubmit={grantViewer}>
          <label htmlFor="service-account-project-filter">Find a project</label>
          <input
            id="service-account-project-filter"
            type="search"
            value={filter}
            onChange={(event) => {
              setFilter(event.target.value);
              setSelected("");
            }}
            disabled={action.pending}
          />
          <label htmlFor="service-account-project">Project</label>
          <select
            id="service-account-project"
            value={selected}
            onChange={(event) => setSelected(event.target.value)}
            disabled={action.pending || matching.length === 0}
          >
            <option value="">
              {matching.length ? "Select a project" : "No matching projects"}
            </option>
            {matching.map((project) => (
              <option key={project.id} value={project.id}>
                {project.name} ({project.slug})
              </option>
            ))}
          </select>
          <button type="submit" disabled={!selected || action.pending}>
            Grant viewer access
          </button>
        </form>
      )}
      {projects.isSuccess && available.length === 0 && (
        <p className="subtle-text">No projects available to grant.</p>
      )}
      <ErrorNotice message={action.error} />
      {account.project_grants.length === 0 ? (
        <p className="subtle-text">No project grants yet.</p>
      ) : (
        <div className="users-table-scroll">
          <table className="table" aria-label="Project viewer grants">
            <thead>
              <tr>
                <th>Project</th>
                <th>Role</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {account.project_grants.map((grant) => {
                const project = projectByID.get(grant.project_id);
                const label = project?.name ?? grant.project_id;
                return (
                  <tr key={grant.project_id}>
                    <td>
                      {project ? (
                        <Link
                          to={`/projects/${encodeURIComponent(project.id)}`}
                        >
                          {label}
                        </Link>
                      ) : (
                        label
                      )}
                    </td>
                    <td>Viewer</td>
                    <td>
                      {confirmRemoval === grant.project_id ? (
                        <>
                          <p>Remove viewer access to {label}?</p>
                          <button
                            type="button"
                            className="destructive-action"
                            disabled={action.pending}
                            onClick={() => removeGrant(grant.project_id)}
                          >
                            Confirm removal
                          </button>{" "}
                          <button
                            type="button"
                            disabled={action.pending}
                            onClick={() => setConfirmRemoval(undefined)}
                          >
                            Cancel
                          </button>
                        </>
                      ) : (
                        <button
                          type="button"
                          className="table-action-button"
                          aria-label={`Remove viewer grant for ${label}`}
                          disabled={action.pending}
                          onClick={() => setConfirmRemoval(grant.project_id)}
                        >
                          Remove
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}

function AccountLifecycle({
  account,
  onUpdated,
}: {
  account: ServiceAccount;
  onUpdated: (account: ServiceAccount) => Promise<void>;
}) {
  const action = useAccountAction();
  const [confirm, setConfirm] = useState<ServiceAccount["status"]>();
  const active = account.status === "active";
  const label = active ? "Disable account" : "Reactivate account";

  function changeStatus() {
    void action.run(
      async () => {
        const updated = await (active
          ? disableServiceAccount(account.id)
          : reactivateServiceAccount(account.id));
        setConfirm(undefined);
        await onUpdated(updated);
      },
      `Failed to ${active ? "disable" : "reactivate"} the service account.`,
    );
  }

  return (
    <section className="settings-panel">
      <h3>Account lifecycle</h3>
      {confirm === account.status ? (
        <>
          <p>
            {active
              ? "Disabling this account permanently revokes all existing credentials and retains project grants. Reactivation will not restore previous credentials."
              : "Reactivation will not restore previous credentials. Issue new credentials before this account can authenticate again."}
          </p>
          <button
            type="button"
            className={active ? "destructive-action" : undefined}
            disabled={action.pending}
            onClick={changeStatus}
          >
            {active ? "Confirm disable" : "Confirm reactivation"}
          </button>{" "}
          <button
            type="button"
            disabled={action.pending}
            onClick={() => {
              setConfirm(undefined);
              action.setError(undefined);
            }}
          >
            Cancel
          </button>
        </>
      ) : (
        <button
          type="button"
          className={active ? "destructive-action" : undefined}
          disabled={action.pending}
          onClick={() => setConfirm(account.status)}
        >
          {label}
        </button>
      )}
      <ErrorNotice message={action.error} />
    </section>
  );
}

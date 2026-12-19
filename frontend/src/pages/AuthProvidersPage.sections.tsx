import { useState, type FormEvent } from "react";
import type { UseQueryResult } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import type {
  AuthProviderCandidate,
  AuthProviderCredential,
  AuthProviderSettings,
  AuthProviderVerification,
  ManagedAuthProvider,
  ManagedAuthProviderCatalog,
  ManagedAuthProviderRevision,
} from "../types/authProvider";
import type { User } from "../types/identity";
import { githubIssuer, validGitHubUserID } from "../utils/externalIdentity";
import { formatTime } from "../utils/time";

const googleIssuer = "https://accounts.google.com";
const validID = /^[a-z0-9][a-z0-9_-]{0,62}$/;
type ProviderType = "google" | "github" | "oidc";
export type ProviderEditor =
  | {
      kind: "activate_catalog" | "upsert_provider";
      existing?: ManagedAuthProvider;
    }
  | { kind: "restore_revision"; historical: ManagedAuthProviderRevision }
  | { kind: "repair_catalog" };

function providerType(provider?: AuthProviderSettings): ProviderType {
  if (provider?.kind === "github") return "github";
  return !provider || provider.issuer === googleIssuer ? "google" : "oidc";
}

function displayKind(provider: AuthProviderSettings) {
  return { github: "GitHub.com", google: "Google", oidc: "OpenID Connect" }[
    providerType(provider)
  ];
}

export function CatalogSection({
  catalog,
  repairAvailable,
  editable,
  disabled,
  onEdit,
  onMove,
  onRetire,
  onOrder,
  order,
}: {
  catalog: ManagedAuthProviderCatalog;
  repairAvailable: boolean;
  editable: boolean;
  disabled: boolean;
  order: string[] | null;
  onEdit: (provider?: ManagedAuthProvider) => void;
  onMove: (id: string, index: number) => void;
  onRetire: (id: string) => void;
  onOrder: (save: boolean) => void;
}) {
  const providers = order
    ? order.flatMap((id) =>
        catalog.providers.filter((provider) => provider.id === id),
      )
    : catalog.providers;
  return (
    <>
      <section className="settings-panel" aria-label="Configuration status">
        <dl className="detail-grid">
          <div>
            <dt className="subtle-text">Effective owner</dt>
            <dd>{catalog.owner}</dd>
          </div>
          <div>
            <dt className="subtle-text">Policy mode</dt>
            <dd>{catalog.mode}</dd>
          </div>
          <div>
            <dt className="subtle-text">Catalog revision</dt>
            <dd>{catalog.revision ?? "Not published"}</dd>
          </div>
        </dl>
        {!repairAvailable &&
          (!catalog.can_write || catalog.mode !== "application") && (
            <p>This catalog is read-only.</p>
          )}
      </section>
      <section className="settings-panel" aria-label="Provider catalog">
        <h2>Provider catalog</h2>
        {catalog.mode === "application" &&
          catalog.can_write &&
          catalog.activation_only && (
            <>
              <p>
                Deployment recovery is effective. Activate a separate
                application catalog with explicitly supplied credentials.
              </p>
              <button
                type="button"
                className="table-action-button"
                disabled={disabled}
                onClick={() => onEdit()}
              >
                Activate application catalog
              </button>
            </>
          )}
        {editable && (
          <button
            type="button"
            className="table-action-button"
            disabled={disabled || Boolean(order) || providers.length >= 16}
            onClick={() => onEdit()}
          >
            Add provider
          </button>
        )}
        {!providers.length ? (
          <p>No provider registrations.</p>
        ) : (
          <div className="users-table-scroll">
            <table
              className="table"
              aria-label="Ordered authentication providers"
            >
              <thead>
                <tr>
                  <th>Provider</th>
                  <th>Type</th>
                  <th>Client ID and callback</th>
                  <th>Credential</th>
                  {editable && <th>Actions</th>}
                </tr>
              </thead>
              <tbody>
                {providers.map((provider, index) => (
                  <tr key={provider.id}>
                    <td>
                      {provider.label} <code>{provider.id}</code>
                      {provider.id === catalog.default_provider_id && (
                        <span> (Default)</span>
                      )}
                      {order &&
                        index === 0 &&
                        provider.id !== catalog.default_provider_id && (
                          <span> (Proposed default)</span>
                        )}
                    </td>
                    <td>{displayKind(provider)}</td>
                    <td>
                      {provider.client_id || "Not reported"}
                      {provider.callback_url && (
                        <div>
                          <code>{provider.callback_url}</code>
                        </div>
                      )}
                    </td>
                    <td>Not reported</td>
                    {editable && (
                      <td>
                        <div className="job-form-actions">
                          <button
                            type="button"
                            className="table-action-button"
                            disabled={disabled || Boolean(order)}
                            onClick={() => onEdit(provider)}
                            aria-label={`Edit ${provider.id}`}
                          >
                            Edit
                          </button>
                          <button
                            type="button"
                            className="table-action-button"
                            disabled={disabled || index === 0}
                            onClick={() => onMove(provider.id, index - 1)}
                            aria-label={`Move ${provider.id} up`}
                            title="Move up"
                          >
                            ↑
                          </button>
                          <button
                            type="button"
                            className="table-action-button"
                            disabled={
                              disabled || index === providers.length - 1
                            }
                            onClick={() => onMove(provider.id, index + 1)}
                            aria-label={`Move ${provider.id} down`}
                            title="Move down"
                          >
                            ↓
                          </button>
                          <button
                            type="button"
                            className="table-action-button"
                            disabled={disabled || index === 0}
                            onClick={() => onMove(provider.id, 0)}
                            aria-label={`Make ${provider.id} default`}
                          >
                            Make default
                          </button>
                          <button
                            type="button"
                            className="table-action-button"
                            disabled={
                              disabled ||
                              Boolean(order) ||
                              providers.length === 1
                            }
                            onClick={() => onRetire(provider.id)}
                            aria-label={`Retire ${provider.id}`}
                          >
                            Retire
                          </button>
                        </div>
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {order && editable && (
          <div className="job-form-actions">
            <button
              type="button"
              className="table-action-button"
              disabled={disabled}
              onClick={() => onOrder(true)}
            >
              Save order
            </button>
            <button
              type="button"
              className="table-action-button"
              disabled={disabled}
              onClick={() => onOrder(false)}
            >
              Cancel reordering
            </button>
          </div>
        )}
      </section>
    </>
  );
}

function SettingsFields({
  index,
  existing,
  callbackOrigin,
  replaceRequired = false,
  onIDChange,
}: {
  index: number;
  existing?: ManagedAuthProvider;
  callbackOrigin?: string;
  replaceRequired?: boolean;
  onIDChange?: (id: string) => void;
}) {
  const [type, setType] = useState(providerType(existing));
  const [id, setID] = useState(existing?.id ?? "");
  const [replace, setReplace] = useState(!existing || replaceRequired);
  const field = (name: string) => `${index}-${name}`;
  const callback =
    existing?.callback_url ??
    (callbackOrigin && validID.test(id)
      ? `${callbackOrigin}/auth/callback/${id}`
      : undefined);
  return (
    <fieldset
      className={
        replaceRequired
          ? "job-form-fieldset provider-repair-fields"
          : "job-form-fieldset"
      }
    >
      <legend>
        {existing ? `Edit ${existing.id}` : "Provider registration"}
      </legend>
      <label>
        Provider type{" "}
        <select
          name={field("type")}
          value={type}
          disabled={Boolean(existing)}
          onChange={(event) => setType(event.target.value as ProviderType)}
        >
          <option value="google">Google</option>
          <option value="github">GitHub.com</option>
          <option value="oidc">Generic OIDC</option>
        </select>
      </label>
      <label>
        Registration ID{" "}
        <input
          name={field("id")}
          value={id}
          readOnly={Boolean(existing)}
          onChange={(event) => {
            setID(event.target.value);
            onIDChange?.(event.target.value);
          }}
        />
      </label>
      <label>
        Display label{" "}
        <input name={field("label")} defaultValue={existing?.label} />
      </label>
      <label>
        Client ID{" "}
        <input name={field("client")} defaultValue={existing?.client_id} />
      </label>
      {type !== "github" && (
        <>
          <label>
            Issuer{" "}
            <input
              key={type}
              name={field("issuer")}
              defaultValue={type === "google" ? googleIssuer : existing?.issuer}
              readOnly={type === "google" || Boolean(existing)}
            />
          </label>
          <label>
            Scopes{" "}
            <input
              name={field("scopes")}
              defaultValue={existing?.scopes?.join(" ")}
              placeholder="openid email profile"
            />
          </label>
        </>
      )}
      {type === "google" && (
        <>
          <label>
            Workspace hosted domain{" "}
            <input
              name={field("hosted")}
              defaultValue={existing?.google_hosted_domain}
              readOnly={Boolean(existing)}
            />
          </label>
          <label>
            Workspace customer ID{" "}
            <input
              name={field("tenant")}
              defaultValue={existing?.directory_tenant_id}
              readOnly={Boolean(existing)}
            />
          </label>
        </>
      )}
      {existing && !replaceRequired && (
        <label>
          <input
            type="checkbox"
            checked={replace}
            onChange={(event) => setReplace(event.target.checked)}
          />{" "}
          Replace client secret
        </label>
      )}
      {replace && (
        <label>
          Client secret{" "}
          <input
            key={type}
            type="password"
            autoComplete="new-password"
            name={field("secret")}
          />
        </label>
      )}
      {callback && (
        <p>
          Register this exact callback URL in your provider's OAuth client:{" "}
          <code>{callback}</code>
        </p>
      )}
    </fieldset>
  );
}

function canReuse(
  provider: AuthProviderSettings,
  catalog: ManagedAuthProviderCatalog,
) {
  return catalog.providers.some(
    (current) =>
      current.id === provider.id &&
      current.kind === provider.kind &&
      (current.issuer ?? "") === (provider.issuer ?? ""),
  );
}

function RestoreFields({
  historical,
  catalog,
}: {
  historical: ManagedAuthProviderRevision;
  catalog: ManagedAuthProviderCatalog;
}) {
  const [replaceIDs, setReplaceIDs] = useState<string[]>([]);
  return (
    <>
      <p>
        Restore creates a new revision. It never restores historical secrets.
        Changed registrations or replacement credentials may require new OAuth
        verification.
      </p>
      <p>
        Current order:{" "}
        {catalog.providers.map((provider) => provider.id).join(", ")}
      </p>
      <ol>
        {historical.providers.map((provider, index) => {
          const reuse = canReuse(provider, catalog);
          return (
            <li key={provider.id}>
              <strong>
                {provider.label} ({provider.id})
                {index === 0 ? " · Default" : ""}
              </strong>
              <div>
                {displayKind(provider)} · Client ID: {provider.client_id}
              </div>
              {provider.issuer && <div>Issuer: {provider.issuer}</div>}
              {provider.scopes?.length ? (
                <div>Scopes: {provider.scopes.join(" ")}</div>
              ) : null}
              {provider.google_hosted_domain && (
                <div>Hosted domain: {provider.google_hosted_domain}</div>
              )}
              {provider.directory_tenant_id && (
                <div>Workspace customer: {provider.directory_tenant_id}</div>
              )}
              {provider.callback_url && (
                <div>
                  Callback: <code>{provider.callback_url}</code>
                </div>
              )}
              {reuse ? (
                <label>
                  <input
                    type="checkbox"
                    checked={replaceIDs.includes(provider.id)}
                    onChange={(event) =>
                      setReplaceIDs(
                        event.target.checked
                          ? [...replaceIDs, provider.id]
                          : replaceIDs.filter((id) => id !== provider.id),
                      )
                    }
                  />{" "}
                  Replace current credential for {provider.id}
                </label>
              ) : (
                <p>Replacement credential required for {provider.id}.</p>
              )}
              {(!reuse || replaceIDs.includes(provider.id)) && (
                <label>
                  Client secret for {provider.id}{" "}
                  <input
                    type="password"
                    autoComplete="new-password"
                    name={`restore-${provider.id}`}
                  />
                </label>
              )}
            </li>
          );
        })}
      </ol>
    </>
  );
}

function readSettings(
  form: FormData,
  index: number,
  existing?: AuthProviderSettings,
): AuthProviderSettings {
  const get = (field: string) =>
    String(form.get(`${index}-${field}`) ?? "").trim();
  const type = existing ? providerType(existing) : get("type");
  const provider: AuthProviderSettings = {
    id: get("id"),
    label: get("label"),
    client_id: get("client"),
    kind: type === "github" ? "github" : "oidc",
  };
  if (
    !validID.test(provider.id) ||
    !provider.label ||
    new TextEncoder().encode(provider.label).length > 128 ||
    !provider.client_id
  )
    throw new Error(
      "Enter a valid registration ID, display label, and client ID.",
    );
  if (type === "github") return provider;
  const issuer = get("issuer");
  if (
    !URL.canParse(issuer) ||
    !issuer.startsWith("https://") ||
    /[?#]/.test(issuer) ||
    new URL(issuer).username ||
    new URL(issuer).password
  )
    throw new Error(
      "Enter a pinned HTTPS issuer URL without credentials, query, or fragment.",
    );
  provider.issuer = issuer;
  const scopes = get("scopes").split(/\s+/).filter(Boolean);
  if (scopes.length) {
    if (!scopes.includes("openid"))
      throw new Error("Custom scopes must include openid.");
    provider.scopes = scopes;
  }
  if (type === "google") {
    const hosted = get("hosted");
    const tenant = get("tenant");
    if (tenant && (!hosted || !/^C[a-zA-Z0-9]+$/.test(tenant)))
      throw new Error(
        "A Workspace customer ID requires a hosted domain and a stable C-prefixed customer ID.",
      );
    if (hosted) provider.google_hosted_domain = hosted;
    if (tenant) provider.directory_tenant_id = tenant;
  }
  return provider;
}

export function CandidateForm({
  editor,
  catalog,
  disabled,
  externalAdministrators,
  onDismiss,
  onStage,
}: {
  editor: ProviderEditor;
  catalog: ManagedAuthProviderCatalog;
  disabled: boolean;
  externalAdministrators?: UseQueryResult<User[]>;
  onDismiss: () => void;
  onStage: (input: AuthProviderCandidate) => void;
}) {
  const repair = editor.kind === "repair_catalog";
  const prefill = repair ? catalog.providers : [];
  const [rows, setRows] = useState(() =>
    prefill.length ? prefill.map((_, index) => index) : [0],
  );
  const [nextRow, setNextRow] = useState(() => Math.max(1, prefill.length));
  const [registrationIDs, setRegistrationIDs] = useState<
    Record<number, string>
  >({});
  const [validation, setValidation] = useState("");
  const callback = catalog.providers.find(
    (provider) => provider.callback_url,
  )?.callback_url;
  const callbackOrigin = callback
    ? new URL(callback).origin
    : repair
      ? window.location.origin
      : undefined;
  const multiProvider = repair || editor.kind === "activate_catalog";
  const admins = externalAdministrators?.isSuccess
    ? externalAdministrators.data
    : [];

  function moveRow(index: number, offset: number) {
    const next = [...rows];
    const [row] = next.splice(index, 1);
    next.splice(index + offset, 0, row);
    setRows(next);
  }

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (disabled) return;
    const form = new FormData(event.currentTarget);
    for (const input of event.currentTarget.querySelectorAll<HTMLInputElement>(
      'input[type="password"]',
    ))
      input.value = "";
    setValidation("");
    const credentials: Record<string, AuthProviderCredential> =
      Object.create(null);
    function credential(field: string, id: string) {
      if (!form.has(field)) {
        if (repair) throw new Error(`Enter a valid client secret for ${id}.`);
        credentials[id] = { action: "keep" };
        return;
      }
      const secret = String(form.get(field) ?? "");
      form.delete(field);
      if (!secret.trim() || new TextEncoder().encode(secret).length > 65536)
        throw new Error(`Enter a valid client secret for ${id}.`);
      credentials[id] = { action: "replace", client_secret: secret };
    }
    const expected_revision = catalog.revision ?? 0;
    try {
      if (editor.kind === "restore_revision") {
        for (const provider of editor.historical.providers)
          credential(`restore-${provider.id}`, provider.id);
        onStage({
          kind: editor.kind,
          expected_revision,
          historical_revision: editor.historical.revision,
          credentials,
        });
      } else {
        const providers = rows.map((row) =>
          readSettings(form, row, repair ? prefill[row] : editor.existing),
        );
        if (
          new Set(providers.map((provider) => provider.id)).size !==
          providers.length
        )
          throw new Error("Registration IDs must be unique.");
        providers.forEach((provider, index) =>
          credential(`${rows[index]}-secret`, provider.id),
        );
        if (repair) {
          const userID = String(form.get("target-user") ?? "");
          const registrationID = String(form.get("target-registration") ?? "");
          const issuer = String(form.get("target-issuer") ?? "");
          const subject = String(form.get("target-subject") ?? "");
          const provider = providers.find(({ id }) => id === registrationID);
          if (!admins.some(({ id }) => id === userID) || !provider)
            throw new Error(
              "Select a separate active administrator and a candidate registration.",
            );
          const pinnedIssuer =
            provider.kind === "github" ? githubIssuer : provider.issuer;
          if (
            issuer !== pinnedIssuer &&
            !(pinnedIssuer === googleIssuer && issuer === "accounts.google.com")
          )
            throw new Error(
              "Enter the exact issuer for the selected registration.",
            );
          if (provider.kind === "github" && !validGitHubUserID(subject))
            throw new Error(
              "Enter a canonical numeric GitHub account ID, not a username or email address.",
            );
          if (!subject.trim() || !/^[\x20-\x7e]{1,255}$/.test(subject))
            throw new Error("Enter the exact external identity subject.");
          onStage({
            kind: editor.kind,
            expected_revision,
            providers,
            credentials,
            target: {
              user_id: userID,
              registration_id: registrationID,
              issuer,
              subject,
            },
          });
        } else if (editor.kind === "activate_catalog")
          onStage({
            kind: editor.kind,
            expected_revision,
            providers,
            credentials,
          });
        else
          onStage({
            kind: editor.kind,
            expected_revision,
            provider: providers[0],
            credentials,
          });
      }
    } catch (error) {
      setValidation(
        error instanceof Error
          ? error.message
          : "Check the form and try again.",
      );
    }
  }

  const title =
    editor.kind === "restore_revision"
      ? `Preview restore of revision ${editor.historical.revision}`
      : repair
        ? "Replace provider catalog"
        : editor.kind === "activate_catalog"
          ? "Activate application catalog"
          : editor.existing
            ? `Edit ${editor.existing.id}`
            : "Add provider";
  return (
    <section className="settings-panel" aria-label={title}>
      <h2>{title}</h2>
      <form className="job-form" onSubmit={submit} noValidate>
        <fieldset className="job-form-fieldset" disabled={disabled}>
          {editor.kind === "restore_revision" ? (
            <RestoreFields catalog={catalog} historical={editor.historical} />
          ) : (
            rows.map((row, index) => (
              <div key={row}>
                {multiProvider && (
                  <p>
                    {index === 0 ? "Default provider" : `Provider ${index + 1}`}
                  </p>
                )}
                <SettingsFields
                  index={row}
                  existing={repair ? prefill[row] : editor.existing}
                  callbackOrigin={callbackOrigin}
                  replaceRequired={repair}
                  onIDChange={
                    repair
                      ? (id) =>
                          setRegistrationIDs({ ...registrationIDs, [row]: id })
                      : undefined
                  }
                />
                {repair && rows.length > 1 && (
                  <div className="job-form-actions">
                    <button
                      type="button"
                      className="table-action-button"
                      aria-label={`Move provider ${index + 1} up`}
                      disabled={index === 0}
                      onClick={() => moveRow(index, -1)}
                    >
                      ↑
                    </button>
                    <button
                      type="button"
                      className="table-action-button"
                      aria-label={`Move provider ${index + 1} down`}
                      disabled={index === rows.length - 1}
                      onClick={() => moveRow(index, 1)}
                    >
                      ↓
                    </button>
                  </div>
                )}
                {rows.length > 1 && (
                  <button
                    type="button"
                    className="table-action-button"
                    onClick={() =>
                      setRows(rows.filter((value) => value !== row))
                    }
                  >
                    Remove provider {index + 1}
                  </button>
                )}
              </div>
            ))
          )}
          {multiProvider && rows.length < 16 && (
            <button
              type="button"
              className="table-action-button"
              onClick={() => {
                setRows([...rows, nextRow]);
                setNextRow(nextRow + 1);
              }}
            >
              Add another provider
            </button>
          )}
        </fieldset>
        {repair && (
          <fieldset
            className="job-form-fieldset provider-repair-fields"
            disabled={disabled}
          >
            <legend>Expected external administrator</legend>
            <p>
              Select a separate active human with the direct global
              administrator role. <Link to="/settings/users">Manage users</Link>
              .
            </p>
            {externalAdministrators?.isPending && (
              <p role="status">Loading eligible administrators...</p>
            )}
            {externalAdministrators?.isError && (
              <p role="alert">
                Unable to load eligible administrators.{" "}
                <button
                  type="button"
                  onClick={() => void externalAdministrators.refetch()}
                >
                  Retry administrators
                </button>
              </p>
            )}
            {externalAdministrators?.isSuccess && admins.length === 0 && (
              <p>No separate active administrator is available.</p>
            )}
            <label>
              External administrator{" "}
              <select name="target-user" defaultValue="">
                <option value="">Select an administrator</option>
                {admins.map((user) => (
                  <option key={user.id} value={user.id}>
                    {user.email}
                  </option>
                ))}
              </select>
            </label>
            <label>
              Target registration{" "}
              <select name="target-registration" defaultValue="">
                <option value="">Select a registration</option>
                {rows.map((row) => {
                  const id = (
                    registrationIDs[row] ??
                    prefill[row]?.id ??
                    ""
                  ).trim();
                  return validID.test(id) ? (
                    <option key={row} value={id}>
                      {id}
                    </option>
                  ) : null;
                })}
              </select>
            </label>
            <label>
              Exact administrator issuer <input name="target-issuer" />
            </label>
            <label>
              Exact administrator subject <input name="target-subject" />
            </label>
            <p>
              For GitHub, use issuer <code>{githubIssuer}</code> and the
              canonical numeric account ID, not a username or email address.
            </p>
          </fieldset>
        )}
        {validation && (
          <p role="alert" className="error-text">
            {validation}
          </p>
        )}
        <div className="job-form-actions">
          <button
            type="submit"
            className="table-action-button"
            disabled={disabled || (repair && admins.length === 0)}
          >
            Stage candidate
          </button>
          <button
            type="button"
            className="table-action-button"
            disabled={disabled}
            onClick={onDismiss}
          >
            Cancel
          </button>
        </div>
      </form>
    </section>
  );
}

export function VerificationSection({
  candidate,
  recovery = false,
  disabled,
  onAuthorize,
  onRefresh,
  onPublish,
  onDismiss,
}: {
  candidate: AuthProviderVerification;
  recovery?: boolean;
  disabled: boolean;
  onAuthorize: (id: string) => void;
  onRefresh: () => void;
  onPublish: () => void;
  onDismiss: () => void;
}) {
  const expired = candidate.state === "expired";
  const usable = !expired && candidate.state !== "stale";
  const eligible = usable && candidate.publication_eligible;
  return (
    <section className="settings-panel" aria-label="Candidate verification">
      <h2>Candidate verification</h2>
      <p>
        Operation status: {expired ? "expired" : candidate.state}. Expected
        revision: {candidate.expected_revision}.
      </p>
      <p>
        Operation expires {formatTime(candidate.expires_at)}. Individual
        attempts and proofs may expire sooner.
      </p>
      {Object.entries(candidate.providers).length ? (
        <ul>
          {Object.entries(candidate.providers).map(([id, state]) => (
            <li key={id} className="job-form-actions">
              {id}: {state}{" "}
              <button
                type="button"
                className="table-action-button"
                disabled={disabled || !usable}
                onClick={() => onAuthorize(id)}
              >
                {state === "pending" ? "Verify" : "Verify again"} {id}
              </button>
            </li>
          ))}
        </ul>
      ) : (
        <p>No OAuth tests required for this candidate.</p>
      )}
      {candidate.admin_match_required && (
        <p>
          {candidate.admin_match_satisfied
            ? recovery
              ? "The intended external administrator identity matched."
              : "Administrator identity matched."
            : recovery
              ? "The selected registration must prove the exact intended external administrator identity."
              : "A successful test must also match your existing administrator identity."}
        </p>
      )}
      <p>
        {eligible
          ? "Eligible for publication."
          : "Not eligible for publication."}
      </p>
      {expired && <p>Stage a new candidate to continue.</p>}
      <div className="job-form-actions">
        <button
          type="button"
          className="table-action-button"
          disabled={disabled || !usable}
          onClick={onRefresh}
        >
          Refresh verification
        </button>
        <button
          type="button"
          className="table-action-button"
          disabled={disabled || !eligible}
          onClick={onPublish}
        >
          Publish candidate
        </button>
        <button
          type="button"
          className="table-action-button"
          disabled={disabled}
          onClick={onDismiss}
        >
          Discard candidate
        </button>
      </div>
    </section>
  );
}

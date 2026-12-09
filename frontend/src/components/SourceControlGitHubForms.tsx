import { useState, type FormEvent } from "react";
import type {
  CreateGitHubAppInput,
  CreateGitHubConnectionInput,
  GitHubAppRegistration,
  RegisterGitHubRepositoryInput,
  SCMConnection,
} from "../api";
import { githubAppName, scmHost } from "../utils/sourceControl";

function text(data: FormData, key: string) {
  return String(data.get(key) ?? "").trim();
}

export function GitHubAppForm({
  pending,
  submit,
}: {
  pending: boolean;
  submit: (input: CreateGitHubAppInput) => Promise<boolean>;
}) {
  const [invalidURL, setInvalidURL] = useState(false);

  async function onSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = event.currentTarget;
    const data = new FormData(form);
    const apiBase = text(data, "api_base_url");
    const webBase = text(data, "web_base_url");
    const invalid = [apiBase, webBase].filter(Boolean).some((value) => {
      if (!URL.canParse(value)) return true;
      const url = new URL(value);
      return (
        !["https:", "http:"].includes(url.protocol) ||
        Boolean(url.username || url.password || url.search || url.hash)
      );
    });
    setInvalidURL(invalid);
    if (invalid) return;

    const input = {
      app_id: text(data, "app_id"),
      display_name: text(data, "display_name"),
      api_base_url: apiBase,
      web_base_url: webBase,
      private_key_secret_ref: text(data, "private_key_secret_ref"),
      webhook_secret_ref: text(data, "webhook_secret_ref"),
    };
    form
      .querySelectorAll<HTMLInputElement>('input[type="password"]')
      .forEach((field) => {
        field.value = "";
      });
    if (await submit(input)) form.reset();
  }

  return (
    <form className="job-form" onSubmit={onSubmit} autoComplete="off">
      <fieldset disabled={pending} className="scm-fields">
        <label>
          Display name
          <input name="display_name" />
        </label>
        <label>
          GitHub App ID
          <input name="app_id" required />
        </label>
        <label>
          API base URL
          <input
            name="api_base_url"
            type="url"
            placeholder="https://api.github.com"
          />
        </label>
        <label>
          Web base URL
          <input
            name="web_base_url"
            type="url"
            placeholder="https://github.com"
          />
        </label>
        <p className="subtle-text">
          Leave URLs blank for GitHub.com. Use only operator-approved custom
          hosts.
        </p>
        {invalidURL && (
          <p role="alert" className="error-text">
            Use an HTTP or HTTPS base URL without credentials, query parameters,
            or a fragment.
          </p>
        )}
        <label>
          Private key secret reference
          <input
            name="private_key_secret_ref"
            type="password"
            autoComplete="off"
            required
          />
        </label>
        <label>
          Webhook secret reference
          <input
            name="webhook_secret_ref"
            type="password"
            autoComplete="off"
            required
          />
        </label>
        <p className="subtle-text">
          Enter configured server-side reference names, not secret values.
        </p>
        <div className="job-form-actions">
          <button type="submit">Create GitHub App registration</button>
        </div>
      </fieldset>
    </form>
  );
}

export function GitHubConnectionForm({
  apps,
  integration,
  pending,
  submit,
}: {
  apps: GitHubAppRegistration[];
  integration: string;
  pending: boolean;
  submit: (input: CreateGitHubConnectionInput) => Promise<boolean>;
}) {
  async function onSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = event.currentTarget;
    const data = new FormData(form);
    if (
      await submit({
        app_registration_id: text(data, "app_registration_id"),
        display_name: text(data, "display_name"),
        installation_id: text(data, "installation_id"),
        account_login: text(data, "account_login"),
        account_type: text(data, "account_type"),
        target_id: text(data, "target_id"),
        enabled: true,
      })
    )
      form.reset();
  }

  return (
    <form className="job-form" onSubmit={onSubmit}>
      <fieldset disabled={pending} className="scm-fields">
        <label>
          GitHub App registration
          <select
            name="app_registration_id"
            defaultValue={integration}
            required
          >
            <option value="">Select a registration</option>
            {apps.map((app) => (
              <option key={app.id} value={app.id}>
                {githubAppName(app)} | {scmHost(app.web_base_url)} | App{" "}
                {app.app_id}
              </option>
            ))}
          </select>
        </label>
        <label>
          Connection display name
          <input name="display_name" required />
        </label>
        <label>
          Installation ID
          <input name="installation_id" required />
        </label>
        <label>
          Account login
          <input name="account_login" required />
        </label>
        <label>
          Account type
          <select name="account_type" defaultValue="" required>
            <option value="">Select an account type</option>
            <option value="Organization">Organization</option>
            <option value="User">User</option>
          </select>
        </label>
        <label>
          Target account ID
          <input name="target_id" required />
        </label>
        <div className="job-form-actions">
          <button type="submit">Create installation connection</button>
        </div>
      </fieldset>
    </form>
  );
}

export function GitHubRepositoryForm({
  connections,
  connection,
  pending,
  submit,
}: {
  connections: SCMConnection[];
  connection: string;
  pending: boolean;
  submit: (input: RegisterGitHubRepositoryInput) => Promise<boolean>;
}) {
  const [byID, setByID] = useState(false);

  async function onSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = event.currentTarget;
    const data = new FormData(form);
    const connectionID = text(data, "connection_id");
    const selector = byID
      ? { provider_repository_id: text(data, "provider_repository_id") }
      : { owner: text(data, "owner"), name: text(data, "name") };
    if (await submit({ connection_id: connectionID, ...selector }))
      form.reset();
  }

  return (
    <form className="job-form" onSubmit={onSubmit}>
      <fieldset disabled={pending} className="scm-fields">
        <label>
          Connection
          <select name="connection_id" defaultValue={connection} required>
            <option value="">Select a connection</option>
            {connections.map((item) => (
              <option key={item.id} value={item.id}>
                {item.display_name} | GitHub | {scmHost(item.web_base_url)} |
                App {item.github_app?.app_id} | Installation{" "}
                {item.github_installation?.installation_id}
              </option>
            ))}
          </select>
        </label>
        <label>
          Identify repository by
          <select
            value={byID ? "id" : "name"}
            onChange={(event) => setByID(event.target.value === "id")}
          >
            <option value="name">Owner and name</option>
            <option value="id">External repository ID</option>
          </select>
        </label>
        {byID ? (
          <label>
            External repository ID
            <input name="provider_repository_id" required />
          </label>
        ) : (
          <>
            <label>
              Repository owner
              <input name="owner" required />
            </label>
            <label>
              Repository name
              <input name="name" required />
            </label>
          </>
        )}
        <div className="job-form-actions">
          <button type="submit">Register repository</button>
        </div>
      </fieldset>
    </form>
  );
}

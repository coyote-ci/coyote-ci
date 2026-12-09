import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Link,
  Navigate,
  NavLink,
  useParams,
  useSearchParams,
} from "react-router-dom";
import { useAuth } from "../auth-context";
import {
  APIError,
  buildGitHubAppWebhookURL,
  createGitHubApp,
  createGitHubConnection,
  listGitHubApps,
  listRegisteredRepositories,
  listSCMConnections,
  refreshRegisteredRepository,
  registerGitHubRepository,
  setSCMConnectionEnabled,
  testSCMConnection,
} from "../api";
import {
  GitHubAppForm,
  GitHubConnectionForm,
  GitHubRepositoryForm,
} from "../components/SourceControlGitHubForms";
import { githubAppName, scmHost } from "../utils/sourceControl";

const root = "/settings/source-control";
const queryKey = ["source-control"];
const views = ["Integrations", "Connections", "Repositories"] as const;
type View = Lowercase<(typeof views)[number]>;

function providerName(provider: string) {
  return provider === "github" ? "GitHub" : provider;
}

function scope(view: View, key: string, id: string) {
  return `${root}/${view}?${new URLSearchParams({ [key]: id })}`;
}

function errorHint(error: unknown) {
  if (error instanceof APIError) {
    if (error.status === 401 || error.status === 403)
      return "Sign in with a global administrator account and retry.";
    if (error.status === 409)
      return "A matching record already exists. Check the list before retrying.";
    if (error.status === 400 || error.status === 422)
      return "Check the selected resource and required fields before retrying.";
  }
  return "Check the connection configuration and permissions, then retry.";
}

export function SourceControlPage() {
  const { isGlobalAdmin, authStatus } = useAuth();
  const { view } = useParams();
  if (authStatus === "loading")
    return <p role="status">Loading authorization...</p>;
  if (authStatus !== "authenticated" || !isGlobalAdmin) {
    return (
      <>
        <h2>Source Control</h2>
        <p role="alert">Global administrator access is required.</p>
      </>
    );
  }
  if (
    view !== "integrations" &&
    view !== "connections" &&
    view !== "repositories"
  ) {
    return <Navigate to={`${root}/integrations`} replace />;
  }
  return <SourceControlAdmin key={view} view={view} />;
}

function SourceControlAdmin({ view }: { view: View }) {
  const [params] = useSearchParams();
  const client = useQueryClient();
  const [pending, setPending] = useState(false);
  const [notice, setNotice] = useState<{ text: string; error?: boolean }>();
  const apps = useQuery({
    queryKey: [...queryKey, "integrations"],
    queryFn: listGitHubApps,
    enabled: view !== "repositories",
  });
  const connections = useQuery({
    queryKey: [...queryKey, "connections"],
    queryFn: listSCMConnections,
  });
  const repositories = useQuery({
    queryKey: [...queryKey, "repositories"],
    queryFn: listRegisteredRepositories,
    enabled: view === "repositories",
  });
  const activeQueries =
    view === "repositories" ? [connections, repositories] : [apps, connections];
  const failed = activeQueries.find((query) => query.isError);
  const loading = activeQueries.some((query) => query.isLoading);
  const integration = params.get("integration") ?? "";
  const connection = params.get("connection") ?? "";
  const repository = params.get("repository") ?? "";
  const allConnections = connections.data ?? [];
  const allApps = apps.data ?? [];
  const connectionByID = new Map(allConnections.map((item) => [item.id, item]));
  const integrationByID = new Map(allApps.map((item) => [item.id, item]));
  const visibleConnections = allConnections.filter(
    (item) =>
      (!integration ||
        item.github_installation?.app_registration_id === integration) &&
      (!connection || item.id === connection),
  );
  const gitHubConnections = allConnections.filter(
    (item) =>
      item.enabled && item.provider === "github" && item.github_installation,
  );
  const visibleRepositories = (repositories.data ?? []).filter(
    (item) =>
      (!connection || item.connection_id === connection) &&
      (!repository || item.id === repository),
  );

  async function write(
    operation: () => Promise<void>,
    success: string,
    failure: string,
  ) {
    setPending(true);
    setNotice(undefined);
    try {
      await operation();
      setNotice({ text: success });
      return true;
    } catch (error) {
      setNotice({ text: `${failure} ${errorHint(error)}`, error: true });
      return false;
    } finally {
      await client.invalidateQueries({ queryKey });
      setPending(false);
    }
  }

  async function copy(endpoint: string) {
    try {
      await navigator.clipboard.writeText(endpoint);
      setNotice({ text: "Webhook endpoint copied." });
    } catch {
      setNotice({
        text: "Could not copy the webhook endpoint. Select and copy the address manually.",
        error: true,
      });
    }
  }

  return (
    <div className="scm-page">
      <h2>Source Control</h2>
      <nav aria-label="Source Control views" className="scm-tabs">
        {views.map((label) => (
          <NavLink key={label} to={`${root}/${label.toLowerCase()}`}>
            {label}
          </NavLink>
        ))}
      </nav>
      {notice && (
        <p
          role={notice.error ? "alert" : "status"}
          className={notice.error ? "error-text" : undefined}
        >
          {notice.text}
        </p>
      )}
      {loading && <p role="status">Loading source control...</p>}
      {failed && (
        <div role="alert" className="error-text">
          <p>
            Could not load source control settings. {errorHint(failed.error)}
          </p>
          <button
            type="button"
            onClick={() => {
              void failed.refetch();
            }}
          >
            Retry
          </button>
        </div>
      )}
      {!loading && !failed && view === "integrations" && (
        <>
          <section aria-label="Integrations">
            <h3>Integrations</h3>
            {!allApps.length && <p>No GitHub App registrations yet.</p>}
            <ul className="scm-records">
              {allApps.map((app) => {
                const count = allConnections.filter(
                  (item) =>
                    item.github_installation?.app_registration_id === app.id,
                ).length;
                const endpoint = buildGitHubAppWebhookURL(
                  window.location.origin,
                  app.id,
                );
                return (
                  <li key={app.id}>
                    <h4>{githubAppName(app)}</h4>
                    <dl className="scm-metadata">
                      <div>
                        <dt>Provider</dt>
                        <dd>GitHub</dd>
                      </div>
                      <div>
                        <dt>App ID</dt>
                        <dd>{app.app_id}</dd>
                      </div>
                      <div>
                        <dt>API host</dt>
                        <dd>{scmHost(app.api_base_url)}</dd>
                      </div>
                      <div>
                        <dt>Web host</dt>
                        <dd>{scmHost(app.web_base_url)}</dd>
                      </div>
                      <div>
                        <dt>Webhook secret</dt>
                        <dd>
                          {app.webhook_configured
                            ? "Reference configured"
                            : "Not configured"}
                        </dd>
                      </div>
                    </dl>
                    <p>
                      <strong>Webhook endpoint</strong> <code>{endpoint}</code>
                    </p>
                    <div className="scm-actions">
                      <button
                        type="button"
                        onClick={() => {
                          void copy(endpoint);
                        }}
                      >
                        Copy webhook endpoint
                      </button>
                      <Link to={scope("connections", "integration", app.id)}>
                        {count
                          ? `View connections (${count})`
                          : "No installation connections"}
                      </Link>
                    </div>
                  </li>
                );
              })}
            </ul>
          </section>
          <section className="settings-panel">
            <h3>Add GitHub App registration</h3>
            <GitHubAppForm
              pending={pending}
              submit={(input) =>
                write(
                  () => createGitHubApp(input),
                  "GitHub App registration created.",
                  "Could not create the GitHub App registration.",
                )
              }
            />
          </section>
        </>
      )}
      {!loading && !failed && view === "connections" && (
        <>
          <section aria-label="Connections">
            <h3>Connections</h3>
            {(integration || connection) && (
              <p>
                {integration
                  ? `Integration: ${integrationByID.get(integration) ? githubAppName(integrationByID.get(integration)!) : "Unknown registration"}`
                  : `Connection: ${connectionByID.get(connection)?.display_name ?? "Unknown connection"}`}{" "}
                <Link to={`${root}/connections`}>All connections</Link>
              </p>
            )}
            <p className="subtle-text">
              Disabling a connection stops webhook-triggered builds and blocks
              checkout for builds using its registered repositories.
            </p>
            {!visibleConnections.length && (
              <p>
                No installation connections{" "}
                {integration
                  ? "for this integration"
                  : connection
                    ? "for this selection"
                    : "yet"}
                .
              </p>
            )}
            <ul className="scm-records">
              {visibleConnections.map((item) => (
                <li key={item.id}>
                  <h4>{item.display_name}</h4>
                  <dl className="scm-metadata">
                    <div>
                      <dt>Provider</dt>
                      <dd>{providerName(item.provider)}</dd>
                    </div>
                    <div>
                      <dt>Host</dt>
                      <dd>{scmHost(item.web_base_url)}</dd>
                    </div>
                    <div>
                      <dt>Integration</dt>
                      <dd>
                        {item.github_app
                          ? `${githubAppName(item.github_app)} (App ${item.github_app.app_id})`
                          : "Not available"}
                      </dd>
                    </div>
                    <div>
                      <dt>Installation ID</dt>
                      <dd>
                        {item.github_installation?.installation_id ??
                          "Not available"}
                      </dd>
                    </div>
                    <div>
                      <dt>Connection state</dt>
                      <dd>{item.enabled ? "Enabled" : "Disabled"}</dd>
                    </div>
                    <div>
                      <dt>Health</dt>
                      <dd className="scm-health">{item.health_status}</dd>
                    </div>
                  </dl>
                  <div className="scm-actions">
                    <button
                      type="button"
                      disabled={pending}
                      onClick={() => {
                        void write(
                          () => setSCMConnectionEnabled(item.id, !item.enabled),
                          item.enabled
                            ? "Connection disabled."
                            : "Connection enabled.",
                          "Could not change the connection state.",
                        );
                      }}
                    >
                      {item.enabled
                        ? "Disable connection"
                        : "Enable connection"}
                    </button>
                    <button
                      type="button"
                      disabled={
                        pending || !item.enabled || item.provider !== "github"
                      }
                      onClick={() => {
                        void write(
                          () => testSCMConnection(item.id),
                          "Connectivity test passed.",
                          "Connectivity test failed.",
                        );
                      }}
                    >
                      Test connection
                    </button>
                    <Link to={scope("repositories", "connection", item.id)}>
                      View repositories
                    </Link>
                  </div>
                  {!item.enabled && (
                    <p className="subtle-text">
                      Enable this connection before testing it.
                    </p>
                  )}
                </li>
              ))}
            </ul>
          </section>
          <section className="settings-panel">
            <h3>Add GitHub installation connection</h3>
            {allApps.length ? (
              <GitHubConnectionForm
                key={integration}
                apps={allApps}
                integration={
                  integrationByID.has(integration) ? integration : ""
                }
                pending={pending}
                submit={(input) =>
                  write(
                    () => createGitHubConnection(input),
                    "Installation connection created.",
                    "Could not create the installation connection.",
                  )
                }
              />
            ) : (
              <p>
                <Link to={`${root}/integrations`}>
                  Create a GitHub App registration
                </Link>{" "}
                before adding a connection.
              </p>
            )}
          </section>
        </>
      )}
      {!loading && !failed && view === "repositories" && (
        <>
          <section aria-label="Repositories">
            <h3>Repositories</h3>
            {connection && (
              <p>
                Connection:{" "}
                {connectionByID.get(connection)?.display_name ??
                  "Unknown connection"}{" "}
                <Link to={`${root}/repositories`}>All repositories</Link>
              </p>
            )}
            {!connection && repository && (
              <p>
                <Link to={`${root}/repositories`}>All repositories</Link>
              </p>
            )}
            <p className="subtle-text">
              Repository availability is read-only here. Connection state is
              managed in Connections.
            </p>
            {!visibleRepositories.length && (
              <p>
                No registered repositories{" "}
                {connection || repository ? "for this selection" : "yet"}.
              </p>
            )}
            <ul className="scm-records">
              {visibleRepositories.map((item) => {
                const parent = connectionByID.get(item.connection_id);
                return (
                  <li key={item.id}>
                    <h4>
                      <Link to={scope("repositories", "repository", item.id)}>
                        {item.full_name}
                      </Link>
                    </h4>
                    <dl className="scm-metadata">
                      <div>
                        <dt>Provider</dt>
                        <dd>
                          {parent
                            ? providerName(parent.provider)
                            : "Unknown provider"}
                        </dd>
                      </div>
                      <div>
                        <dt>Host</dt>
                        <dd>
                          {parent
                            ? scmHost(parent.web_base_url)
                            : "Unknown host"}
                        </dd>
                      </div>
                      <div>
                        <dt>Connection</dt>
                        <dd>{parent?.display_name ?? "Unknown connection"}</dd>
                      </div>
                      <div>
                        <dt>External repository ID</dt>
                        <dd>{item.provider_repository_id}</dd>
                      </div>
                      <div>
                        <dt>Availability</dt>
                        <dd>
                          {item.disabled
                            ? "Repository disabled"
                            : !parent
                              ? "Connection unavailable"
                              : !parent.enabled
                                ? "Connection disabled"
                                : "Available"}
                        </dd>
                      </div>
                      {item.default_branch && (
                        <div>
                          <dt>Default branch</dt>
                          <dd>{item.default_branch}</dd>
                        </div>
                      )}
                    </dl>
                    {item.archived && (
                      <p className="subtle-text">Archived at the provider.</p>
                    )}
                    {parent && !parent.enabled && (
                      <p className="subtle-text">
                        The parent connection is disabled. Enable it before
                        refreshing metadata.
                      </p>
                    )}
                    <div className="scm-actions">
                      <button
                        type="button"
                        disabled={
                          pending ||
                          !parent?.enabled ||
                          parent.provider !== "github"
                        }
                        onClick={() => {
                          void write(
                            () => refreshRegisteredRepository(item.id),
                            "Repository metadata refreshed.",
                            "Could not refresh repository metadata.",
                          );
                        }}
                      >
                        Refresh metadata
                      </button>
                      {parent && (
                        <Link
                          to={scope("connections", "connection", parent.id)}
                        >
                          View connection
                        </Link>
                      )}
                    </div>
                  </li>
                );
              })}
            </ul>
          </section>
          <section className="settings-panel">
            <h3>Register GitHub repository</h3>
            {gitHubConnections.length ? (
              <GitHubRepositoryForm
                key={connection}
                connections={gitHubConnections}
                connection={
                  gitHubConnections.some((item) => item.id === connection)
                    ? connection
                    : ""
                }
                pending={pending}
                submit={(input) =>
                  write(
                    () => registerGitHubRepository(input),
                    "Repository registered.",
                    "Could not register the repository.",
                  )
                }
              />
            ) : (
              <p>
                <Link to={`${root}/connections`}>
                  Add or enable a GitHub connection
                </Link>{" "}
                before registering a repository.
              </p>
            )}
          </section>
        </>
      )}
    </div>
  );
}

import {
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type FormEvent,
} from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  createAPIToken,
  formatAPIErrorMessage,
  isAPIErrorStatus,
  listAPITokens,
  revokeAPIToken,
} from "../api";
import { useAuth } from "../auth-context";
import type { APITokenScope, CreatedAPIToken } from "../types/identity";
import { formatTime } from "../utils/time";

const TOKEN_COPY_STATUS_RESET_MS = 2000;
const UNCERTAIN_ISSUANCE_MESSAGE =
  "Could not confirm issuance. Check the token list and revoke any unexpected new token before retrying.";

const TOKEN_SCOPE_OPTIONS: Array<{
  value: APITokenScope;
  label: string;
  description: string;
}> = [
  {
    value: "project:read",
    label: "Project and job discovery",
    description:
      "Find projects and saved jobs without reading their execution configuration.",
  },
  {
    value: "build:read",
    label: "Build status",
    description: "Read build metadata, status, steps, and queue entries.",
  },
  {
    value: "build:logs",
    label: "Build logs",
    description: "Read raw build and step logs, including live streams.",
  },
  {
    value: "build:run",
    label: "Rerun builds",
    description:
      "Start saved jobs and replay saved-job builds. Does not allow cancellation.",
  },
  {
    value: "build:cancel",
    label: "Cancel builds",
    description: "Cancel builds. Does not allow starting or replaying builds.",
  },
  {
    value: "artifact:read",
    label: "Read artifacts",
    description: "List artifact metadata and download build artifacts.",
  },
  {
    value: "version:assign",
    label: "Assign versions",
    description:
      "Assign immutable versions to artifacts or managed image versions.",
  },
  {
    value: "channel:promote",
    label: "Promote channels",
    description:
      "Move artifact channels or promote an application release to stable.",
  },
];

const TOKEN_SCOPE_PRESETS: { label: string; scopes: APITokenScope[] }[] = [
  { label: "Build diagnostics", scopes: ["build:read", "build:logs"] },
  { label: "Release bridge reads", scopes: ["build:read", "artifact:read"] },
];

export function APITokensPage() {
  const { authMode, authMethod, authStatus, currentUser } = useAuth();
  const identity = [authMode, authMethod, authStatus, currentUser?.id];
  return (
    <PersonalTokens
      key={JSON.stringify(identity)}
      authMode={authMode}
      userID={authStatus === "authenticated" ? currentUser?.id : undefined}
    />
  );
}

function PersonalTokens({
  authMode,
  userID,
}: {
  authMode: ReturnType<typeof useAuth>["authMode"];
  userID: string | undefined;
}) {
  const queryClient = useQueryClient();
  const tokenListKey = ["api-tokens", userID];
  const mounted = useRef(false);
  const inFlight = useRef(false);
  const secretField = useRef<HTMLTextAreaElement>(null);
  const [issuing, setIssuing] = useState(false);
  const [name, setName] = useState("");
  const [expiresAt, setExpiresAt] = useState("");
  const [selectedScopes, setSelectedScopes] = useState<APITokenScope[]>([]);
  const [createdToken, setCreatedToken] = useState<Pick<
    CreatedAPIToken,
    "id" | "token"
  > | null>(null);
  const [copyStatus, setCopyStatus] = useState<"idle" | "copied" | "failed">(
    "idle",
  );
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  const {
    data: tokens,
    isLoading,
    error,
  } = useQuery({
    queryKey: tokenListKey,
    queryFn: listAPITokens,
    enabled: authMode !== "disabled" && !!userID,
  });

  useLayoutEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  function refreshTokenList() {
    return queryClient.invalidateQueries({
      queryKey: tokenListKey,
      exact: true,
    });
  }

  const revokeMutation = useMutation({
    mutationFn: revokeAPIToken,
    onMutate: () => setErrorMessage(null),
    onSuccess: async (_data, tokenID) => {
      if (createdToken?.id === tokenID) {
        setCreatedToken(null);
      }
      await refreshTokenList();
    },
    onError: async (mutationError, tokenID) => {
      if (isAPIErrorStatus(mutationError, 404)) {
        if (createdToken?.id === tokenID) {
          setCreatedToken(null);
        }
        await refreshTokenList();
        return;
      }

      setErrorMessage(
        formatAPIErrorMessage(
          mutationError,
          "API tokens can only be managed from a signed-in user session.",
          "Failed to revoke API token",
        ),
      );
    },
  });

  useEffect(() => {
    if (copyStatus === "idle") {
      return;
    }

    const timer = window.setTimeout(
      () => setCopyStatus("idle"),
      TOKEN_COPY_STATUS_RESET_MS,
    );
    return () => window.clearTimeout(timer);
  }, [copyStatus]);

  async function onSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!userID || inFlight.current) return;
    const trimmedName = name.trim();
    if (!trimmedName) {
      setErrorMessage("Token name is required.");
      return;
    }
    if (selectedScopes.length === 0) {
      setErrorMessage("Select at least one scope.");
      return;
    }

    const expiration = expiresAt ? new Date(expiresAt) : undefined;
    if (expiration && !Number.isFinite(expiration.getTime())) {
      setErrorMessage("Choose a valid expiration date and time.");
      return;
    }

    inFlight.current = true;
    setIssuing(true);
    dismissCreatedToken();
    setErrorMessage(null);
    try {
      const issued = await createAPIToken({
        name: trimmedName,
        expires_at: expiration?.toISOString(),
        scopes: selectedScopes,
      });
      if (!issued?.id || !issued.token) {
        throw new Error("Incomplete issuance response");
      }
      if (!mounted.current) return;
      setCreatedToken({ id: issued.id, token: issued.token });
      setName("");
      setExpiresAt("");
      setSelectedScopes([]);
      void refreshTokenList();
    } catch (failure) {
      if (!mounted.current) return;
      if (
        [400, 401, 403, 404, 409].some((status) =>
          isAPIErrorStatus(failure, status),
        )
      ) {
        setErrorMessage(
          formatAPIErrorMessage(
            failure,
            "API tokens can only be managed from a signed-in user session.",
            "Failed to create API token",
          ).replace(/coyote_pat_[\w-]+/g, "[redacted]"),
        );
      } else {
        void refreshTokenList();
        setErrorMessage(UNCERTAIN_ISSUANCE_MESSAGE);
      }
    } finally {
      inFlight.current = false;
      if (mounted.current) setIssuing(false);
    }
  }

  function toggleScope(scope: APITokenScope) {
    setSelectedScopes((current) => {
      if (current.includes(scope)) {
        return current.filter((value) => value !== scope);
      }
      return [...current, scope].sort();
    });
  }

  async function copyToken() {
    const field = secretField.current;
    if (!createdToken || !field) {
      return;
    }

    try {
      if (!globalThis.navigator?.clipboard?.writeText) {
        throw new Error("Clipboard API unavailable");
      }
      await globalThis.navigator.clipboard.writeText(createdToken.token);
      if (secretField.current === field) setCopyStatus("copied");
    } catch {
      if (secretField.current === field) {
        field.focus();
        field.select();
        setCopyStatus("failed");
      }
    }
  }

  function dismissCreatedToken() {
    setCreatedToken(null);
    setCopyStatus("idle");
  }

  function confirmRevoke(tokenName: string, tokenPrefix: string): boolean {
    return window.confirm(`Revoke API token ${tokenName} (${tokenPrefix})?`);
  }

  if (authMode === "disabled") {
    return (
      <>
        <div className="page-header-row">
          <div>
            <h2>My API Tokens</h2>
            <p className="subtle-text">
              Personal tokens for the Coyote CLI and other authenticated API
              clients.
            </p>
          </div>
        </div>

        <section className="settings-panel" style={{ marginTop: 14 }}>
          <h3>Unavailable in disabled auth mode</h3>
          <p className="subtle-text">
            API tokens require an authenticated user identity. Disabled auth
            mode uses a synthetic local-development identity, so token
            management is not available.
          </p>
        </section>
      </>
    );
  }

  return (
    <>
      <div className="page-header-row">
        <div>
          <h2>My API Tokens</h2>
          <p className="subtle-text">
            Personal tokens for the Coyote CLI and other authenticated API
            clients.
          </p>
        </div>
      </div>

      {errorMessage && <p className="error-text">{errorMessage}</p>}

      <section className="settings-panel" style={{ marginTop: 14 }}>
        <h3>Create Personal Token</h3>
        <form className="job-form" onSubmit={onSubmit}>
          <label htmlFor="api-token-name">Name</label>
          <input
            id="api-token-name"
            value={name}
            onChange={(event) => setName(event.target.value)}
            placeholder="coyote cli"
            disabled={issuing}
          />

          <label htmlFor="api-token-expires-at">Expires At</label>
          <input
            id="api-token-expires-at"
            type="datetime-local"
            value={expiresAt}
            onChange={(event) => setExpiresAt(event.target.value)}
            disabled={issuing}
          />
          <p className="subtle-text api-token-form-copy">
            Leave expiration blank to create a token that does not expire.
          </p>

          <fieldset className="job-form-fieldset">
            <legend>Scopes</legend>
            <p className="subtle-text api-token-form-copy">
              Select at least one scope. The token can only act within your
              current permissions, and access changes when your permissions
              change.
            </p>
            <div className="job-form-actions">
              {TOKEN_SCOPE_PRESETS.map((preset) => (
                <button
                  key={preset.label}
                  type="button"
                  disabled={issuing}
                  onClick={() => setSelectedScopes(preset.scopes)}
                >
                  {preset.label}
                </button>
              ))}
            </div>
            <div className="api-token-scope-list">
              {TOKEN_SCOPE_OPTIONS.map((scope) => {
                const checkboxID = `api-token-scope-${scope.value.replace(/[^a-z0-9]+/gi, "-")}`;
                const labelID = `${checkboxID}-label`;
                const descriptionID = `${checkboxID}-description`;

                return (
                  <label key={scope.value} className="api-token-scope-option">
                    <input
                      id={checkboxID}
                      type="checkbox"
                      checked={selectedScopes.includes(scope.value)}
                      onChange={() => toggleScope(scope.value)}
                      aria-labelledby={labelID}
                      aria-describedby={descriptionID}
                      disabled={issuing}
                    />
                    <span className="api-token-scope-copy">
                      <span id={labelID} className="api-token-scope-label">
                        {scope.label}
                      </span>
                      <span
                        id={descriptionID}
                        className="subtle-text api-token-scope-description"
                      >
                        {scope.description}
                      </span>
                    </span>
                  </label>
                );
              })}
            </div>
          </fieldset>

          <div className="job-form-actions">
            <button type="submit" disabled={issuing || !userID}>
              {issuing ? "Creating..." : "Create Token"}
            </button>
          </div>
        </form>
      </section>

      {createdToken && (
        <section className="settings-panel api-token-created-panel">
          <h3>Copy Your New Token Now</h3>
          <p className="subtle-text">
            Copy this token now. Coyote will not show it again.
          </p>
          <p className="subtle-text">
            Store it securely before dismissing this panel or navigating away.
          </p>
          <textarea
            key={createdToken.id}
            ref={secretField}
            readOnly
            value={createdToken.token}
            aria-label="New token"
            rows={3}
            className="api-token-created-secret"
          />
          <div className="api-token-created-actions">
            <button
              type="button"
              className="table-action-button"
              onClick={() => void copyToken()}
            >
              Copy token
            </button>
            <button
              type="button"
              className="table-action-button"
              onClick={dismissCreatedToken}
            >
              Done
            </button>
          </div>
          <p className="subtle-text api-token-command-copy">Next CLI step</p>
          <code className="api-token-command">coyote auth token set</code>
          {copyStatus === "copied" && (
            <p className="subtle-text api-token-copy-status" aria-live="polite">
              Token copied.
            </p>
          )}
          {copyStatus === "failed" && (
            <p className="error-text api-token-copy-status" aria-live="polite">
              Unable to copy token.
            </p>
          )}
          {copyStatus === "failed" && (
            <p className="subtle-text">Select and copy the token manually.</p>
          )}
        </section>
      )}

      <section className="settings-panel" style={{ marginTop: 16 }}>
        <h3>Existing Tokens</h3>
        {isLoading && <p>Loading API tokens...</p>}
        {error && (
          <p className="error-text">
            {formatAPIErrorMessage(
              error,
              "API tokens can only be managed from a signed-in user session.",
              "Failed to load API tokens",
            )}
          </p>
        )}
        {tokens && tokens.length === 0 && (
          <p className="subtle-text">
            No personal API tokens yet. Create one here to use the Coyote CLI or
            another authenticated API client without relying on a browser
            session.
          </p>
        )}
        {tokens && tokens.length > 0 && (
          <table className="table">
            <thead>
              <tr>
                <th>Name</th>
                <th>Prefix</th>
                <th>Scopes</th>
                <th>Created</th>
                <th>Last Used</th>
                <th>Expires</th>
                <th>Status</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {tokens.map((token) => {
                const isRevoked = Boolean(token.revoked_at);

                return (
                  <tr key={token.id}>
                    <td>{token.name}</td>
                    <td>
                      <code>{token.token_prefix}</code>
                    </td>
                    <td>
                      {token.scopes.length > 0
                        ? token.scopes.join(", ")
                        : "Identity only"}
                    </td>
                    <td>{formatTime(token.created_at)}</td>
                    <td>
                      {token.last_used_at
                        ? formatTime(token.last_used_at)
                        : "-"}
                    </td>
                    <td>
                      {token.expires_at
                        ? formatTime(token.expires_at)
                        : "Never"}
                    </td>
                    <td>{isRevoked ? "Revoked" : "Active"}</td>
                    <td>
                      <button
                        type="button"
                        className="table-action-button"
                        onClick={() => {
                          if (!confirmRevoke(token.name, token.token_prefix)) {
                            return;
                          }
                          revokeMutation.mutate(token.id);
                        }}
                        disabled={revokeMutation.isPending || isRevoked}
                      >
                        {isRevoked ? "Revoked" : "Revoke"}
                      </button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </section>
    </>
  );
}

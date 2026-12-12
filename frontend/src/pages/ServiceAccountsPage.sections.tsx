import { useLayoutEffect, useRef, useState, type FormEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  APIError,
  issueServiceAccountCredential,
  listServiceAccountCredentials,
  revokeServiceAccountCredential,
} from "../api";
import type {
  ServiceAccount,
  ServiceAccountCredential,
  ServiceAccountCredentialScope,
} from "../types/serviceAccount";
import { formatTime } from "../utils/time";

const scopes: ServiceAccountCredentialScope[] = ["build:read", "artifact:read"];
const disabledIssuanceMessage =
  "API 409: service account credential issuance is disabled";
const uncertainIssuanceMessage =
  "Could not confirm issuance. Check the credential list and revoke any unexpected new credential before retrying.";
type ErrorFormatter = (error: unknown, fallback: string) => string;

function credentialStatus(credential: ServiceAccountCredential) {
  if (credential.revoked_at) return "Revoked";
  return Date.parse(credential.expires_at) <= Date.now()
    ? "Expired"
    : "Unexpired";
}

function toExplicitExpiration(value: string): string | undefined {
  const parts = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})$/.exec(value);
  if (!parts) return;
  const [, year, month, day, hour, minute] = parts.map(Number);
  const matchesLocalTime = (date: Date) =>
    date.getFullYear() === year &&
    date.getMonth() + 1 === month &&
    date.getDate() === day &&
    date.getHours() === hour &&
    date.getMinutes() === minute;
  const date = new Date(value);
  if (!matchesLocalTime(date) || date.getTime() <= Date.now()) return;

  const nextDay = new Date(date.getTime() + 24 * 60 * 60 * 1000);
  const offsetChange = nextDay.getTimezoneOffset() - date.getTimezoneOffset();
  if (
    offsetChange > 0 &&
    matchesLocalTime(new Date(date.getTime() + offsetChange * 60 * 1000))
  )
    return;
  return date.toISOString();
}

export function ServiceAccountCredentials({
  account,
  queryKey,
  formatError,
}: {
  account: ServiceAccount;
  queryKey: readonly string[];
  formatError: ErrorFormatter;
}) {
  const client = useQueryClient();
  const credentials = useQuery({
    queryKey,
    queryFn: () => listServiceAccountCredentials(account.id),
  });
  const [now, setNow] = useState(() => Date.now());
  useLayoutEffect(() => {
    const nextExpiration = Math.min(
      ...(credentials.data ?? [])
        .filter((credential) => !credential.revoked_at)
        .map((credential) => Date.parse(credential.expires_at))
        .filter(
          (expiration) => Number.isFinite(expiration) && expiration > now,
        ),
    );
    if (!Number.isFinite(nextExpiration)) return;
    const timer = window.setTimeout(
      () => setNow(Date.now()),
      Math.min(Math.max(nextExpiration - Date.now(), 0), 2_147_483_647),
    );
    return () => window.clearTimeout(timer);
  }, [credentials.data, now]);
  const refresh = () => client.invalidateQueries({ queryKey });
  const revoke = useMutation({
    mutationFn: (credentialID: string) =>
      revokeServiceAccountCredential(account.id, credentialID),
    onSuccess: refresh,
  });

  return (
    <section className="settings-panel">
      <h3>Credentials</h3>
      <p className="subtle-text">
        Credential usability depends on instance activation, account status,
        scopes, and project viewer grants.
      </p>
      {credentials.isPending && <p role="status">Loading credentials...</p>}
      {credentials.isError && (
        <p role="alert" className="error-text">
          {formatError(credentials.error, "Failed to load credentials.")}
        </p>
      )}
      {revoke.isError && (
        <p role="alert" className="error-text">
          {formatError(revoke.error, "Failed to revoke credential.")}
        </p>
      )}
      {credentials.data?.length === 0 && (
        <p className="subtle-text">No credentials yet.</p>
      )}
      {Boolean(credentials.data?.length) && (
        <div className="users-table-scroll">
          <table className="table" aria-label="Service account credentials">
            <thead>
              <tr>
                <th>Name</th>
                <th>Status</th>
                <th>Scopes</th>
                <th>Created</th>
                <th>Expires</th>
                <th>Last used</th>
                <th>Revoked</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {credentials.data?.map((credential) => (
                <tr key={credential.id}>
                  <td>
                    {credential.name}
                    <br />
                    <code>{credential.display_prefix}</code>
                  </td>
                  <td>{credentialStatus(credential)}</td>
                  <td>{credential.scopes.join(", ")}</td>
                  <td>{formatTime(credential.created_at)}</td>
                  <td>{formatTime(credential.expires_at)}</td>
                  <td>
                    {credential.last_used_at
                      ? formatTime(credential.last_used_at)
                      : "Never"}
                  </td>
                  <td>
                    {credential.revoked_at
                      ? formatTime(credential.revoked_at)
                      : "Not revoked"}
                  </td>
                  <td>
                    {!credential.revoked_at && (
                      <button
                        type="button"
                        className="table-action-button"
                        aria-label={`Revoke ${credential.name}`}
                        disabled={revoke.isPending}
                        onClick={() => {
                          if (
                            window.confirm(
                              `Permanently revoke credential ${credential.name} (${credential.display_prefix})?`,
                            )
                          )
                            revoke.mutate(credential.id);
                        }}
                      >
                        Revoke
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {account.status === "active" ? (
        <CredentialIssuer
          key={account.id}
          accountID={account.id}
          refresh={refresh}
          formatError={formatError}
        />
      ) : (
        <p className="subtle-text">
          Reactivate this account before issuing new credentials.
        </p>
      )}
    </section>
  );
}

function CredentialIssuer({
  accountID,
  refresh,
  formatError,
}: {
  accountID: string;
  refresh: () => Promise<void>;
  formatError: ErrorFormatter;
}) {
  const mounted = useRef(false);
  const inFlight = useRef(false);
  const [pending, setPending] = useState(false);
  const [unavailable, setUnavailable] = useState(false);
  const [error, setError] = useState<string>();
  const [explicit, setExplicit] = useState(false);
  const [reveal, setReveal] = useState<{
    secret: string;
    expiration: string;
  }>();

  useLayoutEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (inFlight.current || unavailable || reveal) return;
    const formElement = event.currentTarget;
    const form = new FormData(formElement);
    const name = String(form.get("name") ?? "").trim();
    const selected = scopes.filter((scope) =>
      form.getAll("scopes").includes(scope),
    );
    if (!name || [...name].length > 120 || name.includes("\0")) {
      setError("Credential name must contain 1 to 120 characters.");
      return;
    }
    if (selected.length === 0) {
      setError("Select at least one credential scope.");
      return;
    }
    const expiration = explicit
      ? toExplicitExpiration(String(form.get("expires_at")))
      : undefined;
    if (explicit && !expiration) {
      setError(
        "Choose a valid, unambiguous local date and time in the future.",
      );
      return;
    }

    inFlight.current = true;
    setPending(true);
    setError(undefined);
    try {
      const issued = await issueServiceAccountCredential(accountID, {
        name,
        scopes: selected,
        ...(expiration ? { expires_at: expiration } : {}),
      });
      void refresh();
      if (mounted.current) {
        setReveal({
          secret: issued.secret,
          expiration: issued.credential.expires_at,
        });
      }
    } catch (failure) {
      if (
        failure instanceof APIError &&
        failure.status === 409 &&
        failure.code === "conflict" &&
        failure.message === disabledIssuanceMessage
      ) {
        if (mounted.current) setUnavailable(true);
      } else if (
        failure instanceof APIError &&
        [400, 401, 403, 404, 409].includes(failure.status)
      ) {
        if (mounted.current)
          setError(formatError(failure, "Failed to issue credential."));
      } else {
        void refresh();
        if (mounted.current) setError(uncertainIssuanceMessage);
      }
    } finally {
      inFlight.current = false;
      if (mounted.current) setPending(false);
    }
  }

  return (
    <>
      <h4>Issue credential</h4>
      <p className="subtle-text">
        To rotate, issue a replacement, update and verify the consumer, then
        revoke the previous credential.
      </p>
      {unavailable ? (
        <>
          <p role="alert" className="error-text">
            Machine credential issuance is disabled by instance configuration.
          </p>
          <button type="button" onClick={() => setUnavailable(false)}>
            Retry issuance
          </button>
        </>
      ) : reveal ? (
        <CredentialReveal
          {...reveal}
          onDone={() => {
            setReveal(undefined);
            setExplicit(false);
          }}
        />
      ) : (
        <form
          className="job-form"
          onSubmit={(event) => void submit(event)}
          noValidate
        >
          <fieldset className="job-form-fieldset" disabled={pending}>
            <label htmlFor="service-account-credential-name">
              Credential name
            </label>
            <input id="service-account-credential-name" name="name" required />
          </fieldset>
          <fieldset className="job-form-fieldset" disabled={pending}>
            <legend>Scopes</legend>
            <div className="api-token-scope-list">
              {scopes.map((scope) => (
                <label key={scope} className="api-token-scope-option">
                  <input type="checkbox" name="scopes" value={scope} /> {scope}
                </label>
              ))}
            </div>
          </fieldset>
          <fieldset className="job-form-fieldset" disabled={pending}>
            <label htmlFor="service-account-expiration-mode">Expiration</label>
            <select
              id="service-account-expiration-mode"
              value={explicit ? "explicit" : "default"}
              onChange={(event) =>
                setExplicit(event.target.value === "explicit")
              }
            >
              <option value="default">Use server default</option>
              <option value="explicit">Choose expiration</option>
            </select>
            {explicit && (
              <>
                <label htmlFor="service-account-expiration">
                  Expiration (local time)
                </label>
                <input
                  id="service-account-expiration"
                  name="expires_at"
                  type="datetime-local"
                  required
                />
              </>
            )}
          </fieldset>
          {error && (
            <p role="alert" className="error-text">
              {error}
            </p>
          )}
          <button type="submit" disabled={pending}>
            {pending ? "Issuing..." : "Issue credential"}
          </button>
        </form>
      )}
    </>
  );
}

function CredentialReveal({
  secret,
  expiration,
  onDone,
}: {
  secret: string;
  expiration: string;
  onDone: () => void;
}) {
  const [copyStatus, setCopyStatus] = useState<"copied" | "failed">();
  const input = useRef<HTMLTextAreaElement>(null);

  async function copy() {
    try {
      await navigator.clipboard.writeText(secret);
      setCopyStatus("copied");
    } catch {
      setCopyStatus("failed");
      input.current?.focus();
      input.current?.select();
    }
  }

  return (
    <div
      className="api-token-created-panel"
      role="region"
      aria-label="New credential secret"
    >
      <h4>Copy your new credential now</h4>
      <p>
        This secret cannot be recovered after you dismiss this panel or navigate
        away.
      </p>
      <p>Expires {formatTime(expiration)}.</p>
      <textarea
        ref={input}
        readOnly
        spellCheck={false}
        value={secret}
        aria-label="New credential secret"
        rows={3}
        className="api-token-created-secret"
      />
      <div className="api-token-created-actions">
        <button
          type="button"
          className="table-action-button"
          onClick={() => void copy()}
        >
          Copy credential
        </button>
        <button type="button" className="table-action-button" onClick={onDone}>
          Done
        </button>
      </div>
      {copyStatus === "copied" && <p role="status">Credential copied.</p>}
      {copyStatus === "failed" && (
        <p role="alert" className="error-text">
          Unable to copy. Select and copy the secret manually.
        </p>
      )}
    </div>
  );
}

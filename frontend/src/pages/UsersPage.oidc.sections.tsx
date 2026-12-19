import { useState, type FormEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  APIError,
  listOIDCRegistrations,
  readOIDCApproval,
  writeOIDCApproval,
  type ApprovalMethod,
  type OIDCApproval,
} from "../api";
import { captureAuthCacheSession } from "../auth-context";
import type { User } from "../types/identity";
import { maxGitHubUserID, validGitHubUserID } from "../utils/externalIdentity";

const methods = {
  exact_subject: "Exact issuer and subject",
  verified_email: "Verified email",
} as const;

function authorizationError(error: unknown) {
  return (
    error instanceof APIError && (error.status === 401 || error.status === 403)
  );
}

export function UserOIDCApproval({
  user,
  administratorID,
  recovery = false,
  onClose,
}: {
  user: User;
  administratorID?: string;
  recovery?: boolean;
  onClose: () => void;
}) {
  const client = useQueryClient();
  const approvalKey = ["oidc-approval", administratorID, user.id];
  const registrationsKey = ["oidc-registrations", administratorID];
  const approval = useQuery({
    queryKey: approvalKey,
    queryFn: ({ signal }) => readOIDCApproval(user.id, signal),
    retry: false,
    gcTime: 0,
  });
  const registrations = useQuery({
    queryKey: registrationsKey,
    queryFn: ({ signal }) => listOIDCRegistrations(signal),
    retry: false,
    gcTime: 0,
  });
  const [registrationID, setRegistrationID] = useState("");
  const [selectedMethod, setSelectedMethod] =
    useState<ApprovalMethod>("exact_subject");
  const [issuerOverride, setIssuerOverride] = useState<string>();
  const [subject, setSubject] = useState("");
  const [verified, setVerified] = useState(false);
  const [confirmRevoke, setConfirmRevoke] = useState(false);
  const mutation = useMutation({
    mutationFn: (next: OIDCApproval | null) => writeOIDCApproval(user.id, next),
    onMutate: () => captureAuthCacheSession(client),
    onSuccess: async (_result, _next, sessionIsCurrent) => {
      if (!sessionIsCurrent?.()) return;
      setConfirmRevoke(false);
      setIssuerOverride(undefined);
      setSubject("");
      setVerified(false);
      await client.invalidateQueries({ queryKey: approvalKey });
    },
    onError: async (error, _next, sessionIsCurrent) => {
      if (!sessionIsCurrent?.()) return;
      if (
        error instanceof APIError &&
        (error.status === 400 || error.status === 409)
      ) {
        await Promise.all([
          client.invalidateQueries({ queryKey: approvalKey }),
          client.invalidateQueries({ queryKey: registrationsKey }),
        ]);
      }
    },
    gcTime: 0,
  });
  const accessDenied = [
    approval.error,
    registrations.error,
    mutation.error,
  ].some(authorizationError);
  const pending = approval.data;
  const available = registrations.isSuccess ? registrations.data : [];
  const registration = available.find(({ id }) => id === registrationID);
  const isGitHub = registration?.kind === "github";
  const pendingGitHub = available.some(
    ({ id, kind }) => id === pending?.registration_id && kind === "github",
  );
  const canRevoke =
    !recovery ||
    (pending?.method === "exact_subject" &&
      available.some(
        ({ id, tenant, issuer: pinnedIssuer, approval_methods: supported }) =>
          id === pending.registration_id &&
          tenant === pending.tenant &&
          supported.includes("exact_subject") &&
          (pinnedIssuer === pending.issuer ||
            (pinnedIssuer === "https://accounts.google.com" &&
              pending.issuer === "accounts.google.com")),
      ));
  const enabledMethods = (Object.keys(methods) as ApprovalMethod[]).filter(
    (method) =>
      ((!isGitHub && !recovery) || method === "exact_subject") &&
      registration?.approval_methods.includes(method),
  );
  const method = enabledMethods.includes(selectedMethod)
    ? selectedMethod
    : enabledMethods[0];
  const exactSubjectRequired = method === "exact_subject";
  const issuer =
    (isGitHub || recovery
      ? registration?.issuer
      : (issuerOverride ?? registration?.issuer)) ?? "";
  const invalidGitHubID = isGitHub && !validGitHubUserID(subject);
  const showGitHubIDError = subject !== "" && invalidGitHubID;
  const incomplete =
    !registration ||
    !method ||
    (exactSubjectRequired &&
      (!issuer.trim() || !subject.trim() || invalidGitHubID || !verified));

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (
      incomplete ||
      !approval.isSuccess ||
      pending !== null ||
      user.status !== "active" ||
      mutation.isPending
    )
      return;
    const scope = {
      registration_id: registration.id,
      tenant: registration.tenant,
    };
    mutation.mutate(
      method === "exact_subject"
        ? { ...scope, method, issuer, subject }
        : { ...scope, method },
    );
  }

  return (
    <section className="settings-panel" aria-labelledby="oidc-approval-heading">
      <div className="page-header-row">
        <h3 id="oidc-approval-heading">Sign-in approval for {user.email}</h3>
        <button type="button" onClick={onClose}>
          Close approval
        </button>
      </div>
      {accessDenied ? (
        <p role="alert">
          {recovery
            ? "An active recovery administrator session is required."
            : "An active native administrator session is required."}
        </p>
      ) : (
        <>
          <p>
            Approval authorizes initial identity binding to this user only. It
            does not provision users or link accounts automatically. Revoking
            approval does not remove an established binding.
          </p>
          {(approval.isPending || registrations.isPending) && (
            <p>Loading sign-in approval information…</p>
          )}
          {approval.isError && (
            <p role="alert">
              Could not inspect the current approval.{" "}
              <button type="button" onClick={() => void approval.refetch()}>
                Retry approval
              </button>
            </p>
          )}
          {registrations.isError && (
            <p role="alert">
              Could not load available sign-in registrations.{" "}
              <button
                type="button"
                onClick={() => void registrations.refetch()}
              >
                Retry registrations
              </button>
            </p>
          )}
          {mutation.error && (
            <p role="alert">
              {mutation.error instanceof APIError &&
              mutation.error.code &&
              mutation.error.status < 500
                ? mutation.error.message
                : "Could not update the sign-in approval. Try again."}
            </p>
          )}
          {approval.isSuccess && pending && (
            <>
              <h4>Awaiting first binding</h4>
              <dl>
                <dt>Registration</dt>
                <dd>{pending.registration_id}</dd>
                <dt>Onboarding scope</dt>
                <dd>{pending.tenant || "Default"}</dd>
                <dt>Approval method</dt>
                <dd>{methods[pending.method]}</dd>
                {pending.method === "exact_subject" && (
                  <>
                    <dt>Approved issuer</dt>
                    <dd>{pending.issuer}</dd>
                    <dt>
                      {pendingGitHub ? "GitHub user ID" : "Approved subject"}
                    </dt>
                    <dd>{pending.subject}</dd>
                  </>
                )}
              </dl>
              {registrations.isSuccess &&
                !available.some(
                  ({ id, tenant, approval_methods: supported }) =>
                    id === pending.registration_id &&
                    tenant === pending.tenant &&
                    supported.includes(pending.method),
                ) && (
                  <p>
                    This approval’s registration, scope, or method is no longer
                    available.
                  </p>
                )}
              {!canRevoke ? (
                <p>
                  This approval cannot be revoked from a local recovery session.
                </p>
              ) : confirmRevoke ? (
                <div className="table-actions">
                  <button
                    type="button"
                    className="destructive-action"
                    disabled={mutation.isPending}
                    onClick={() => mutation.mutate(null)}
                  >
                    Confirm revoke
                  </button>
                  <button
                    type="button"
                    disabled={mutation.isPending}
                    onClick={() => setConfirmRevoke(false)}
                  >
                    Cancel revoke
                  </button>
                </div>
              ) : (
                <button type="button" onClick={() => setConfirmRevoke(true)}>
                  Revoke approval
                </button>
              )}
              <p>
                To replace this approval, revoke it first, then create a new
                one.
              </p>
            </>
          )}
          {approval.isSuccess && pending === null && (
            <>
              <h4>No pending approval</h4>
              <p>
                This does not indicate whether the user already has an
                established binding.
              </p>
              {user.status !== "active" ? (
                <p>Only active users can receive an approval.</p>
              ) : (
                registrations.isSuccess &&
                (available.length === 0 ? (
                  <p>No sign-in registrations are available for onboarding.</p>
                ) : (
                  <form className="job-form" onSubmit={submit}>
                    <fieldset disabled={mutation.isPending}>
                      <legend>Create first-binding approval</legend>
                      <label htmlFor="oidc-registration">
                        Registration and onboarding scope
                      </label>
                      <select
                        id="oidc-registration"
                        value={registrationID}
                        onChange={(event) => {
                          setRegistrationID(event.target.value);
                          setSelectedMethod("exact_subject");
                          setIssuerOverride(undefined);
                          setSubject("");
                          setVerified(false);
                        }}
                      >
                        <option value="">Select a registration</option>
                        {available.map(({ id, label, tenant }) => (
                          <option key={id} value={id}>
                            {label} ({id}) · {tenant || "Default scope"}
                          </option>
                        ))}
                      </select>
                      {registration &&
                        (method ? (
                          <>
                            {isGitHub || recovery ? (
                              <p>Approval method: Exact subject</p>
                            ) : (
                              <>
                                <label htmlFor="oidc-approval-method">
                                  Approval method
                                </label>
                                <select
                                  id="oidc-approval-method"
                                  value={method}
                                  onChange={(event) =>
                                    setSelectedMethod(
                                      event.target.value as ApprovalMethod,
                                    )
                                  }
                                >
                                  {enabledMethods.map((value) => (
                                    <option key={value} value={value}>
                                      {methods[value]}
                                    </option>
                                  ))}
                                </select>
                              </>
                            )}
                            {exactSubjectRequired ? (
                              <>
                                {!isGitHub && (
                                  <>
                                    <label htmlFor="oidc-issuer">
                                      Exact issuer
                                    </label>
                                    <input
                                      id="oidc-issuer"
                                      required
                                      value={issuer}
                                      readOnly={recovery}
                                      onChange={(event) => {
                                        setIssuerOverride(event.target.value);
                                        setVerified(false);
                                      }}
                                    />
                                  </>
                                )}
                                <label htmlFor="oidc-subject">
                                  {isGitHub
                                    ? "GitHub user ID"
                                    : "Exact subject"}
                                </label>
                                {isGitHub && (
                                  <p id="github-user-id-help">
                                    Enter the immutable numeric GitHub account
                                    ID, not the username. Read the{" "}
                                    <code>id</code> from{" "}
                                    <code>api.github.com/users/USERNAME</code>,
                                    then confirm it independently with the
                                    intended contributor.
                                  </p>
                                )}
                                <input
                                  id="oidc-subject"
                                  required
                                  inputMode={isGitHub ? "numeric" : undefined}
                                  aria-describedby={
                                    showGitHubIDError
                                      ? "github-user-id-help github-user-id-error"
                                      : isGitHub
                                        ? "github-user-id-help"
                                        : undefined
                                  }
                                  aria-invalid={showGitHubIDError || undefined}
                                  value={subject}
                                  onChange={(event) => {
                                    setSubject(event.target.value);
                                    setVerified(false);
                                  }}
                                />
                                {showGitHubIDError && (
                                  <p id="github-user-id-error">
                                    Use digits without leading zeros, from 1 to{" "}
                                    {maxGitHubUserID}.
                                  </p>
                                )}
                                <label>
                                  <input
                                    type="checkbox"
                                    checked={verified}
                                    onChange={(event) =>
                                      setVerified(event.target.checked)
                                    }
                                  />{" "}
                                  {isGitHub
                                    ? "I independently verified this GitHub user ID with the intended contributor."
                                    : "I independently verified the issuer and exact subject for this user."}
                                </label>
                              </>
                            ) : (
                              <p>
                                Sign-in must verify the email on this user
                                record: {user.email}.
                              </p>
                            )}
                          </>
                        ) : (
                          <p>
                            No supported approval method is available for this
                            registration.
                          </p>
                        ))}
                      <div className="job-form-actions">
                        <button type="submit" disabled={incomplete}>
                          Create approval
                        </button>
                      </div>
                    </fieldset>
                  </form>
                ))
              )}
            </>
          )}
        </>
      )}
    </section>
  );
}

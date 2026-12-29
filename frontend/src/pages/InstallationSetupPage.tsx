import { useEffect, useEffectEvent, useRef, useState } from "react";
import * as setup from "../api";
import type {
  InstallationStatus,
  SetupProfile,
  SetupProgress,
} from "../types/installationSetup";
import { SettingsFields } from "../components/AuthProviderFields";
import { readSettings } from "../components/AuthProviderFields.helpers";
import { SetupCopy, SetupLayout } from "./InstallationSetupPage.sections";

const hasProof = (progress: SetupProgress, now: number) =>
  Date.parse(progress.proof_expires_at ?? "") > now;
type SetupProof = Pick<SetupProgress, "revision" | "proof_expires_at">;
const sameProof = (progress: SetupProof, previous?: SetupProof) =>
  previous?.revision === progress.revision &&
  previous.proof_expires_at === progress.proof_expires_at;
const statusCode = (error: unknown) =>
  error instanceof setup.APIError ? error.status : undefined;

export default function InstallationSetupPage({
  initialStatus,
}: {
  initialStatus: Exclude<InstallationStatus, "ready">;
}) {
  const [activation, setActivation] = useState<
    "checking" | "starting" | "ready"
  >(initialStatus === "starting" ? "starting" : "checking");
  const [checkingCompletion, setCheckingCompletion] = useState(
    initialStatus === "starting",
  );
  const [progress, setProgress] = useState<SetupProgress | null>();
  const [expires, setExpires] = useState("");
  const [message, setMessage] = useState("");
  const [busy, setBusy] = useState(false);
  const operation = useRef(false);
  const completionAcknowledged = useRef(initialStatus === "starting");
  const [retryUntil, setRetryUntil] = useState(0);
  const [review, setReview] = useState(false);
  const [editing, setEditing] = useState(false);
  const [rejectedProof, setRejectedProof] = useState<SetupProof>();
  const [profile, setProfile] = useState<SetupProfile>({ email: "" });
  const [authorizationURL, setAuthorizationURL] = useState("");
  const [clock, setClock] = useState(() => Date.now());

  function expire() {
    setProgress(null);
    setExpires("");
    setReview(false);
    setEditing(false);
    setRejectedProof(undefined);
    setAuthorizationURL("");
    setProfile({ email: "" });
  }

  async function restore(signal?: AbortSignal) {
    try {
      const session = await setup.getSetupSession(signal);
      const saved = await setup.getSetupProgress(signal);
      if (signal?.aborted) return;
      if (
        progress &&
        (saved.revision !== progress.revision ||
          saved.proof_expires_at !== progress.proof_expires_at)
      ) {
        setReview(false);
        setEditing(false);
        setAuthorizationURL("");
      }
      setExpires(session.expires_at);
      setProgress(saved);
      setClock(Date.now());
      return saved;
    } catch (error) {
      if (signal?.aborted) return;
      if (statusCode(error) !== 401) throw error;
      expire();
    }
  }

  function restoreError(error: unknown) {
    setMessage(
      statusCode(error) === 403
        ? "Open setup at the canonical HTTPS address configured for this installation."
        : "Could not load saved setup progress. Try again.",
    );
  }

  const initialize = useEffectEvent((signal: AbortSignal) => {
    void restore(signal).catch(restoreError);
  });

  useEffect(() => {
    if (initialStatus !== "setup_required") return;
    const controller = new AbortController();
    const timer = window.setTimeout(() => initialize(controller.signal), 0);
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [initialStatus]);

  async function run(action: () => Promise<unknown>, failure: string) {
    if (operation.current) return;
    operation.current = true;
    setBusy(true);
    setMessage("");
    try {
      await action();
    } catch (error) {
      switch (statusCode(error)) {
        case 401:
          if (progress) expire();
          setMessage(
            progress
              ? "Your setup session expired or was replaced. Enter a new code to resume saved configuration."
              : "That setup code is invalid, expired, or already used. Request a new code and try again.",
          );
          break;
        case 403:
          restoreError(error);
          break;
        case 409:
          setReview(false);
          setEditing(false);
          setAuthorizationURL("");
          try {
            await restore();
            setMessage(
              "Setup prerequisites changed. Review the latest saved progress before trying again.",
            );
          } catch (refreshError) {
            restoreError(refreshError);
          }
          break;
        case 429:
          setRetryUntil(
            Date.now() +
              (error instanceof setup.SetupCodeError ? error.retryAfter : 10) *
                1000,
          );
          setMessage("Too many attempts. Wait briefly before trying again.");
          break;
        default:
          setMessage(failure);
      }
    } finally {
      operation.current = false;
      setBusy(false);
    }
  }

  const refreshOnFocus = useEffectEvent(() => {
    if (!progress || checkingCompletion || editing) return;
    void run(restore, "Could not check provider verification. Try again.");
  });

  const expireSession = useEffectEvent(() => {
    if (checkingCompletion) return;
    expire();
    setMessage(
      "Your setup session expired. Enter a new code to resume saved configuration.",
    );
  });

  useEffect(() => {
    if (!expires) return;
    const timer = window.setTimeout(
      () => expireSession(),
      Math.max(0, Date.parse(expires) - Date.now()),
    );
    return () => window.clearTimeout(timer);
  }, [expires]);

  useEffect(() => {
    const deadline = Math.min(
      retryUntil || Infinity,
      ...[Date.parse(progress?.proof_expires_at ?? "")].filter(
        (value) => value > Date.now(),
      ),
    );
    if (!Number.isFinite(deadline)) return;
    const timer = window.setTimeout(
      () => {
        setClock(Date.now());
        if (retryUntil && retryUntil <= Date.now()) setRetryUntil(0);
      },
      Math.min(2147483647, Math.max(0, deadline - Date.now())),
    );
    return () => window.clearTimeout(timer);
  }, [progress?.proof_expires_at, retryUntil]);

  const recoverIncomplete = useEffectEvent(async () => {
    await restore();
    setReview(false);
    setMessage(
      "Completion was not confirmed. Review the current prerequisites before submitting again.",
    );
    setCheckingCompletion(false);
  });

  useEffect(() => {
    if (checkingCompletion) return;
    const controller = new AbortController();
    let pending = false;
    let observedCompletion = false;
    async function observe() {
      if (document.visibilityState === "hidden" || pending || operation.current)
        return;
      pending = true;
      try {
        const status = await setup.getInstallationStatus(controller.signal);
        if (
          controller.signal.aborted ||
          operation.current ||
          (status !== "starting" && status !== "ready")
        )
          return;
        observedCompletion = true;
        completionAcknowledged.current = true;
        setActivation(status);
        setMessage("");
        setCheckingCompletion(true);
      } catch {
        return;
      } finally {
        pending = false;
      }
    }
    async function handleFocus() {
      await observe();
      if (!controller.signal.aborted && !observedCompletion) refreshOnFocus();
    }
    const timer = window.setInterval(() => void observe(), 5000);
    window.addEventListener("focus", handleFocus);
    document.addEventListener("visibilitychange", observe);
    return () => {
      controller.abort();
      window.clearInterval(timer);
      window.removeEventListener("focus", handleFocus);
      document.removeEventListener("visibilitychange", observe);
    };
  }, [checkingCompletion]);

  const activationReady = activation === "ready";
  useEffect(() => {
    if (checkingCompletion && activationReady) window.location.replace("/");
  }, [activationReady, checkingCompletion]);
  useEffect(() => {
    if (!checkingCompletion || activationReady) return;
    const controller = new AbortController();
    let timer: number;
    async function probe() {
      try {
        const status = await setup.getInstallationStatus(controller.signal);
        if (controller.signal.aborted) return;
        if (status === "setup_required") {
          if (!completionAcknowledged.current) {
            await recoverIncomplete();
            return;
          }
        } else {
          completionAcknowledged.current = true;
          setActivation(status);
          setMessage("");
          if (status === "ready") return;
        }
      } catch {
        if (controller.signal.aborted) return;
        setMessage(
          "The server is temporarily unreachable. Checking again automatically.",
        );
      }
      timer = window.setTimeout(probe, 1500);
    }
    void probe();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [activationReady, checkingCompletion]);

  const notice = message && (
    <p className="installation-notice" role="alert">
      {message}
    </p>
  );

  if (checkingCompletion) {
    return (
      <SetupLayout
        title={
          activation === "ready" ? "Coyote CI is ready" : "Activating Coyote CI"
        }
        description={
          activation === "ready"
            ? "Installation is complete. Sign in with the provider and account you verified."
            : activation === "starting"
              ? "Configuration is saved. The application is starting."
              : "Checking whether the server saved your installation."
        }
      >
        {notice}
        {activation === "ready" ? (
          <a className="installation-primary" href="/">
            Continue to sign in
          </a>
        ) : (
          <p className="installation-activation-status" role="status">
            <span className="installation-spinner" aria-hidden="true" />
            Waiting for the application to become ready...
          </p>
        )}
      </SetupLayout>
    );
  }

  if (progress === undefined) {
    return (
      <SetupLayout
        title="Checking setup session"
        description="Looking for saved installation progress."
      >
        {notice}
        {message ? (
          <button
            type="button"
            disabled={busy}
            onClick={() =>
              void run(
                restore,
                "Could not load saved setup progress. Try again.",
              )
            }
          >
            Try again
          </button>
        ) : (
          <p role="status">Loading...</p>
        )}
      </SetupLayout>
    );
  }

  if (!progress) {
    return (
      <SetupLayout
        step={0}
        title="Set up Coyote CI"
        description="Redeem a one-time setup code to begin or resume this installation."
      >
        {notice}
        <form
          className="installation-form"
          onSubmit={(event) => {
            event.preventDefault();
            const form = event.currentTarget;
            const code = String(new FormData(form).get("code") ?? "").trim();
            form.reset();
            void run(async () => {
              await setup.redeemSetupCode(code);
              await restore();
            }, "Could not confirm redemption. Check the setup session before requesting another code.");
          }}
        >
          <label>
            Setup code
            <input name="code" type="password" required autoComplete="off" />
          </label>
          <div className="installation-actions">
            <button type="submit" disabled={busy || retryUntil !== 0}>
              {busy ? "Checking..." : "Redeem code"}
            </button>
            <button
              type="button"
              disabled={busy}
              onClick={() =>
                void run(
                  restore,
                  "Could not check the setup session. Try again.",
                )
              }
            >
              Check session
            </button>
          </div>
        </form>
        <details className="installation-help" open>
          <summary>Where do I get a setup code?</summary>
          <p>
            After commissioning and arming, run this in the server container or
            with the matched server image in a private terminal. Replace{" "}
            <code>N</code> with the configured installation epoch.
          </p>
          <SetupCopy
            label="Setup command"
            value="server installation issue-setup-code --epoch N"
          />
          <p>
            Use the printed code within 30 minutes. To revoke a lost code or an
            active session, add <code>--replace</code>. Never share the code in
            logs or chat.
          </p>
        </details>
      </SetupLayout>
    );
  }

  if (!progress.storage_validated) {
    return (
      <SetupLayout
        step={1}
        title="Validate deployment storage"
        description="Check artifact storage and, when enabled, storage for workspace revisions and brokered cache."
      >
        {notice}
        <button
          type="button"
          className="installation-primary"
          disabled={busy}
          onClick={() =>
            void run(async () => {
              await setup.validateSetupStorage();
              await restore();
            }, "Storage could not be validated. Check server logs and verify the configured storage settings, permissions, and connectivity, then try again.")
          }
        >
          {busy ? "Validating storage..." : "Validate storage"}
        </button>
      </SetupLayout>
    );
  }

  const proofRejected = sameProof(progress, rejectedProof);
  const proofCurrent = hasProof(progress, clock);

  if (!progress.provider || !proofCurrent || proofRejected || editing) {
    return (
      <SetupLayout
        step={2}
        title="Connect an identity provider"
        description="Configure the provider and verify the external account that will become the first administrator."
      >
        {notice}
        {!progress.provider || editing ? (
          <form
            className="installation-form"
            onSubmit={(event) => {
              event.preventDefault();
              const form = new FormData(event.currentTarget);
              const input = event.currentTarget.elements.namedItem("0-secret");
              if (input instanceof HTMLInputElement) input.value = "";
              void run(async () => {
                let provider;
                try {
                  provider = readSettings(form, 0);
                } catch (error) {
                  setMessage(
                    error instanceof Error
                      ? error.message
                      : "Check your provider settings.",
                  );
                  return;
                }
                const credential = String(form.get("0-secret") ?? "");
                form.delete("0-secret");
                if (
                  !credential.trim() ||
                  new TextEncoder().encode(credential).length > 4096
                ) {
                  setMessage(
                    "Enter a client secret no longer than 4096 bytes.",
                  );
                  return;
                }
                await setup.saveSetupProvider(
                  progress.revision,
                  provider,
                  credential,
                );
                setAuthorizationURL("");
                setEditing(false);
                setReview(false);
                await restore();
              }, "Could not save the provider. Check the registration and re-enter the client secret to retry.");
            }}
          >
            <SettingsFields
              index={0}
              renderCallback={(callback) => (
                <SetupCopy label="Callback URL" value={callback} />
              )}
              existing={progress.provider}
              callbackOrigin={window.location.origin}
              setup
            />
            <div className="installation-actions">
              <button type="submit" disabled={busy}>
                Save provider
              </button>
              {editing && (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => setEditing(false)}
                >
                  Cancel edit
                </button>
              )}
            </div>
          </form>
        ) : (
          <>
            <p>
              <strong>{progress.provider.label}</strong> is saved.{" "}
              {proofRejected && proofCurrent
                ? "Verify the saved provider again before completing setup."
                : progress.proof_expires_at
                  ? "Verification expired. Verify again to continue."
                  : "Verify the administrator account to continue."}
            </p>
            <p>
              Register this exact redirect URI in the provider's OAuth client
              settings:
            </p>
            <p>
              <SetupCopy
                label="Callback URL"
                value={`${window.location.origin}/auth/callback/${progress.provider.id}`}
              />
            </p>
            <div className="installation-actions">
              <button
                type="button"
                disabled={busy}
                onClick={() =>
                  void run(async () => {
                    setAuthorizationURL("");
                    const result = await setup.authorizeSetupProvider(
                      progress.revision,
                    );
                    const url = new URL(result.authorization_url);
                    if (url.protocol !== "https:")
                      throw new Error("Invalid provider authorization URL");
                    setAuthorizationURL(url.href);
                  }, "Could not start verification. Check the provider configuration and try again.")
                }
              >
                {authorizationURL
                  ? "Start a new attempt"
                  : "Start verification"}
              </button>
              <button
                type="button"
                disabled={busy}
                onClick={() => setEditing(true)}
              >
                Edit provider
              </button>
            </div>
            {authorizationURL && (
              <div className="installation-verification">
                <a
                  className="installation-primary"
                  href={authorizationURL}
                  target="_blank"
                  rel="noreferrer"
                >
                  Open provider in a new tab
                </a>
                <p>
                  Sign in as the intended administrator. Close the verification
                  tab and return here when done, or close it to cancel.
                </p>
                <div className="installation-actions">
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() =>
                      void run(async () => {
                        const saved = await restore();
                        if (
                          saved &&
                          (!hasProof(saved, Date.now()) ||
                            sameProof(saved, rejectedProof))
                        )
                          setMessage(
                            "If verification did not finish, reopen the provider or start a new attempt.",
                          );
                      }, "Could not check verification. Try again.")
                    }
                  >
                    Check verification
                  </button>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => setAuthorizationURL("")}
                  >
                    Dismiss attempt
                  </button>
                </div>
              </div>
            )}
          </>
        )}
      </SetupLayout>
    );
  }

  if (!review) {
    return (
      <SetupLayout
        step={3}
        title="Set the administrator profile"
        description="The verified external account becomes the administrator. The email below is profile metadata, not a verified identity."
      >
        {notice}
        <form
          className="installation-form"
          onSubmit={(event) => {
            event.preventDefault();
            const form = new FormData(event.currentTarget);
            const email = String(form.get("email") ?? "").trim();
            const displayName = String(form.get("name") ?? "").trim();
            if (
              new TextEncoder().encode(email).length > 254 ||
              new TextEncoder().encode(displayName).length > 256
            ) {
              setMessage(
                "Shorten the email or display name before continuing.",
              );
              return;
            }
            setMessage("");
            setProfile({ email, display_name: displayName || undefined });
            setReview(true);
          }}
        >
          <label>
            Email
            <input
              name="email"
              type="email"
              required
              maxLength={254}
              value={profile.email}
              onChange={(event) =>
                setProfile((current) => ({
                  ...current,
                  email: event.target.value,
                }))
              }
            />
          </label>
          <label>
            Display name (optional)
            <input
              name="name"
              maxLength={256}
              defaultValue={profile.display_name}
            />
          </label>
          <p className="subtle-text">
            Your profile is saved only when installation completes.
          </p>
          <div className="installation-actions">
            <button type="submit" disabled={busy}>
              Review installation
            </button>
            <button
              type="button"
              disabled={busy}
              onClick={() => setEditing(true)}
            >
              Edit provider
            </button>
          </div>
        </form>
      </SetupLayout>
    );
  }

  return (
    <SetupLayout
      step={4}
      title="Review installation"
      description="Confirm your configuration before activating the application."
    >
      {notice}
      <dl className="installation-summary">
        <dt>Deployment storage</dt>
        <dd>Validated</dd>
        <dt>Identity provider</dt>
        <dd>
          {progress.provider.label} ({progress.provider.id})
        </dd>
        <dt>Administrator account</dt>
        <dd>External identity verified</dd>
        <dt>Profile email</dt>
        <dd>{profile.email}</dd>
        {profile.display_name && (
          <>
            <dt>Display name</dt>
            <dd>{profile.display_name}</dd>
          </>
        )}
      </dl>
      <div className="installation-actions">
        <button
          type="button"
          disabled={busy}
          onClick={() =>
            void run(async () => {
              try {
                await setup.completeSetup(progress.revision, profile);
                completionAcknowledged.current = true;
                setActivation("starting");
              } catch (error) {
                const status = statusCode(error);
                if (status === 409) {
                  setRejectedProof({
                    revision: progress.revision,
                    proof_expires_at: progress.proof_expires_at,
                  });
                }
                if (status && [400, 403, 409].includes(status)) throw error;
                setActivation("checking");
              }
              setCheckingCompletion(true);
            }, "Could not complete installation. Check your profile and saved configuration.")
          }
        >
          {busy ? "Completing..." : "Complete installation"}
        </button>
        <button type="button" disabled={busy} onClick={() => setReview(false)}>
          Back to profile
        </button>
      </div>
    </SetupLayout>
  );
}

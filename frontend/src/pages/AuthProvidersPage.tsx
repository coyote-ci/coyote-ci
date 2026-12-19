import {
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import {
  CancelledError,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { useLocation, useNavigate } from "react-router-dom";
import {
  APIError,
  authorizeAuthProvider,
  changeAuthProviderCatalog,
  getAuthProviderCatalog,
  getAuthProviderHistory,
  getAuthProviderVerification,
  listUsers,
  stageAuthProviderCandidate,
} from "../api";
import {
  canAdministerLocalRecovery,
  canManageAuthenticationProviders,
  captureAuthCacheSession,
  useAuth,
} from "../auth-context";
import { PageHeader } from "../components/PageHeader";
import type {
  AuthProviderCandidate,
  AuthProviderCommand,
  AuthProviderVerification,
  ManagedAuthProviderCatalog,
} from "../types/authProvider";
import { formatTime } from "../utils/time";
import {
  CandidateForm,
  CatalogSection,
  VerificationSection,
  type ProviderEditor,
} from "./AuthProvidersPage.sections";

const denied =
  "An active native OIDC global administrator session is required.";
const recoveryDenied =
  "An active local recovery administrator session is required.";
const conflict =
  "The catalog or verification changed. Review the reloaded catalog and retry explicitly.";
const returnID =
  /^#verification=([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$/;

function catalogMetadata(
  snapshot: ManagedAuthProviderCatalog | undefined,
  recovery: boolean,
) {
  if (!snapshot || !recovery) return snapshot;
  if (
    !Array.isArray(snapshot.providers) ||
    typeof snapshot.can_write !== "boolean" ||
    (snapshot.revision !== null &&
      (!Number.isSafeInteger(snapshot.revision) || snapshot.revision <= 0))
  )
    return undefined;
  return snapshot;
}

function canWriteCatalog(
  catalog: ManagedAuthProviderCatalog | undefined,
  recovery: boolean,
) {
  return (
    catalog?.can_write === true &&
    (recovery
      ? catalog.mode === "deployment" || catalog.mode === "recovery"
      : catalog.mode === "application")
  );
}

function isDenied(error: unknown) {
  return (
    error instanceof APIError && (error.status === 401 || error.status === 403)
  );
}

function operationError(error: unknown) {
  if (error instanceof APIError) {
    if (error.status === 400)
      return "The server rejected the operation. Check the registration or verification settings and retry.";
    if (error.status === 404)
      return "The provider or verification is no longer available. Stage a new candidate if needed.";
    if (error.code === "auth_provider_read_only")
      return "The server no longer permits this operation. Review the reloaded catalog.";
    if (error.status === 409) return conflict;
    if (error.status === 503)
      return "Authentication configuration is unavailable. Check the reloaded catalog before retrying.";
  }
  return "Could not confirm the operation. Check the reloaded catalog before retrying.";
}

export function AuthProvidersPage() {
  const auth = useAuth();
  const recovery = canAdministerLocalRecovery(auth);
  const identity = canManageAuthenticationProviders(auth)
    ? auth.currentUser?.id
    : undefined;
  const { pathname, search, hash } = useLocation();
  const navigate = useNavigate();
  useEffect(() => {
    if (auth.authStatus !== "loading" && hash.startsWith("#verification=")) {
      void navigate({ pathname, search }, { replace: true });
    }
  }, [auth.authStatus, hash, navigate, pathname, search]);
  if (auth.authStatus === "loading")
    return <p role="status">Loading authorization...</p>;
  return (
    <div className="ci-workspace">
      <PageHeader title="Authentication Providers" />
      {identity ? (
        <ProviderAccess
          key={JSON.stringify([identity, auth.authMethod])}
          identity={identity}
          recovery={recovery}
          callbackID={hash.match(returnID)?.[1]}
        />
      ) : (
        <p role="alert" className="error-text">
          {denied}
        </p>
      )}
    </div>
  );
}

function ProviderAccess({
  identity,
  recovery,
  callbackID,
}: {
  identity: string;
  recovery: boolean;
  callbackID?: string;
}) {
  const [accessError, setAccessError] = useState("");
  return accessError ? (
    <p role="alert" className="error-text">
      {accessError}
    </p>
  ) : (
    <ProviderWorkspace
      identity={identity}
      recovery={recovery}
      callbackID={callbackID}
      onAccessDenied={setAccessError}
    />
  );
}

function ProviderWorkspace({
  identity,
  recovery,
  callbackID,
  onAccessDenied,
}: {
  identity: string;
  recovery: boolean;
  callbackID?: string;
  onAccessDenied: (message: string) => void;
}) {
  const client = useQueryClient();
  const { refreshCurrentUser } = useAuth();
  const [scope] = useState(() =>
    recovery
      ? (["auth-provider-admin", identity, "local_recovery"] as const)
      : (["auth-provider-admin", identity] as const),
  );
  const catalogKey = [...scope, "catalog"] as const;
  const [sessionCurrent] = useState(() => captureAuthCacheSession(client));
  const mounted = useRef(false);
  const blocked = useRef(false);
  const inFlight = useRef(false);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  const [candidate, setCandidate] = useState<AuthProviderVerification>();
  const [resumeID, setResumeID] = useState(callbackID);
  const [observedRevision, setObservedRevision] = useState<number | null>();
  const [draft, setDraft] = useState<{
    editor: ProviderEditor;
    revision: number;
  }>();
  const [orderDraft, setOrderDraft] = useState<{
    ids: string[];
    revision: number;
  }>();
  const [before, setBefore] = useState<number>();

  useLayoutEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      if (sessionCurrent()) client.removeQueries({ queryKey: scope });
    };
  }, [client, scope, sessionCurrent]);

  function isCurrent() {
    return mounted.current && !blocked.current && sessionCurrent();
  }

  function discardCandidate() {
    setCandidate(undefined);
    setResumeID(undefined);
  }

  function blockAccess(failure: unknown) {
    if (!isDenied(failure)) return false;
    blocked.current = true;
    client.removeQueries({ queryKey: scope });
    const wrongOrigin =
      failure instanceof APIError &&
      failure.message === "API 403: same-origin request required";
    onAccessDenied(
      wrongOrigin
        ? "Open Coyote through its configured browser origin and try again."
        : recovery
          ? recoveryDenied
          : denied,
    );
    if (!wrongOrigin) void refreshCurrentUser();
    return true;
  }

  async function read<Result>(
    signal: AbortSignal,
    request: () => Promise<Result>,
  ) {
    try {
      const result = await request();
      if (!isCurrent() || signal.aborted)
        throw new CancelledError({ silent: true });
      return result;
    } catch (failure) {
      if (isCurrent() && !signal.aborted) blockAccess(failure);
      throw failure;
    }
  }

  const catalogQuery = useQuery({
    queryKey: catalogKey,
    queryFn: ({ signal }) => read(signal, () => getAuthProviderCatalog(signal)),
    retry: false,
    gcTime: 0,
  });
  const catalog = catalogMetadata(
    catalogQuery.isSuccess ? catalogQuery.data : undefined,
    recovery,
  );
  const revision = catalog?.revision ?? 0;
  if (catalog && observedRevision !== catalog.revision) {
    setObservedRevision(catalog.revision);
    if (observedRevision !== undefined) {
      if (candidate || resumeID) setError(conflict);
      setCandidate(undefined);
      setResumeID(undefined);
    }
  }
  const canWrite = canWriteCatalog(catalog, recovery);
  const editable =
    !recovery &&
    canWrite &&
    !catalog?.activation_only &&
    catalog?.owner === "application";
  const draftAllowed =
    draft?.editor.kind === "repair_catalog"
      ? recovery && canWrite
      : draft?.editor.kind === "activate_catalog"
        ? canWrite && catalog?.activation_only
        : editable;
  const editor =
    draftAllowed && draft?.revision === revision ? draft.editor : undefined;
  const order =
    editable && orderDraft?.revision === revision ? orderDraft.ids : null;
  const history = useQuery({
    queryKey: [...scope, "history", before],
    queryFn: ({ signal }) =>
      read(signal, () => getAuthProviderHistory(before, signal)),
    enabled: Boolean(catalog),
    retry: false,
    gcTime: 0,
  });
  const externalAdministrators = useQuery({
    queryKey: [...scope, "external-administrators"],
    queryFn: ({ signal }) =>
      read(signal, async () =>
        (await listUsers("active")).filter(
          (user) =>
            user.id !== identity &&
            user.status === "active" &&
            user.global_role === "admin",
        ),
      ),
    enabled: editor?.kind === "repair_catalog",
    retry: false,
    gcTime: 0,
  });

  async function reconcile() {
    setBefore(undefined);
    await client.invalidateQueries({ queryKey: scope });
  }

  async function act(operation: () => Promise<void>) {
    if (
      !isCurrent() ||
      inFlight.current ||
      catalogQuery.isFetching ||
      !canWrite
    )
      return;
    inFlight.current = true;
    setPending(true);
    setError("");
    setNotice("");
    try {
      await operation();
    } catch (failure) {
      if (!isCurrent() || blockAccess(failure)) return;
      setError(operationError(failure));
      if (failure instanceof APIError && failure.status === 404)
        discardCandidate();
      if (
        !(failure instanceof APIError) ||
        failure.status === 409 ||
        failure.status >= 500
      ) {
        discardCandidate();
        setDraft(undefined);
        setOrderDraft(undefined);
        await reconcile();
      }
    } finally {
      inFlight.current = false;
      if (isCurrent()) setPending(false);
    }
  }

  async function refreshVerification(id: string) {
    const result = await getAuthProviderVerification(id);
    if (!isCatalogCurrent()) return;
    if (result.state === "stale" || result.expected_revision !== revision) {
      throw new APIError(409, "", "auth_provider_conflict");
    }
    setCandidate(result);
    return result;
  }

  function isCatalogCurrent(expectedRevision = revision) {
    const latest = client.getQueryState<typeof catalog>(catalogKey);
    const metadata = catalogMetadata(latest?.data, recovery);
    return (
      isCurrent() &&
      latest?.status === "success" &&
      canWriteCatalog(metadata, recovery) &&
      (metadata?.revision ?? 0) === expectedRevision
    );
  }

  const resume = useEffectEvent((id: string) => {
    setResumeID(undefined);
    void act(() => refreshVerification(id).then(() => undefined));
  });
  const ready = canWrite && !catalogQuery.isFetching;
  useEffect(() => {
    if (!ready || !resumeID) return;
    const timer = window.setTimeout(() => resume(resumeID), 0);
    return () => window.clearTimeout(timer);
  }, [ready, resumeID]);

  function edit(value: ProviderEditor) {
    discardCandidate();
    setDraft({ editor: value, revision });
    setError("");
    setNotice("");
  }

  function stage(input: AuthProviderCandidate) {
    const expectedRevision = input.expected_revision;
    void act(() => {
      const request = stageAuthProviderCandidate(input);
      return request.then((result) => {
        if (!isCatalogCurrent(expectedRevision)) return;
        if (
          result.state === "stale" ||
          result.expected_revision !== expectedRevision
        )
          throw new APIError(409, "", "auth_provider_conflict");
        setCandidate(result);
        setDraft(undefined);
      });
    });
    delete input.credentials;
  }

  async function change(command: AuthProviderCommand, success: string) {
    await changeAuthProviderCatalog(command);
    if (!isCurrent()) return;
    discardCandidate();
    setDraft(undefined);
    setOrderDraft(undefined);
    setNotice(success);
    await reconcile();
  }

  function publish() {
    if (
      !candidate ||
      !window.confirm(
        "Publish this candidate as the active authentication provider catalog?",
      )
    )
      return;
    void act(async () => {
      const fresh = await refreshVerification(candidate.id);
      if (
        !fresh?.publication_eligible ||
        fresh.state === "expired" ||
        !isCatalogCurrent()
      )
        return;
      await change(
        {
          kind: "publish_verified",
          expected_revision: candidate.expected_revision,
          verification_id: candidate.id,
        },
        recovery
          ? "Authentication provider catalog published. Ordinary OAuth remains disabled."
          : "Authentication provider catalog published.",
      );
    });
  }

  function authorize(providerID: string) {
    if (!candidate) return;
    void act(async () => {
      const fresh = await refreshVerification(candidate.id);
      if (!fresh || fresh.state === "expired" || !isCatalogCurrent()) return;
      const { authorization_url } = await authorizeAuthProvider(
        candidate.id,
        providerID,
      );
      if (!isCatalogCurrent()) return;
      const destination = new URL(authorization_url);
      if (
        destination.protocol !== "https:" ||
        destination.username ||
        destination.password
      ) {
        setError("The server did not return a valid HTTPS authorization URL.");
        return;
      }
      location.assign(destination.href);
    });
  }

  function move(id: string, index: number) {
    if (!catalog) return;
    const ids = (
      order ?? catalog.providers.map((provider) => provider.id)
    ).filter((value) => value !== id);
    ids.splice(index, 0, id);
    setOrderDraft({ ids, revision });
    discardCandidate();
  }

  function retire(id: string) {
    if (!catalog || catalog.providers.length <= 1) return;
    const newDefault =
      catalog.providers[0].id === id
        ? ` ${catalog.providers[1].label} will become the default.`
        : "";
    if (
      !window.confirm(
        `Retire ${id} from the authentication provider catalog?${newDefault}`,
      )
    )
      return;
    void act(() =>
      change(
        { kind: "retire", provider_id: id, expected_revision: revision },
        "Provider retired.",
      ),
    );
  }

  if (catalogQuery.isPending)
    return <p role="status">Loading authentication provider catalog...</p>;
  if (!catalog)
    return (
      <>
        <p role="alert" className="error-text">
          Authentication provider catalog is unavailable.
        </p>
        <button
          type="button"
          className="table-action-button"
          disabled={catalogQuery.isFetching}
          onClick={() => void catalogQuery.refetch()}
        >
          Retry catalog
        </button>
      </>
    );
  const disabled = pending || catalogQuery.isFetching;
  return (
    <>
      {error && (
        <p role="alert" className="error-text">
          {error}
        </p>
      )}
      {notice && <p role="status">{notice}</p>}
      <CatalogSection
        catalog={catalog}
        repairAvailable={recovery && canWrite}
        editable={editable}
        disabled={disabled || Boolean(editor)}
        order={order}
        onEdit={(existing) =>
          edit({
            kind: catalog.activation_only
              ? "activate_catalog"
              : "upsert_provider",
            existing,
          })
        }
        onMove={move}
        onRetire={retire}
        onOrder={(save) => {
          if (!save) setOrderDraft(undefined);
          else if (order)
            void act(() =>
              change(
                {
                  kind: "reorder",
                  provider_ids: order,
                  expected_revision: revision,
                },
                "Provider order saved.",
              ),
            );
        }}
      />
      {recovery && (
        <section
          className="settings-panel"
          aria-label="Recovery catalog repair"
        >
          <h2>Recovery catalog repair</h2>
          <p>
            Supply replacement credentials for every retained provider. Recovery
            cannot reuse existing credentials.
          </p>
          <p>
            Publication does not enable ordinary OAuth. Returning to application
            mode requires a coordinated operator rollout. The selected external
            administrator completes binding through their first ordinary
            sign-in.
          </p>
          {canWrite && (
            <button
              type="button"
              className="table-action-button"
              disabled={disabled || Boolean(editor)}
              onClick={() => edit({ kind: "repair_catalog" })}
            >
              Repair provider catalog
            </button>
          )}
        </section>
      )}
      {editor && (
        <CandidateForm
          editor={editor}
          catalog={catalog}
          disabled={disabled}
          externalAdministrators={
            editor.kind === "repair_catalog"
              ? externalAdministrators
              : undefined
          }
          onStage={stage}
          onDismiss={() => {
            setDraft(undefined);
            setError("");
          }}
        />
      )}
      {candidate && canWrite && candidate.expected_revision === revision && (
        <VerificationSection
          candidate={candidate}
          recovery={recovery}
          disabled={disabled}
          onAuthorize={authorize}
          onRefresh={() =>
            void act(() =>
              refreshVerification(candidate.id).then(() => undefined),
            )
          }
          onPublish={publish}
          onDismiss={discardCandidate}
        />
      )}
      <section className="settings-panel" aria-label="Configuration history">
        <h2>Configuration history</h2>
        {history.isPending && <p role="status">Loading revision history...</p>}
        {history.isError && (
          <>
            <p role="alert" className="error-text">
              Revision history is unavailable.
            </p>
            <button
              type="button"
              className="table-action-button"
              disabled={history.isFetching || disabled}
              onClick={() => void history.refetch()}
            >
              Retry history
            </button>
          </>
        )}
        {history.isSuccess && (
          <>
            {!history.data.length ? (
              <p>No historical revisions on this page.</p>
            ) : (
              <ul>
                {history.data.map((entry) => (
                  <li key={entry.revision} className="job-form-actions">
                    <span>
                      Revision {entry.revision} · {formatTime(entry.created_at)}{" "}
                      ·{" "}
                      {entry.providers
                        .map((provider) => provider.label)
                        .join(", ")}
                    </span>
                    <button
                      type="button"
                      className="table-action-button"
                      disabled={disabled || Boolean(order) || Boolean(editor)}
                      onClick={() =>
                        edit({ kind: "restore_revision", historical: entry })
                      }
                      hidden={!editable}
                    >
                      Preview restore of revision {entry.revision}
                    </button>
                  </li>
                ))}
              </ul>
            )}
            {history.data.length === 20 && (
              <button
                type="button"
                className="table-action-button"
                disabled={disabled || history.isFetching}
                onClick={() => setBefore(history.data.at(-1)?.revision)}
              >
                Older revisions
              </button>
            )}
          </>
        )}
        {before !== undefined && (
          <button
            type="button"
            className="table-action-button"
            disabled={disabled || history.isFetching}
            onClick={() => setBefore(undefined)}
          >
            Latest history
          </button>
        )}
      </section>
    </>
  );
}

import { useState, type FormEvent } from "react";
import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import {
  APIError,
  createJob,
  discoverProjectSCMRepositories,
  listProjects,
  listProjectSCMConnections,
  listSourceCredentials,
} from "../api";
import { captureAuthCacheSession, useAuth } from "../auth-context";
import {
  ManagedBuildImageFields,
  type ManagedBuildImageValue,
} from "../components/ManagedBuildImageFields";
import type { CreateJobRepositorySource } from "../types/job";
import { ConnectedRepositoryFields } from "./JobCreatePage.sections";

const MIN_PRIORITY = 1;
const MAX_PRIORITY = 10;

type PipelineMode = "inline" | "repo";

const DEFAULT_PIPELINE_YAML = `version: 1
steps:
  - name: test
    run: go test ./...
`;

function isRepositoryAccessDenied(error: unknown) {
  return error instanceof APIError && [401, 403].includes(error.status);
}

function useConnectedRepository(projectID: string, identity: string) {
  const client = useQueryClient();
  const [scope, setScope] = useState(projectID);
  const [chosenConnection, setChosenConnection] = useState("");
  const [draft, setDraft] = useState<{
    connectionID: string;
    repositoryID: string;
    ref: string;
  }>();

  if (scope !== projectID) {
    setScope(projectID);
    setChosenConnection("");
    setDraft(undefined);
  }

  async function readDiscovery<Page>(
    signal: AbortSignal,
    read: () => Promise<Page>,
  ) {
    const isCurrent = captureAuthCacheSession(client);
    const page = await read();
    signal.throwIfAborted();
    if (!isCurrent()) throw new DOMException("Session changed", "AbortError");
    return page;
  }

  const projectKey = ["job-scm-discovery", identity, projectID];
  const connectionsQuery = useInfiniteQuery({
    queryKey: [...projectKey, "connections"],
    queryFn: ({ pageParam, signal }) =>
      readDiscovery(signal, () =>
        listProjectSCMConnections(projectID, pageParam, signal),
      ),
    initialPageParam: 1,
    getNextPageParam: (last) => last.next_page,
    enabled: Boolean(projectID),
    retry: false,
    gcTime: 0,
  });
  const connectionsDenied = isRepositoryAccessDenied(connectionsQuery.error);
  const connections = connectionsDenied
    ? []
    : (connectionsQuery.data?.pages.flatMap((page) => page.items) ?? []);
  const hasChosenConnection = connections.some(
    (connection) => connection.connection_id === chosenConnection,
  );
  const connectionID = hasChosenConnection
    ? chosenConnection
    : !connectionsQuery.hasNextPage && connections.length === 1
      ? connections[0].connection_id
      : "";

  const repositoriesQuery = useInfiniteQuery({
    queryKey: [...projectKey, "repositories", connectionID],
    queryFn: ({ pageParam, signal }) =>
      readDiscovery(signal, () =>
        discoverProjectSCMRepositories(
          projectID,
          connectionID,
          pageParam,
          signal,
        ),
      ),
    initialPageParam: 1,
    getNextPageParam: (last) => last.next_page,
    enabled: Boolean(projectID && connectionID),
    retry: false,
    gcTime: 0,
  });
  const repositoriesDenied = isRepositoryAccessDenied(repositoriesQuery.error);
  const repositories = repositoriesDenied
    ? []
    : Array.from(
        new Map(
          repositoriesQuery.data?.pages.flatMap((page) =>
            page.items.map(
              (item) => [item.provider_repository_id, item] as const,
            ),
          ),
        ).values(),
      );
  const selected =
    draft?.connectionID === connectionID
      ? repositories.find(
          (repository) =>
            repository.provider_repository_id === draft.repositoryID &&
            !repository.disabled,
        )
      : undefined;

  if (draft && !selected) setDraft(undefined);
  if (chosenConnection && !hasChosenConnection) setChosenConnection("");

  return {
    connectionsQuery,
    connectionsDenied,
    connections,
    connectionID,
    repositoriesQuery,
    repositoriesDenied,
    repositories,
    selected,
    ref: selected ? (draft?.ref ?? "") : "",
    chooseConnection: (id: string) => {
      setChosenConnection(id);
      setDraft(undefined);
    },
    chooseRepository: (id: string) => {
      const repository = repositories.find(
        (item) => item.provider_repository_id === id && !item.disabled,
      );
      setDraft(
        repository
          ? {
              connectionID,
              repositoryID: id,
              ref: repository.default_branch ?? "",
            }
          : undefined,
      );
    },
    editRef: (ref: string) => {
      if (draft) setDraft({ ...draft, ref });
    },
    refreshAccess: () => {
      setDraft(undefined);
      void client.invalidateQueries({ queryKey: projectKey });
    },
  };
}

export function JobCreatePage() {
  const auth = useAuth();
  const identity = JSON.stringify([
    auth.authStatus,
    auth.authMode,
    auth.authMethod,
    auth.currentUser?.id,
  ]);
  return <JobCreateForm key={identity} identity={identity} />;
}

function JobCreateForm({ identity }: { identity: string }) {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [searchParams] = useSearchParams();
  const [projectID, setProjectID] = useState("");
  const [name, setName] = useState("");
  const [priority, setPriority] = useState("5");
  const [sourceMode, setSourceMode] = useState<"connected" | "manual">(
    "connected",
  );
  const [repositoryURL, setRepositoryURL] = useState("");
  const [manualRef, setManualRef] = useState("main");
  const [pushEnabled, setPushEnabled] = useState(false);
  const [pullRequestEnabled, setPullRequestEnabled] = useState(false);
  const [pushBranch, setPushBranch] = useState("main");
  const [pipelineMode, setPipelineMode] = useState<PipelineMode>("inline");
  const [pipelineYAML, setPipelineYAML] = useState(DEFAULT_PIPELINE_YAML);
  const [pipelinePath, setPipelinePath] = useState(".coyote/pipeline.yml");
  const [managedImage, setManagedImage] = useState<ManagedBuildImageValue>({
    enabled: false,
    managedImageName: "go",
    pipelinePath: ".coyote/pipeline.yml",
    writeCredentialID: "",
    botBranchPrefix: "coyote/managed-image-refresh",
    commitAuthorName: "Coyote CI Bot",
    commitAuthorEmail: "bot@coyote-ci.local",
  });
  const [enabled, setEnabled] = useState(true);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  const { data: credentials = [], isLoading: credentialsLoading } = useQuery({
    queryKey: ["source-credentials"],
    queryFn: () => listSourceCredentials(),
  });

  const { data: projects = [], isLoading: projectsLoading } = useQuery({
    queryKey: ["projects"],
    queryFn: () => listProjects(),
  });

  const requestedProjectID = searchParams.get("project_id")?.trim() ?? "";
  const hasRequestedProject = projects.some(
    (project) => project.id === requestedProjectID,
  );
  const selectedProjectID =
    projectID ||
    (hasRequestedProject ? requestedProjectID : "") ||
    projects[0]?.id ||
    "";
  const connected = useConnectedRepository(
    sourceMode === "connected" ? selectedProjectID : "",
    identity,
  );
  const defaultRef = sourceMode === "connected" ? connected.ref : manualRef;

  const createMutation = useMutation({
    mutationFn: createJob,
    onMutate: () => {
      setErrorMessage(null);
      return captureAuthCacheSession(queryClient);
    },
    onSuccess: (job, _input, isCurrent) => {
      if (isCurrent?.()) navigate(`/jobs/${job.id}`);
    },
    onError: (mutationError, input, isCurrent) => {
      if (!isCurrent?.()) return;
      if (input.scm_repository && isRepositoryAccessDenied(mutationError)) {
        connected.refreshAccess();
        setErrorMessage(
          "Access denied for the selected SCM repository. Project access may have changed, or the repository may be disabled in Coyote CI.",
        );
        return;
      }
      setErrorMessage(`Failed to create job: ${String(mutationError)}`);
    },
  });

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();

    const trimmedProjectID = selectedProjectID.trim();
    const trimmedName = name.trim();
    const parsedPriority = Number.parseInt(priority, 10);
    const trimmedRepositoryURL = repositoryURL.trim();
    const trimmedDefaultRef = defaultRef.trim();
    const trimmedPushBranch = pushBranch.trim();

    if (!trimmedProjectID || !trimmedName) {
      setErrorMessage("Project and name are required.");
      return;
    }

    let repository: CreateJobRepositorySource;
    if (sourceMode === "connected") {
      if (!connected.selected) {
        setErrorMessage("Select a connected repository.");
        return;
      }
      repository = {
        scm_repository: {
          connection_id: connected.connectionID,
          provider_repository_id: connected.selected.provider_repository_id,
        },
      };
    } else if (trimmedRepositoryURL) {
      repository = { repository_url: trimmedRepositoryURL };
    } else {
      setErrorMessage("Repository URL is required.");
      return;
    }

    if (!trimmedDefaultRef) {
      setErrorMessage("Default ref is required.");
      return;
    }

    if (
      Number.isNaN(parsedPriority) ||
      parsedPriority < MIN_PRIORITY ||
      parsedPriority > MAX_PRIORITY
    ) {
      setErrorMessage("Priority must be a number from 1 to 10.");
      return;
    }

    if (
      managedImage.enabled &&
      (!managedImage.managedImageName.trim() ||
        !managedImage.pipelinePath.trim() ||
        !managedImage.writeCredentialID.trim())
    ) {
      setErrorMessage(
        "Managed build image name, pipeline path, and write credential are required when automation is enabled.",
      );
      return;
    }

    const managedImagePayload = managedImage.enabled
      ? {
          enabled: true,
          managed_image_name: managedImage.managedImageName.trim(),
          pipeline_path: managedImage.pipelinePath.trim(),
          write_credential_id: managedImage.writeCredentialID.trim(),
          bot_branch_prefix: managedImage.botBranchPrefix.trim(),
          commit_author_name: managedImage.commitAuthorName.trim(),
          commit_author_email: managedImage.commitAuthorEmail.trim(),
        }
      : undefined;

    if (pipelineMode === "inline") {
      const trimmedYAML = pipelineYAML.trim();
      if (!trimmedYAML) {
        setErrorMessage("Pipeline YAML is required.");
        return;
      }
      createMutation.mutate({
        project_id: trimmedProjectID,
        name: trimmedName,
        priority: parsedPriority,
        ...repository,
        default_ref: trimmedDefaultRef,
        push_enabled: pushEnabled,
        pull_request_enabled: pullRequestEnabled,
        push_branch: pushEnabled ? trimmedPushBranch : "",
        pipeline_yaml: trimmedYAML,
        managed_image: managedImagePayload,
        enabled,
      });
    } else {
      const trimmedPath = pipelinePath.trim();
      if (!trimmedPath) {
        setErrorMessage("Pipeline file path is required.");
        return;
      }
      createMutation.mutate({
        project_id: trimmedProjectID,
        name: trimmedName,
        priority: parsedPriority,
        ...repository,
        default_ref: trimmedDefaultRef,
        push_enabled: pushEnabled,
        pull_request_enabled: pullRequestEnabled,
        push_branch: pushEnabled ? trimmedPushBranch : "",
        pipeline_path: trimmedPath,
        managed_image: managedImagePayload,
        enabled,
      });
    }
  };

  return (
    <div className="ci-workspace">
      <Link
        to={
          hasRequestedProject
            ? `/projects/${encodeURIComponent(requestedProjectID)}`
            : "/jobs"
        }
      >
        {hasRequestedProject ? "← Back to project" : "← Back to jobs"}
      </Link>
      <h2>Create Job</h2>
      <p className="subtle-text">
        Define a reusable pipeline. Builds are created by running a job.
      </p>

      <form className="job-form" onSubmit={onSubmit}>
        <label htmlFor="job-project-id">Project</label>
        <select
          id="job-project-id"
          value={selectedProjectID}
          onChange={(event) => {
            setProjectID(event.target.value);
            setErrorMessage(null);
          }}
          disabled={createMutation.isPending || projectsLoading}
        >
          <option value="">Select a project</option>
          {projects.map((project) => (
            <option key={project.id} value={project.id}>
              {project.name} ({project.slug})
            </option>
          ))}
        </select>
        {projects.length === 0 && !projectsLoading && (
          <p className="subtle-text">
            No projects found.{" "}
            <Link to="/projects">Create a project first.</Link>
          </p>
        )}

        <label htmlFor="job-name">Name</label>
        <input
          id="job-name"
          value={name}
          onChange={(event) => setName(event.target.value)}
          disabled={createMutation.isPending}
          placeholder="backend-ci"
        />

        <label htmlFor="job-priority">Priority</label>
        <input
          id="job-priority"
          type="number"
          min={MIN_PRIORITY}
          max={MAX_PRIORITY}
          value={priority}
          onChange={(event) => setPriority(event.target.value)}
          disabled={createMutation.isPending}
        />
        <p className="subtle-text">
          Higher priority builds are dispatched first. Default is 5.
        </p>

        <fieldset disabled={createMutation.isPending}>
          <legend>Repository Source</legend>
          <label className="radio-label">
            <input
              type="radio"
              name="repository-source"
              checked={sourceMode === "connected"}
              onChange={() => {
                setSourceMode("connected");
                setErrorMessage(null);
              }}
            />
            Connected source control
          </label>
          <label className="radio-label">
            <input
              type="radio"
              name="repository-source"
              checked={sourceMode === "manual"}
              onChange={() => {
                setSourceMode("manual");
                setErrorMessage(null);
              }}
            />
            Manual URL
          </label>
        </fieldset>

        {sourceMode === "connected" ? (
          <ConnectedRepositoryFields
            picker={connected}
            projectID={selectedProjectID}
            disabled={createMutation.isPending}
          />
        ) : (
          <>
            <label htmlFor="job-repository-url">Repository URL</label>
            <input
              id="job-repository-url"
              value={repositoryURL}
              onChange={(event) => setRepositoryURL(event.target.value)}
              disabled={createMutation.isPending}
              placeholder="https://github.com/org/repo.git"
            />
          </>
        )}

        <label htmlFor="job-default-ref">Default Ref</label>
        <input
          id="job-default-ref"
          value={defaultRef}
          onChange={(event) => {
            if (sourceMode === "connected")
              connected.editRef(event.target.value);
            else setManualRef(event.target.value);
          }}
          disabled={
            createMutation.isPending ||
            (sourceMode === "connected" && !connected.selected)
          }
          placeholder="main"
        />

        <label className="checkbox-label" htmlFor="job-push-enabled">
          <input
            id="job-push-enabled"
            type="checkbox"
            checked={pushEnabled}
            onChange={(event) => setPushEnabled(event.target.checked)}
            disabled={createMutation.isPending}
          />
          Enable push trigger
        </label>

        {pushEnabled && (
          <>
            <label htmlFor="job-push-branch">Push Branch</label>
            <input
              id="job-push-branch"
              value={pushBranch}
              onChange={(event) => setPushBranch(event.target.value)}
              disabled={createMutation.isPending}
              placeholder="main"
            />
          </>
        )}

        <label className="checkbox-label" htmlFor="job-pull-request-enabled">
          <input
            id="job-pull-request-enabled"
            type="checkbox"
            checked={pullRequestEnabled}
            onChange={(event) => setPullRequestEnabled(event.target.checked)}
            disabled={createMutation.isPending}
          />
          Enable pull request trigger
        </label>

        <fieldset disabled={createMutation.isPending}>
          <legend>Pipeline Source</legend>
          <label className="radio-label">
            <input
              type="radio"
              name="pipeline-mode"
              value="inline"
              checked={pipelineMode === "inline"}
              onChange={() => setPipelineMode("inline")}
            />
            Inline YAML
          </label>
          <label className="radio-label">
            <input
              type="radio"
              name="pipeline-mode"
              value="repo"
              checked={pipelineMode === "repo"}
              onChange={() => setPipelineMode("repo")}
            />
            File in repository
          </label>
        </fieldset>

        {pipelineMode === "inline" && (
          <>
            <label htmlFor="job-pipeline-yaml">Pipeline YAML</label>
            <textarea
              id="job-pipeline-yaml"
              value={pipelineYAML}
              onChange={(event) => setPipelineYAML(event.target.value)}
              rows={14}
              disabled={createMutation.isPending}
            />
          </>
        )}

        {pipelineMode === "repo" && (
          <>
            <label htmlFor="job-pipeline-path">Pipeline File Path</label>
            <input
              id="job-pipeline-path"
              value={pipelinePath}
              onChange={(event) => setPipelinePath(event.target.value)}
              disabled={createMutation.isPending}
              placeholder=".coyote/pipeline.yml"
            />
            <p className="subtle-text">
              Path to pipeline file inside the repository. Loaded at build time.
            </p>
          </>
        )}

        <ManagedBuildImageFields
          value={managedImage}
          onChange={(patch) =>
            setManagedImage((current) => ({ ...current, ...patch }))
          }
          credentials={credentials}
          credentialsLoading={credentialsLoading}
          disabled={createMutation.isPending}
        />

        <label className="checkbox-label" htmlFor="job-enabled">
          <input
            id="job-enabled"
            type="checkbox"
            checked={enabled}
            onChange={(event) => setEnabled(event.target.checked)}
            disabled={createMutation.isPending}
          />
          Enabled
        </label>

        <button type="submit" disabled={createMutation.isPending}>
          {createMutation.isPending ? "Creating…" : "Create Job"}
        </button>
      </form>

      {errorMessage && <p className="error-text">{errorMessage}</p>}
    </div>
  );
}

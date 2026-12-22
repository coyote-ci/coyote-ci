import { useState } from "react";
import type { UseInfiniteQueryResult } from "@tanstack/react-query";
import { APIError, type DiscoveredSCMRepository } from "../api";

type DiscoveryQuery = Pick<
  UseInfiniteQueryResult,
  | "error"
  | "isLoading"
  | "isFetching"
  | "isSuccess"
  | "hasNextPage"
  | "isFetchingNextPage"
  | "isFetchNextPageError"
  | "fetchNextPage"
  | "refetch"
>;

interface Picker {
  connectionsQuery: DiscoveryQuery;
  connectionsDenied: boolean;
  connections: { connection_id: string; display_name: string }[];
  connectionID: string;
  repositoriesQuery: DiscoveryQuery;
  repositoriesDenied: boolean;
  repositories: DiscoveredSCMRepository[];
  selected?: DiscoveredSCMRepository;
  chooseConnection: (id: string) => void;
  chooseRepository: (id: string) => void;
}

function DiscoveryProgress({
  query,
  resource,
  denied,
}: {
  query: DiscoveryQuery;
  resource: "connections" | "repositories";
  denied: boolean;
}) {
  const { error } = query;
  if (denied) {
    return (
      <p role="alert" className="error-text">
        Access denied for these SCM {resource}.
      </p>
    );
  }
  if (query.isLoading) return <p role="status">Loading SCM {resource}...</p>;

  return (
    <>
      {error && (
        <p role="alert" className="error-text">
          {error instanceof APIError && error.status === 429
            ? "The source control provider rate limit was reached. Try again later."
            : `Unable to load SCM ${resource}.`}
        </p>
      )}
      {(error || query.hasNextPage) && (
        <button
          type="button"
          disabled={query.isFetching}
          onClick={() => {
            if (query.isFetchNextPageError || !error)
              void query.fetchNextPage();
            else void query.refetch();
          }}
        >
          {query.isFetchingNextPage
            ? "Loading more..."
            : error
              ? `Retry loading ${resource}`
              : `Load more ${resource}`}
        </button>
      )}
    </>
  );
}

function repositoryLabel(repository: DiscoveredSCMRepository) {
  return [
    repository.full_name,
    repository.default_branch && `Default: ${repository.default_branch}`,
    repository.private && "Private",
    repository.archived && "Archived",
    repository.disabled && "Provider disabled",
  ]
    .filter(Boolean)
    .join(" | ");
}

function RepositoryResults({ picker }: { picker: Picker }) {
  const [filter, setFilter] = useState("");
  const { repositories, repositoriesQuery, selected } = picker;
  const search = filter.trim().toLowerCase();
  const matches = repositories.filter((repository) =>
    repository.full_name.toLowerCase().includes(search),
  );
  const selectedOutsideFilter = selected && !matches.includes(selected);

  return (
    <>
      {repositories.length > 0 && (
        <>
          <label htmlFor="job-scm-filter">Filter loaded repositories</label>
          <input
            id="job-scm-filter"
            value={filter}
            onChange={(event) => setFilter(event.target.value)}
          />
          <label htmlFor="job-scm-repository">Repository</label>
          <select
            id="job-scm-repository"
            value={selected?.provider_repository_id ?? ""}
            onChange={(event) => picker.chooseRepository(event.target.value)}
          >
            <option value="">Select a repository</option>
            {(selectedOutsideFilter ? [selected, ...matches] : matches).map(
              (repository) => (
                <option
                  key={repository.provider_repository_id}
                  value={repository.provider_repository_id}
                  disabled={repository.disabled}
                >
                  {repositoryLabel(repository)}
                </option>
              ),
            )}
          </select>
          {matches.length === 0 && (
            <p role="status">No loaded repositories match this filter.</p>
          )}
        </>
      )}
      {repositoriesQuery.isSuccess && repositories.length === 0 && (
        <p>No accessible repositories found.</p>
      )}
      <DiscoveryProgress
        query={repositoriesQuery}
        resource="repositories"
        denied={picker.repositoriesDenied}
      />
    </>
  );
}

export function ConnectedRepositoryFields({
  picker,
  projectID,
  disabled,
}: {
  picker: Picker;
  projectID: string;
  disabled: boolean;
}) {
  const { connections, connectionsQuery, connectionID } = picker;
  if (!projectID)
    return <p>Select a project to browse connected repositories.</p>;

  return (
    <fieldset disabled={disabled}>
      <legend>Connected repository</legend>
      <p className="subtle-text">
        Previously unused repositories are registered automatically when you
        create a job.
      </p>
      {connections.length > 0 && (
        <>
          <label htmlFor="job-scm-connection">SCM connection</label>
          <select
            id="job-scm-connection"
            value={connectionID}
            onChange={(event) => picker.chooseConnection(event.target.value)}
          >
            <option value="" disabled>
              Select a connection
            </option>
            {connections.map((connection) => (
              <option
                key={connection.connection_id}
                value={connection.connection_id}
              >
                {connection.display_name}
              </option>
            ))}
          </select>
        </>
      )}
      {connectionsQuery.isSuccess &&
        connections.length === 0 &&
        !connectionsQuery.hasNextPage && (
          <p>
            No enabled SCM connections are granted to this project. Select
            Manual URL to enter a repository URL.
          </p>
        )}
      <DiscoveryProgress
        query={connectionsQuery}
        resource="connections"
        denied={picker.connectionsDenied}
      />
      {connectionID && (
        <RepositoryResults
          key={JSON.stringify([projectID, connectionID])}
          picker={picker}
        />
      )}
    </fieldset>
  );
}

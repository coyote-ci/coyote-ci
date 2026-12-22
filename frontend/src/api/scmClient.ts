import type { DataEnvelope } from "../types/build";
import {
  BASE,
  deleteNoContent,
  fetchJSON,
  postJSON,
  postNoBodyJSON,
} from "./request";

export interface GitHubAppRegistration {
  id: string;
  app_id: string;
  display_name?: string;
  api_base_url: string;
  web_base_url: string;
  webhook_configured: boolean;
}

export interface SCMConnection {
  id: string;
  provider: string;
  display_name: string;
  web_base_url: string;
  enabled: boolean;
  health_status: string;
  github_app?: GitHubAppRegistration;
  github_installation?: {
    app_registration_id: string;
    installation_id: string;
  };
}

export interface RegisteredRepository {
  id: string;
  connection_id: string;
  provider_repository_id: string;
  full_name: string;
  default_branch?: string;
  archived: boolean;
  disabled: boolean;
}

export interface SCMProjectConnectionGrant {
  connection_id: string;
  project_id: string;
  created_at: string;
}

export interface ProjectSCMConnection {
  connection_id: string;
  display_name: string;
  provider: string;
  web_base_url: string;
}

export interface DiscoveredSCMRepository {
  connection_id: string;
  provider_repository_id: string;
  full_name: string;
  name: string;
  owner: string;
  web_url: string;
  default_branch?: string | null;
  private: boolean;
  archived: boolean;
  disabled: boolean;
}

interface SCMDiscoveryPage<Item> {
  items: Item[];
  next_page: number | null;
}

export interface CreateGitHubAppInput {
  app_id: string;
  display_name: string;
  api_base_url: string;
  web_base_url: string;
  private_key_secret_ref: string;
  webhook_secret_ref: string;
}

export interface CreateGitHubConnectionInput {
  app_registration_id: string;
  display_name: string;
  installation_id: string;
  account_login: string;
  account_type: string;
  target_id: string;
  enabled: boolean;
}

export type RegisterGitHubRepositoryInput = { connection_id: string } & (
  { provider_repository_id: string } | { owner: string; name: string }
);

const base = "/settings/scm";

async function fetchSCMDiscoveryPage<Item>(
  path: string,
  page: number,
  signal?: AbortSignal,
) {
  const { data } = await fetchJSON<DataEnvelope<SCMDiscoveryPage<Item>>>(
    `${path}?page=${page}`,
    { signal },
  );
  return data;
}

export function listProjectSCMConnections(
  projectID: string,
  page: number,
  signal?: AbortSignal,
) {
  return fetchSCMDiscoveryPage<ProjectSCMConnection>(
    `/projects/${encodeURIComponent(projectID)}/scm/connections`,
    page,
    signal,
  );
}

export function discoverProjectSCMRepositories(
  projectID: string,
  connectionID: string,
  page: number,
  signal?: AbortSignal,
) {
  return fetchSCMDiscoveryPage<DiscoveredSCMRepository>(
    `/projects/${encodeURIComponent(projectID)}/scm/connections/${encodeURIComponent(connectionID)}/repositories`,
    page,
    signal,
  );
}

function projectGrantsPath(connectionID: string) {
  return `${base}/connections/${encodeURIComponent(connectionID)}/project-grants`;
}

export function buildGitHubAppWebhookURL(origin: string, id: string) {
  const api = new URL(BASE, origin);
  return `${api.origin}${api.pathname.replace(/\/$/, "")}/webhooks/github/apps/${encodeURIComponent(id)}`;
}

export async function listGitHubApps() {
  const { data } = await fetchJSON<
    DataEnvelope<{ github_apps: GitHubAppRegistration[] }>
  >(`${base}/github-apps`);
  return data.github_apps;
}

export async function listSCMConnections() {
  const { data } = await fetchJSON<
    DataEnvelope<{ connections: SCMConnection[] }>
  >(`${base}/connections`);
  return data.connections;
}

export async function listSCMProjectConnectionGrants(
  connectionID: string,
  signal?: AbortSignal,
) {
  const { data } = await fetchJSON<
    DataEnvelope<{ grants: SCMProjectConnectionGrant[] }>
  >(projectGrantsPath(connectionID), { signal });
  return data.grants;
}

export async function grantSCMProjectConnection(
  connectionID: string,
  projectID: string,
) {
  const { data } = await fetchJSON<DataEnvelope<SCMProjectConnectionGrant>>(
    `${projectGrantsPath(connectionID)}/${encodeURIComponent(projectID)}`,
    { method: "PUT" },
  );
  return data;
}

export async function revokeSCMProjectConnection(
  connectionID: string,
  projectID: string,
) {
  await deleteNoContent(
    `${projectGrantsPath(connectionID)}/${encodeURIComponent(projectID)}`,
  );
}

export async function listRegisteredRepositories() {
  const { data } = await fetchJSON<
    DataEnvelope<{ repositories: RegisteredRepository[] }>
  >(`${base}/repositories`);
  return data.repositories;
}

export async function createGitHubApp(input: CreateGitHubAppInput) {
  await postJSON(`${base}/github-apps`, input);
}

export async function createGitHubConnection(
  input: CreateGitHubConnectionInput,
) {
  await postJSON(`${base}/connections/github-app-installations`, input);
}

export async function setSCMConnectionEnabled(id: string, enabled: boolean) {
  await fetchJSON(`${base}/connections/${encodeURIComponent(id)}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ enabled }),
  });
}

export async function testSCMConnection(id: string) {
  await postNoBodyJSON(`${base}/connections/${encodeURIComponent(id)}/test`);
}

export async function registerGitHubRepository(
  input: RegisterGitHubRepositoryInput,
) {
  await postJSON(`${base}/repositories`, input);
}

export async function refreshRegisteredRepository(id: string) {
  await postNoBodyJSON(
    `${base}/repositories/${encodeURIComponent(id)}/refresh`,
  );
}

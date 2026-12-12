import type {
  CreateServiceAccountRequest,
  GrantServiceAccountProjectRequest,
  IssuedServiceAccountCredential,
  IssueServiceAccountCredentialRequest,
  ServiceAccount,
  ServiceAccountCredential,
  ServiceAccountDetail,
  ServiceAccountProjectGrant,
  UpdateServiceAccountRequest,
} from "../types/serviceAccount";
import {
  deleteNoContent,
  fetchJSON,
  postJSON,
  postNoBodyJSON,
} from "./request";

type DataEnvelope<T> = { data: T };

const root = "/admin/service-accounts";

function accountPath(id: string) {
  return `${root}/${encodeURIComponent(id)}`;
}

function projectPath(id: string, projectID: string) {
  return `${accountPath(id)}/projects/${encodeURIComponent(projectID)}`;
}

export async function listServiceAccounts(): Promise<ServiceAccount[]> {
  const { data } =
    await fetchJSON<DataEnvelope<{ service_accounts: ServiceAccount[] }>>(root);
  return data.service_accounts;
}

export async function createServiceAccount(
  input: CreateServiceAccountRequest,
): Promise<ServiceAccount> {
  const { data } = await postJSON<
    DataEnvelope<ServiceAccount>,
    CreateServiceAccountRequest
  >(root, input);
  return data;
}

export async function getServiceAccount(
  id: string,
): Promise<ServiceAccountDetail> {
  const { data } = await fetchJSON<DataEnvelope<ServiceAccountDetail>>(
    accountPath(id),
  );
  return data;
}

export async function updateServiceAccount(
  id: string,
  input: UpdateServiceAccountRequest,
): Promise<ServiceAccount> {
  const { data } = await fetchJSON<DataEnvelope<ServiceAccount>>(
    accountPath(id),
    {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(input),
    },
  );
  return data;
}

export async function grantServiceAccountProject(
  id: string,
  projectID: string,
  input: GrantServiceAccountProjectRequest,
): Promise<ServiceAccountProjectGrant> {
  const { data } = await fetchJSON<DataEnvelope<ServiceAccountProjectGrant>>(
    projectPath(id, projectID),
    {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(input),
    },
  );
  return data;
}

export function removeServiceAccountProject(id: string, projectID: string) {
  return deleteNoContent(projectPath(id, projectID));
}

export async function disableServiceAccount(
  id: string,
): Promise<ServiceAccount> {
  const { data } = await postNoBodyJSON<DataEnvelope<ServiceAccount>>(
    `${accountPath(id)}/disable`,
  );
  return data;
}

export async function reactivateServiceAccount(
  id: string,
): Promise<ServiceAccount> {
  const { data } = await postNoBodyJSON<DataEnvelope<ServiceAccount>>(
    `${accountPath(id)}/reactivate`,
  );
  return data;
}

export async function listServiceAccountCredentials(
  id: string,
): Promise<ServiceAccountCredential[]> {
  const { data } = await fetchJSON<
    DataEnvelope<{ credentials: ServiceAccountCredential[] }>
  >(`${accountPath(id)}/credentials`);
  return data.credentials;
}

export async function issueServiceAccountCredential(
  id: string,
  input: IssueServiceAccountCredentialRequest,
): Promise<IssuedServiceAccountCredential> {
  const { data } = await postJSON<
    DataEnvelope<IssuedServiceAccountCredential>,
    IssueServiceAccountCredentialRequest
  >(`${accountPath(id)}/credentials`, input);
  return data;
}

export function revokeServiceAccountCredential(
  id: string,
  credentialID: string,
) {
  return deleteNoContent(
    `${accountPath(id)}/credentials/${encodeURIComponent(credentialID)}`,
  );
}
